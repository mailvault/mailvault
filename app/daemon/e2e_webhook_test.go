package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"filippo.io/age"
	"github.com/mailvault/mailvault/app/api"
	"github.com/mailvault/mailvault/domain/account"
	"github.com/mailvault/mailvault/domain/endpoint"
	"github.com/mailvault/mailvault/domain/routing"
	"github.com/mailvault/mailvault/gateways/repository/pg"
	resolverapi "github.com/mailvault/mailvault/gateways/resolver/api"
	"github.com/mailvault/mailvault/internal/testpg"
	"github.com/mailvault/mailvault/internal/websign"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestEndToEndEncryptedWebhookDelivery is the executable proof that the
// webhook feature is actually connected. Every part of it is tested in
// isolation, and none of the ways it could stay unwired break the build.
//
// So this deliberately goes through build(ctx, cfg) rather than assembling
// the pieces by hand: a real Config, the real construction path, a real
// SMTP transaction over a real socket, resolved out of a real database, and
// a real POST arriving at a real HTTP server. Then it decrypts the body with
// a real age identity and verifies the signature against the key the daemon
// publishes at its own well-known route.
//
// If build stopped wiring the poster, the guard, the signer, the recipient
// validator or the health recorder, this test fails. That is the entire
// point of it.
func TestEndToEndEncryptedWebhookDelivery(t *testing.T) {
	if testing.Short() {
		t.Skip("requires docker")
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	identity, err := age.GenerateX25519Identity()
	require.NoError(t, err)

	endpointSrv, posts := endpointServer(t)

	pool, dsn := testpg.Start(t)
	domainID := seedDomain(t, pool, "example.test")
	endpointID := seedAliasWithEndpoint(t, pool, domainID, "hooks",
		endpointSrv.URL, identity.Recipient().String())

	d, err := build(ctx, webhookE2EConfig(dsn))
	require.NoError(t, err)
	defer d.pool.Close()
	defer func() { _ = d.httpLn.Close() }()

	// The wiring itself, asserted before a single byte moves: each of these
	// is nil in the unwired state and nothing else would notice.
	require.NotNil(t, d.poster, "build must wire a poster, or every endpoint delivery fails permanently")
	require.NotNil(t, d.endpoints, "build must wire the endpoints use case, or /v1/endpoints is unmounted")
	require.Len(t, d.signingKeys, 1, "build must publish the verifying half of the signing key")
	// A key that is not one, on an endpoint otherwise acceptable: refused
	// before anything is stored, and refused by the parser. Built without a
	// validator the use case refuses every key, which reads the same from
	// the status code and differs only in why.
	_, probeErr := d.endpoints.Add(ctx, "wiring-probe", endpoint.Input{
		Name: "wiring-probe", URL: endpointSrv.URL, AgeRecipient: "age1notakey", Encrypt: true,
	})
	require.ErrorIs(t, probeErr, endpoint.ErrInvalidRecipient)
	assert.NotContains(t, probeErr.Error(), "not wired",
		"build must give the endpoints use case a recipient validator, which fails closed without one")

	done := make(chan error, 1)
	go func() { done <- d.smtpSrv.Serve(d.smtpLn) }()
	t.Cleanup(func() {
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer shutdownCancel()
		_ = d.smtpSrv.Shutdown(shutdownCtx)
		assert.NoError(t, <-done, "Serve should return nil after Shutdown")
	})

	const subject = "quarterly-numbers-webhook"
	raw := "From: cfo@corp.example\r\n" +
		"To: hooks@example.test\r\n" +
		"Subject: " + subject + "\r\n" +
		"\r\n" +
		"revenue was 4.2M and the acquisition closes friday\r\n"

	require.NoError(t, sendMessageFrom(t, d.smtpLn.Addr().String(), "cfo@corp.example", "hooks@example.test", raw))

	got := posts()
	require.Len(t, got, 1, "one inbound message must produce exactly one POST")
	post := got[0]

	// 1. It left encrypted. Asserted as "the plaintext is not in there"
	//    first, because that is the claim, and then positively by actually
	//    decrypting it — either check alone is weaker than it looks.
	assert.Equal(t, "age", post.headers.Get("X-MailVault-Encryption"))
	assert.NotContains(t, string(post.body), subject,
		"the posted body must not carry the subject in the clear")
	assert.NotContains(t, string(post.body), "acquisition closes friday",
		"the posted body must not carry the message body in the clear")

	r, err := age.Decrypt(bytes.NewReader(post.body), identity)
	require.NoError(t, err, "the posted body must decrypt with the endpoint's own age identity")
	plain, err := io.ReadAll(r)
	require.NoError(t, err)

	var payload struct {
		Recipient string `json:"recipient"`
		Message   struct {
			Subject string `json:"subject"`
		} `json:"message"`
		Auth struct {
			Action string `json:"action"`
			SPF    struct {
				Result string `json:"result"`
			} `json:"spf"`
			DMARC struct {
				Result string `json:"result"`
			} `json:"dmarc"`
		} `json:"authentication"`
	}
	require.NoError(t, json.Unmarshal(plain, &payload))
	assert.Equal(t, "hooks@example.test", payload.Recipient)
	assert.Equal(t, subject, payload.Message.Subject)

	// The documented authentication block is actually filled in. It was
	// permanently empty until the SMTP session started carrying the verify
	// result onto the envelope: only the poster's own unit test ever set
	// that field, so every real delivery shipped
	// "spf":{"result":""} while docs/webhooks.md showed it populated. A
	// receiver gating on dmarc.result would have seen "" forever.
	assert.Equal(t, "accept", payload.Auth.Action,
		"the pipeline's verdict must reach the payload, not the zero value")
	assert.NotEmpty(t, payload.Auth.SPF.Result,
		"every check reports a status, even a disabled one (\"none\") — never an empty string")
	assert.NotEmpty(t, payload.Auth.DMARC.Result)

	// 2. The signature verifies against the key this daemon publishes, with
	//    the id it publishes it under. A receiver that fetched the key from
	//    the well-known route and ran websign.Verify — which is exactly what
	//    docs/webhooks.md tells them to do — gets this result.
	rec := httptest.NewRecorder()
	d.handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/.well-known/mailvault-webhook-keys", nil))
	require.Equal(t, http.StatusOK, rec.Code)

	var keySet struct {
		Keys []struct {
			ID        string `json:"id"`
			Alg       string `json:"alg"`
			PublicKey string `json:"public_key"`
		} `json:"keys"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &keySet))
	require.Len(t, keySet.Keys, 1, "the well-known route must publish the signing key, or no receiver can verify")
	assert.Equal(t, "e2e", keySet.Keys[0].ID)
	assert.Equal(t, "ed25519", keySet.Keys[0].Alg)

	sig := post.headers.Get("X-MailVault-Signature")
	require.NotEmpty(t, sig)
	assert.Contains(t, sig, "k=e2e", "the header must name the key id the well-known route publishes")

	// The management surface is mounted too: 401 (no api key) rather than
	// 404 (no such route). A nil endpoints service unmounts /v1/endpoints
	// silently, and nothing else in this daemon would look any different.
	rec = httptest.NewRecorder()
	d.handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/endpoints", nil))
	assert.Equal(t, http.StatusUnauthorized, rec.Code,
		"/v1/endpoints must be mounted; a 404 here means the endpoints use case was not wired into the router")

	// And the internal health-report surface the smtp role calls back on.
	// It is mounted only when build passed a non-nil health recorder, so a
	// 404 here means that wiring was dropped — which would cost a split
	// deployment its endpoint health silently, with delivery still working.
	healthReq := httptest.NewRequest(http.MethodPost, "/internal/v1/endpoint-health",
		strings.NewReader(`{"endpoint_id":"`+endpointID+`","ok":true}`))
	healthReq.Header.Set("Authorization", "Bearer "+testInternalToken)
	healthReq.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	d.handler.ServeHTTP(rec, healthReq)
	assert.Equal(t, http.StatusNoContent, rec.Code,
		"/internal/v1/endpoint-health must be mounted with a live recorder behind it")
	assert.NoError(t, websign.Verify(sig, post.body, keySet.Keys[0].PublicKey, time.Now(), 5*time.Minute))

	// Flip one byte and it must stop verifying, or the check above proves
	// nothing about the signature.
	tampered := append([]byte(nil), post.body...)
	tampered[len(tampered)-1] ^= 0xff
	assert.Error(t, websign.Verify(sig, tampered, keySet.Keys[0].PublicKey, time.Now(), 5*time.Minute))

	// 3. Health was recorded, which is what proves the poster's Recorder was
	//    wired for this role rather than left nil. An all-role daemon writes
	//    it straight to the database it owns.
	var successes int
	require.Eventually(t, func() bool {
		var lastSuccess *time.Time
		if err := pool.QueryRow(ctx,
			`SELECT last_success_at FROM endpoints WHERE id = $1`, endpointID).Scan(&lastSuccess); err != nil {
			return false
		}
		if lastSuccess != nil {
			successes++
		}
		return successes > 0
	}, 5*time.Second, 50*time.Millisecond,
		"a successful delivery must record endpoint health, or the poster's Recorder is not wired")
}

// TestEndToEndSMTPRoleReportsEndpointHealthOverTheInternalAPI is the
// role-specific half of the wiring, and the one that cannot be seen from a
// single-process test: the smtp role holds no database credentials at all,
// so its poster's health Recorder has to be the resolverapi.Client — the
// same client, the same token, the same internal surface it already resolves
// recipients through. Wire the wrong one and delivery still works perfectly;
// health simply stops being recorded, for ever, silently.
func TestEndToEndSMTPRoleReportsEndpointHealthOverTheInternalAPI(t *testing.T) {
	if testing.Short() {
		t.Skip("requires docker")
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	identity, err := age.GenerateX25519Identity()
	require.NoError(t, err)

	endpointSrv, posts := endpointServer(t)

	// --- The api role: a real database behind newRouter, with the internal
	// surface mounted. ---
	pool, _ := testpg.Start(t)
	domainID := seedDomain(t, pool, "example.test")
	endpointID := seedAliasWithEndpoint(t, pool, domainID, "hooks",
		endpointSrv.URL, identity.Recipient().String())

	// An unversioned report can update the initial version. Use an edited
	// row so dropping the version anywhere on the round trip fails the test.
	_, err = pool.Exec(ctx, "UPDATE endpoints SET config_version = 2 WHERE id = $1", endpointID)
	require.NoError(t, err)

	apiLog := slog.New(slog.NewTextHandler(io.Discard, nil))
	ts := httptest.NewServer(newRouter(
		Config{InternalToken: testInternalToken},
		api.Services{
			Accounts:       account.New(pg.NewAccountRepository(pool), apiLog),
			Routing:        routing.New(pg.NewRoutingRepository(pool), &net.Resolver{}, apiLog),
			Resolver:       pg.NewForwardRepository(pool),
			EndpointHealth: pg.NewEndpointRepository(pool),
		}, nil, apiLog,
	))
	defer ts.Close()

	// --- The smtp role, built by build() with no DATABASE_URL reachable
	// from it: DatabaseURL is left at migrationConfig's value but the role
	// never opens a pool, which is the property under test. ---
	cfg := webhookE2EConfig("postgres://unused@127.0.0.1:1/unused?sslmode=disable")
	cfg.Role = roleSMTP
	cfg.APIURL = ts.URL
	cfg.InternalToken = testInternalToken
	cfg.ResolveTimeout = 2 * time.Second

	d, err := build(ctx, cfg)
	require.NoError(t, err)
	require.Nil(t, d.pool, "the smtp role must open no database pool")
	defer func() { _ = d.httpLn.Close() }()

	require.NotNil(t, d.poster, "the smtp role must wire a poster: it is the role that delivers")
	assert.Nil(t, d.endpoints, "the smtp role owns no database and must wire no endpoints use case")
	assert.IsType(t, (*resolverapi.Client)(nil), d.resolver)

	done := make(chan error, 1)
	go func() { done <- d.smtpSrv.Serve(d.smtpLn) }()
	t.Cleanup(func() {
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer shutdownCancel()
		_ = d.smtpSrv.Shutdown(shutdownCtx)
		assert.NoError(t, <-done, "Serve should return nil after Shutdown")
	})

	raw := "From: cfo@corp.example\r\n" +
		"To: hooks@example.test\r\n" +
		"Subject: split-role-webhook\r\n" +
		"\r\n" +
		"posted from a pod with no database credentials\r\n"

	require.NoError(t, sendMessageFrom(t, d.smtpLn.Addr().String(), "cfo@corp.example", "hooks@example.test", raw))

	require.Len(t, posts(), 1, "the smtp role must post to the endpoint it learned about over HTTP")

	require.Eventually(t, func() bool {
		var lastSuccess *time.Time
		if err := pool.QueryRow(ctx,
			`SELECT last_success_at FROM endpoints WHERE id = $1`, endpointID).Scan(&lastSuccess); err != nil {
			return false
		}
		return lastSuccess != nil
	}, 5*time.Second, 50*time.Millisecond,
		"the smtp role must report delivery health back over /internal/v1/endpoint-health")
}

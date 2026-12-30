package daemon

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-smtp"
	"github.com/mailvault/mailvault/app/api"
	"github.com/mailvault/mailvault/app/smtpd"
	"github.com/mailvault/mailvault/domain/account"
	"github.com/mailvault/mailvault/domain/forward"
	"github.com/mailvault/mailvault/domain/routing"
	"github.com/mailvault/mailvault/gateways/repository/pg"
	resolverapi "github.com/mailvault/mailvault/gateways/resolver/api"
	"github.com/mailvault/mailvault/internal/testcert"
	"github.com/mailvault/mailvault/internal/testpg"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestEndToEndSplitRoles is the executable proof that the split-role
// architecture actually works: an api-role process that owns the database
// and answers a token-protected internal resolve endpoint, and a wholly
// separate smtp-role process that never touches a database at all — it
// resolves every recipient by calling the api role over HTTP — still
// deliver mail together exactly as the single "all" role does in every test
// above. It also pins the two properties that make exposing the smtp role
// to the internet with no database credentials safe: plaintext mail is
// refused outright (RequireTLS), and an unreachable api role defers mail
// with 451 rather than bouncing it with a 5xx.
//
// DNS is deliberately not exercised here, matching
// TestEndToEndAPIThenSMTPThenRelay: the domain is marked verified with a
// direct SQL update instead of the real verification path.
func TestEndToEndSplitRoles(t *testing.T) {
	if testing.Short() {
		t.Skip("requires docker")
	}

	ctx := context.Background()

	// --- 1. api role: real Postgres, InternalToken set so
	// /internal/v1/resolve mounts (see api.NewRouter's doc comment), served
	// over HTTP. Its own logger is captured into apiLogs. ---

	pool, _ := testpg.Start(t)

	apiLogs := &syncBuffer{}
	apiLog := capturedLogger(apiLogs)

	accounts := account.New(pg.NewAccountRepository(pool), apiLog)
	routes := routing.New(pg.NewRoutingRepository(pool), &net.Resolver{}, apiLog)

	ts := httptest.NewServer(newRouter(
		Config{RegistrationToken: "", InternalToken: testInternalToken},
		api.Services{
			Accounts:       accounts,
			Routing:        routes,
			Resolver:       pg.NewForwardRepository(pool),
			EndpointHealth: pg.NewEndpointRepository(pool),
		}, nil, apiLog,
	))
	defer ts.Close()

	// --- 2. smtp role, built by hand with no database anywhere on this
	// side: no pool, no pg repository, only an HTTP resolver pointed at ts.
	// That absence is the whole point of the split. Its own logger is
	// captured into a second buffer, smtpLogs. ---

	smtpLogs := &syncBuffer{}
	smtpLog := capturedLogger(smtpLogs)

	resolver, err := resolverapi.New(resolverapi.Config{
		BaseURL: ts.URL,
		Token:   testInternalToken,
		Timeout: 2 * time.Second,
	}, smtpLog)
	require.NoError(t, err)

	const bounceAddress = "bounces@mail.test"
	relay := &fakeRelay{}
	uc := forward.New(resolver, relay, nil, nil, forward.Config{
		BounceAddress: bounceAddress,
		Hostname:      "mail.test",
	}, smtpLog)

	certPath, keyPath := testcert.Write(t, t.TempDir(), 1, "mail.test")

	smtpSrv, err := smtpd.New(smtpd.Config{
		Addr:            "127.0.0.1:0",
		Hostname:        "mail.test",
		TLSMode:         smtpd.TLSStartTLS,
		TLSCert:         certPath,
		TLSKey:          keyPath,
		RequireTLS:      true,
		MaxMessageBytes: 1 << 20,
		MaxRecipients:   10,
		ReadTimeout:     10 * time.Second,
		WriteTimeout:    10 * time.Second,
		RatePerMinute:   6000,
		RateBurst:       100,
		OpTimeout:       10 * time.Second,
		DeliverTimeout:  20 * time.Second,
	}, uc, smtpLog)
	require.NoError(t, err)

	ln, err := smtpSrv.Listen()
	require.NoError(t, err)

	done := make(chan error, 1)
	go func() { done <- smtpSrv.Serve(ln) }()
	t.Cleanup(func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = smtpSrv.Shutdown(shutdownCtx)
		assert.NoError(t, <-done, "Serve should return nil after Shutdown")
	})

	smtpAddr := ln.Addr().String()

	// --- 3. Over the API: register, add the domain, mark it verified with
	// SQL, add the alias. ---

	var reg map[string]any
	apiDo(t, ts, http.MethodPost, "/v1/register", "",
		map[string]any{"email": "owner@example.test"}, http.StatusCreated, &reg)
	apiKey, ok := reg["api_key"].(string)
	require.True(t, ok, "api_key missing from register response: %v", reg)

	var dom map[string]any
	apiDo(t, ts, http.MethodPost, "/v1/domains", apiKey,
		map[string]any{"domain": "example.test"}, http.StatusCreated, &dom)
	domainID, ok := dom["id"].(string)
	require.True(t, ok, "id missing from domain response: %v", dom)

	_, err = pool.Exec(ctx,
		`UPDATE domains SET verification_status='verified' WHERE id=$1`, domainID)
	require.NoError(t, err)

	var addrResp map[string]any
	apiDo(t, ts, http.MethodPost, "/v1/addresses", apiKey, map[string]any{
		"domain_id": domainID, "local_part": "hello", "destinations": []string{"me@dest.test"},
	}, http.StatusCreated, &addrResp)
	_, ok = addrResp["id"].(string)
	require.True(t, ok, "id missing from address response: %v", addrResp)

	// --- 4. Plaintext MAIL FROM must be refused outright: RequireTLS is
	// set, and this connection has not completed STARTTLS. ---

	plainConn, err := smtp.Dial(smtpAddr)
	require.NoError(t, err)
	defer func() { _ = plainConn.Close() }()
	require.NoError(t, plainConn.Hello("client.test"))

	mailErr := plainConn.Mail("cfo@corp.example", nil)
	require.Error(t, mailErr, "MAIL FROM over plaintext must be refused when RequireTLS is set")

	var plaintextErr *smtp.SMTPError
	require.ErrorAs(t, mailErr, &plaintextErr)
	assert.Equal(t, 530, plaintextErr.Code)
	assert.Equal(t, smtp.EnhancedCode{5, 7, 0}, plaintextErr.EnhancedCode)

	assert.Empty(t, relay.snapshot(), "a refused plaintext MAIL FROM must relay nothing")

	// --- 5. Upgrade with STARTTLS, then a full transaction whose recipient
	// the smtp role only knows about because it just asked the api role
	// over HTTP. ---

	raw := "From: cfo@corp.example\r\n" +
		"To: hello@example.test\r\n" +
		"Subject: split-role-relay-proof\r\n" +
		"\r\n" +
		"resolved over http, relayed byte for byte\r\n"

	// go-smtp v0.25 exposes no separate Dial+Hello+StartTLS steps of its
	// own — startTLS is unexported — so DialStartTLS is the only way to
	// drive dial, EHLO, STARTTLS, and the handshake together.
	tlsConn, err := smtp.DialStartTLS(smtpAddr, &tls.Config{InsecureSkipVerify: true}) //nolint:gosec // dialing our own self-signed test certificate from internal/testcert, not a real host
	require.NoError(t, err)
	defer func() { _ = tlsConn.Close() }()

	require.NoError(t, tlsConn.Mail("cfo@corp.example", nil))
	require.NoError(t, tlsConn.Rcpt("hello@example.test", nil))

	w, err := tlsConn.Data()
	require.NoError(t, err)
	_, err = io.WriteString(w, raw)
	require.NoError(t, err)
	require.NoError(t, w.Close())
	require.NoError(t, tlsConn.Quit())

	sends := relay.snapshot()
	require.Len(t, sends, 1, "one delivered message must produce exactly one relay transaction")
	assert.Equal(t, []string{"me@dest.test"}, sends[0].to)
	assert.Equal(t, bounceAddress, sends[0].from,
		"forwarded mail leaves with the configured bounce address, not the original sender")

	relayed := string(sends[0].raw)
	require.True(t, strings.HasSuffix(relayed, raw),
		"the relayed bytes must end with the original message exactly; got %q", relayed)

	// --- 6. Log hygiene on both roles. Distinctive strings throughout, and
	// both buffers proven non-empty above, so neither negative assertion
	// below can pass vacuously. ---

	apiLogText := apiLogs.String()
	smtpLogText := smtpLogs.String()
	require.NotEmpty(t, apiLogText,
		"the api log buffer must have captured something, or the scan below proves nothing")
	require.NotEmpty(t, smtpLogText,
		"the smtp log buffer must have captured something, or the scan below proves nothing")

	for _, secret := range []string{
		"hello@example.test", "cfo@corp.example", "me@dest.test",
		"split-role-relay-proof", "resolved over http, relayed byte for byte",
		testInternalToken,
	} {
		assert.NotContains(t, apiLogText, secret, "the api log output must not contain %q", secret)
		assert.NotContains(t, smtpLogText, secret, "the smtp log output must not contain %q", secret)
	}

	// --- 7. Once the api role is unreachable, the resolver's ErrUnavailable
	// must defer mail (451), never bounce it (5xx): the recipient might
	// still be perfectly good, only unreachable to check right now. ---

	ts.Close()

	outageConn, err := smtp.DialStartTLS(smtpAddr, &tls.Config{InsecureSkipVerify: true}) //nolint:gosec // dialing our own self-signed test certificate from internal/testcert, not a real host
	require.NoError(t, err)
	defer func() { _ = outageConn.Close() }()

	require.NoError(t, outageConn.Mail("cfo@corp.example", nil))
	rcptErr := outageConn.Rcpt("hello@example.test", nil)
	require.Error(t, rcptErr, "RCPT TO must be refused once the api role is unreachable")

	var outageErr *smtp.SMTPError
	require.ErrorAs(t, rcptErr, &outageErr)
	assert.Equal(t, 451, outageErr.Code,
		"an unreachable resolver must tempfail, never bounce a message that might still be good")

	assert.Len(t, relay.snapshot(), 1, "the outage attempt must not add a second relay transaction")
}

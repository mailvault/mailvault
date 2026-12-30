package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/emersion/go-smtp"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/mailvault/mailvault/app/smtpd"
	"github.com/mailvault/mailvault/domain/forward"
	"github.com/mailvault/mailvault/domain/verify"
	"github.com/mailvault/mailvault/gateways/repository/pg"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// apiDo issues one JSON request against ts, authenticating with apiKey (a
// bearer token) when non-empty, asserts the response status, and decodes
// the response body into out unless out is nil.
func apiDo(t *testing.T, ts *httptest.Server, method, path, apiKey string, body any, wantStatus int, out any) {
	t.Helper()

	var buf bytes.Buffer
	require.NoError(t, json.NewEncoder(&buf).Encode(body))

	req, err := http.NewRequest(method, ts.URL+path, &buf)
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}

	resp, err := ts.Client().Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()

	respBody, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, wantStatus, resp.StatusCode, "%s %s: response body: %s", method, path, respBody)

	if out != nil {
		require.NoError(t, json.Unmarshal(respBody, out))
	}
}

// --- fixtures ---------------------------------------------------------

// seedDomain inserts an owner and a verified domain, returning the domain's
// id. verification_token is NOT NULL with no default, so it is supplied
// here even though nothing in the forwarding path reads it.
func seedDomain(t *testing.T, pool *pgxpool.Pool, domain string) string {
	t.Helper()
	ctx := context.Background()

	var userID, domainID string
	require.NoError(t, pool.QueryRow(ctx,
		`INSERT INTO users (email) VALUES ($1) RETURNING id`, "owner@"+domain,
	).Scan(&userID))
	require.NoError(t, pool.QueryRow(ctx,
		`INSERT INTO domains (user_id, domain, verification_status, verification_token)
		 VALUES ($1, $2, 'verified', $3) RETURNING id`, userID, domain, "tok-"+domain,
	).Scan(&domainID))
	return domainID
}

// seedAlias inserts an enabled alias for one local part.
func seedAlias(t *testing.T, pool *pgxpool.Pool, domainID, localPart string, dests ...string) {
	t.Helper()
	_, err := pool.Exec(context.Background(),
		`INSERT INTO addresses (domain_id, local_part, destinations) VALUES ($1, $2, $3)`,
		domainID, localPart, dests)
	require.NoError(t, err)
}

// seedCatchAll inserts the domain's catch-all: an addresses row whose
// local_part is NULL. A catch-all takes no destinations, and an address with
// no sink is deferred at RCPT TO, so it gets an inbox — enough for tests that
// only look at RCPT TO.
func seedCatchAll(t *testing.T, pool *pgxpool.Pool, domainID string) {
	t.Helper()
	_, err := pool.Exec(context.Background(),
		`WITH box AS (
			INSERT INTO inboxes (user_id, name, age_recipient)
			SELECT user_id, 'main', $2 FROM domains WHERE id = $1
			RETURNING id
		)
		INSERT INTO addresses (domain_id, local_part, destinations, inbox_id)
		SELECT $1, NULL, '{}', id FROM box`,
		domainID, "age1ql3z7hjy54pw3hyww5ayyfg7zqgvc7w3j2elw8zmrj2kg5sfn9aqmcac8p")
	require.NoError(t, err)
}

// --- fakes ------------------------------------------------------------

// relayedMessage is one recorded Relay.Send call.
type relayedMessage struct {
	from string
	to   []string
	raw  []byte
}

// fakeRelay is an in-process forward.Relay. It records every send and can be
// given a per-destination outcome function, which is how the permanent- and
// temporary-failure paths are driven without a second SMTP server.
type fakeRelay struct {
	mu    sync.Mutex
	sends []relayedMessage

	// outcomes, when set, produces the per-destination results for a send.
	// Nil means every destination succeeds.
	outcomes func(to []string) []forward.Outcome
}

var _ forward.Relay = (*fakeRelay)(nil)

func (f *fakeRelay) Send(_ context.Context, from string, to []string, header string, raw []byte) ([]forward.Outcome, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.sends = append(f.sends, relayedMessage{
		from: from,
		to:   append([]string(nil), to...),
		// One message, as it goes on the wire.
		raw: append([]byte(header), raw...),
	})

	if f.outcomes != nil {
		return f.outcomes(to), nil
	}

	out := make([]forward.Outcome, len(to))
	for i, d := range to {
		out[i] = forward.Outcome{Destination: d}
	}
	return out, nil
}

func (f *fakeRelay) snapshot() []relayedMessage {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]relayedMessage(nil), f.sends...)
}

// fakeVerifyResolver is a minimal verify.Resolver for the end-to-end tests:
// every query fails NXDOMAIN except the DNSBL domain-zone names a test
// deliberately provisions as "listed" via ipAddr.
type fakeVerifyResolver struct {
	ipAddr map[string][]net.IPAddr
	// txt serves SPF and DMARC TXT record lookups. Keyed exactly as those
	// checks query: the bare domain for SPF (spf.go passes it straight to
	// blitiri.com.ar/go/spf, which issues no trailing dot), and
	// "_dmarc.<domain>" for DMARC (go-msgauth/dmarc's LookupWithOptions
	// prepends that prefix itself before calling our LookupTXT bridge).
	txt map[string][]string
}

func (f *fakeVerifyResolver) LookupTXT(_ context.Context, name string) ([]string, error) {
	if recs, ok := f.txt[name]; ok {
		return recs, nil
	}
	return nil, notFoundDNSErr(name)
}

func (f *fakeVerifyResolver) LookupMX(_ context.Context, name string) ([]*net.MX, error) {
	return nil, notFoundDNSErr(name)
}

func (f *fakeVerifyResolver) LookupIPAddr(_ context.Context, host string) ([]net.IPAddr, error) {
	if recs, ok := f.ipAddr[host]; ok {
		return recs, nil
	}
	return nil, notFoundDNSErr(host)
}

func (f *fakeVerifyResolver) LookupAddr(_ context.Context, addr string) ([]string, error) {
	return nil, notFoundDNSErr(addr)
}

func notFoundDNSErr(name string) error {
	return &net.DNSError{Err: "no such host", Name: name, IsNotFound: true}
}

var _ verify.Resolver = (*fakeVerifyResolver)(nil)

// --- harness ----------------------------------------------------------

// startDaemonSMTP runs the real wiring — pg repository, forward use case,
// smtpd server — against the given relay on a loopback port, and returns its
// address plus the captured log output. Every test using this gets the log
// capture, even the ones that don't inspect it, because it costs nothing and
// keeps the helper single-purpose.
//
// The Verifier is nil, which is deliberate: it is what lets
// TestEndToEndForwardsByteIdentical assert that the ONLY field prepended to
// a forwarded message is the Received: line. Tests that want the anti-spam
// pipeline itself use startDaemonSMTPWithVerifier below.
func startDaemonSMTP(t *testing.T, pool *pgxpool.Pool, relay forward.Relay) (addr string, logs *syncBuffer) {
	t.Helper()
	return startDaemonSMTPWithVerifier(t, pool, relay, nil)
}

// startDaemonSMTPWithVerifier is startDaemonSMTP plus an explicit Verifier,
// for the end-to-end tests that exercise the anti-spam wiring itself against
// a real database.
func startDaemonSMTPWithVerifier(t *testing.T, pool *pgxpool.Pool, relay forward.Relay, v smtpd.Verifier) (addr string, logs *syncBuffer) {
	t.Helper()

	logs = &syncBuffer{}
	log := capturedLogger(logs)
	uc := forward.New(pg.NewForwardRepository(pool), relay, nil, nil, forward.Config{
		BounceAddress: "bounces@mail.test",
		Hostname:      "mail.test",
	}, log)

	srv, err := smtpd.New(smtpd.Config{
		Addr:            "127.0.0.1:0",
		Hostname:        "mail.test",
		TLSMode:         smtpd.TLSOff,
		MaxMessageBytes: 1 << 20,
		MaxRecipients:   10,
		ReadTimeout:     10 * time.Second,
		WriteTimeout:    10 * time.Second,
		RatePerMinute:   6000,
		RateBurst:       100,
		OpTimeout:       10 * time.Second,
		DeliverTimeout:  20 * time.Second,
		Verifier:        v,
	}, uc, log)
	require.NoError(t, err)

	// srv.Listen(), not a bare net.Listen: this is the "real wiring" helper
	// (see doc comment above), so it must exercise the same accept-time
	// path production uses — otherwise RatePerMinute/RateBurst above are dead
	// on this, the one test surface meant to catch exactly that.
	ln, err := srv.Listen()
	require.NoError(t, err)

	done := make(chan error, 1)
	go func() { done <- srv.Serve(ln) }()

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		assert.NoError(t, <-done, "Serve should return nil after Shutdown")
	})

	return ln.Addr().String(), logs
}

// sendMessage runs one complete transaction and returns the DATA result.
func sendMessage(t *testing.T, addr, to, body string) error {
	t.Helper()

	c, err := smtp.Dial(addr)
	require.NoError(t, err)
	defer func() { _ = c.Close() }()

	require.NoError(t, c.Hello("client.test"))
	require.NoError(t, c.Mail("sender@remote.test", nil))
	require.NoError(t, c.Rcpt(to, nil))

	w, err := c.Data()
	require.NoError(t, err)
	if _, err := io.WriteString(w, body); err != nil {
		return err
	}
	return w.Close()
}

// capturedLogger writes every record, debug included, to a buffer that a
// test scans for message content. A nil HandlerOptions stops at info, so a
// debug line carrying an address or a subject would pass the scan unseen.
func capturedLogger(logs *syncBuffer) *slog.Logger {
	return slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

// syncBuffer is a bytes.Buffer safe for concurrent writes: the SMTP server
// logs from its own goroutines while a test reads the buffer after delivery
// completes, and this repo's tests run with -race.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// assertSMTPCode checks the numeric reply code the server sent, rather than
// matching on err.Error()'s text: go-smtp's client always returns rejections
// as *smtp.SMTPError, whose Error() renders as "SMTP error 550: ...", not a
// bare "550 ..." — a prefix match against the string would never pass.
func assertSMTPCode(t *testing.T, err error, want int, recipient string) {
	t.Helper()

	var smtpErr *smtp.SMTPError
	if errors.As(err, &smtpErr) {
		assert.Equal(t, want, smtpErr.Code, "recipient %s: reply was %q", recipient, err)
		return
	}
	assert.True(t, strings.HasPrefix(err.Error(), strconv.Itoa(want)),
		"recipient %s: expected a %d reply, got %q", recipient, want, err)
}

// --- The wiring, end to end --------------------------------------------

// seedAliasWithEndpoint inserts an enabled, endpoint-only alias plus a
// verified endpoint attached to it, and returns the endpoint's id.
//
// Endpoint-only: destinations is empty, which the 000002 migration's relaxed
// bound permits. That is deliberate — it means the relay is never involved,
// so anything that arrives at the endpoint got there through the webhook
// path and nothing else.
func seedAliasWithEndpoint(t *testing.T, pool *pgxpool.Pool, domainID, localPart, url, ageRecipient string) string {
	t.Helper()
	return seedAddressWithEndpoint(t, pool, domainID, &localPart, url, ageRecipient)
}

// seedAddressWithEndpoint is seedAliasWithEndpoint with a nullable local
// part, so it can seed a catch-all too.
func seedAddressWithEndpoint(t *testing.T, pool *pgxpool.Pool, domainID string, localPart *string, url, ageRecipient string) string {
	t.Helper()
	ctx := context.Background()

	var addressID, endpointID, userID string
	require.NoError(t, pool.QueryRow(ctx,
		`INSERT INTO addresses (domain_id, local_part, destinations) VALUES ($1, $2, '{}')
		 RETURNING id`, domainID, localPart,
	).Scan(&addressID))
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT user_id FROM domains WHERE id = $1`, domainID).Scan(&userID))
	require.NoError(t, pool.QueryRow(ctx,
		`INSERT INTO endpoints (user_id, name, url, age_recipient, encrypt, format, state, verify_token, verified_at)
		 VALUES ($1, 'prod', $2, $3, true, 'json', 'verified', 'seeded-token', now())
		 RETURNING id`, userID, url, ageRecipient,
	).Scan(&endpointID))
	_, err := pool.Exec(ctx,
		`INSERT INTO address_endpoints (address_id, endpoint_id) VALUES ($1, $2)`, addressID, endpointID)
	require.NoError(t, err)
	return endpointID
}

// capturedPost is one request an endpoint fixture received.
type capturedPost struct {
	body    []byte
	headers http.Header
}

// endpointServer is an httptest.Server standing in for a customer's
// receiver. It records every POST and answers 200.
func endpointServer(t *testing.T) (*httptest.Server, func() []capturedPost) {
	t.Helper()

	var (
		mu   sync.Mutex
		got  []capturedPost
		srv  *httptest.Server
		hndl = func(w http.ResponseWriter, r *http.Request) {
			body, err := io.ReadAll(r.Body)
			require.NoError(t, err)
			mu.Lock()
			got = append(got, capturedPost{body: body, headers: r.Header.Clone()})
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		}
	)
	srv = httptest.NewServer(http.HandlerFunc(hndl))
	t.Cleanup(srv.Close)

	return srv, func() []capturedPost {
		mu.Lock()
		defer mu.Unlock()
		return append([]capturedPost(nil), got...)
	}
}

// webhookE2EConfig is migrationConfig plus everything build needs to wire
// endpoint delivery against a loopback httptest server: a signing key, and
// the two development-only relaxations that let an http:// URL on 127.0.0.1
// past the egress screen.
func webhookE2EConfig(dsn string) Config {
	cfg := migrationConfig(dsn)
	cfg.Environment = "development"
	cfg.WebhookSigningKey = testWebhookSeed
	cfg.WebhookSigningKeyID = "e2e"
	cfg.WebhookTimeout = 10 * time.Second
	cfg.WebhookMaxBytes = 26214400
	cfg.WebhookAllowInsecure = true
	cfg.WebhookAllowPrivate = true
	// Set so the all-role daemon mounts /internal/v1/*, which is the only
	// way to see from outside whether build wired the health recorder.
	cfg.InternalToken = testInternalToken
	return cfg
}

// sendMessageFrom is sendMessage with the envelope sender under the caller's
// control, which the webhook tests need because the payload carries it.
func sendMessageFrom(t *testing.T, addr, from, to, body string) error {
	t.Helper()

	c, err := smtp.Dial(addr)
	require.NoError(t, err)
	defer func() { _ = c.Close() }()

	require.NoError(t, c.Hello("client.test"))
	require.NoError(t, c.Mail(from, nil))
	require.NoError(t, c.Rcpt(to, nil))

	w, err := c.Data()
	require.NoError(t, err)
	if _, err := io.WriteString(w, body); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return err
	}
	return c.Quit()
}

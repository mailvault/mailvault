package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mailvault/mailvault/domain/forward"
	"github.com/mailvault/mailvault/domain/inbox"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testToken = "internal-secret-abc123"

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// newTestClient builds a Client against srv with testToken and a generous
// default timeout. Tests that care about a specific Config.Timeout build
// their own Config directly instead.
func newTestClient(t *testing.T, baseURL string) *Client {
	t.Helper()
	c, err := New(Config{BaseURL: baseURL, Token: testToken, Timeout: 5 * time.Second}, discardLogger())
	require.NoError(t, err)
	return c
}

// assertRequest checks the parts of the request every scripted handler below
// must get right: method, path, the *decoded* query parameters, and the
// bearer token. Checking the decoded values (r.URL.Query().Get, not the raw
// query string) is what makes TestResolve_QuotedLocalPartIsEncoded meaningful
// — it proves the special characters survive encode-then-decode, not just
// that some bytes were sent.
//
// assert, never require: this runs on the httptest server's own goroutine,
// and require's t.FailNow must only be called from the test's goroutine.
func assertRequest(t *testing.T, r *http.Request, domain, localPart string) {
	t.Helper()
	assert.Equal(t, http.MethodGet, r.Method)
	assert.Equal(t, "/internal/v1/resolve", r.URL.Path)
	assert.Equal(t, "Bearer "+testToken, r.Header.Get("Authorization"))
	assert.Equal(t, domain, r.URL.Query().Get("domain"))
	assert.Equal(t, localPart, r.URL.Query().Get("local_part"))
}

func TestResolve_SuccessDecodesRoute(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertRequest(t, r, "example.test", "hello")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"address_id":    "addr-1",
			"destinations":  []string{"a@dest.test", "b@dest.test"},
			"via_catch_all": true,
		})
	}))
	defer srv.Close()

	c := newTestClient(t, srv.URL)
	route, err := c.ResolveRecipient(context.Background(), "example.test", "hello")
	require.NoError(t, err)
	assert.Equal(t, "addr-1", route.AddressID)
	assert.Equal(t, []string{"a@dest.test", "b@dest.test"}, route.Destinations)
	assert.True(t, route.ViaCatchAll)
	assert.Empty(t, route.Recipient, "Recipient is forward.UseCase.Resolve's job to fill in, not the gateway's")
}

// TestResolve_DecodesEndpoints pins the other half of the resolve wire
// contract: an endpoint's public key, URL, format, id and
// encrypt flag all survive the round trip through resolveResponse, and land
// on the exact forward.Endpoint the poster needs.
func TestResolve_DecodesEndpoints(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertRequest(t, r, "example.test", "hello")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"address_id":   "addr-1",
			"destinations": []string{"a@dest.test"},
			"endpoints": []map[string]any{
				{
					"id":            "ep-1",
					"url":           "https://hooks.test/m",
					"age_recipient": "age1ql3z7hjy54pw3hyww5ayyfg7zqgvc7w3j2elw8zmrj2kg5sfn9aqmcac8p",
					"format":        "json",
					"encrypt":       true,
				},
			},
		})
	}))
	defer srv.Close()

	c := newTestClient(t, srv.URL)
	route, err := c.ResolveRecipient(context.Background(), "example.test", "hello")
	require.NoError(t, err)
	require.Len(t, route.Endpoints, 1)
	assert.Equal(t, forward.Endpoint{
		ID:           "ep-1",
		URL:          "https://hooks.test/m",
		AgeRecipient: "age1ql3z7hjy54pw3hyww5ayyfg7zqgvc7w3j2elw8zmrj2kg5sfn9aqmcac8p",
		Format:       "json",
		Encrypt:      true,
	}, route.Endpoints[0])
}

// TestResolve_NoEndpointsFieldDecodesToNoEndpoints proves an older or
// endpoint-less resolve response — no "endpoints" key at all — decodes to an
// empty Route.Endpoints rather than an error or a panic.
func TestResolve_NoEndpointsFieldDecodesToNoEndpoints(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"address_id":   "addr-1",
			"destinations": []string{"a@dest.test"},
		})
	}))
	defer srv.Close()

	c := newTestClient(t, srv.URL)
	route, err := c.ResolveRecipient(context.Background(), "example.test", "hello")
	require.NoError(t, err)
	assert.Empty(t, route.Endpoints)
}

func TestResolve_QuotedLocalPartIsEncoded(t *testing.T) {
	const quoted = `"a@b"`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertRequest(t, r, "example.test", quoted)
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"address_id":   "addr-1",
			"destinations": []string{"a@dest.test"},
		})
	}))
	defer srv.Close()

	c := newTestClient(t, srv.URL)
	route, err := c.ResolveRecipient(context.Background(), "example.test", quoted)
	require.NoError(t, err)
	assert.Equal(t, "addr-1", route.AddressID)
}

// TestResolve_SentinelMapping sends the identical HTTP status (404) for all
// three error codes: mapping must read the body's "error" field, not branch
// on resp.StatusCode.
func TestResolve_SentinelMapping(t *testing.T) {
	for _, tc := range []struct {
		name string
		code string
		want error
	}{
		{"domain not found", "domain_not_found", forward.ErrDomainNotFound},
		{"domain not verified", "domain_not_verified", forward.ErrDomainNotVerified},
		{"domain contested", "domain_contested", forward.ErrDomainContested},
		{"recipient not found", "recipient_not_found", forward.ErrRecipientNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assertRequest(t, r, "example.test", "hello")
				w.WriteHeader(http.StatusNotFound)
				_ = json.NewEncoder(w).Encode(map[string]string{
					"error":   tc.code,
					"message": "does not matter",
				})
			}))
			defer srv.Close()

			c := newTestClient(t, srv.URL)
			route, err := c.ResolveRecipient(context.Background(), "example.test", "hello")
			assert.ErrorIs(t, err, tc.want)
			assert.False(t, errors.Is(err, ErrUnavailable), "a recognised sentinel must not also be ErrUnavailable")
			assert.Equal(t, forward.Route{}, route)
		})
	}
}

func TestResolve_401IsUnavailable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "unauthorized", "message": "a valid API key is required"})
	}))
	defer srv.Close()

	c := newTestClient(t, srv.URL)
	route, err := c.ResolveRecipient(context.Background(), "example.test", "hello")
	assert.ErrorIs(t, err, ErrUnavailable)
	assert.Equal(t, forward.Route{}, route)
}

func TestResolve_5xxIsUnavailable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "internal", "message": "internal server error"})
	}))
	defer srv.Close()

	c := newTestClient(t, srv.URL)
	route, err := c.ResolveRecipient(context.Background(), "example.test", "hello")
	assert.ErrorIs(t, err, ErrUnavailable)
	assert.Equal(t, forward.Route{}, route)
}

// TestResolve_MalformedBodyIsUnavailable sends 200 with a body that isn't
// JSON at all: decoding fails, and that failure must not be reported as a
// zero-value success Route.
// TestResolve_MalformedBodyIsUnavailable covers both ways a 200 response can
// fail to yield a usable Route: a body that isn't JSON at all, and one that
// decodes fine but has no address_id (which must not be reported as a
// zero-value success — a Route with an empty AddressID and no destinations
// is not "resolved", it's absent).
func TestResolve_MalformedBodyIsUnavailable(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
	}{
		{"not json", "not json"},
		{"valid json missing address_id", `{"destinations":["a@dest.test"]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			c := newTestClient(t, srv.URL)
			route, err := c.ResolveRecipient(context.Background(), "example.test", "hello")
			assert.ErrorIs(t, err, ErrUnavailable)
			assert.Equal(t, forward.Route{}, route)
		})
	}
}

func TestResolve_ConnectionRefusedIsUnavailable(t *testing.T) {
	// Distinctive enough that neither substring can appear in a dial error
	// by coincidence: if either shows up in err.Error(), it can only be
	// because the request URL (which carries them as query parameters) leaked
	// into the wrapped error.
	const domain = "secret-domain.invalid"
	const localPart = "secret-local-part"

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := ln.Addr().String()
	require.NoError(t, ln.Close())

	c := newTestClient(t, "http://"+addr)
	route, err := c.ResolveRecipient(context.Background(), domain, localPart)
	assert.ErrorIs(t, err, ErrUnavailable)
	assert.Equal(t, forward.Route{}, route)
	// net/http reports a dial failure as a *url.Error, whose Error() string
	// includes the request URL — and therefore domain and local_part, which
	// travel as its query parameters. Nothing must let that string reach the
	// error this client returns.
	require.Error(t, err)
	assert.NotContains(t, err.Error(), testToken)
	assert.NotContains(t, err.Error(), domain, "the recipient domain must never appear in a transport error")
	assert.NotContains(t, err.Error(), localPart, "the recipient local part must never appear in a transport error")
}

// TestResolve_TimeoutIsUnavailableAndHonoursContext proves Config.Timeout and
// ctx cancellation each independently cut a slow call short: the handler
// always sleeps 2s, far longer than either bound, and far longer than the 1s
// ceiling this test itself asserts on. It also proves both failure modes stay
// distinguishable as a timeout via errors.Is(err, context.DeadlineExceeded),
// and that neither leaks the recipient address that a *url.Error's Error()
// string would otherwise carry as query parameters.
func TestResolve_TimeoutIsUnavailableAndHonoursContext(t *testing.T) {
	// Distinctive enough that neither substring can appear in a timeout error
	// by coincidence.
	const domain = "secret-domain.invalid"
	const localPart = "secret-local-part"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(2 * time.Second)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	t.Run("Config.Timeout alone", func(t *testing.T) {
		c, err := New(Config{BaseURL: srv.URL, Token: testToken, Timeout: 200 * time.Millisecond}, discardLogger())
		require.NoError(t, err)

		start := time.Now()
		_, err = c.ResolveRecipient(context.Background(), domain, localPart)
		assert.ErrorIs(t, err, ErrUnavailable)
		assert.ErrorIs(t, err, context.DeadlineExceeded, "a caller must still be able to recognise this as a timeout")
		assert.Less(t, time.Since(start), time.Second,
			"Config.Timeout must cut the request off long before the handler's 2s sleep ends")
		require.Error(t, err)
		assert.NotContains(t, err.Error(), testToken, "a timeout's *url.Error must not carry the token")
		assert.NotContains(t, err.Error(), domain, "the recipient domain must never appear in a transport error")
		assert.NotContains(t, err.Error(), localPart, "the recipient local part must never appear in a transport error")
	})

	t.Run("context cancellation despite a long Config.Timeout", func(t *testing.T) {
		c, err := New(Config{BaseURL: srv.URL, Token: testToken, Timeout: 5 * time.Second}, discardLogger())
		require.NoError(t, err)
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()

		start := time.Now()
		_, err = c.ResolveRecipient(ctx, domain, localPart)
		assert.ErrorIs(t, err, ErrUnavailable)
		assert.ErrorIs(t, err, context.DeadlineExceeded, "a caller must still be able to recognise this as a timeout")
		assert.Less(t, time.Since(start), time.Second,
			"ctx cancellation must cut the request off even though Config.Timeout is long")
		require.Error(t, err)
		assert.NotContains(t, err.Error(), testToken, "a cancelled request's *url.Error must not carry the token")
		assert.NotContains(t, err.Error(), domain, "the recipient domain must never appear in a transport error")
		assert.NotContains(t, err.Error(), localPart, "the recipient local part must never appear in a transport error")
	})
}

// TestResolve_NeverLogsTheAddress uses a distinctive domain and local part —
// both attacker-supplied strings straight from RCPT TO on the SMTP side —
// plus the bearer token, and checks the captured debug log after a
// successful call. None of the three may appear: debug logs may carry only
// status and elapsed_ms.
func TestResolve_NeverLogsTheAddress(t *testing.T) {
	const domain = "wormhole-domain-zz.test"
	const localPart = "zeppelin-mailbox-zz"

	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"address_id":   "addr-1",
			"destinations": []string{"dest@elsewhere.test"},
		})
	}))
	defer srv.Close()

	c, err := New(Config{BaseURL: srv.URL, Token: testToken, Timeout: 5 * time.Second}, log)
	require.NoError(t, err)

	_, err = c.ResolveRecipient(context.Background(), domain, localPart)
	require.NoError(t, err)

	require.NotEmpty(t, buf.String(), "the call must still be logged, by status/elapsed_ms only")
	assert.NotContains(t, buf.String(), domain)
	assert.NotContains(t, buf.String(), localPart)
	assert.NotContains(t, buf.String(), testToken, "the bearer token must never be logged either")
}

func TestNew_ValidatesConfig(t *testing.T) {
	log := discardLogger()
	valid := Config{BaseURL: "http://api.test", Token: "tok", Timeout: time.Second}

	withBaseURL := func(v string) Config { c := valid; c.BaseURL = v; return c }
	withToken := func(v string) Config { c := valid; c.Token = v; return c }
	withTimeout := func(v time.Duration) Config { c := valid; c.Timeout = v; return c }

	for _, tc := range []struct {
		name string
		cfg  Config
	}{
		{"empty base url", withBaseURL("")},
		{"base url with no scheme", withBaseURL("api.test")},
		{"base url with unsupported scheme", withBaseURL("ftp://api.test")},
		{"base url with no host", withBaseURL("http:///no-host")},
		// A path/query/fragment on BaseURL would silently produce
		// <base-path>/internal/v1/resolve instead of the intended endpoint:
		// loud eventually (every RCPT TO tempfails) but only once the first
		// message arrives, not at startup. The field's doc comment says none
		// of these is expected; New must enforce that rather than let it ride.
		{"base url with a path", withBaseURL("http://api.test/some/path")},
		{"base url with a query", withBaseURL("http://api.test?x=1")},
		{"base url with a fragment", withBaseURL("http://api.test#frag")},
		{"empty token", withToken("")},
		{"zero timeout", withTimeout(0)},
		{"negative timeout", withTimeout(-time.Second)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := New(tc.cfg, log)
			assert.Error(t, err)
		})
	}

	_, err := New(valid, log)
	assert.NoError(t, err)

	// A bare trailing slash is the one "path" New must still accept: url.Parse
	// reports it as Path "/", which is indistinguishable from no path at all.
	_, err = New(withBaseURL("http://api.test/"), log)
	assert.NoError(t, err, "a bare trailing slash must still be accepted")
}

// --- RecordOutcome ------------------------------------------------------

func TestRecordOutcome_PostsTheExpectedRequest(t *testing.T) {
	var gotMethod, gotPath, gotAuth, gotContentType string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotContentType = r.Header.Get("Content-Type")
		require.NoError(t, json.NewDecoder(r.Body).Decode(&gotBody))
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	c := newTestClient(t, srv.URL)
	err := c.RecordOutcome(context.Background(), "ep-1", 7, false, "endpoint replied 500")
	require.NoError(t, err)

	assert.Equal(t, http.MethodPost, gotMethod)
	assert.Equal(t, "/internal/v1/endpoint-health", gotPath)
	assert.Equal(t, "Bearer "+testToken, gotAuth)
	assert.Equal(t, "application/json", gotContentType)
	assert.Equal(t, "ep-1", gotBody["endpoint_id"])
	assert.Equal(t, float64(7), gotBody["version"])
	assert.Equal(t, false, gotBody["ok"])
	assert.Equal(t, "endpoint replied 500", gotBody["reason"])
}

func TestRecordOutcome_NonSuccessStatusIsUnavailable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	c := newTestClient(t, srv.URL)
	err := c.RecordOutcome(context.Background(), "ep-1", 7, true, "")
	assert.ErrorIs(t, err, ErrUnavailable)
}

func TestRecordOutcome_SuccessOnNoContent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	c := newTestClient(t, srv.URL)
	assert.NoError(t, c.RecordOutcome(context.Background(), "ep-1", 7, true, ""))
}

// TestRecordOutcome_ConnectionRefusedNeverLeaksTheReason mirrors
// TestResolve_ConnectionRefusedIsUnavailable: a *url.Error's Error() string
// embeds the request URL, and the request URL here carries nothing sensitive
// (no recipient address travels through this call at all) — but the reason
// text, which can be an endpoint's own reply, must still never leak into the
// returned error.
func TestRecordOutcome_ConnectionRefusedNeverLeaksTheReason(t *testing.T) {
	const reason = "secret-endpoint-reply-text"

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := ln.Addr().String()
	require.NoError(t, ln.Close())

	c := newTestClient(t, "http://"+addr)
	err = c.RecordOutcome(context.Background(), "ep-1", 7, false, reason)
	assert.ErrorIs(t, err, ErrUnavailable)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), reason)
	assert.NotContains(t, err.Error(), testToken)
}

// --- The inbox on resolve -----------------------------------------------

func TestResolveRecipient_DeclaresTheInboxCapability(t *testing.T) {
	var caps string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertRequest(t, r, "example.test", "hello")
		caps = r.URL.Query().Get("caps")
		_, _ = w.Write([]byte(`{"address_id":"addr-1"}`))
	}))
	defer srv.Close()

	_, err := newTestClient(t, srv.URL).ResolveRecipient(context.Background(), "example.test", "hello")
	require.NoError(t, err)
	assert.Equal(t, "inbox", caps)
}

func TestResolveRecipient_DecodesTheInbox(t *testing.T) {
	for _, tc := range []struct {
		body string
		want *forward.Inbox
	}{
		{`{"address_id":"addr-1","inbox":{"id":"inbox-1","age_recipient":"age1abc"}}`, &forward.Inbox{ID: "inbox-1", AgeRecipient: "age1abc"}},
		{`{"address_id":"addr-1","inbox":null}`, nil},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(tc.body))
		}))
		route, err := newTestClient(t, srv.URL).ResolveRecipient(context.Background(), "example.test", "hello")
		srv.Close()
		require.NoError(t, err)
		assert.Equal(t, tc.want, route.Inbox)
	}
}

func TestResolveRecipient_CapabilityRequiredIsUnavailable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"error":"capability_required","message":"m"}`))
	}))
	defer srv.Close()

	route, err := newTestClient(t, srv.URL).ResolveRecipient(context.Background(), "example.test", "hello")
	assert.ErrorIs(t, err, ErrUnavailable)
	assert.Equal(t, forward.Route{}, route)
}

// --- Deposit ------------------------------------------------------------

func testDeposit() inbox.Deposit {
	return inbox.Deposit{
		InboxID:        "inbox-1",
		Recipient:      "hello@example.test",
		IdempotencyKey: strings.Repeat("ab", 32),
		ReceivedAt:     time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
		Ciphertext:     []byte(inbox.CiphertextMagic + "\x00\xff"),
	}
}

// refusingAddr returns an address nothing listens on.
func refusingAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := ln.Addr().String()
	require.NoError(t, ln.Close())
	return "http://" + addr
}

func TestDeposit_SendsTheDepositAndReportsStored(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
		want   bool
	}{
		{http.StatusCreated, `{"stored":true}`, true},
		{http.StatusOK, `{"stored":false}`, false},
	} {
		var got map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, http.MethodPost, r.Method)
			assert.Equal(t, "/internal/v1/inbox-messages", r.URL.Path)
			assert.Empty(t, r.URL.RawQuery)
			assert.Equal(t, "Bearer "+testToken, r.Header.Get("Authorization"))
			assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&got))
			w.WriteHeader(tc.status)
			_, _ = w.Write([]byte(tc.body))
		}))
		stored, err := newTestClient(t, srv.URL).Deposit(context.Background(), testDeposit())
		srv.Close()

		require.NoError(t, err)
		assert.Equal(t, tc.want, stored)
		assert.Equal(t, map[string]any{
			"inbox_id":        "inbox-1",
			"recipient":       "hello@example.test",
			"received_at":     "2026-01-02T03:04:05Z",
			"idempotency_key": strings.Repeat("ab", 32),
			"ciphertext":      base64.StdEncoding.EncodeToString(testDeposit().Ciphertext),
		}, got)
	}
}

// A success the client cannot confirm must not be one: the caller answers the
// sender 250 on a nil error, and the message would be lost.
func TestDeposit_AnUnconfirmedSuccessIsUnavailable(t *testing.T) {
	for _, body := range []string{``, `not json`, `{}`, `{"stored":null}`} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(body))
		}))
		_, err := newTestClient(t, srv.URL).Deposit(context.Background(), testDeposit())
		srv.Close()
		assert.ErrorIs(t, err, ErrUnavailable, "body %q", body)
	}
}

func TestDeposit_MapsErrorCodes(t *testing.T) {
	sentinels := []error{inbox.ErrNotFound, inbox.ErrFull, inbox.ErrTooLarge, ErrUnavailable}

	// Every case but the last few answers the same status, so only the code
	// can tell them apart.
	for _, tc := range []struct {
		name   string
		status int
		code   string
		want   error
	}{
		{"not found", http.StatusTeapot, "not_found", inbox.ErrNotFound},
		{"full", http.StatusTeapot, "inbox_full", inbox.ErrFull},
		{"too large", http.StatusTeapot, "too_large", inbox.ErrTooLarge},
		{"unknown code", http.StatusTeapot, "surprise", ErrUnavailable},
		{"validation", http.StatusBadRequest, "validation", ErrUnavailable},
		{"401", http.StatusUnauthorized, "unauthorized", ErrUnavailable},
		{"500", http.StatusInternalServerError, "internal", ErrUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": tc.code, "message": "m"})
			}))
			defer srv.Close()

			stored, err := newTestClient(t, srv.URL).Deposit(context.Background(), testDeposit())
			assert.False(t, stored)
			for _, s := range sentinels {
				assert.Equal(t, s == tc.want, errors.Is(err, s), "%v against %v", err, s)
			}
		})
	}

	t.Run("refused connection", func(t *testing.T) {
		_, err := newTestClient(t, refusingAddr(t)).Deposit(context.Background(), testDeposit())
		assert.ErrorIs(t, err, ErrUnavailable)
	})
}

func TestDeposit_IsBoundedByTheCallerNotTheResolveTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case <-time.After(300 * time.Millisecond):
		case <-r.Context().Done():
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"stored":true}`))
	}))
	defer srv.Close()
	c, err := New(Config{BaseURL: srv.URL, Token: testToken, Timeout: 50 * time.Millisecond}, discardLogger())
	require.NoError(t, err)

	stored, err := c.Deposit(context.Background(), testDeposit())
	require.NoError(t, err)
	assert.True(t, stored)

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err = c.Deposit(ctx, testDeposit())
	assert.ErrorIs(t, err, ErrUnavailable)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestDeposit_ErrorsNeverCarryTheRecipient(t *testing.T) {
	const marker = "zeppelin-mailbox-zz"
	d := testDeposit()
	d.Recipient = marker + "@example.test"

	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	check := func(t *testing.T, ctx context.Context, baseURL string) {
		t.Helper()
		c, err := New(Config{BaseURL: baseURL, Token: testToken, Timeout: 5 * time.Second}, log)
		require.NoError(t, err)
		_, err = c.Deposit(ctx, d)
		require.Error(t, err)
		assert.NotContains(t, err.Error(), marker)
		assert.NotContains(t, err.Error(), testToken)
	}

	// Every reply echoes the recipient wherever it can.
	for name, reply := range map[string]struct {
		status int
		body   string
	}{
		"not found":            {http.StatusNotFound, `{"error":"not_found","message":"` + marker + `"}`},
		"full":                 {http.StatusConflict, `{"error":"inbox_full","message":"` + marker + `"}`},
		"too large":            {http.StatusRequestEntityTooLarge, `{"error":"too_large","message":"` + marker + `"}`},
		"unknown code":         {http.StatusInternalServerError, `{"error":"` + marker + `","message":"` + marker + `"}`},
		"undecodable error":    {http.StatusBadGateway, marker},
		"undecodable success":  {http.StatusCreated, marker},
		"success not reported": {http.StatusCreated, `{"` + marker + `":true}`},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(reply.status)
				_, _ = w.Write([]byte(reply.body))
			}))
			defer srv.Close()
			check(t, context.Background(), srv.URL)
		})
	}
	t.Run("refused connection", func(t *testing.T) { check(t, context.Background(), refusingAddr(t)) })
	t.Run("cancelled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		check(t, ctx, refusingAddr(t))
	})

	require.NotEmpty(t, buf.String())
	assert.NotContains(t, buf.String(), marker)
}

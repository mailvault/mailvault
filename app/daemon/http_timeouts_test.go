package daemon

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ardanlabs/conf/v3"
	"github.com/mailvault/mailvault/internal/agecrypt"
	"github.com/mailvault/mailvault/internal/testpg"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// httpBudget is how long these tests give the server to end a connection it
// should end on a timeout of a few hundred milliseconds. Reaching it means
// the server never did.
const httpBudget = 3 * time.Second

// runHTTP serves handler through run, with cfg's HTTP settings, until the
// test ends, and returns the address it listens on.
func runHTTP(t *testing.T, cfg Config, handler http.Handler) string {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	cfg.Role = roleAPI
	cfg.Environment = "test"
	cfg.ShutdownTimeout = 5 * time.Second

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, cfg, deps{log: discardLogger(), httpLn: ln, handler: handler}) }()
	t.Cleanup(func() {
		cancel()
		assert.NoError(t, <-done, "the server must shut down cleanly")
	})
	return ln.Addr().String()
}

// dialHTTP opens a plain connection to addr that is closed when the test
// ends, before the server above is shut down.
func dialHTTP(t *testing.T, addr string) (net.Conn, *bufio.Reader) {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return conn, bufio.NewReader(conn)
}

// requireClosedByServer reads conn until the server closes it, and fails if
// that takes longer than httpBudget. Whatever the server sent first, such
// as an error response, is discarded: the point is that the connection and
// the goroutine serving it are gone.
func requireClosedByServer(t *testing.T, conn net.Conn, br *bufio.Reader, why string) {
	t.Helper()
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(httpBudget)))
	_, err := io.Copy(io.Discard, br)
	// io.Copy reports a clean end of stream as nil; a reset is the server
	// closing with unread input, which is also the connection ending.
	if err != nil && !errors.Is(err, io.EOF) && !strings.Contains(err.Error(), "connection reset") {
		t.Fatalf("%s: the server kept the connection open for %s: %v", why, httpBudget, err)
	}
}

// TestRun_ClosesAKeepAliveConnectionLeftIdle: a client that finishes a
// request and then says nothing keeps a connection and a goroutine for as
// long as it likes unless the server ends it.
func TestRun_ClosesAKeepAliveConnectionLeftIdle(t *testing.T) {
	addr := runHTTP(t, Config{HTTPReadTimeout: time.Minute, HTTPIdleTimeout: 200 * time.Millisecond},
		healthOnlyHandler())

	conn, br := dialHTTP(t, addr)
	_, err := fmt.Fprint(conn, "GET /healthz HTTP/1.1\r\nHost: mailvault.test\r\n\r\n")
	require.NoError(t, err)
	resp, err := http.ReadResponse(br, nil)
	require.NoError(t, err)
	_, _ = io.Copy(io.Discard, resp.Body)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.False(t, resp.Close, "the server must offer to keep the connection for this test to mean anything")

	requireClosedByServer(t, conn, br, "an idle keep-alive connection")
}

// TestRun_AbandonsARequestWhoseBodyStopsArriving sends the headers of a
// request, part of the body it announced, and then nothing. Both shapes of
// handler have to be covered, because the server reads the body in
// different places: a handler that reads it blocks in its own read, and one
// that answers without reading it (every route behind authentication, for
// an unauthenticated caller) leaves the server itself reading the rest
// before it sends the answer.
func TestRun_AbandonsARequestWhoseBodyStopsArriving(t *testing.T) {
	handlers := map[string]http.HandlerFunc{
		"a handler that reads the body": func(w http.ResponseWriter, r *http.Request) {
			if _, err := io.ReadAll(r.Body); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		},
		"a handler that answers without reading it": func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
		},
	}
	for name, handler := range handlers {
		t.Run(name, func(t *testing.T) {
			returned := make(chan struct{})
			addr := runHTTP(t, Config{HTTPReadTimeout: 300 * time.Millisecond, HTTPIdleTimeout: time.Minute},
				http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					defer close(returned)
					handler(w, r)
				}))

			conn, br := dialHTTP(t, addr)
			_, err := fmt.Fprint(conn, "POST /v1/anything HTTP/1.1\r\nHost: mailvault.test\r\n"+
				"Content-Type: application/json\r\nContent-Length: 1024\r\n\r\n"+`{"email":"a@b.te`)
			require.NoError(t, err)

			requireClosedByServer(t, conn, br, "a request whose body stopped arriving")
			select {
			case <-returned:
			case <-time.After(httpBudget):
				t.Fatal("the handler is still waiting for the body")
			}
		})
	}
}

// TestRun_ARequestHeldLongerThanTheReadTimeoutIsAnswered pins what the read
// timeout must not do. It bounds reading the request, not answering it: a
// listing held open for mail is the ordinary case of a handler that takes
// longer than that, and the client hanging up must still end the wait.
func TestRun_ARequestHeldLongerThanTheReadTimeoutIsAnswered(t *testing.T) {
	const readTimeout = 200 * time.Millisecond
	hungUp := make(chan struct{}, 1)
	addr := runHTTP(t, Config{HTTPReadTimeout: readTimeout, HTTPIdleTimeout: time.Minute},
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
				hungUp <- struct{}{}
			case <-time.After(5 * readTimeout):
				_, _ = io.WriteString(w, "held")
			}
		}))

	resp, err := http.Get("http://" + addr + "/")
	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "held", string(body))

	// A client that leaves after the read timeout has passed is noticed too.
	ctx, cancel := context.WithTimeout(context.Background(), 2*readTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+"/", nil)
	require.NoError(t, err)
	_, err = (&http.Client{Transport: &http.Transport{}}).Do(req) //nolint:bodyclose // the request is cancelled before any response
	require.Error(t, err)
	select {
	case <-hungUp:
	case <-time.After(4 * readTimeout):
		t.Fatal("the handler kept waiting for a client that had hung up")
	}
}

// defaultHTTPTimeouts returns cfg with the HTTP timeouts a daemon gets from
// an environment that sets neither.
func defaultHTTPTimeouts(t *testing.T, cfg Config) Config {
	t.Helper()
	var defaults Config
	_, err := conf.Parse("TESTMV_HTTP_DEFAULTS", &defaults)
	require.NoError(t, err)
	require.Positive(t, defaults.HTTPReadTimeout, "the defaults must bound reading a request")
	require.Positive(t, defaults.HTTPIdleTimeout, "the defaults must bound an idle connection")
	cfg.HTTPReadTimeout = defaults.HTTPReadTimeout
	cfg.HTTPIdleTimeout = defaults.HTTPIdleTimeout
	return cfg
}

// ageCiphertextOfSize encrypts to recipient a plaintext chosen so that the
// age file is exactly size bytes. The file is longer than its plaintext by a
// header and by a tag per 64 KiB chunk, so the plaintext is corrected by the
// difference until the size is met.
func ageCiphertextOfSize(t *testing.T, recipient string, size int) []byte {
	t.Helper()
	plain := size
	for range 8 {
		ciphertext, err := agecrypt.Encrypt(make([]byte, plain), recipient)
		require.NoError(t, err)
		if len(ciphertext) == size {
			return ciphertext
		}
		plain -= len(ciphertext) - size
		require.Positive(t, plain, "size %d is smaller than an age file can be", size)
	}
	t.Fatalf("no plaintext length gives an age file of exactly %d bytes", size)
	return nil
}

// TestEndToEndInbox_ADepositOfTheMaximumSizeFitsTheDefaultHTTPTimeouts is
// the largest body this server accepts, a ciphertext of exactly
// INBOX_MAX_MESSAGE_BYTES in base64, through the real route under the
// default timeouts.
func TestEndToEndInbox_ADepositOfTheMaximumSizeFitsTheDefaultHTTPTimeouts(t *testing.T) {
	if testing.Short() {
		t.Skip("requires docker")
	}

	pool, dsn := testpg.Start(t)
	domainID := seedDomain(t, pool, "example.test")
	inboxID, identity := seedInbox(t, pool, domainOwner(t, pool, domainID), "main")

	cfg := defaultHTTPTimeouts(t, apiRoleConfig(dsn))
	d, _ := startDaemon(t, cfg)

	ciphertext := ageCiphertextOfSize(t, identity.Recipient().String(), int(cfg.InboxMaxMessageBytes))
	body, err := json.Marshal(map[string]any{
		"inbox_id": inboxID, "recipient": "hello@example.test",
		"received_at": time.Now().UTC().Format(time.RFC3339), "idempotency_key": strings.Repeat("ab", 32),
		"ciphertext": ciphertext,
	})
	require.NoError(t, err)
	req, err := http.NewRequest(http.MethodPost,
		"http://"+d.httpLn.Addr().String()+"/internal/v1/inbox-messages", bytes.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+testInternalToken)

	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	respBody, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, http.StatusCreated, resp.StatusCode, "response body: %s", respBody)

	msgs := storedMessages(t, pool)
	require.Len(t, msgs, 1)
	assert.Len(t, msgs[0].ciphertext, int(cfg.InboxMaxMessageBytes))
}

// TestEndToEndInbox_AHeldListingOutlivesTheHTTPReadTimeout is the real long
// poll with a read timeout far shorter than the wait it asks for.
func TestEndToEndInbox_AHeldListingOutlivesTheHTTPReadTimeout(t *testing.T) {
	if testing.Short() {
		t.Skip("requires docker")
	}

	pool, dsn := testpg.Start(t)
	pool.Close()

	cfg := apiRoleConfig(dsn)
	cfg.HTTPReadTimeout = 500 * time.Millisecond
	cfg.HTTPIdleTimeout = time.Minute
	d, _ := startDaemon(t, cfg)
	base := "http://" + d.httpLn.Addr().String()

	call := func(method, path, apiKey, body string) (int, string) {
		t.Helper()
		req, err := http.NewRequest(method, base+path, strings.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		if apiKey != "" {
			req.Header.Set("Authorization", "Bearer "+apiKey)
		}
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		got, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		return resp.StatusCode, string(got)
	}

	status, body := call(http.MethodPost, "/v1/register", "", `{"email":"owner@example.test"}`)
	require.Equal(t, http.StatusCreated, status, body)
	var reg struct {
		APIKey string `json:"api_key"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &reg))

	identity := "age1ql3z7hjy54pw3hyww5ayyfg7zqgvc7w3j2elw8zmrj2kg5sfn9aqmcac8p"
	status, body = call(http.MethodPost, "/v1/inboxes", reg.APIKey,
		`{"name":"main","age_recipient":"`+identity+`"}`)
	require.Equal(t, http.StatusCreated, status, body)
	var box struct {
		ID string `json:"id"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &box))

	start := time.Now()
	status, body = call(http.MethodGet, "/v1/inboxes/"+box.ID+"/messages?wait=2", reg.APIKey, "")
	held := time.Since(start)

	assert.Equal(t, http.StatusOK, status, body)
	assert.JSONEq(t, `{"messages":[],"cursor":0}`, body)
	assert.GreaterOrEqual(t, held, 2*time.Second, "the listing must be held for the wait it asked for")
}

// TestValidateRejectsANonPositiveHTTPTimeout: zero is not "use a default"
// here. To net/http it means no timeout at all, which is the unbounded read
// and the immortal idle connection these settings exist to end, so a daemon
// configured that way must not start as if it were protected.
func TestValidateRejectsANonPositiveHTTPTimeout(t *testing.T) {
	settings := map[string]func(*Config, time.Duration){
		"HTTP_READ_TIMEOUT": func(c *Config, d time.Duration) { c.HTTPReadTimeout = d },
		"HTTP_IDLE_TIMEOUT": func(c *Config, d time.Duration) { c.HTTPIdleTimeout = d },
	}
	for name, set := range settings {
		for _, d := range []time.Duration{0, -time.Second} {
			for _, role := range []string{roleAll, roleAPI, roleSMTP} {
				cfg := validConfigFor(t, role)
				set(&cfg, d)

				err := cfg.Validate()

				require.Error(t, err, "%s=%s on role %s", name, d, role)
				assert.Contains(t, err.Error(), name)
			}
		}
	}
}

// TestConfigLoadAppliesHTTPTimeoutDefaults pins the shipped values. The
// read timeout has to cover the largest body, a deposit, and the idle
// timeout has to outlast the 90s a Go client such as the smtp role keeps an
// unused connection, or the server closes connections its peer is about to
// reuse.
func TestConfigLoadAppliesHTTPTimeoutDefaults(t *testing.T) {
	var cfg Config
	require.NoError(t, cfg.Load("TESTMV"))

	assert.Equal(t, 60*time.Second, cfg.HTTPReadTimeout)
	assert.Equal(t, 120*time.Second, cfg.HTTPIdleTimeout)
	assert.Greater(t, cfg.HTTPIdleTimeout, http.DefaultTransport.(*http.Transport).IdleConnTimeout)
}

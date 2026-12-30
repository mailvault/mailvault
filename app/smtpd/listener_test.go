package smtpd

import (
	"context"
	"io"
	"log/slog"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/emersion/go-smtp"
	"github.com/mailvault/mailvault/domain/forward"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// assertNoGreeting dials addr and asserts the server closes the raw TCP
// connection without ever sending the "220 ..." banner — the signature of a
// rejection at the accept boundary, as opposed to a rejection answered after
// a greeting exchange (e.g. the old EHLO-time 421).
func assertNoGreeting(t *testing.T, addr string) {
	t.Helper()

	conn, err := net.Dial("tcp", addr)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()

	require.NoError(t, conn.SetReadDeadline(time.Now().Add(2*time.Second)))
	buf := make([]byte, 16)
	n, err := conn.Read(buf)

	assert.True(t, n == 0 && err != nil,
		"a peer refused at accept must receive zero bytes, not a greeting followed by a reply; got n=%d err=%v", n, err)
}

// dialAndGreet opens a raw TCP connection and reads the "220 ..." banner,
// proving the connection was admitted at accept. It leaves the connection
// open so callers can hold several of these concurrently.
func dialAndGreet(t *testing.T, addr string) net.Conn {
	t.Helper()

	conn, err := net.Dial("tcp", addr)
	require.NoError(t, err)

	require.NoError(t, conn.SetReadDeadline(time.Now().Add(2*time.Second)))
	buf := make([]byte, 64)
	n, err := conn.Read(buf)
	require.NoError(t, err, "an admitted connection must receive the greeting")
	require.True(t, n > 0)
	require.NoError(t, conn.SetReadDeadline(time.Time{}))

	return conn
}

func TestListenRefusesAnIPOverTheRateLimitBeforeAnyGreeting(t *testing.T) {
	// This is not an EHLO-time rejection (which would send the 220 banner,
	// let the client speak EHLO, and only then reply 421): here the
	// offending peer must get nothing at all, because the check happens at
	// Accept, before go-smtp — and therefore before any SMTP dialogue — ever
	// starts.
	cfg := testConfig()
	cfg.RatePerMinute = 60
	cfg.RateBurst = 1

	fake := &fakeDeliverer{known: map[string]forward.Route{}}
	addr := startServer(t, cfg, fake)

	// First connection spends the sole burst token and is admitted normally.
	c1 := dialAndGreet(t, addr)
	defer func() { _ = c1.Close() }()

	// The second connection from the same IP, still within the same burst
	// window, must be refused at accept: no greeting, no SMTP reply at all.
	assertNoGreeting(t, addr)
}

func TestListenAdmitsUpToMaxConcurrentConnectionsThenRefusesTheNextOne(t *testing.T) {
	// RatePerMinute is disabled so only the concurrency cap is under test.
	// The first N connections are held open CONCURRENTLY — not opened and
	// closed in sequence — which is what distinguishes this from the rate
	// limiter: a sequential test would pass even if only the rate limiter,
	// not a real concurrency cap, were enforced.
	cfg := testConfig()
	cfg.RatePerMinute = 0
	cfg.MaxConcurrentConnections = 2

	fake := &fakeDeliverer{known: map[string]forward.Route{}}
	addr := startServer(t, cfg, fake)

	c1 := dialAndGreet(t, addr)
	defer func() { _ = c1.Close() }()
	c2 := dialAndGreet(t, addr)
	defer func() { _ = c2.Close() }()

	// A third connection, concurrent with the first two still-open ones, must
	// be refused at accept.
	assertNoGreeting(t, addr)

	// Freeing a slot by closing one of the first two must admit a new one.
	require.NoError(t, c1.Close())

	require.Eventually(t, func() bool {
		conn, err := net.Dial("tcp", addr)
		if err != nil {
			return false
		}
		defer func() { _ = conn.Close() }()
		_ = conn.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
		buf := make([]byte, 16)
		n, err := conn.Read(buf)
		return n > 0 && err == nil
	}, 2*time.Second, 20*time.Millisecond,
		"closing one of two connections at the cap must free a slot for a new one")
}

func TestListenMaxConcurrentConnectionsZeroDisablesTheCap(t *testing.T) {
	// MaxConcurrentConnections == 0 disables the cap.
	cfg := testConfig()
	cfg.RatePerMinute = 0
	cfg.MaxConcurrentConnections = 0

	fake := &fakeDeliverer{known: map[string]forward.Route{}}
	addr := startServer(t, cfg, fake)

	// Comfortably more connections than any earlier test's cap (2), held
	// open concurrently, all admitted.
	const n = 20
	conns := make([]net.Conn, 0, n)
	defer func() {
		for _, c := range conns {
			_ = c.Close()
		}
	}()

	for range n {
		conns = append(conns, dialAndGreet(t, addr))
	}
}

func TestRateLimiterIsConsultedOnceAtAcceptNotOncePerCommand(t *testing.T) {
	// RateBurst=1 means exactly one connection's worth of budget exists for
	// this IP. A single connection then issues many commands (well under
	// session.go's own maxFailedRecipients cap, which would otherwise
	// confound the result). If the rate limiter were wrongly consulted per
	// command instead of once at accept, repeated commands on this one
	// already-admitted connection would risk tripping it and producing a 421
	// mid-transaction — which must never happen here, because the connection
	// already spent its only token getting in.
	cfg := testConfig()
	cfg.RatePerMinute = 60
	cfg.RateBurst = 1

	fake := &fakeDeliverer{known: map[string]forward.Route{}}
	addr := startServer(t, cfg, fake)

	c, err := smtp.Dial(addr)
	require.NoError(t, err)
	defer func() { _ = c.Close() }()

	require.NoError(t, c.Hello("client.test"))
	require.NoError(t, c.Mail("sender@remote.test", nil))

	for i := range 10 {
		err := c.Rcpt("nobody@example.com", nil)
		require.Error(t, err, "attempt %d", i+1)
		assertSMTPCode(t, err, 550) // rejected as unknown, never 421
	}
	require.NoError(t, c.Reset())
	require.NoError(t, c.Noop())

	// The one and only token for this IP was spent at accept, by this
	// connection. A second, separate connection from the same IP must be
	// refused — proof the limiter is genuinely active, not merely idle.
	assertNoGreeting(t, addr)
}

func TestListenCapsConnectionsPerIPButAdmitsADifferentIP(t *testing.T) {
	// MaxConcurrentConnections alone is a single global budget, so one IP
	// that fills it starves every other sender. This is the per-source floor
	// beneath that backstop.
	cfg := testConfig()
	cfg.RatePerMinute = 0
	cfg.MaxConcurrentConnections = 0
	cfg.MaxConnectionsPerIP = 2

	fake := &fakeDeliverer{known: map[string]forward.Route{}}
	addr := startServer(t, cfg, fake)

	c1 := dialAndGreet(t, addr)
	defer func() { _ = c1.Close() }()
	c2 := dialAndGreet(t, addr)
	defer func() { _ = c2.Close() }()

	// A third connection from the same IP — dialAndGreet and assertNoGreeting
	// both dial with an unspecified local address, which a loopback server
	// always sees as 127.0.0.1 — is refused while the first two are open.
	assertNoGreeting(t, addr)

	// A connection from a genuinely different source IP, admitted at the same
	// time, is what distinguishes a per-IP cap from a second global one:
	// 127.0.0.0/8 is entirely loopback on Linux, so binding the dialer's own
	// local address to 127.0.0.2 exercises a distinct rate-limiter/cap bucket
	// without needing a second real host.
	d := net.Dialer{LocalAddr: &net.TCPAddr{IP: net.ParseIP("127.0.0.2")}}
	c3, err := d.Dial("tcp", addr)
	require.NoError(t, err)
	defer func() { _ = c3.Close() }()
	require.NoError(t, c3.SetReadDeadline(time.Now().Add(2*time.Second)))
	buf := make([]byte, 64)
	n, err := c3.Read(buf)
	require.NoError(t, err, "a different source IP must still be admitted while 127.0.0.1 is at its own per-IP cap")
	require.True(t, n > 0)
}

func TestListenClosesAConnectionOnceItsLifetimeElapses(t *testing.T) {
	// ReadTimeout/WriteTimeout bound each operation, not the connection, and
	// go-smtp refreshes both on every read and write — so ReadTimeout alone
	// cannot bound a peer that stays just inside its window. ReadTimeout is
	// set far longer than MaxConnectionLifetime here specifically so that if
	// the connection closes anyway, it can only be MaxConnectionLifetime
	// that did it.
	cfg := testConfig()
	cfg.RatePerMinute = 0
	cfg.ReadTimeout = 5 * time.Second
	cfg.MaxConnectionLifetime = 150 * time.Millisecond

	fake := &fakeDeliverer{known: map[string]forward.Route{}}
	addr := startServer(t, cfg, fake)

	c := dialAndGreet(t, addr)
	defer func() { _ = c.Close() }()

	// The peer does nothing further. The 3s local deadline is a backstop, not
	// the thing under test — a read that blocks until IT fires would mean the
	// client's own timeout ended the test, not the server's lifetime cap, so
	// elapsed is checked below to rule that out. It must also be well short
	// of ReadTimeout (5s), so a read timing out quickly can only be explained
	// by MaxConnectionLifetime.
	require.NoError(t, c.SetReadDeadline(time.Now().Add(3*time.Second)))
	start := time.Now()
	buf := make([]byte, 16)
	n, err := c.Read(buf)
	elapsed := time.Since(start)

	assert.True(t, n == 0 && err != nil,
		"the connection must be closed once its lifetime elapses, independent of ReadTimeout; got n=%d err=%v", n, err)
	assert.Less(t, elapsed, time.Second,
		"the read returned after %s, close to the 3s local deadline rather than the 150ms MaxConnectionLifetime — "+
			"this means the server never actually closed the connection and the client's own timeout ended the test instead", elapsed)
}

func TestLimitedListenerLogsAnAcceptTimeRefusal(t *testing.T) {
	// A refused peer gets no SMTP-level diagnostic (see limitedListener's
	// doc comment for why), so the log line is the only signal an operator
	// has that mail is being refused at all. This pins that the line
	// actually gets written, not just that the connection gets closed.
	//
	// Built directly rather than via startServer: New always sets its stored
	// cfg.Logger from its own log parameter (see New's doc comment on why),
	// so a cfg.Logger set before calling startServer — which hardcodes its
	// own discard logger into New — would be silently overwritten before
	// srv.Listen() ever saw it.
	var buf syncLogBuffer
	log := slog.New(slog.NewTextHandler(&buf, nil))

	cfg := testConfig()
	cfg.Addr = "127.0.0.1:0"
	cfg.RatePerMinute = 60
	cfg.RateBurst = 1

	fake := &fakeDeliverer{known: map[string]forward.Route{}}
	srv, err := New(cfg, fake, log)
	require.NoError(t, err)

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
	addr := ln.Addr().String()

	c1 := dialAndGreet(t, addr)
	defer func() { _ = c1.Close() }()

	assertNoGreeting(t, addr)

	require.Eventually(t, func() bool {
		return strings.Contains(buf.String(), "rate limit")
	}, 2*time.Second, 20*time.Millisecond,
		"a rate-limit refusal must be logged, since the refused peer is never told why")
}

// syncLogBuffer is a bytes.Buffer safe for concurrent writes: limitedListener
// logs from its own Accept goroutine while the test reads the buffer.
type syncLogBuffer struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (b *syncLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestCountingConnDoubleCloseReleasesItsSlotExactlyOnce(t *testing.T) {
	// Nothing else in this suite calls Close twice on an accepted
	// connection, but go-smtp genuinely does — both smtp.Server.Close and
	// handleConn's own deferred close call Close on every live connection.
	// Without the CAS guard in countingConn.Close, this would
	// double-decrement current and silently raise the effective cap.
	// Exercised directly against limitedListener/countingConn rather than
	// through a full server, since that is the unit the guard lives on.
	base, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = base.Close() }()

	lim, err := newLimiter(0, 0)
	require.NoError(t, err)
	ll := newLimitedListener(base, lim,
		slog.New(slog.NewTextHandler(io.Discard, nil)), 1, 0, 0)

	accept := func() net.Conn {
		t.Helper()
		acceptedCh := make(chan net.Conn, 1)
		go func() {
			c, err := ll.Accept()
			if err == nil {
				acceptedCh <- c
			}
		}()
		client, err := net.Dial("tcp", base.Addr().String())
		require.NoError(t, err)
		t.Cleanup(func() { _ = client.Close() })

		select {
		case c := <-acceptedCh:
			return c
		case <-time.After(2 * time.Second):
			t.Fatal("Accept did not return")
			return nil
		}
	}

	first := accept()
	require.NoError(t, first.Close())
	// The underlying net.Conn is not itself idempotent — a real socket's
	// second Close ordinarily returns "use of closed network connection" —
	// so only the guard's own effect (the slot count) is asserted here, not
	// the second call's return value.
	_ = first.Close()

	assert.Equal(t, int64(0), ll.current.Load(),
		"a double Close must release the concurrency slot exactly once, not twice")

	// With max=1, a slot freed by the (double-)closed connection above must
	// still admit a new one — proving the counter did not go negative and
	// silently raise the effective cap.
	second := accept()
	defer func() { _ = second.Close() }()
}

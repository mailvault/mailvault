package smtpd

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/emersion/go-smtp"
)

// Server owns the inbound SMTP listener's lifecycle.
type Server struct {
	srv     *smtp.Server
	backend *Backend
	cfg     Config
	log     *slog.Logger
}

// New builds the server. It returns an error rather than degrading when the
// TLS configuration is unusable, so a misconfigured deployment fails at
// startup instead of quietly serving plaintext.
//
// cfg.Verifier may be nil: a nil Verifier disables the anti-spam pipeline
// entirely, and every message is accepted and tagged "accept". It is a
// Config field rather than a parameter of its own so that a caller with no
// pipeline to wire has nothing to pass.
func New(cfg Config, d Deliverer, log *slog.Logger) (*Server, error) {
	// Carried on our own copy of cfg (a value parameter, so this cannot
	// surprise the caller) so that Server.Listen — which calls the
	// package-level Listen(s.cfg) — logs accept-time refusals through the
	// same configured logger as everything else this Server does, rather than
	// through Listen's own slog.Default() fallback.
	//
	// This must happen before buildTLSConfig: in TLSStartTLS/TLSImplicit it
	// constructs the certReloader backing srv.TLSConfig below, and that
	// reloader's Warn/Error logging (stat and reload failures) needs to reach
	// this Server's actual logger, not buildTLSConfig's own nil fallback to
	// slog.Default() — which the daemon never configures, so anything logged
	// through it would land as unstructured text on stderr instead of the
	// daemon's structured logger.
	cfg.Logger = log

	// You cannot require what you do not offer. Refusing this combination
	// here, unconditionally, is what lets the daemon layer carve out a
	// development exception without smtpd itself needing any
	// notion of environment: the daemon simply never passes RequireTLS=true
	// down alongside TLSOff outside that carve-out.
	if cfg.RequireTLS && cfg.TLSMode == TLSOff {
		return nil, fmt.Errorf("smtpd: RequireTLS needs TLSMode starttls or implicit, got %q", cfg.TLSMode)
	}

	tlsCfg, err := buildTLSConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("smtpd: %w", err)
	}

	// A zero DeliverTimeout means "unset", not "no time at all": handing
	// context.WithTimeout a zero duration produces an already-expired
	// deadline that would fail every single delivery.
	deliverTimeout := cfg.DeliverTimeout
	if deliverTimeout <= 0 {
		deliverTimeout = cfg.OpTimeout
	}

	backend := &Backend{
		deliverer:      d,
		verifier:       cfg.Verifier,
		identity:       cfg.Hostname,
		log:            log,
		opTimeout:      cfg.OpTimeout,
		deliverTimeout: deliverTimeout,
		requireTLS:     cfg.RequireTLS,

		maxMessageBytes: cfg.MaxMessageBytes,
		maxHeaderBytes:  cfg.MaxHeaderBytes,
		maxHeaderFields: cfg.MaxHeaderFields,
	}

	srv := smtp.NewServer(backend)
	srv.Addr = cfg.Addr
	srv.Domain = cfg.Hostname
	srv.ReadTimeout = cfg.ReadTimeout
	srv.WriteTimeout = cfg.WriteTimeout
	srv.MaxMessageBytes = cfg.MaxMessageBytes
	srv.MaxRecipients = cfg.MaxRecipients

	// nil in TLSOff, which is how STARTTLS stops being advertised. In
	// TLSImplicit go-smtp suppresses the capability itself once the connection
	// is already encrypted.
	srv.TLSConfig = tlsCfg

	// No AUTH mechanism is registered. This listener accepts inbound mail for
	// local domains and never relays, so there is nothing to authenticate and
	// no credential to leak.
	srv.AllowInsecureAuth = false

	srv.ErrorLog = &smtpLogger{log: log.With(slog.String("component", "smtp"))}
	if cfg.Debug {
		// Logs the raw dialogue, message bodies included. Never enable this in
		// production: it writes to disk exactly what the database refuses to
		// store in the clear.
		srv.Debug = &smtpDebugWriter{log: log.With(slog.String("component", "smtp_protocol"))}
	}

	return &Server{srv: srv, backend: backend, cfg: cfg, log: log}, nil
}

// Listen builds the listener for this Server, using the exact Config it was
// constructed with.
//
// This exists so a caller never has to project the same daemon config into
// smtpd.Config twice — once for New, once for the package-level Listen — and
// risk the two calls silently drifting apart. That would be easy to miss: a
// mismatch would not fail to compile, and every existing test binds its own
// listener up front, so nothing would fail either. Callers that already have
// a listener from elsewhere (tests constructing one directly, or the
// package-level Listen itself) are unaffected; this is a convenience for the
// common case of "build a server, then listen for it".
func (s *Server) Listen() (net.Listener, error) {
	return Listen(s.cfg)
}

// Serve accepts connections until Shutdown is called, at which point it
// returns nil.
func (s *Server) Serve(l net.Listener) error {
	s.log.Info("smtp server listening",
		slog.String("addr", l.Addr().String()),
		slog.String("hostname", s.cfg.Hostname),
		slog.String("tls_mode", string(s.cfg.TLSMode)),
	)
	return s.srv.Serve(l)
}

// Shutdown stops accepting and drains in-flight sessions, bounded by ctx.
//
// go-smtp's Shutdown closes the listeners and then waits on live connections
// without closing them, so a single idle peer holds it until ctx expires. We
// report that as success rather than an error: the caller is on its way out,
// and a deadline here is a slow drain, not a failure. Letting it escape would
// make an ordinary SIGTERM look like a crash to whatever supervises this
// process.
//
// We deliberately do NOT force the remaining connections closed here, even
// though limitedListener (below) now tracks every open connection and could,
// in principle, close them all. That capability is a deliberate deferral, not
// a limitation of the tracking: force-closing would change Shutdown's
// contract (a peer mid-DATA would be cut off rather than allowed to finish
// inside ctx's deadline), and that deserves its own task and its own tests
// rather than a bolt-on here. go-smtp's own Close is a no-op once Shutdown has
// run — both guard on the same internal "done" channel — so the process
// exiting immediately after this returns is what actually reclaims the
// sockets in the meantime.
func (s *Server) Shutdown(ctx context.Context) error {
	// Existing connections can issue multiple MAIL commands. Only a
	// transaction already admitted may use the remaining drain budget.
	s.backend.draining.Store(true)
	s.log.Info("stopping smtp server")

	err := s.srv.Shutdown(ctx)
	switch {
	case err == nil || isServerClosed(err):
		return nil
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		s.log.Warn("smtp graceful shutdown timed out; remaining connections will be closed on exit",
			slog.String("error", err.Error()))
		return nil
	default:
		return fmt.Errorf("shutting down smtp server: %w", err)
	}
}

func isServerClosed(err error) bool {
	return err == smtp.ErrServerClosed //nolint:errorlint // go-smtp returns this sentinel unwrapped
}

// smtpLogger adapts go-smtp's Logger interface onto slog, choosing a level
// per record rather than reporting everything as a warning.
type smtpLogger struct{ log *slog.Logger }

func (l *smtpLogger) Printf(format string, v ...any) {
	l.write(fmt.Sprintf(format, v...))
}

func (l *smtpLogger) Println(v ...any) {
	l.write(fmt.Sprint(v...))
}

// write emits one go-smtp record at the level its content deserves.
func (l *smtpLogger) write(msg string) {
	if peerHangup(msg) {
		l.log.Debug(msg)
		return
	}
	l.log.Warn(msg)
}

// peerHangup reports whether msg describes the other end simply going away: a
// health probe that opens the port and closes it, a scanner, a client whose
// network dropped mid-session.
//
// go-smtp reports these through the same Logger as genuine protocol failures,
// but they call for no action and they are not rare. A Kubernetes readiness
// probe that dials the SMTP port gets the 220 greeting and closes without
// QUIT, which at a ten-second period is ~8,600 records a day on its own, and
// an internet-facing listener sees the same from every scanner that touches
// it. Left at warn they bury the records that do need someone to act, so they
// are reported at debug instead.
//
// The test is on the error text because go-smtp's Logger interface hands over
// a formatted string and no error value to inspect. An i/o timeout is
// deliberately absent from the list: a peer that connects and then stalls is
// worth seeing, and is what a slow-loris looks like.
func peerHangup(msg string) bool {
	for _, substr := range [...]string{
		"connection reset by peer",
		"use of closed network connection",
		"broken pipe",
	} {
		if strings.Contains(msg, substr) {
			return true
		}
	}
	// io.EOF has no wrapping text of its own, so a clean close lands at the end
	// of go-smtp's "error handling <addr>: <err>" line rather than inside it.
	// Matching the suffix keeps "unexpected EOF" mid-message out of this branch.
	return strings.HasSuffix(msg, ": EOF")
}

// smtpDebugWriter splits go-smtp's raw protocol dump into one log record per
// line, so a large message does not produce a single unreadable entry.
type smtpDebugWriter struct{ log *slog.Logger }

func (w *smtpDebugWriter) Write(p []byte) (int, error) {
	for line := range strings.SplitSeq(strings.TrimSpace(string(p)), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			w.log.Debug("smtp", slog.String("line", line))
		}
	}
	return len(p), nil
}

// limitedListener enforces all the accept-time controls
// before go-smtp ever sees the connection: the per-IP rate limit, a global
// concurrent-connection cap, a per-IP concurrent-connection cap, and an
// absolute connection lifetime.
//
// This is deliberately not done in Backend.NewSession. go-smtp calls
// NewSession from handleGreet, i.e. only once the peer has sent EHLO/HELO —
// so a peer that opens a socket and never greets is invisible to it, and
// ReadTimeout bounds each read rather than the connection, so that peer can
// hold a goroutine open indefinitely by sending one byte before each
// deadline. Refusing at Accept closes the TCP connection itself, before any
// SMTP banner is even sent, which is the only point that sees every peer
// regardless of whether it ever speaks the protocol.
//
// Refusals are silent at the protocol level by necessity, not just by
// choice: writing an SMTP error (e.g. 421) here would mean writing plaintext
// onto a socket that, in TLSImplicit mode, sits below the TLS layer and that
// the peer expects to open with a ClientHello — corrupting the handshake for
// every mode, not just the encrypted one, since a peer in any mode that gets
// bytes before it dialled expects a banner would be equally confused. See
// Accept's own doc comment below for how refusals are still made observable
// to an operator, since the peer itself never learns why.
//
// # Why this must sit BELOW any TLS listener, not above it
//
// go-smtp detects an already-encrypted connection with the concrete type
// assertion c.conn.(*tls.Conn) (go-smtp conn.go:189), which is what suppresses
// the STARTTLS advertisement in TLSImplicit mode. countingConn, below, wraps
// the raw connection returned by Accept so it can observe Close and release
// its slots — and that wrapping would hide the *tls.Conn from go-smtp's
// assertion if it happened *after* the TLS handshake was applied.
//
// Listen (tls.go) avoids this by layering limitedListener underneath
// tls.NewListener rather than on top of it: tls.NewListener.Accept always
// wraps whatever net.Conn its underlying listener hands back inside a fresh
// *tls.Conn of tls.NewListener's own construction, regardless of that
// net.Conn's concrete type. So go-smtp always receives a genuine *tls.Conn in
// implicit mode, no matter what limitedListener returns underneath — and
// *tls.Conn's Close/SetDeadline/SetReadDeadline/SetWriteDeadline are all pure
// passthroughs to their underlying connection (crypto/tls conn.go:143-158),
// so countingConn's release and deadline clamp (below) still apply
// transitively without go-smtp or crypto/tls needing to know either exists.
// The other ordering is a bug, not a style choice: a wrapper *above* the TLS
// listener reaches go-smtp directly and breaks the assertion.
type limitedListener struct {
	net.Listener
	limiter  *limiter
	log      *slog.Logger
	max      int64         // global concurrency cap; <= 0 disables it. Set once, never mutated.
	maxPerIP int64         // per-IP concurrency cap; <= 0 disables it. Set once, never mutated.
	lifetime time.Duration // absolute connection lifetime; <= 0 disables it. Set once, never mutated.

	current atomic.Int64 // connections currently admitted by this listener
	atCap   atomic.Bool  // true once a global-cap refusal has been logged since the listener was last under the cap

	perIPMu sync.Mutex
	perIP   map[string]int64 // open connections per bucket key; entries are deleted at zero
}

// newLimitedListener wraps l with the accept-time controls. lim must be
// non-nil; a limiter built from a non-positive RatePerMinute already disables
// itself (see ratelimit.go), so there is no separate "off" case to handle
// here. max, maxPerIP <= 0 disable their respective caps; lifetime <= 0
// disables the connection lifetime.
func newLimitedListener(l net.Listener, lim *limiter, log *slog.Logger, max, maxPerIP int, lifetime time.Duration) *limitedListener {
	ll := &limitedListener{
		Listener: l,
		limiter:  lim,
		log:      log,
		max:      int64(max),
		maxPerIP: int64(maxPerIP),
		lifetime: lifetime,
	}
	if ll.maxPerIP > 0 {
		ll.perIP = make(map[string]int64)
	}
	return ll
}

// Accept blocks until a connection passes every accept-time check, silently
// closing and retrying anything that fails one. It never returns an error
// for a rejected peer: doing so would make go-smtp's Serve loop treat an
// ordinary rejection as a fatal listener failure and stop accepting
// entirely.
//
// Every refusal is logged at Warn, because the peer itself receives no
// diagnostic (see limitedListener's doc comment for why) — the log is the
// only signal an operator has that mail is being refused at all, and without
// it a saturated cap or a misconfigured rate limit looks identical to a
// perfectly healthy, quiet server. The one exception is a sustained cap
// refusal: logging every refusal while an attacker holds the concurrency cap
// full would itself become an unbounded log flood driven entirely by
// legitimate senders retrying against a full cap, so that case logs only the
// saturation transition (see atCap) rather than every subsequent refusal.
// Rate-limit refusals aren't given the same treatment because each one costs
// the peer a real TCP handshake, which already bounds how often they can
// arrive — unlike a concurrency-cap refusal, which costs a rejected peer
// almost nothing and can recur as fast as it can dial.
func (ll *limitedListener) Accept() (net.Conn, error) {
	for {
		conn, err := ll.Listener.Accept()
		if err != nil {
			return nil, err
		}

		ip := hostKey(conn.RemoteAddr())

		if !ll.limiter.allow(ip) {
			ll.log.Warn("smtp connection refused: rate limit exceeded", slog.String("remote_ip", ip))
			_ = conn.Close()
			continue
		}

		if ll.max > 0 && ll.current.Add(1) > ll.max {
			ll.current.Add(-1)
			if !ll.atCap.Swap(true) {
				ll.log.Warn("smtp connection refused: concurrent connection cap reached; further refusals will not be logged individually until a slot frees",
					slog.Int64("max", ll.max))
			}
			_ = conn.Close()
			continue
		}

		if !ll.admitPerIP(ip) {
			if ll.max > 0 {
				ll.current.Add(-1)
			}
			ll.log.Warn("smtp connection refused: per-IP concurrent connection cap reached",
				slog.String("remote_ip", ip), slog.Int64("max", ll.maxPerIP))
			_ = conn.Close()
			continue
		}

		var deadline time.Time
		if ll.lifetime > 0 {
			deadline = time.Now().Add(ll.lifetime)
			// Set once here as the baseline for the brief window before
			// go-smtp issues its own first SetReadDeadline/SetWriteDeadline
			// call; countingConn's override (below) is what keeps it in
			// force after that.
			if err := conn.SetDeadline(deadline); err != nil {
				if ll.max > 0 {
					ll.current.Add(-1)
				}
				ll.releasePerIP(ip)
				// Logged like every other refusal, so that "every
				// refusal is logged" (the doc comment above) holds for
				// this case too. A SetDeadline failure this early is itself
				// diagnostic of something wrong with the connection
				// (already closed by the peer, an exotic net.Conn
				// implementation in tests, ...), so it is worth exactly the
				// same Warn every other refusal gets.
				ll.log.Warn("smtp connection refused: failed to set connection deadline",
					slog.String("remote_ip", ip), slog.String("error", err.Error()))
				_ = conn.Close()
				continue
			}
		}

		return &countingConn{Conn: conn, ll: ll, ip: ip, deadline: deadline}, nil
	}
}

// admitPerIP reserves a per-IP concurrency slot for ip, reporting whether one
// was available. A disabled cap (maxPerIP <= 0) always admits.
func (ll *limitedListener) admitPerIP(ip string) bool {
	if ll.maxPerIP <= 0 {
		return true
	}
	ll.perIPMu.Lock()
	defer ll.perIPMu.Unlock()
	if ll.perIP[ip] >= ll.maxPerIP {
		return false
	}
	ll.perIP[ip]++
	return true
}

// releasePerIP returns ip's slot. Entries are deleted once they reach zero
// rather than left at 0 indefinitely, so a source that connects once and
// never returns does not grow this map forever — the same reasoning
// ratelimit.go's sweepLocked applies to the rate limiter's own bucket map.
func (ll *limitedListener) releasePerIP(ip string) {
	if ll.maxPerIP <= 0 {
		return
	}
	ll.perIPMu.Lock()
	defer ll.perIPMu.Unlock()
	if n := ll.perIP[ip] - 1; n <= 0 {
		delete(ll.perIP, ip)
	} else {
		ll.perIP[ip] = n
	}
}

// countingConn releases every slot it was admitted under — the global cap,
// its per-IP cap — exactly once, on Close. That includes a Close triggered
// indirectly by the *tls.Conn wrapping it in TLSImplicit mode (whose Close is
// a pure passthrough to this one), and the case where nothing about the
// connection was ever read: an idle peer that never sends a byte still
// occupies its slots until its own connection or the server closes it.
// Backend.NewSession and session.Logout cannot provide this signal, because
// neither fires for a peer that never gets as far as EHLO. released guards
// against double-decrementing on a double Close, which genuinely happens:
// both go-smtp's Server.Close and its handleConn's own deferred close call
// Close on every live connection.
type countingConn struct {
	net.Conn
	ll       *limitedListener
	ip       string
	deadline time.Time   // zero means no MaxConnectionLifetime cap
	released atomic.Bool // guards Close so a double Close only releases once
}

func (c *countingConn) Close() error {
	if c.released.CompareAndSwap(false, true) {
		if c.ll.max > 0 {
			if c.ll.current.Add(-1) < c.ll.max {
				c.ll.atCap.Store(false)
			}
		}
		c.ll.releasePerIP(c.ip)
	}
	return c.Conn.Close()
}

// SetReadDeadline, SetWriteDeadline, and SetDeadline all clamp the caller's
// requested deadline to c.deadline (MaxConnectionLifetime), when set.
//
// go-smtp refreshes both deadlines on every read and write to implement
// ReadTimeout/WriteTimeout (conn.go:1262-1303 in go-smtp v0.25.0) — calling
// SetWriteDeadline(time.Now().Add(WriteTimeout)) before every response and
// SetReadDeadline(time.Now().Add(ReadTimeout)) before every read. Those
// bound each *operation*, not the connection: without this clamp, a peer
// that always responds just inside those per-operation windows would have
// Accept's one-time SetDeadline silently overwritten and extended forever by
// go-smtp's own refresh, on literally the first read or write — defeating
// the lifetime cap almost immediately rather than after MaxConnectionLifetime
// elapses. The clamp intercepts every such refresh no matter which layer
// issues it, including through TLSImplicit's *tls.Conn (see limitedListener's
// doc comment for why that passthrough holds).
func (c *countingConn) SetReadDeadline(t time.Time) error {
	return c.Conn.SetReadDeadline(clampDeadline(t, c.deadline))
}

func (c *countingConn) SetWriteDeadline(t time.Time) error {
	return c.Conn.SetWriteDeadline(clampDeadline(t, c.deadline))
}

func (c *countingConn) SetDeadline(t time.Time) error {
	return c.Conn.SetDeadline(clampDeadline(t, c.deadline))
}

// clampDeadline caps requested at limit, treating a zero limit as "no cap"
// (requested passes through unchanged) and a zero requested — net.Conn's
// convention for "clear the deadline" — as "use the cap" rather than letting
// it through as unbounded.
func clampDeadline(requested, limit time.Time) time.Time {
	if limit.IsZero() {
		return requested
	}
	if requested.IsZero() || requested.After(limit) {
		return limit
	}
	return requested
}

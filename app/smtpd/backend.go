package smtpd

import (
	"context"
	"log/slog"
	"net"
	"net/netip"
	"sync/atomic"
	"time"

	"github.com/emersion/go-smtp"
	"github.com/mailvault/mailvault/domain/forward"
	"github.com/mailvault/mailvault/domain/verify"
)

// Deliverer is the slice of the forwarding use case that the SMTP layer
// needs.
//
// It is declared here, at the consumer, rather than exported from
// domain/forward so this package can be tested against a fake without a
// database or a relay. *forward.UseCase satisfies it structurally.
//
// Deliver takes every accepted route at once, not one at a time: forwarding
// a message to N recipients is a single outbound transaction with a
// deduplicated destination list, and it is forward.Deliver — not this
// package — that collapses the per-destination outcomes into the one error
// SMTP has room to report for a DATA command.
type Deliverer interface {
	Resolve(ctx context.Context, addr string) (forward.Route, error)
	Deliver(ctx context.Context, routes []forward.Route, raw []byte, env forward.Envelope) error
}

// Verifier is the slice of the anti-spam pipeline the SMTP layer needs.
//
// Declared here, at the consumer, mirroring Deliverer above: *verify.Verifier
// satisfies it structurally, with no adapter, so this package can be tested
// against a fake without touching DNS. A nil Verifier is a valid Backend
// field (see session.Data) — it disables verification entirely: a daemon
// that never wires one up accepts every message and tags it "accept".
type Verifier interface {
	Verify(ctx context.Context, in verify.Input) verify.Result
}

// Backend creates one session per SMTP connection.
//
// The rate limit and concurrency cap are not enforced here. go-smtp calls
// NewSession from handleGreet — only once the peer has sent EHLO/HELO — so a
// peer that opens a connection and never greets would be invisible to a
// check made here, and ReadTimeout bounds each read rather than the
// connection, so such a peer could hold a goroutine open indefinitely for
// free. Both controls live in limitedListener (server.go), applied at
// Accept, before go-smtp sees the connection at all.
type Backend struct {
	draining  atomic.Bool
	deliverer Deliverer
	verifier  Verifier
	// identity is this deployment's authserv-id (RFC 8601 §2.2), the token
	// AuthResultsHeader prepends first — the SMTP listener's own hostname,
	// the same value the server announces at greeting.
	identity  string
	log       *slog.Logger
	opTimeout time.Duration
	// deliverTimeout bounds the single Deliver call at DATA. See
	// Config.DeliverTimeout for why it is not opTimeout.
	deliverTimeout time.Duration
	// requireTLS mirrors Config.RequireTLS onto the backend every session
	// reads it from at Mail. See Config.RequireTLS for what it refuses and
	// why.
	requireTLS bool

	// maxMessageBytes mirrors Config.MaxMessageBytes, which go-smtp
	// enforces. A session reads it only to bound the buffer it sets aside
	// for a message whose size the sender declared.
	maxMessageBytes int64
	// maxHeaderBytes and maxHeaderFields mirror Config.MaxHeaderBytes and
	// Config.MaxHeaderFields.
	maxHeaderBytes  int64
	maxHeaderFields int
}

// NewSession is called by go-smtp once the client has greeted (EHLO/HELO).
func (b *Backend) NewSession(c *smtp.Conn) (smtp.Session, error) {
	ip := remoteIP(c)

	// go-smtp recreates the session after a successful STARTTLS upgrade
	// (conn.go's handleStartTLS logs out the old session, sets it to nil,
	// and clears helo, so the client's next command drives a fresh EHLO and
	// this method runs again) — that is what lets a connection that started
	// in plaintext be seen here as TLS-active once it has upgraded.
	_, tlsActive := c.TLSConnectionState()

	return &session{
		backend:    b,
		log:        b.log.With(slog.String("remote_ip", ip)),
		remoteIP:   ip,
		remoteAddr: rawRemoteIP(c),
		heloDomain: c.Hostname(),
		tlsActive:  tlsActive,
	}, nil
}

// rawRemoteIP extracts the peer's address unmasked, for verify.Input.RemoteIP.
//
// remoteIP/hostKey above mask an IPv6 peer to its /64 for rate-limit
// bucketing and logging, where treating a whole allocation as one source is
// the point. SPF and DNSBL both evaluate the exact sending IP against DNS
// records and blocklists keyed on the full address, so verification needs
// the address the masked helpers deliberately discard.
func rawRemoteIP(c *smtp.Conn) net.IP {
	if c == nil || c.Conn() == nil {
		return nil
	}
	host, _, err := net.SplitHostPort(c.Conn().RemoteAddr().String())
	if err != nil {
		return nil
	}
	return net.ParseIP(host)
}

// remoteIP extracts the peer's address for per-session logging, via the same
// bucketing as the accept-time rate limiter (hostKey/bucketKey) so a logged
// IPv6 address and its rate-limit bucket always agree.
func remoteIP(c *smtp.Conn) string {
	if c == nil || c.Conn() == nil {
		return ""
	}
	return hostKey(c.Conn().RemoteAddr())
}

// hostKey turns a peer address into the rate limiter's bucket key. It is
// shared between remoteIP (per-session logging, keyed off a *smtp.Conn) and
// limitedListener.Accept (the accept-time check, keyed off a raw net.Conn) so
// the bucketing logic — including the IPv6 /64 mask — exists in exactly one
// place.
func hostKey(addr net.Addr) string {
	if addr == nil {
		return ""
	}

	host, _, err := net.SplitHostPort(addr.String())
	if err != nil {
		return addr.String()
	}
	return bucketKey(host)
}

// bucketKey turns a bare host (no port) into the rate limiter's bucket key.
//
// IPv6 hosts are masked to their /64 prefix, IPv4 hosts are returned as-is,
// and anything that does not parse as an IP falls back to the raw string
// unchanged, exactly as before this existed.
func bucketKey(host string) string {
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return host
	}
	if ip.Is6() && !ip.Is4In6() {
		if prefix, err := ip.Prefix(64); err == nil {
			return prefix.Addr().String()
		}
	}
	return host
}

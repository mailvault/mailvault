package smtpd

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"strings"
	"time"

	"github.com/emersion/go-smtp"
	"github.com/mailvault/mailvault/domain/forward"
	"github.com/mailvault/mailvault/domain/verify"
	"github.com/mailvault/mailvault/internal/hookpayload"
	"github.com/mailvault/mailvault/internal/mailaddr"
)

// maxFailedRecipients caps how many rejected RCPT TO commands one session may
// issue. Past the cap we stop resolving entirely, which is what matters: it
// closes both the database amplification and the enumeration oracle, since
// every further answer is identical regardless of whether the mailbox exists.
// 20 matches Postfix's smtpd_hard_error_limit default.
const maxFailedRecipients = 20

// resolved pairs the address the client sent with what it resolved to. The
// original string is kept only for log lines.
type resolved struct {
	addr  string
	route forward.Route
}

// session handles one SMTP connection.
type session struct {
	backend  *Backend
	log      *slog.Logger
	remoteIP string
	// remoteAddr is the peer's address unmasked, for verify.Input.RemoteIP.
	// remoteIP above is bucketed (IPv6 masked to /64) for rate limiting and
	// logging; SPF and DNSBL need the exact address instead.
	remoteAddr net.IP
	// heloDomain is the argument the client gave to EHLO/HELO, captured once
	// at NewSession (go-smtp populates Conn.helo before calling it) and
	// carried through to verify.Input.HeloDomain.
	heloDomain string
	// tlsActive reports whether this connection had negotiated TLS at the
	// moment NewSession ran — STARTTLS already completed, or the implicit
	// wrapper active from the first byte. Captured once, like remoteAddr and
	// heloDomain above; Backend.requireTLS's check in Mail is what actually
	// reads it.
	tlsActive bool

	from string
	// declared is how large the sender said the message is (SIZE, RFC 1870),
	// or zero when it did not say. It only sizes the buffer the message is
	// read into: go-smtp has already refused a size over the limit, and the
	// limit is enforced again on what actually arrives.
	declared int64
	rcpts    []resolved
	// seenAddrIDs dedupes rcpts on forward.Route.AddressID, not on the
	// recipient string. On a catch-all domain many distinct, unregistered
	// local parts all resolve to the same AddressID, so string-based dedupe
	// would miss exactly the case that makes duplicate RCPT TOs weaponisable:
	// one connection, one rate-limit token, naming N distinct strings that all
	// land on the same alias and would otherwise multiply the outbound
	// destinations this one message is relayed to by N.
	seenAddrIDs map[string]struct{}

	// failedRcpts counts rejected RCPT TO commands. It is per connection, not
	// per transaction: Reset must not clear it, or a single RSET would let an
	// attacker restart the enumeration budget for free.
	failedRcpts int
}

// Mail records the return path. Nothing is validated here: the envelope sender
// is unauthenticated by definition, and the SPF check at DATA is what gives
// it meaning.
//
// The TLS check runs before anything in this method or the rest
// of the transaction touches the network or the database: MAIL FROM is the
// first command a transaction can be refused on, so it is the earliest point
// Config.RequireTLS can actually be enforced.
func (s *session) Mail(from string, opts *smtp.MailOptions) error {
	if s.backend.draining.Load() {
		return &smtp.SMTPError{
			Code: 421, EnhancedCode: smtp.EnhancedCode{4, 3, 2},
			Message: "Server shutting down, try again later",
		}
	}
	if s.backend.requireTLS && !s.tlsActive {
		// Debug, not Warn: an ordinary scanner or a misconfigured client
		// hitting a TLS-required listener is the expected shape of most
		// plaintext traffic here, not an anomaly worth an operator's
		// attention the way a Rcpt dictionary attack is (see Rcpt's Warn,
		// above). Never the sender address: it is attacker-controlled and
		// unauthenticated, exactly like the recipient rejectReason already
		// keeps out of Rcpt's own log line.
		s.log.Debug("mail from refused: tls required", slog.String("reason", "plaintext_refused"))
		return &smtp.SMTPError{
			Code:         530,
			EnhancedCode: smtp.EnhancedCode{5, 7, 0},
			Message:      "Must issue a STARTTLS command first",
		}
	}

	s.from = from
	s.declared = 0
	if opts != nil {
		s.declared = opts.Size
	}
	return nil
}

// Rcpt resolves the recipient and rejects it if it does not exist.
//
// This is the first anti-spam control and the strongest single filter
// available: a dictionary attack against the domain is refused here, before
// one byte of DATA crosses the wire.
func (s *session) Rcpt(to string, _ *smtp.RcptOptions) error {
	// Short-circuit before the lookup. go-smtp's MaxRecipients check only
	// counts recipients that were accepted, so without this a single
	// connection could otherwise issue an unbounded stream of RCPT TO
	// commands — each one a database round trip and an enumeration oracle.
	if s.failedRcpts >= maxFailedRecipients {
		return &smtp.SMTPError{
			Code:         421,
			EnhancedCode: smtp.EnhancedCode{4, 7, 0},
			Message:      "Too many invalid recipients",
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), s.backend.opTimeout)
	defer cancel()

	route, err := s.backend.deliverer.Resolve(ctx, to)
	if err != nil {
		s.failedRcpts++
		// Logs the recipient's DOMAIN but never its local part, and never the
		// error text. The local part is a real person's mailbox on an ordinary
		// misdirected message, and a string a stranger chose during a
		// dictionary attack — either way it has no business in the operator's
		// log aggregator. err.Error() is no safer: the sentinels are wrapped
		// with the offending address via %q, so logging the message leaks the
		// local part just as surely.
		//
		// The domain is the opposite: it is public in DNS, it identifies no
		// person, and on the common domain_not_found path it is not even a
		// domain this host serves. It is also the field that answers the
		// question an operator actually has — which domains is this traffic
		// aimed at — which the reason token alone cannot.
		//
		// The reason token already says whether the domain is one we serve:
		// domain_not_found means it is not, domain_not_verified and
		// recipient_not_found mean it is. A separate "hosted" field would only
		// restate that.
		s.log.Warn("recipient rejected",
			slog.String("reason", rejectReason(err)),
			slog.String("domain", rejectDomain(to)))
		return resolveError(err)
	}

	// Dedupe on the resolved AddressID, not the string the client sent. Two
	// RCPT TO commands that resolve to the same alias — whether it's the
	// same address typed twice or two distinct unmatched local parts falling
	// through to the same catch-all — must deliver once, not once per string.
	// Still reply 250: that's what MTAs expect for a repeated recipient, and
	// on a catch-all domain revealing "you already named this mailbox" would
	// itself be a small enumeration signal. This is not a failure, so
	// failedRcpts is not incremented.
	if s.seenAddrIDs == nil {
		s.seenAddrIDs = make(map[string]struct{})
	}
	if _, dup := s.seenAddrIDs[route.AddressID]; dup {
		return nil
	}
	s.seenAddrIDs[route.AddressID] = struct{}{}

	s.rcpts = append(s.rcpts, resolved{addr: to, route: route})
	return nil
}

// Data reads the message and forwards it to every accepted recipient.
//
// The reader is consumed in full before anything else happens, as go-smtp
// requires. The bytes are passed on unparsed: nothing about the message is
// inspected, and nothing derived from it is logged.
func (s *session) Data(r io.Reader) error {
	raw, err := readMessage(r, s.declared, s.backend.maxMessageBytes)
	if err != nil {
		s.log.Error("reading message failed", slog.String("error", err.Error()))
		// go-smtp signals size and reset failures with *smtp.SMTPError values
		// that already carry the correct permanent code and fixed, message-free
		// text (for example ErrDataTooLarge, 552). Collapsing those to 451
		// would make a sender retry an oversize message for the life of its
		// queue — exactly the bandwidth MaxMessageBytes exists to refuse.
		var smtpErr *smtp.SMTPError
		if errors.As(err, &smtpErr) {
			return smtpErr
		}
		return tempFail()
	}

	// The moment the message became ours: DATA is fully read and the
	// transaction is about to be decided. It is what the endpoint payload's
	// received_at reports, so it is taken here rather than at the POST —
	// several endpoints posted in sequence must all report the one time the
	// message arrived, not the times we got round to each of them.
	receivedAt := time.Now().UTC()

	if len(s.rcpts) == 0 {
		return &smtp.SMTPError{
			Code:         554,
			EnhancedCode: smtp.EnhancedCode{5, 5, 1},
			Message:      "No valid recipients",
		}
	}

	// From here on the message has one reading of where its header's lines
	// end, whoever reads it: the verifier just below, this server looking
	// for its own fields' names, and whatever program receives the message.
	// It has to come before verification. A header verified as it arrived
	// and straightened out afterwards could show its reader a From field
	// that the verdict above it was never reached on.
	raw = verify.NormalizeHeader(raw)

	// Before anything reads the header: see Config.MaxHeaderBytes and
	// Config.MaxHeaderFields for what reading a large one costs. Permanent,
	// like a message over its own limit, since the same header would be
	// refused on every retry.
	size, fields := verify.HeaderSize(raw)
	if limit := s.backend.maxHeaderBytes; limit > 0 && int64(size) > limit {
		s.log.Warn("message refused: header over the limit",
			slog.Int("header_bytes", size), slog.Int64("limit", limit))
		return headerTooLarge("Message header too large")
	}
	if limit := s.backend.maxHeaderFields; limit > 0 && fields > limit {
		s.log.Warn("message refused: header has too many fields",
			slog.Int("header_fields", fields), slog.Int("limit", limit))
		return headerTooLarge("Message header has too many fields")
	}

	// A nil Verifier (Backend.verifier) skips the block below entirely and
	// every message is forwarded tagged accept with no Authentication-Results
	// header at all — the property that makes wiring the pipeline in safe to
	// roll out gradually.
	action := verify.ActionAccept
	var header string
	// auth is the same verdict as header, in the structured form an endpoint
	// payload carries. A `raw` endpoint gets the header prepended and takes
	// from this only whether the message was quarantined; a `json` endpoint
	// has only this. Left at its zero value
	// when no verifier ran, which is the honest report of "nothing was
	// checked" — the same thing an absent header says.
	var auth hookpayload.Authentication

	if s.backend.verifier != nil {
		// Verification runs once per message, after the reader is fully
		// drained and before the single Deliver call below — never once per
		// recipient. A per-message verdict applied to every accepted
		// recipient is correct precisely because Rcpt already deduped
		// recipients by AddressID, and it keeps DNS work off the delivery
		// path: nothing here opens a transaction, touches the database, or
		// talks to the relay.
		ctx, cancel := context.WithTimeout(context.Background(), s.backend.opTimeout)
		in := verify.Input{
			RemoteIP:   s.remoteAddr,
			HeloDomain: s.heloDomain,
			MailFrom:   s.from,
			Raw:        raw,
		}
		result := s.backend.verifier.Verify(ctx, in)
		cancel()

		// verify.Verifier.Verify never returns an error — every DNS failure
		// or timeout it can encounter already resolves to ActionTempFail
		// inside result.Action (see verify.go's own doc comment) — so a
		// stuck or failed pipeline is handled by this same switch, not by a
		// separate error path. The invariant: a failed or timed-out
		// verification produces 451, never a silent accept.
		switch result.Action {
		case verify.ActionAccept, verify.ActionQuarantine:
			// Handled below, after the switch: a quarantined message is
			// still forwarded, only tagged differently —
			// forward.Deliver turns ActionQuarantine into an
			// X-MailVault-Action header the destination can filter on.
			// There is no quarantine folder here to hide it in: an agent
			// waiting on something like a signup confirmation must never
			// have it silently vanish. Treating ActionQuarantine as "drop
			// the message" here would be the single most consequential
			// mistake this switch could make.
		case verify.ActionReject:
			// Nothing is forwarded, and the reply is fixed text: naming
			// which check failed would tell a spammer precisely what to
			// fix.
			s.log.Warn("message rejected by verification",
				slog.Float64("score", result.Score))
			return messageRejected()
		case verify.ActionTempFail:
			s.log.Warn("message tempfailed by verification",
				slog.Float64("score", result.Score))
			return tempFail()
		default:
			// Every value verify.Verifier.Verify can actually produce is
			// handled above; this default exists for the value this switch
			// was never told about — a zero Action from some other Verifier
			// implementation, or a future Decide branch that forgets to set
			// one. Falling through to delivery here would forward a message
			// with no record of why. Every other unrecognised-value site in
			// this pipeline fails safe the same way rather than guessing:
			// authres.go's resultValue returns ResultTempError for a Status
			// it doesn't recognise, and spf.go's spfStatus refuses to guess
			// at an unrecognised SPF result either. An unrecognised action
			// gets the same 451 a failed or timed-out pipeline gets — never
			// a silent accept.
			s.log.Warn("message tempfailed: unrecognised verification action")
			return tempFail()
		}
		//
		// Our own header is NOT prepended here. It is handed to the
		// deliverer instead, so that forward.Deliver can put its own
		// Received: line above it: RFC 5321 §4.4 wants the newest trace
		// field on top, and Authentication-Results describes the very hop
		// that Received: line records.
		header = verify.AuthResultsHeader(s.backend.identity, in, result)
		auth = hookAuth(result)
		action = result.Action
	}

	// Verified or not, the message is about to have this server's own
	// fields put above it: a Received line always, and with a verifier its
	// Authentication-Results and the quarantine mark. What the message
	// itself says in those fields' names, or could add to them from its
	// first line, is taken out of the way first.
	//
	// Any pre-existing Authentication-Results field already claiming our
	// identity is renamed out of the way (RFC 8601 §5 — see
	// SanitizeAuthResults' own doc comment): otherwise a spammer-forged
	// header naming this deployment's identity would travel to the
	// destination right beside our genuine one, or in place of it when no
	// verifier ran, with no way for the reader to tell them apart.
	//
	// Both run after Verify and only rename those two fields, which no
	// check reads, so what was verified is otherwise what is passed on.
	raw = verify.SanitizeReserved(raw)
	raw = verify.SanitizeAuthResults(raw, s.backend.identity)

	routes := make([]forward.Route, len(s.rcpts))
	for i, r := range s.rcpts {
		routes[i] = r.route
	}

	// One Deliver call for the whole transaction, bounded by deliverTimeout
	// rather than opTimeout: this call opens an entire outbound SMTP
	// transaction, not a database round trip (see Config.DeliverTimeout).
	ctx, cancel := context.WithTimeout(context.Background(), s.backend.deliverTimeout)
	err = s.backend.deliverer.Deliver(ctx, routes, raw, forward.Envelope{
		HeloDomain: s.heloDomain,
		RemoteIP:   s.remoteAddr,
		// Passed through unchanged, including the empty string a
		// `MAIL FROM:<>` produces: forward.Deliver preserves a null
		// reverse-path on the outbound leg (RFC 5321 §4.5.5) and rewrites
		// anything else, and this is the only place it can learn which it has.
		MailFrom:          s.from,
		AuthResultsHeader: header,
		Action:            action,
		// Endpoint payloads only; the relay path ignores both. Without
		// these the documented "authentication" block ships permanently
		// empty to every json endpoint, and a receiver gating on
		// dmarc.result sees "" forever.
		Auth:       auth,
		ReceivedAt: receivedAt,
	})
	cancel()

	if err == nil {
		return nil
	}

	// Deliberately logs the route count and the error, never the recipient
	// addresses or anything derived from the message.
	s.log.Error("delivery failed",
		slog.Int("routes", len(routes)),
		slog.String("error", err.Error()),
	)

	// SMTP has one reply for the whole DATA command, so a message accepted
	// for several recipients cannot be half-accepted. forward.Deliver is
	// what collapses the per-destination outcomes into the single error
	// examined here, and it resolves a mixed batch to the permanent one:
	// retrying can only reproduce that failure while duplicating mail to
	// every destination that already succeeded. Failing the transaction can
	// duplicate mail on a sender retry; that is deliberate. A duplicate is
	// visible and recoverable, and a silently dropped message is neither.
	if isPermanent(err) {
		return permanentFail()
	}
	return tempFail()
}

// Reset discards the in-progress transaction. The connection, and therefore
// the rate-limit token already spent, survives.
func (s *session) Reset() {
	s.from = ""
	s.declared = 0
	s.rcpts = nil
	s.seenAddrIDs = nil
}

// Logout ends the session.
func (s *session) Logout() error {
	return nil
}

// hookAuth flattens a verify.Result onto the authentication block an
// endpoint payload carries (docs/webhooks.md, "What arrives").
//
// It is the structured twin of verify.AuthResultsHeader: the same verdict,
// for a reader that parses JSON instead of RFC 8601. The two deliberately
// stay in sync on what they report, and deliberately differ on what they
// omit — the header drops a StatusNone check entirely (there is no way to
// say "not checked" in it), while this block has a fixed shape, so a check
// that did not run reports its status verbatim ("none") rather than an
// empty string a receiver would have to guess at.
//
// DNSBL and rspamd are not represented, for the same reason the header does
// not carry them: this block reports sender authentication, and neither is
// that. Result.Action is what the pipeline concluded from all of them.
func hookAuth(res verify.Result) hookpayload.Authentication {
	return hookpayload.Authentication{
		Action: string(res.Action),
		SPF: hookpayload.SPF{
			Result: string(res.SPF.Status),
			Domain: res.SPF.Domain,
		},
		DKIM: hookpayload.DKIM{
			Result: string(res.DKIM.Status),
			// Selector stays empty: go-msgauth/dkim exposes "d=" and not
			// "s=", so verify.DKIMSignature has no selector to report (see
			// authres.go, which leaves the header's own s= out for the
			// identical reason). Inventing one would be worse than omitting
			// it — a receiver that checks the selector would be checking a
			// value we made up.
			Domain: dkimDomain(res.DKIM),
		},
		DMARC: hookpayload.DMARC{
			Result: string(res.DMARC.Status),
			Policy: res.DMARC.Policy,
			// One boolean for two: DMARC passes on EITHER aligned
			// identifier (RFC 7489 §4.2), so "aligned" is that disjunction,
			// not a claim about a particular identifier.
			Aligned: res.DMARC.SPFAligned || res.DMARC.DKIMAligned,
		},
	}
}

// dkimDomain picks the signing domain to report for a message that may carry
// several signatures: the first one that verified, falling back to the first
// signature present.
//
// A passing signature is what a receiver acts on — it is the identifier
// DMARC aligns against — so reporting a failed d= beside "result": "pass"
// would name the wrong domain in exactly the case the field matters. Empty
// when no signature was found at all, matching the header's own behaviour
// on DKIM's structural-failure path.
func dkimDomain(res verify.DKIMResult) string {
	for _, sig := range res.Signatures {
		if sig.Status == verify.StatusPass {
			return sig.Domain
		}
	}
	if len(res.Signatures) > 0 {
		return res.Signatures[0].Domain
	}
	return ""
}

// rejectDomain returns the recipient's domain for the rejection log, and only
// the domain.
//
// It finds the last '@' and normalises just the right-hand side rather than
// calling mailaddr.Split, for two reasons. Split also normalises the local
// part and fails when that half is malformed — which is exactly the
// dictionary-attack case where the domain is still the thing worth counting.
// And never binding the local part to a variable means there is nothing there
// to leak into a log line by a later accident.
//
// An address with no usable domain yields "", so a garbage RCPT TO records an
// empty domain rather than falling back to logging the whole string.
func rejectDomain(addr string) string {
	addr = strings.TrimSpace(addr)

	// RFC 5321 permits '@' inside a quoted local part, so the separator is the
	// LAST one — matching mailaddr.Split.
	at := strings.LastIndex(addr, "@")
	if at <= 0 || at == len(addr)-1 {
		return ""
	}

	domain, err := mailaddr.NormalizeDomain(addr[at+1:])
	if err != nil {
		return ""
	}
	return domain
}

// rejectReason turns a recipient-resolution failure into a fixed token for
// the log line, derived from the sentinel and never from the error's text.
//
// It mirrors resolveError's ladder deliberately: the two answer the same
// question for two different audiences — the sender gets a reply code, the
// operator gets this — and keeping them in the same order makes a new
// sentinel that one handles and the other does not visible at a glance.
func rejectReason(err error) string {
	switch {
	case errors.Is(err, forward.ErrRecipientNotFound):
		return "recipient_not_found"
	case errors.Is(err, forward.ErrDomainNotFound):
		return "domain_not_found"
	case errors.Is(err, forward.ErrDomainNotVerified):
		return "domain_not_verified"
	case errors.Is(err, forward.ErrDomainContested):
		return "domain_contested"
	case errors.Is(err, forward.ErrInvalidAddress):
		return "invalid_address"
	case errors.Is(err, forward.ErrNoLiveSink):
		// The one token whose reply is the default's. The sender is told
		// the same thing, "try again later", but the operator is not: this
		// is an address its owner has to put right, and "internal" would
		// send whoever reads the log to the database.
		return "no_live_sink"
	default:
		// Matches resolveError's default: an unrecognised failure is a fault
		// on our side, most often the database.
		return "internal"
	}
}

// resolveError maps a recipient-resolution failure onto an SMTP reply.
//
// Each rejection reason gets its own enhanced code so an operator reading a
// bounce can tell "you mistyped the mailbox" from "this domain is not set up
// here" from "the owner has not finished verifying it".
func resolveError(err error) error {
	switch {
	case errors.Is(err, forward.ErrRecipientNotFound):
		return &smtp.SMTPError{
			Code:         550,
			EnhancedCode: smtp.EnhancedCode{5, 1, 1},
			Message:      "No such recipient",
		}
	case errors.Is(err, forward.ErrDomainNotFound):
		return &smtp.SMTPError{
			Code:         550,
			EnhancedCode: smtp.EnhancedCode{5, 1, 2},
			Message:      "Domain not configured here",
		}
	case errors.Is(err, forward.ErrDomainNotVerified):
		return &smtp.SMTPError{
			Code:         550,
			EnhancedCode: smtp.EnhancedCode{5, 7, 1},
			Message:      "Domain not verified",
		}
	case errors.Is(err, forward.ErrDomainContested):
		// Temporary on purpose. Who holds the domain is being settled, and
		// until it is its mail goes to nobody: neither the account whose
		// record is gone nor the one that holds nothing yet. A sender keeps
		// a message for days, which is longer than a contest lasts.
		return &smtp.SMTPError{
			Code:         451,
			EnhancedCode: smtp.EnhancedCode{4, 7, 1},
			Message:      "Domain ownership is being confirmed, try again later",
		}
	case errors.Is(err, forward.ErrInvalidAddress):
		return &smtp.SMTPError{
			Code:         550,
			EnhancedCode: smtp.EnhancedCode{5, 1, 3},
			Message:      "Invalid recipient address",
		}
	case errors.Is(err, forward.ErrNoLiveSink):
		// Temporary, and worded as a fault here is: what the address lacks
		// is not the sender's business. Named so that this ladder and
		// rejectReason's keep the same rungs.
		return tempFail()
	default:
		// An unrecognised failure is a fault on our side — most often the
		// database. Say "try again" rather than telling a legitimate sender
		// their mailbox does not exist.
		return tempFail()
	}
}

// isPermanent reports whether a forwarding error can never succeed on retry.
//
// Three cases qualify. A relay that refused a destination with a 5xx will
// refuse it identically forever, so the sender should bounce now instead of
// retrying for days. A message that tripped the loop guard has already been
// round the loop MaxReceived times and will do so again on every retry. An
// endpoint post that failed permanently — a 410 Gone, an unbuildable
// payload, or endpoints configured with no poster wired — will fail the
// same way again. Everything else — an unreachable relay, a 4xx, a database
// fault, a timeout — is assumed transient, which is the safe default: a
// wrong "retry" costs a delay, a wrong "bounce" loses the message.
//
// This matches only domain/forward's own sentinels, never a relay reply code
// directly: this package sits above domain/forward, and pinning to the
// transport's taxonomy here would mean a change to how forward.Deliver
// classifies outcomes could silently stop matching, turning every permanent
// refusal into a 451 retried forever instead of a bounce.
func isPermanent(err error) bool {
	return errors.Is(err, forward.ErrRelayPermanent) || errors.Is(err, forward.ErrTooManyHops) ||
		errors.Is(err, forward.ErrPostPermanent)
}

// tempFail and permanentFail build the two DATA-stage replies.
//
// Both use fixed text. The underlying error is logged, never echoed: a reply
// that quoted a relay's or a database's error could carry a fragment of the
// message and turn SMTP into a plaintext oracle over mail this server is
// only meant to pass through.
func tempFail() error {
	return &smtp.SMTPError{
		Code:         451,
		EnhancedCode: smtp.EnhancedCode{4, 3, 0},
		Message:      "Temporary failure, try again later",
	}
}

func permanentFail() error {
	return &smtp.SMTPError{
		Code:         554,
		EnhancedCode: smtp.EnhancedCode{5, 4, 4},
		Message:      "Forwarding failed permanently",
	}
}

// messageRejected is the fixed 550 reply for a message the anti-spam
// pipeline decided to refuse outright (verify.ActionReject).
//
// Fixed text, exactly like tempFail/permanentFail above: a reply naming
// which check failed — SPF, DKIM, DMARC policy, a specific blocklist — would
// tell a spammer precisely what to fix and turn SMTP into a tuning oracle
// for the pipeline that is supposed to stop them. Enhanced code 5.7.1
// ("delivery not authorized, message refused", RFC 3463) is the standard
// code for exactly this: a policy-based refusal, not a mailbox problem.
func messageRejected() error {
	return &smtp.SMTPError{
		Code:         550,
		EnhancedCode: smtp.EnhancedCode{5, 7, 1},
		Message:      "Message rejected",
	}
}

// headerTooLarge is the reply to a message whose header is over
// Config.MaxHeaderBytes or Config.MaxHeaderFields. It is the code and
// enhanced code of a message over MaxMessageBytes (5.3.4, "message too big
// for system", RFC 3463), with a text that says which limit it was.
func headerTooLarge(text string) error {
	return &smtp.SMTPError{
		Code:         552,
		EnhancedCode: smtp.EnhancedCode{5, 3, 4},
		Message:      text,
	}
}

// unlimitedPrealloc is the most room readMessage sets aside on a sender's
// word when the server has no message size limit to hold it to.
const unlimitedPrealloc = 32 << 20

// readMessage reads the whole of the message from r.
//
// A sender that declared the size has room for all of it set aside at once.
// Reading into a buffer that grows as it fills allocates more than twice the
// message on the way, and every buffer it outgrew is garbage the process
// still holds while the message is delivered; a message of the largest size
// is where that matters, and the senders of large mail declare it.
//
// The declaration is a hint and nothing more. A message longer than declared
// is read to its end all the same, r is what refuses one over the limit, and
// a sender that declares a large size and sends nothing holds no more than
// one that sends it: at most limit for each connection, which is what
// Config.MaxConcurrentConnections is sized against.
func readMessage(r io.Reader, declared, limit int64) ([]byte, error) {
	if declared <= 0 {
		return io.ReadAll(r)
	}
	if limit <= 0 {
		limit = unlimitedPrealloc
	}
	// bytes.MinRead more, because ReadFrom wants that much free before each
	// read, the one that finds the end included.
	buf := bytes.NewBuffer(make([]byte, 0, int(min(declared, limit))+bytes.MinRead))
	_, err := buf.ReadFrom(r)
	return buf.Bytes(), err
}

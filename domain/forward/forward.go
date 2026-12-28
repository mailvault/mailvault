// Package forward holds the business logic for forwarding-only mail: resolving
// an RCPT TO to the destinations it should relay to, prepending the trace
// headers a compliant relay must add, guarding against mail loops, and
// collapsing a batch of per-destination relay outcomes into one SMTP-shaped
// error.
//
// The package knows nothing about SMTP and nothing about SQL. The protocol
// layer (app/smtpd) translates these errors into reply codes; the gateway
// layer (gateways/repository/pg) implements Repository, and the outbound
// transport implements Relay. That is the point of the split: a data
// provider or a transport can be swapped without touching this package.
package forward

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"time"

	"github.com/mailvault/mailvault/domain/verify"
	"github.com/mailvault/mailvault/internal/hookpayload"
	"github.com/mailvault/mailvault/internal/mailaddr"
)

// DefaultMaxReceived is the loop-guard threshold used when Config.MaxReceived
// is unset.
const DefaultMaxReceived = 25

// Route is one resolved delivery destination for a recipient address.
type Route struct {
	AddressID string
	// Recipient is the normalised RCPT TO, "local@domain"; used only for the
	// Received: "for" clause.
	Recipient    string
	Destinations []string // normalised; may be empty when another sink is set
	Endpoints    []Endpoint
	Inbox        *Inbox // nil = this address has no inbox
	ViaCatchAll  bool
}

// hasNoSink reports whether the route has nowhere to deliver to: every sink
// the address has is unverified (the resolve SQL only returns endpoints in
// state 'verified') or has been deleted out from under it.
func (r Route) hasNoSink() bool {
	return len(r.Destinations) == 0 && len(r.Endpoints) == 0 && r.Inbox == nil
}

// Inbox is the hot-path view of an inbox. Its JSON tags are the wire contract of
// the resolve response, as Endpoint's are.
type Inbox struct {
	ID           string `json:"id"`
	AgeRecipient string `json:"age_recipient"`
}

// Endpoint is one HTTP delivery target attached to a recipient address. It
// is deliberately a different, smaller type than endpoint.Endpoint: this
// package is on the SMTP hot path and needs only what a POST needs, and
// duplicating these fields keeps domain/forward from depending on
// domain/endpoint. The same reasoning is why gateways/resolver/api
// duplicates the resolve wire contract rather than importing it.
// The JSON tags are the wire contract for BOTH the resolve response
// (app/api/handlers_internal.go) and the json_agg the resolve SQL builds
// (gateways/repository/pg/forward.go). They live on the type so those two
// cannot drift apart.
type Endpoint struct {
	Version      int64  `json:"version,omitempty"`
	ID           string `json:"id"`
	URL          string `json:"url"`
	AgeRecipient string `json:"age_recipient"` // "" exactly when Encrypt is false
	Format       string `json:"format"`        // "raw" or "json"
	Encrypt      bool   `json:"encrypt"`
}

// PostTarget is one (recipient, endpoint) pair to deliver to. A message for
// two recipients that share an endpoint produces two targets: they carry
// different recipients and therefore different idempotency keys, and the
// receiver needs both.
type PostTarget struct {
	Endpoint    Endpoint
	Recipient   string
	AddressID   string
	ViaCatchAll bool
}

// PostOutcome is one target's result.
type PostOutcome struct {
	EndpointID string
	Err        error // nil, or *PostError
}

// DepositTarget is one (recipient, inbox) pair to store for. As with
// PostTarget, two recipients that share an inbox are two targets.
type DepositTarget struct {
	Inbox       Inbox
	Recipient   string
	AddressID   string
	ViaCatchAll bool
}

// DepositOutcome is one target's result.
type DepositOutcome struct {
	InboxID string
	Err     error // nil, or *PostError
}

// PostError is an endpoint's reply, carried through PostOutcome.Err, or an
// inbox deposit's failure, carried through DepositOutcome.Err.
type PostError struct {
	// Status is the HTTP status, or 0 for a transport failure.
	Status int
	// Permanent decides whether the SMTP transaction answers 5xx or 451.
	// Only two things are permanent: a 410 Gone, and a payload this server
	// cannot build, encrypt, size or address. Everything else defers, so a
	// receiver's bug or a full inbox delays mail rather than bouncing it.
	Permanent bool
	// Reason is short and operator-facing. It is NEVER a response body,
	// which is written by whoever controls the endpoint.
	Reason string
}

func (e *PostError) Error() string {
	if e.Status == 0 {
		return "endpoint post failed: " + e.Reason
	}
	return fmt.Sprintf("endpoint post failed with %d: %s", e.Status, e.Reason)
}

// PostEnvelope is what a payload builder needs about the transaction. It is
// separate from Envelope because Envelope carries relay-specific fields
// (the bounce rewrite, the quarantine marker) that mean nothing to an HTTP
// endpoint or an inbox.
type PostEnvelope struct {
	MailFrom          string
	HeloDomain        string
	RemoteIP          string
	AuthResultsHeader string
	Auth              hookpayload.Authentication
	ReceivedAt        time.Time
}

// Poster is the outbound HTTP transport this use case needs. A nil Poster
// means no endpoint delivery is configured; Deliver refuses to silently drop
// endpoint deliveries in that case (see ErrPostPermanent).
type Poster interface {
	Post(ctx context.Context, targets []PostTarget, raw []byte, env PostEnvelope) ([]PostOutcome, error)
}

// Depositor is the inbox storage this use case needs. It returns one outcome
// per target, and a nil DepositOutcome.Err means the encrypted message is
// stored: it is what lets the sender be told 250. A nil Depositor means this
// process cannot store inbox mail; Deliver refuses to silently drop deposits
// in that case (see ErrPostPermanent).
type Depositor interface {
	Deposit(ctx context.Context, targets []DepositTarget, raw []byte, env PostEnvelope) ([]DepositOutcome, error)
}

// Repository is the persistence this use case needs to turn a recipient
// address into its delivery destinations.
type Repository interface {
	// ResolveRecipient looks up an already-normalised domain and local part.
	// It returns ErrDomainNotFound, ErrDomainNotVerified, or
	// ErrRecipientNotFound to distinguish the three rejection reasons.
	ResolveRecipient(ctx context.Context, domain, localPart string) (Route, error)
}

// Outcome is one destination's result from a Relay.Send call.
type Outcome struct {
	Destination string
	Err         error // nil, or *RelayError
}

// RelayError is a relay's per-destination reply, carried through Outcome.Err.
type RelayError struct {
	Code      int
	Permanent bool
	Msg       string
}

func (e *RelayError) Error() string {
	return fmt.Sprintf("relay replied %d: %s", e.Code, e.Msg)
}

// Relay is the outbound transport this use case needs.
//
// The message sent is header and then raw: the fields this server puts above
// a message, as whole lines, and the message as it arrived. They are handed
// over apart so that nothing has to join them: joined, they are a second
// copy of the message, held for as long as the relay takes to answer.
type Relay interface {
	Send(ctx context.Context, from string, to []string, header string, raw []byte) ([]Outcome, error)
}

// Config is the forwarding use case's static configuration.
type Config struct {
	// BounceAddress is the envelope sender put on relayed mail, replacing the
	// original reverse-path (except a null one; see Deliver). Resolve refuses
	// it as a recipient unconditionally, so it can never be a mailbox this
	// server delivers to — see Resolve for why that matters.
	BounceAddress string
	Hostname      string
	MaxReceived   int // 0 means DefaultMaxReceived
}

// Envelope is everything about the inbound SMTP transaction that the
// Received: header and quarantine marker need, independent of the message
// bytes themselves.
type Envelope struct {
	HeloDomain string
	RemoteIP   net.IP
	// MailFrom is the inbound RFC5321.MailFrom exactly as the peer gave it,
	// with "" meaning the null reverse-path (`MAIL FROM:<>`). Deliver needs
	// the distinction, not the value: a null reverse-path is preserved on the
	// outbound leg, anything else is replaced by Config.BounceAddress. It is
	// never logged and never written into the message.
	MailFrom          string
	AuthResultsHeader string // "" when no verifier ran; otherwise ends in CRLF
	Action            verify.Action
	// Auth and ReceivedAt are carried for endpoint and inbox payloads only;
	// the relay path ignores both.
	Auth       hookpayload.Authentication
	ReceivedAt time.Time
}

// UseCase is the forwarding entry point.
type UseCase struct {
	repo      Repository
	relay     Relay
	poster    Poster
	depositor Depositor
	cfg       Config
	log       *slog.Logger
	now       func() time.Time // injectable for tests
	// bounce is Config.BounceAddress normalised the same way Resolve
	// normalises a RCPT TO, so the two can be compared as strings. Empty when
	// no bounce address is configured or it does not normalise — in which
	// case no address is blocked, since blocking "" would refuse everything.
	bounce string
}

// New builds the use case. A nil poster is legal and means no endpoint
// delivery is configured, and a nil depositor that no inbox can be stored to;
// see Poster, Depositor and ErrPostPermanent.
func New(repo Repository, relay Relay, poster Poster, depositor Depositor, cfg Config, log *slog.Logger) *UseCase {
	if cfg.MaxReceived <= 0 {
		cfg.MaxReceived = DefaultMaxReceived
	}
	// Normalised once here rather than on every RCPT TO: it is static
	// configuration, and Resolve is on the per-recipient path.
	bounce, err := mailaddr.Normalize(cfg.BounceAddress)
	if err != nil {
		bounce = ""
	}
	return &UseCase{repo: repo, relay: relay, poster: poster, depositor: depositor, cfg: cfg, log: log, now: time.Now, bounce: bounce}
}

// Resolve turns an SMTP recipient string into a resolved Route.
//
// Callers should invoke this at RCPT TO rather than at DATA: rejecting an
// unknown recipient before any message body is transferred is the first
// anti-spam control, and it is what stops a dictionary attack from costing
// bandwidth.
func (uc *UseCase) Resolve(ctx context.Context, addr string) (Route, error) {
	domain, localPart, err := mailaddr.Split(addr)
	if err != nil {
		return Route{}, fmt.Errorf("%w: %v", ErrInvalidAddress, err)
	}

	// The bounce mailbox is never deliverable, whatever the database says,
	// and this runs before the lookup so no configuration can make it
	// deliverable by accident. Nothing stops an operator hosting the domain
	// their Config.BounceAddress lives on; with a catch-all there, a bounce
	// arriving for a forwarded message would be accepted, forwarded onward,
	// and leave again with the bounce address as its sender — feeding itself.
	// The Received: loop guard only stops that after MaxReceived round trips,
	// each one a real outbound delivery. ErrRecipientNotFound, not a distinct
	// sentinel: which mailbox does not exist here is not a sender's business.
	if uc.bounce != "" && localPart+"@"+domain == uc.bounce {
		return Route{}, ErrRecipientNotFound
	}

	r, err := uc.repo.ResolveRecipient(ctx, domain, localPart)
	if err != nil {
		return Route{}, err
	}
	// Deferred here, at RCPT TO, so that only this recipient is retried:
	// once accepted, Deliver can only defer the whole transaction.
	if r.hasNoSink() {
		uc.log.Warn("recipient has no live sink", slog.String("address_id", r.AddressID))
		return Route{}, ErrNoLiveSink
	}
	r.Recipient = localPart + "@" + domain
	return r, nil
}

// Deliver stores raw in every inbox and posts it to every endpoint named by
// routes, then prepends trace headers and relays it to every destination,
// deduplicated and in one relay transaction.
//
// raw is the complete RFC822 message as received. It is never mutated: the
// relayed message is built in a fresh slice, prefix followed by the original
// bytes.
func (uc *UseCase) Deliver(ctx context.Context, routes []Route, raw []byte, env Envelope) error {
	if countReceived(raw) > uc.cfg.MaxReceived {
		return ErrTooManyHops
	}

	// Every recipient needs a sink of its own. Resolve already defers a
	// recipient without one at RCPT TO; this is the backstop, so that a 250
	// never rests on the caller having obtained its routes from Resolve.
	// Answering 250 for such a route would drop its copy — no relay, no POST,
	// no deposit, no bounce, no retry — which is exactly the silent loss the
	// SMTP layer never trades a duplicate for.
	//
	// It sees routes as they were resolved. A sink deleted between RCPT and
	// DATA is still named by its route, and is the transport's to handle.
	//
	// The check is per recipient because one recipient's sink must not stand
	// in for another's, and it runs before anything is delivered so that the
	// sender's retry of the whole transaction duplicates nothing.
	//
	// Temporary, not permanent, and deliberately so: a permanent failure
	// bounces immediately, which is wrong while the operator is still
	// bringing the endpoint up (pending is a normal, retryable state).
	// Temporary defers, the sender retries, and the retry succeeds the moment
	// verification completes; a sender that eventually gives up bounces
	// visibly.
	if ids := sinklessAddressIDs(routes); len(ids) > 0 || len(routes) == 0 {
		uc.log.Warn("message has no live sink",
			slog.String("address_ids", strings.Join(ids, ",")),
			slog.Int("bytes", len(raw)),
		)
		return ErrPostTemporary
	}

	// Inboxes and endpoints are served before the relay runs, and raw is what
	// they get — not the prefixed copy below.
	//
	// Order is deliberate. A relay failure after a successful deposit or post
	// repeats both on the sender's retry, and those carry an idempotency key
	// that the inbox and a receiver can dedupe on. The reverse order would
	// duplicate mailbox deliveries instead, which nothing can dedupe.
	//
	// Both always run, whatever the first one reports: they are one stage and
	// their outcomes collapse together.
	postEnv := uc.postEnvelope(env)
	depositErr := uc.deposit(ctx, routes, raw, postEnv)
	postErr := uc.post(ctx, routes, raw, postEnv)
	if err := collapseStage(depositErr, postErr); err != nil {
		return err
	}

	seen := make(map[string]bool)
	dests := make([]string, 0, len(routes))
	addressIDs := make([]string, 0, len(routes))
	for _, r := range routes {
		addressIDs = append(addressIDs, r.AddressID)
		for _, d := range r.Destinations {
			if seen[d] {
				continue
			}
			seen[d] = true
			dests = append(dests, d)
		}
	}

	if len(dests) == 0 {
		// No route has a destination. There is nothing to relay, and
		// opening a transaction with no recipients would be an error at the
		// relay rather than a no-op here.
		uc.log.Info("message delivered without a relay",
			slog.String("address_ids", strings.Join(addressIDs, ",")),
			slog.Int("bytes", len(raw)),
			slog.String("action", string(env.Action)),
		)
		return nil
	}

	// What the relay is sent above the message: the trace headers. The
	// message itself goes as it is, not as a copy with these in front.
	var prefix strings.Builder
	prefix.WriteString(receivedHeader(uc.cfg.Hostname, env, routes, uc.now()))
	if env.AuthResultsHeader != "" {
		prefix.WriteString(env.AuthResultsHeader)
	}
	if env.Action == verify.ActionQuarantine {
		prefix.WriteString(hookpayload.QuarantineHeader)
	}
	header := prefix.String()

	// RFC 5321 §4.5.5: a null reverse-path marks a message that must never
	// itself generate a bounce — a delivery-status notification, most often.
	// Rewriting it to a real sender (which is right for ordinary mail)
	// would invite the destination to bounce the bounce, which
	// is the loop the null sender exists to prevent. So the rewrite applies
	// to everything except this.
	from := uc.cfg.BounceAddress
	if env.MailFrom == "" {
		from = ""
	}

	outcomes, err := uc.relay.Send(ctx, from, dests, header, raw)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrRelayTemporary, err)
	}

	var failed batch
	for i, o := range outcomes {
		if o.Err == nil {
			continue
		}
		// Deliberately logs no destination address — only its position in
		// this transaction and the relay's own status code.
		var relayErr *RelayError
		if errors.As(o.Err, &relayErr) {
			uc.log.Warn("relay outcome failed",
				slog.Int("destination_index", i),
				slog.Int("code", relayErr.Code))
			failed.add(relayErr.Permanent)
			continue
		}
		uc.log.Warn("relay outcome failed", slog.Int("destination_index", i))
		failed.add(false)
	}
	if err := failed.result(ErrRelayPermanent, ErrRelayTemporary); err != nil {
		return err
	}

	// Deliberately logs no sender, no subject, no body, and no recipient
	// address — only routing identity and sizes.
	uc.log.Info("message forwarded",
		slog.String("address_ids", strings.Join(addressIDs, ",")),
		slog.Int("destinations", len(dests)),
		slog.Int("bytes", len(header)+len(raw)),
		slog.String("action", string(env.Action)),
	)
	return nil
}

// sinklessAddressIDs names the routes that have nowhere to deliver to.
func sinklessAddressIDs(routes []Route) []string {
	var ids []string
	for _, r := range routes {
		if r.hasNoSink() {
			ids = append(ids, r.AddressID)
		}
	}
	return ids
}

// postEnvelope is the view of env both the deposit and the post get. It is
// built once per message so the two carry the same ReceivedAt.
func (uc *UseCase) postEnvelope(env Envelope) PostEnvelope {
	receivedAt := env.ReceivedAt
	if receivedAt.IsZero() {
		receivedAt = uc.now()
	}
	return PostEnvelope{
		MailFrom:          env.MailFrom,
		HeloDomain:        env.HeloDomain,
		RemoteIP:          ipString(env.RemoteIP),
		AuthResultsHeader: env.AuthResultsHeader,
		Auth:              env.Auth,
		ReceivedAt:        receivedAt,
	}
}

// collapseStage merges the deposit's and the post's results into one: a
// permanent failure of either wins, otherwise any failure does.
func collapseStage(depositErr, postErr error) error {
	if depositErr == nil || errors.Is(postErr, ErrPostPermanent) {
		return postErr
	}
	return depositErr
}

// deposit stores raw in the inbox of every route that has one, and collapses
// the outcomes exactly as post does. No inbox at all is a successful no-op.
func (uc *UseCase) deposit(ctx context.Context, routes []Route, raw []byte, env PostEnvelope) error {
	var targets []DepositTarget
	for _, r := range routes {
		if r.Inbox == nil {
			continue
		}
		targets = append(targets, DepositTarget{
			Inbox:       *r.Inbox,
			Recipient:   r.Recipient,
			AddressID:   r.AddressID,
			ViaCatchAll: r.ViaCatchAll,
		})
	}
	if len(targets) == 0 {
		return nil
	}
	if uc.depositor == nil {
		// As with a nil poster: failing is the only honest answer, because
		// forwarding anyway would leave the inbox's owner believing the
		// message was stored when it never was.
		uc.log.Error("inboxes configured but no depositor is wired",
			slog.Int("targets", len(targets)))
		return ErrPostPermanent
	}

	outcomes, err := uc.depositor.Deposit(ctx, targets, raw, env)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrPostTemporary, err)
	}
	// A target without an outcome may not have been stored, and a nil error
	// here is what lets the sender be told 250.
	if len(outcomes) != len(targets) {
		uc.log.Error("depositor did not report one outcome per target",
			slog.Int("targets", len(targets)),
			slog.Int("outcomes", len(outcomes)))
		return ErrPostTemporary
	}

	var failed batch
	for _, o := range outcomes {
		if o.Err == nil {
			continue
		}
		// Logs the inbox id and whether the sender will retry, never the
		// recipient.
		_, permanent := postFailure(o.Err)
		uc.log.Warn("inbox outcome failed",
			slog.String("inbox_id", o.InboxID),
			slog.Bool("permanent", permanent))
		failed.add(permanent)
	}
	return failed.result(ErrPostPermanent, ErrPostTemporary)
}

// post delivers raw to every endpoint attached to every route, and collapses
// the outcomes the same way the relay's are collapsed: a mixed batch
// resolves to the permanent error, because retrying can only reproduce that
// failure while duplicating deliveries that already succeeded.
//
// No endpoint at all is a successful no-op: Deliver has already checked that
// every route has some sink.
func (uc *UseCase) post(ctx context.Context, routes []Route, raw []byte, env PostEnvelope) error {
	var targets []PostTarget
	for _, r := range routes {
		for _, e := range r.Endpoints {
			targets = append(targets, PostTarget{
				Endpoint:    e,
				Recipient:   r.Recipient,
				AddressID:   r.AddressID,
				ViaCatchAll: r.ViaCatchAll,
			})
		}
	}
	if len(targets) == 0 {
		return nil
	}
	if uc.poster == nil {
		// Endpoints exist in the database but this process cannot deliver to
		// them. Failing is the only honest answer: forwarding anyway would
		// leave the customer believing a webhook fired when it never did.
		uc.log.Error("endpoints configured but no poster is wired",
			slog.Int("targets", len(targets)))
		return ErrPostPermanent
	}

	outcomes, err := uc.poster.Post(ctx, targets, raw, env)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrPostTemporary, err)
	}
	// As with a deposit, a target without an outcome may not have been served.
	if len(outcomes) != len(targets) {
		uc.log.Error("poster did not report one outcome per target",
			slog.Int("targets", len(targets)),
			slog.Int("outcomes", len(outcomes)))
		return ErrPostTemporary
	}

	var failed batch
	for _, o := range outcomes {
		if o.Err == nil {
			continue
		}
		// Logs the endpoint id and, when the endpoint answered, its status:
		// never the URL or the recipient.
		pe, permanent := postFailure(o.Err)
		attrs := []any{slog.String("endpoint_id", o.EndpointID)}
		if pe != nil {
			attrs = append(attrs, slog.Int("status", pe.Status))
		}
		uc.log.Warn("endpoint outcome failed", attrs...)
		failed.add(permanent)
	}
	return failed.result(ErrPostPermanent, ErrPostTemporary)
}

// postFailure reads one failed outcome of a deposit or a post: the
// *PostError it carries, if it carries one, and whether it is permanent. An
// error that does not say is not permanent: the transport may simply not
// have reached the target, and the sender's retry is how that is found out.
func postFailure(err error) (pe *PostError, permanent bool) {
	if errors.As(err, &pe) {
		return pe, pe.Permanent
	}
	return nil, false
}

// batch is what the failed outcomes of one transport's targets add up to.
type batch struct{ permanent, temporary bool }

// add records one failed outcome.
func (b *batch) add(permanent bool) {
	if permanent {
		b.permanent = true
	} else {
		b.temporary = true
	}
}

// result is the one answer a batch collapses to. A mixed batch resolves to
// the permanent error, because retrying can only reproduce that failure
// while duplicating deliveries that already succeeded; otherwise any failure
// is the temporary one, and no failure is nil.
func (b batch) result(permanent, temporary error) error {
	switch {
	case b.permanent:
		return permanent
	case b.temporary:
		return temporary
	}
	return nil
}

// ipString renders an envelope IP for a payload, "" when unset.
func ipString(ip net.IP) string {
	if ip == nil {
		return ""
	}
	return ip.String()
}

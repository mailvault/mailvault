// Package http implements forward.Poster and endpoint.Challenger: it builds
// a payload, encrypts it to the endpoint's key, signs it, and posts it.
//
// It performs no retries. A failed POST becomes a temporary outcome, the
// SMTP transaction answers 451, and the sending MTA retries — a durable
// queue this server neither operates nor can lose on a restart. An in-memory
// retry worker is what this deliberately does not have.
package http

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	stdhttp "net/http"
	"time"

	"github.com/mailvault/mailvault/domain/forward"
	"github.com/mailvault/mailvault/internal/agecrypt"
	"github.com/mailvault/mailvault/internal/egress"
	"github.com/mailvault/mailvault/internal/hookpayload"
	"github.com/mailvault/mailvault/internal/websign"
)

// challengeReplyLimit caps how much of a verification reply is read. The
// reply is a customer's server answering; it is not trusted to be small.
const challengeReplyLimit = 8 << 10

// recordTimeout bounds the best-effort health write. It runs on its own
// context.Background(), never on the delivery's ctx: a delivery that has
// already completed must not have its health write cancelled by the SMTP
// deadline expiring a moment later.
const recordTimeout = 5 * time.Second

// Recorder is the health-tracking write path a delivery may use. It is
// deliberately narrower than any repository interface: an endpoint id, version, a
// success bit and a short reason are all a delivery has to report, and all
// it should ever be able to write.
//
// A nil Recorder on Config is legal and means health is not tracked; a
// delivery's outcome must never depend on whether one is wired up.
type Recorder interface {
	RecordOutcome(ctx context.Context, endpointID string, version int64, ok bool, reason string) error
}

// Config configures a Poster.
type Config struct {
	Guard    *egress.Guard
	Signer   *websign.Signer
	MaxBytes int64
	Log      *slog.Logger
	// Recorder tracks endpoint health. Nil means "not tracked" — see Recorder.
	Recorder Recorder
}

// Poster posts messages to endpoints.
type Poster struct {
	cfg Config
	now func() time.Time
}

// New validates cfg and builds the poster.
func New(cfg Config) (*Poster, error) {
	if cfg.Guard == nil {
		return nil, errors.New("poster: egress guard is required")
	}
	if cfg.Signer == nil {
		return nil, errors.New("poster: signer is required")
	}
	if cfg.MaxBytes <= 0 {
		return nil, errors.New("poster: max bytes must be positive")
	}
	if cfg.Log == nil {
		return nil, errors.New("poster: logger is required")
	}
	return &Poster{cfg: cfg, now: time.Now}, nil
}

// Post delivers raw to every target, in order, one attempt each.
//
// The returned error is non-nil only for a fault in this server; a failure
// to reach an endpoint is reported per target in PostOutcome.Err, so a
// caller can tell "one endpoint is down" from "nothing was attempted".
func (p *Poster) Post(ctx context.Context, targets []forward.PostTarget, raw []byte, env forward.PostEnvelope) ([]forward.PostOutcome, error) {
	out := make([]forward.PostOutcome, 0, len(targets))
	for _, t := range targets {
		out = append(out, forward.PostOutcome{
			EndpointID: t.Endpoint.ID,
			Err:        p.postOne(ctx, t, raw, env),
		})
	}
	return out, nil
}

// postOne delivers to a single target, and always records its own outcome
// exactly once: err is a named return, and the single deferred call below
// fires on every return path — a nil error included — instead of a
// p.record call being duplicated at each early return.
func (p *Poster) postOne(ctx context.Context, t forward.PostTarget, raw []byte, env forward.PostEnvelope) (err error) {
	defer func() { p.record(t.Endpoint.ID, t.Endpoint.Version, err) }()

	// Re-screened per delivery, not only at endpoint add: DNS moves, and the
	// dialer's own check is the backstop rather than the first line.
	if guardErr := p.cfg.Guard.CheckURL(ctx, t.Endpoint.URL); guardErr != nil {
		// DNS failure leaves the policy decision pending. Defer delivery
		// without dialing or exposing the hostname in endpoint health.
		if errors.Is(guardErr, egress.ErrResolution) {
			return &forward.PostError{Reason: "dns resolution failed"}
		}
		return &forward.PostError{Permanent: true, Reason: "url refused by egress policy"}
	}

	deliveryID := hookpayload.NewDeliveryID()
	parts, contentType, buildErr := hookpayload.Parts(t.Endpoint.Format, hookpayload.Input{
		DeliveryID:        deliveryID,
		Recipient:         t.Recipient,
		ViaCatchAll:       t.ViaCatchAll,
		ReceivedAt:        env.ReceivedAt,
		MailFrom:          env.MailFrom,
		HeloDomain:        env.HeloDomain,
		RemoteIP:          env.RemoteIP,
		AuthResultsHeader: env.AuthResultsHeader,
		Auth:              env.Auth,
		Raw:               raw,
	})
	if buildErr != nil {
		// A format this server cannot build is a configuration fault, and
		// retrying reproduces it.
		err = &forward.PostError{Permanent: true, Reason: "payload could not be built"}
		return err
	}

	// Permanent on purpose: the sender gets a bounce it can see, rather
	// than days of silent 451s for a message that will never fit.
	tooLarge := &forward.PostError{Permanent: true, Reason: "payload exceeds the configured maximum"}
	plain := 0
	for _, part := range parts {
		plain += len(part)
	}
	// Checked here on the plaintext, before there is room set aside for a
	// body that will not be posted, and below on the body itself, which
	// encryption makes a little longer.
	if int64(plain) > p.cfg.MaxBytes {
		err = tooLarge
		return err
	}

	// The body is written once, into the one piece of memory it is signed
	// in and posted from. For a `raw` endpoint that is the only copy of the
	// message this makes: the plaintext is never joined, it goes into the
	// encryption part by part, and what comes out lands after the timestamp
	// it is signed with. A message of the largest size is held by every
	// connection that carries one, for as long as the endpoint takes to
	// answer, so each copy not made here is one fewer for all of that time.
	encryption := "none"
	var body *websign.Body
	if t.Endpoint.Encrypt {
		body = websign.NewBody(p.now(), agecrypt.CiphertextSize(plain))
		if encErr := agecrypt.EncryptTo(body, t.Endpoint.AgeRecipient, parts...); encErr != nil {
			err = &forward.PostError{Permanent: true, Reason: "payload could not be encrypted"}
			return err
		}
		contentType, encryption = "application/octet-stream", "age"
	} else {
		body = websign.NewBody(p.now(), plain)
		for _, part := range parts {
			_, _ = body.Write(part)
		}
	}

	if int64(len(body.Bytes())) > p.cfg.MaxBytes {
		err = tooLarge
		return err
	}

	req, reqErr := stdhttp.NewRequestWithContext(ctx, stdhttp.MethodPost, t.Endpoint.URL, bytes.NewReader(body.Bytes()))
	if reqErr != nil {
		err = &forward.PostError{Permanent: true, Reason: "endpoint url is not usable"}
		return err
	}
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("User-Agent", "MailVault")
	req.Header.Set("X-MailVault-Format", t.Endpoint.Format)
	req.Header.Set("X-MailVault-Encryption", encryption)
	req.Header.Set("X-MailVault-Delivery", deliveryID)
	req.Header.Set("X-MailVault-Idempotency-Key", hookpayload.IdempotencyKey(t.Recipient, raw))
	req.Header.Set("X-MailVault-Signature", p.cfg.Signer.SignBody(body))

	resp, doErr := p.cfg.Guard.Client().Do(req)
	if doErr != nil {
		// Never log the URL or the error verbatim: a transport error string
		// carries the host. The endpoint id is enough to find it.
		p.cfg.Log.WarnContext(ctx, "endpoint post failed",
			slog.String("endpoint_id", t.Endpoint.ID))
		err = &forward.PostError{Permanent: false, Reason: "transport failure"}
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	// Drain a bounded amount so the connection can be reused where keep-alive
	// is on, and so a huge reply cannot be used to hold this goroutine.
	_, _ = io.CopyN(io.Discard, resp.Body, challengeReplyLimit)

	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		return nil
	case resp.StatusCode == stdhttp.StatusGone:
		// The endpoint is telling us to stop. Anything else is treated as
		// temporary so that a receiver's bug defers mail rather than
		// bouncing it.
		err = &forward.PostError{Status: resp.StatusCode, Permanent: true, Reason: "endpoint replied 410 gone"}
		return err
	default:
		p.cfg.Log.WarnContext(ctx, "endpoint rejected delivery",
			slog.String("endpoint_id", t.Endpoint.ID),
			slog.Int("status", resp.StatusCode))
		err = &forward.PostError{Status: resp.StatusCode, Permanent: false,
			Reason: fmt.Sprintf("endpoint replied %d", resp.StatusCode)}
		return err
	}
}

// record is the single write path a delivery has, called exactly once per
// postOne invocation via that method's deferred call. It is best-effort: a
// health write failing must never change what the caller already learned
// about the delivery itself, so its own error is only logged.
//
// It runs on a fresh context.Background() with its own short timeout,
// deliberately not on the delivery's ctx — a delivery that already
// succeeded (or failed) must not have this write cancelled by the SMTP
// deadline expiring a moment later.
func (p *Poster) record(endpointID string, version int64, deliveryErr error) {
	if p.cfg.Recorder == nil {
		return
	}

	ok := deliveryErr == nil
	reason := ""
	if !ok {
		var pe *forward.PostError
		if errors.As(deliveryErr, &pe) {
			reason = pe.Reason
		} else {
			// Every path above returns a *PostError; this is a backstop
			// against a future change forgetting to, not a case reachable
			// today. Never the raw error: see PostError.Reason's contract.
			reason = "internal error"
		}
	}

	rctx, cancel := context.WithTimeout(context.Background(), recordTimeout)
	defer cancel()
	if err := p.cfg.Recorder.RecordOutcome(rctx, endpointID, version, ok, reason); err != nil {
		p.cfg.Log.WarnContext(rctx, "recording endpoint health failed",
			slog.String("endpoint_id", endpointID))
	}
}

type challengeBody struct {
	Type     string `json:"type"`
	Token    string `json:"token"`
	Endpoint string `json:"endpoint"`
}

type challengeReply struct {
	Token string `json:"token"`
}

// Challenge asks a URL to prove it wants mail by echoing token back.
//
// Echo, not merely 200: any URL on the internet returns 200. Echoing proves
// the receiver parsed our payload and chose to answer it, which is the only
// thing that distinguishes an endpoint from a bystander.
//
// The challenge is never encrypted — the receiver has to read it to answer
// it, and it contains nothing of the customer's — but it IS signed, with the
// same key and header a real delivery uses, so a receiver can verify it with
// the code it will use for mail.
func (p *Poster) Challenge(ctx context.Context, url, token, name string) error {
	if err := p.cfg.Guard.CheckURL(ctx, url); err != nil {
		return fmt.Errorf("endpoint url refused: %w", err)
	}

	body, err := json.Marshal(challengeBody{Type: "endpoint.verify", Token: token, Endpoint: name})
	if err != nil {
		return fmt.Errorf("building challenge: %w", err)
	}

	req, err := stdhttp.NewRequestWithContext(ctx, stdhttp.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("building challenge request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "MailVault")
	req.Header.Set("X-MailVault-Format", hookpayload.FormatJSON)
	req.Header.Set("X-MailVault-Encryption", "none")
	req.Header.Set("X-MailVault-Delivery", hookpayload.NewDeliveryID())
	req.Header.Set("X-MailVault-Signature", p.cfg.Signer.Sign(p.now(), body))

	resp, err := p.cfg.Guard.Client().Do(req)
	if err != nil {
		return fmt.Errorf("contacting endpoint: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("endpoint replied %d, want 2xx", resp.StatusCode)
	}

	replyBytes, err := io.ReadAll(io.LimitReader(resp.Body, challengeReplyLimit))
	if err != nil {
		return fmt.Errorf("reading challenge reply: %w", err)
	}
	var reply challengeReply
	if err := json.Unmarshal(replyBytes, &reply); err != nil {
		return errors.New(`endpoint replied 2xx but not with JSON; it must answer {"token":"<the token>"}`)
	}
	if reply.Token != token {
		return errors.New(`endpoint did not echo the verification token`)
	}
	return nil
}

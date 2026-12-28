// Package api implements forward.Repository over the mailvault API's
// internal recipient-resolve endpoint (see app/api/handlers_internal.go),
// so that a split deployment's SMTP role can answer RCPT TO without holding
// any database credentials of its own. Its Deposit stores inbox mail the same
// way. It lives under gateways/ and
// therefore must not import anything under app/ — the wire contract below
// is duplicated rather than imported from app/api.
package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"time"

	"github.com/mailvault/mailvault/domain/forward"
	"github.com/mailvault/mailvault/domain/inbox"
)

// ErrUnavailable is returned for every failure that is not one of forward's
// own sentinels: an unreachable or slow API, a context cancellation, an HTTP
// status this client does not specifically recognise (including 401 and
// every 5xx), an unrecognised error code, or a malformed response body.
// app/smtpd.resolveError maps an unrecognised error to a temporary (451)
// SMTP reply, so an API outage defers mail rather than bouncing it.
var ErrUnavailable = errors.New("resolver: api unavailable")

// resolvePath is the internal endpoint's path, relative to Config.BaseURL.
// See app/api/router.go.
const resolvePath = "internal/v1/resolve"

// healthPath is the internal endpoint the smtp role reports delivery
// outcomes to, relative to Config.BaseURL. See app/api/router.go.
const healthPath = "internal/v1/endpoint-health"

// depositPath is the internal endpoint the smtp role stores encrypted inbox
// mail through, relative to Config.BaseURL. See app/api/router.go.
const depositPath = "internal/v1/inbox-messages"

// capInbox, sent as ?caps= on every resolve, declares that this process can
// deposit into an inbox. Without it the API refuses to return a route that has
// one. See app/api/handlers_internal.go.
const capInbox = "inbox"

// resolveBodyLimit caps how much of a response body ResolveRecipient will
// read, so a misbehaving or compromised API cannot make this client buffer
// an unbounded amount of memory.
const resolveBodyLimit = 64 << 10

// The three error codes the internal resolve endpoint distinguishes; see
// app/api/respond.go. ResolveRecipient maps on this field, never on HTTP
// status — the endpoint is free to answer any of the three with whatever
// status it likes, and this client must not shortcut through status.
const (
	codeDomainNotFound    = "domain_not_found"
	codeDomainNotVerified = "domain_not_verified"
	codeDomainContested   = "domain_contested"
	codeRecipientNotFound = "recipient_not_found"
)

// The error codes of the internal deposit endpoint that Deposit maps back to
// domain/inbox's sentinels, again on the code and never on HTTP status.
const (
	codeNotFound  = "not_found"
	codeInboxFull = "inbox_full"
	codeTooLarge  = "too_large"
)

// resolveResponse mirrors app/api's resolveResponse: the wire shape of a
// successful resolve. There is deliberately no field for the recipient
// address itself — forward.UseCase.Resolve fills Route.Recipient once this
// call returns, from the original RCPT TO, not from anything the API sends
// back.
type resolveResponse struct {
	AddressID    string             `json:"address_id"`
	Destinations []string           `json:"destinations"`
	ViaCatchAll  bool               `json:"via_catch_all"`
	Endpoints    []forward.Endpoint `json:"endpoints"`
	Inbox        *forward.Inbox     `json:"inbox"`
}

// depositRequest is the wire shape of one encrypted message to store. It
// mirrors app/api's depositRequest.
type depositRequest struct {
	InboxID        string    `json:"inbox_id"`
	Recipient      string    `json:"recipient"`
	ReceivedAt     time.Time `json:"received_at"`
	IdempotencyKey string    `json:"idempotency_key"`
	Ciphertext     []byte    `json:"ciphertext"` // encoding/json renders standard base64
}

// depositResponse mirrors app/api's depositResponse. Stored is a pointer so
// that a success body without it is told apart from "already stored".
type depositResponse struct {
	Stored *bool `json:"stored"`
}

// healthRequest is the wire shape of one delivery outcome report. It mirrors
// app/api's endpointHealthRequest.
type healthRequest struct {
	EndpointID string `json:"endpoint_id"`
	Version    int64  `json:"version,omitempty"`
	OK         bool   `json:"ok"`
	Reason     string `json:"reason"`
}

// errorResponse mirrors app/api's errorResponse envelope.
type errorResponse struct {
	Error   string `json:"error"`
	Message string `json:"message"`
}

// Config configures a Client.
type Config struct {
	// BaseURL is the API's base address, e.g. "https://api.example.test".
	// It must parse as an absolute http or https URL with a host; no path,
	// query, or fragment is expected on it — ResolveRecipient appends its
	// own path and query.
	BaseURL string
	// Token is the shared secret sent as "Authorization: Bearer <Token>" —
	// the same credential app/api's requireInternalToken checks. Required.
	Token string
	// Timeout bounds one ResolveRecipient call, request creation through
	// response body. Required to be positive.
	Timeout time.Duration
}

// Client resolves recipients by calling the mailvault API's internal
// recipient-resolve endpoint instead of a database. It implements
// forward.Repository — see the package doc for why that split exists.
type Client struct {
	cfg        Config
	baseURL    *url.URL
	httpClient *http.Client
	// depositClient has no timeout of its own: Config.Timeout is sized for a
	// recipient lookup, not for uploading a message. The caller's context
	// bounds a deposit.
	depositClient *http.Client
	log           *slog.Logger
}

var _ forward.Repository = (*Client)(nil)

// Compile-time proof that Client also satisfies gateways/poster/http's
// Recorder shape, without this package importing that one (a gateway
// package importing another would invert the dependency this package's
// wire-contract duplication already exists to avoid).
var _ interface {
	RecordOutcome(ctx context.Context, endpointID string, version int64, ok bool, reason string) error
} = (*Client)(nil)

// The same for gateways/depositor's Sink.
var _ interface {
	Deposit(ctx context.Context, d inbox.Deposit) (stored bool, err error)
} = (*Client)(nil)

// New validates cfg and builds a Client.
func New(cfg Config, log *slog.Logger) (*Client, error) {
	u, err := url.Parse(cfg.BaseURL)
	if err != nil {
		return nil, fmt.Errorf("resolver: invalid base url %q: %w", cfg.BaseURL, err)
	}
	if !u.IsAbs() || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("resolver: base url %q must be an absolute http or https url with a host", cfg.BaseURL)
	}
	// A path, query, or fragment on BaseURL would silently produce
	// <base-path>/internal/v1/resolve?<base-query>#<base-fragment> instead of
	// the intended endpoint: loud eventually (every RCPT TO tempfails on the
	// resulting 404 or routing mismatch) but only once the first message
	// arrives, not at startup. Path is checked against "/" as well as "": a
	// bare trailing slash (e.g. "https://api.example.test/") parses to Path
	// "/" and carries no base path of its own, so it is not the mistake this
	// guards against.
	if u.Path != "" && u.Path != "/" {
		return nil, fmt.Errorf("resolver: base url %q must not have a path", cfg.BaseURL)
	}
	if u.RawQuery != "" {
		return nil, fmt.Errorf("resolver: base url %q must not have a query", cfg.BaseURL)
	}
	if u.Fragment != "" {
		return nil, fmt.Errorf("resolver: base url %q must not have a fragment", cfg.BaseURL)
	}
	if cfg.Token == "" {
		return nil, fmt.Errorf("resolver: token is required")
	}
	if cfg.Timeout <= 0 {
		return nil, fmt.Errorf("resolver: timeout must be positive")
	}
	return &Client{
		cfg:           cfg,
		baseURL:       u,
		httpClient:    &http.Client{Timeout: cfg.Timeout},
		depositClient: &http.Client{},
		log:           log,
	}, nil
}

// transportCause extracts the safe-to-wrap cause of an error returned by
// (*http.Client).Do. Do documents that a transport-level failure (dial
// refused, DNS lookup failed, timeout, context cancellation) always comes
// back as a *url.Error, whose own Error() string embeds the full request
// URL — and reqURL's query carries domain and local_part in clear text, so
// wrapping that error directly would put the recipient address in every
// caller's error value, one "log the error" commit away from a real leak.
//
// url.Error.Err is the underlying cause with no URL in it: a *net.OpError for
// a dial or DNS failure; for a timeout or cancellation, an unexported
// net/http error (Client.Timeout) or a context error (ctx expiring or being
// cancelled) — verified empirically (see the package tests) to still satisfy
// errors.Is against context.DeadlineExceeded or context.Canceled as
// appropriate. Returning it — rather than a fixed string — keeps that cause
// in the chain, so a caller can still tell a timeout apart from any other
// failure.
//
// The fallback only matters if Do's documented contract is ever violated: it
// names the operation rather than risk propagating whatever the mystery error
// actually says.
func transportCause(err error) error {
	var uerr *url.Error
	if errors.As(err, &uerr) {
		return uerr.Err
	}
	return errors.New("request failed")
}

// ResolveRecipient calls
// GET {BaseURL}/internal/v1/resolve?domain=&local_part=&caps=inbox and maps the result onto forward.Repository's contract.
//
// Route.Recipient is always left empty: forward.UseCase.Resolve fills it in
// from the original RCPT TO after this returns (see domain/forward/forward.go),
// so this client never has to reconstruct — and never logs — the address
// itself.
func (c *Client) ResolveRecipient(ctx context.Context, domain, localPart string) (forward.Route, error) {
	start := time.Now()

	reqURL := c.baseURL.JoinPath(resolvePath)
	reqURL.RawQuery = url.Values{"domain": {domain}, "local_part": {localPart}, "caps": {capInbox}}.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL.String(), nil)
	if err != nil {
		return forward.Route{}, fmt.Errorf("%w: building request: %w", ErrUnavailable, err)
	}
	req.Header.Set("Authorization", "Bearer "+c.cfg.Token)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return forward.Route{}, fmt.Errorf("%w: %w", ErrUnavailable, transportCause(err))
	}
	defer func() { _ = resp.Body.Close() }()

	// Logged as soon as a response exists, before the body is even read:
	// status and elapsed time are the only things worth knowing about this
	// call in production, and neither domain nor localPart — nor anything
	// derived from them, nor the token — ever appears here or in any error
	// this method returns.
	c.log.Debug("resolve recipient",
		slog.Int("status", resp.StatusCode),
		slog.Int64("elapsed_ms", time.Since(start).Milliseconds()),
	)

	body := io.LimitReader(resp.Body, resolveBodyLimit)

	if resp.StatusCode == http.StatusOK {
		var out resolveResponse
		if err := json.NewDecoder(body).Decode(&out); err != nil {
			return forward.Route{}, fmt.Errorf("%w: decoding response: %w", ErrUnavailable, err)
		}
		if out.AddressID == "" {
			// A 200 with no address_id is not a valid Route — treating it as
			// one would hand forward.UseCase an empty AddressID and no
			// destinations to deliver to, silently, instead of the deferred
			// failure ErrUnavailable produces.
			return forward.Route{}, fmt.Errorf("%w: response missing address_id", ErrUnavailable)
		}
		return forward.Route{
			AddressID:    out.AddressID,
			Destinations: out.Destinations,
			Endpoints:    out.Endpoints,
			Inbox:        out.Inbox,
			ViaCatchAll:  out.ViaCatchAll,
		}, nil
	}

	var errBody errorResponse
	if err := json.NewDecoder(body).Decode(&errBody); err != nil {
		return forward.Route{}, fmt.Errorf("%w: status %d: decoding error body: %w", ErrUnavailable, resp.StatusCode, err)
	}

	switch errBody.Error {
	case codeDomainNotFound:
		return forward.Route{}, forward.ErrDomainNotFound
	case codeDomainNotVerified:
		return forward.Route{}, forward.ErrDomainNotVerified
	case codeDomainContested:
		return forward.Route{}, forward.ErrDomainContested
	case codeRecipientNotFound:
		return forward.Route{}, forward.ErrRecipientNotFound
	default:
		return forward.Route{}, fmt.Errorf("%w: status %d: unrecognised error code %q", ErrUnavailable, resp.StatusCode, errBody.Error)
	}
}

// healthBodyLimit caps how much of a health-report response body
// RecordOutcome will read. The response carries nothing but a status; there
// is never a legitimate reason for it to be large.
const healthBodyLimit = 4 << 10

// RecordOutcome reports one delivery outcome to
// POST {BaseURL}/internal/v1/endpoint-health. It is best-effort by
// construction: the caller (gateways/poster/http) must treat the returned
// error as advisory only, logging it rather than letting it change an
// already-decided SMTP reply — a health write failing must never turn a
// successful (or already-failed) delivery into a different outcome.
//
// endpointID and reason are not the recipient address, so neither this
// method's request body nor its error path carries the same leak surface
// ResolveRecipient's transportCause guards against; a reason may still be an
// endpoint's own reply text, though, so it is never logged here beyond what
// c.log.Debug's status/elapsed_ms shape already allows.
func (c *Client) RecordOutcome(ctx context.Context, endpointID string, version int64, ok bool, reason string) error {
	start := time.Now()

	body, err := json.Marshal(healthRequest{EndpointID: endpointID, Version: version, OK: ok, Reason: reason})
	if err != nil {
		return fmt.Errorf("%w: encoding request: %w", ErrUnavailable, err)
	}

	reqURL := c.baseURL.JoinPath(healthPath)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, reqURL.String(), bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("%w: building request: %w", ErrUnavailable, err)
	}
	req.Header.Set("Authorization", "Bearer "+c.cfg.Token)
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrUnavailable, transportCause(err))
	}
	defer func() { _ = resp.Body.Close() }()

	c.log.Debug("record endpoint outcome",
		slog.Int("status", resp.StatusCode),
		slog.Int64("elapsed_ms", time.Since(start).Milliseconds()),
	)

	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, healthBodyLimit))

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("%w: status %d", ErrUnavailable, resp.StatusCode)
	}
	return nil
}

// depositReplyLimit caps how much of a deposit's response body is read. It
// carries one bool, or an error envelope.
const depositReplyLimit = 4 << 10

// Deposit stores one encrypted message through
// POST {BaseURL}/internal/v1/inbox-messages. stored is false, with no error,
// when the same message was already there. ctx alone bounds the call.
//
// inbox.ErrNotFound, inbox.ErrFull and inbox.ErrTooLarge come back as
// themselves, because the depositor answers the sender differently for each;
// every other failure is ErrUnavailable. No error or log line carries the
// recipient, nor any text from the API's reply, which might echo it.
func (c *Client) Deposit(ctx context.Context, d inbox.Deposit) (stored bool, err error) {
	start := time.Now()

	body, err := json.Marshal(depositRequest{
		InboxID:        d.InboxID,
		Recipient:      d.Recipient,
		ReceivedAt:     d.ReceivedAt,
		IdempotencyKey: d.IdempotencyKey,
		Ciphertext:     d.Ciphertext,
	})
	if err != nil {
		return false, fmt.Errorf("%w: encoding request: %w", ErrUnavailable, err)
	}

	reqURL := c.baseURL.JoinPath(depositPath)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, reqURL.String(), bytes.NewReader(body))
	if err != nil {
		return false, fmt.Errorf("%w: building request: %w", ErrUnavailable, err)
	}
	req.Header.Set("Authorization", "Bearer "+c.cfg.Token)
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.depositClient.Do(req)
	if err != nil {
		return false, fmt.Errorf("%w: %w", ErrUnavailable, transportCause(err))
	}
	defer func() { _ = resp.Body.Close() }()

	c.log.Debug("inbox deposit",
		slog.Int("status", resp.StatusCode),
		slog.Int64("elapsed_ms", time.Since(start).Milliseconds()),
	)

	reply := json.NewDecoder(io.LimitReader(resp.Body, depositReplyLimit))

	if resp.StatusCode == http.StatusCreated || resp.StatusCode == http.StatusOK {
		var out depositResponse
		// A nil error here becomes a 250 to the sender, so a reply that does
		// not say the message is stored is a failure.
		if err := reply.Decode(&out); err != nil || out.Stored == nil {
			return false, fmt.Errorf("%w: status %d: reply does not confirm the deposit", ErrUnavailable, resp.StatusCode)
		}
		return *out.Stored, nil
	}

	var errBody errorResponse
	if err := reply.Decode(&errBody); err != nil {
		return false, fmt.Errorf("%w: status %d: undecodable error body", ErrUnavailable, resp.StatusCode)
	}

	switch errBody.Error {
	case codeNotFound:
		return false, inbox.ErrNotFound
	case codeInboxFull:
		return false, inbox.ErrFull
	case codeTooLarge:
		return false, inbox.ErrTooLarge
	default:
		return false, fmt.Errorf("%w: status %d: unrecognised error code", ErrUnavailable, resp.StatusCode)
	}
}

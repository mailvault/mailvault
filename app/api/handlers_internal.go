package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/mailvault/mailvault/domain/endpoint"
	"github.com/mailvault/mailvault/domain/forward"
	"github.com/mailvault/mailvault/domain/inbox"
	"github.com/mailvault/mailvault/internal/mailaddr"
	"github.com/mailvault/mailvault/internal/safecause"
)

// EndpointHealthRecorder records how a delivery went, so `endpoint list` can
// show health on a split deployment where the delivering (smtp-role) pod
// holds no database credentials of its own. Satisfied directly by
// *pg.EndpointRepository — its RecordOutcome already has this exact
// signature — and by any test double this package's tests build.
type EndpointHealthRecorder interface {
	RecordOutcome(ctx context.Context, endpointID string, version int64, ok bool, reason string, at time.Time) error
}

// resolveResponse is the wire shape of a successful resolve. There is
// deliberately no "recipient" field: forward.UseCase.Resolve sets
// Route.Recipient itself, after the repository returns, precisely so that
// nothing below it — including this handler — ever has to reconstruct the
// address. This type mirrors what ResolveRecipient actually returns, not
// what forward.UseCase.Resolve later adds to it.
type resolveResponse struct {
	AddressID    string   `json:"address_id"`
	Destinations []string `json:"destinations"`
	ViaCatchAll  bool     `json:"via_catch_all"`
	// Endpoints carries each endpoint's PUBLIC key, its URL, its format and
	// its id and version for reporting the outcome. forward.Endpoint
	// has no field for the verification token at all, so there is nothing
	// here for a compromised SMTP pod to re-verify an endpoint with, or to
	// enumerate a user's estate beyond what this one recipient already
	// resolves to.
	Endpoints []forward.Endpoint `json:"endpoints"`
	// Inbox is null for an address without one.
	Inbox *forward.Inbox `json:"inbox"`
}

// capInbox is what a caller of resolve lists in ?caps= (comma-separated) to
// declare that it can deposit into an inbox.
const capInbox = "inbox"

// resolve answers GET /internal/v1/resolve: the one persistence call the
// SMTP role needs, exposed over HTTP so that role can hold no database
// credentials of its own. It is a thin face over resolver.ResolveRecipient —
// the same forward.Repository the in-process "all" role calls directly —
// so the two code paths can never diverge in what a recipient resolves to.
//
// domain and local_part are attacker-supplied strings straight from a
// client's RCPT TO. They are re-normalised here (mailaddr.NormalizeDomain
// and mailaddr.NormalizeLocalPart are idempotent on already-normalised
// input, so this is a no-op for a well-behaved caller) and never logged: see
// logOutcome below.
//
// A route with an inbox is refused to a caller that did not declare capInbox.
// The smtp role is a separate image, deployed and rolled back on its own: one
// that predates inboxes would ignore the field, deliver to the address's other
// sinks, answer 250 and store nothing. It reads the refusal's unknown code as
// "API unavailable" and defers with 451 instead.
func (h *handler) resolve(w http.ResponseWriter, r *http.Request) {
	// Not r.URL.Query(), which drops the pairs it cannot decode. The error
	// quotes the input, so it goes no further.
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		h.logOutcome(r, codeValidation)
		writeError(w, http.StatusBadRequest, codeValidation, "the query string is malformed")
		return
	}
	rawDomain := query.Get("domain")
	rawLocalPart := query.Get("local_part")
	if rawDomain == "" || rawLocalPart == "" {
		h.logOutcome(r, codeValidation)
		writeError(w, http.StatusBadRequest, codeValidation, "domain and local_part query parameters are both required")
		return
	}

	domain, err := mailaddr.NormalizeDomain(rawDomain)
	if err != nil {
		h.logOutcome(r, codeValidation)
		writeError(w, http.StatusBadRequest, codeValidation, "domain is not a valid domain name")
		return
	}
	localPart, err := mailaddr.NormalizeLocalPart(rawLocalPart)
	if err != nil {
		h.logOutcome(r, codeValidation)
		writeError(w, http.StatusBadRequest, codeValidation, "local_part is not a valid mailbox name")
		return
	}

	route, err := h.resolver.ResolveRecipient(r.Context(), domain, localPart)
	switch {
	case errors.Is(err, forward.ErrDomainNotFound):
		h.logOutcome(r, codeDomainNotFound)
		writeError(w, http.StatusNotFound, codeDomainNotFound, msgDomainNotFound)
		return
	case errors.Is(err, forward.ErrDomainNotVerified):
		h.logOutcome(r, codeDomainNotVerified)
		writeError(w, http.StatusForbidden, codeDomainNotVerified, msgDomainNotVerified)
		return
	case errors.Is(err, forward.ErrDomainContested):
		h.logOutcome(r, codeDomainContested)
		writeError(w, http.StatusConflict, codeDomainContested, msgDomainContested)
		return
	case errors.Is(err, forward.ErrRecipientNotFound):
		h.logOutcome(r, codeRecipientNotFound)
		writeError(w, http.StatusNotFound, codeRecipientNotFound, msgRecipientNotFound)
		return
	case err != nil:
		// Unmapped: h.fail logs err.Error() itself. The sentinels above are
		// matched first, so anything reaching here is an infrastructure
		// failure the repository already took care not to spell the address
		// into (see pg.ForwardRepository.ResolveRecipient) — this handler
		// must not undo that by wrapping err with domain/localPart itself.
		h.fail(w, r, err)
		return
	}

	if route.Inbox != nil && !slices.Contains(strings.Split(query.Get("caps"), ","), capInbox) {
		h.logOutcome(r, codeCapabilityRequired)
		writeError(w, http.StatusConflict, codeCapabilityRequired, msgCapabilityRequired)
		return
	}

	// Rendered as [] rather than null whatever the resolver returns: a
	// resolverapi.Client on the other end never has to special-case an
	// absent field, and the wire contract does not depend on whether this
	// particular forward.Repository happens to leave a nil slice or an
	// empty one (the same reason routing.Address's endpoint_ids never
	// renders as null either).
	endpoints := route.Endpoints
	if endpoints == nil {
		endpoints = []forward.Endpoint{}
	}

	h.logOutcome(r, "ok")
	writeJSON(w, http.StatusOK, resolveResponse{
		AddressID:    route.AddressID,
		Destinations: route.Destinations,
		ViaCatchAll:  route.ViaCatchAll,
		Endpoints:    endpoints,
		Inbox:        route.Inbox,
	})
}

// endpointHealthBodyLimit caps the request body: the payload is one id, a
// bool and a short reason, and nothing legitimate is anywhere near this
// size.
const endpointHealthBodyLimit = 4 << 10

// endpointHealthRequest is the wire shape of a delivery outcome report.
type endpointHealthRequest struct {
	EndpointID string `json:"endpoint_id"`
	Version    int64  `json:"version,omitempty"`
	OK         bool   `json:"ok"`
	Reason     string `json:"reason"`
}

// endpointHealth answers POST /internal/v1/endpoint-health: the smtp role
// reporting how one delivery went, so `endpoint list` can show health on a
// split deployment where the delivering pod holds no database credentials
// of its own.
//
// It writes only the health columns (see endpoint.Repository.RecordOutcome)
// and takes no user context. The resolved id and version limit what it can
// touch — so the worst this route allows is making one endpoint look healthier
// or sicker than it is. It is not the worst a leaked internal token allows:
// see depositInbox. reason is never logged: it
// can be an endpoint's own reply text carried through forward.PostError, and
// this handler holds it to the same discipline logOutcome does for the
// domain and local part.
func (h *handler) endpointHealth(w http.ResponseWriter, r *http.Request) {
	var req endpointHealthRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, endpointHealthBodyLimit)).Decode(&req); err != nil || req.EndpointID == "" {
		h.logOutcome(r, codeValidation)
		writeError(w, http.StatusBadRequest, codeValidation, "endpoint_id is required")
		return
	}

	if err := h.endpointHealthRecorder.RecordOutcome(r.Context(), req.EndpointID, req.Version, req.OK, req.Reason, time.Now().UTC()); err != nil {
		// An unknown endpoint id is not a server fault and must not be
		// retried: the endpoint was most likely deleted between resolve and
		// delivery.
		if errors.Is(err, endpoint.ErrNotFound) {
			h.logOutcome(r, codeNotFound)
			writeError(w, http.StatusNotFound, codeNotFound, "endpoint not found")
			return
		}
		h.fail(w, r, err)
		return
	}

	h.logOutcome(r, "ok")
	w.WriteHeader(http.StatusNoContent)
}

// defaultInboxMaxMessageBytes stands in for an unset
// Config.InboxMaxMessageBytes.
const defaultInboxMaxMessageBytes = 8 << 20

// depositBodyLimit is the largest deposit request body for messages of up to
// maxMessage bytes: the ciphertext in base64, plus room for the other fields.
func depositBodyLimit(maxMessage int64) int64 {
	if maxMessage <= 0 {
		maxMessage = defaultInboxMaxMessageBytes
	}
	return 4*maxMessage/3 + 4096
}

// depositRequest is the wire shape of one encrypted message to store.
type depositRequest struct {
	InboxID        string    `json:"inbox_id"`
	Recipient      string    `json:"recipient"`
	ReceivedAt     time.Time `json:"received_at"`
	IdempotencyKey string    `json:"idempotency_key"`
	Ciphertext     []byte    `json:"ciphertext"` // encoding/json reads standard base64
}

// depositResponse reports whether the message was stored now (true) or
// already had been (false). Either way it is stored.
type depositResponse struct {
	Stored bool `json:"stored"`
}

// depositInbox answers POST /internal/v1/inbox-messages: the smtp role, which
// holds no database credentials, storing a message it has already encrypted.
//
// This is the most a leaked internal token can do. Whoever holds it can put
// messages of their own making into any inbox, which a reader cannot tell from
// real mail because the authentication verdict is inside the payload, and can
// fill an inbox so that real mail to it defers. Resolve hands out the inbox id
// and public key needed for both. Someone who also knows a message's exact bytes
// and recipient can deposit under its idempotency key first, so that the real
// message is answered as a duplicate and never stored; and the 201 or 200 tells
// them whether a message they know was already there. The token cannot read,
// list or delete what an inbox holds, nor keep a message past the retention:
// the use case clamps a future received_at.
//
// Nothing here logs an error's text: the handler does not rely on it being free
// of the recipient. See failDeposit.
func (h *handler) depositInbox(w http.ResponseWriter, r *http.Request) {
	var req depositRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, h.depositBodyLimit)).Decode(&req); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			h.failDeposit(w, r, req.InboxID, inbox.ErrTooLarge)
			return
		}
		h.failDeposit(w, r, req.InboxID, inbox.ErrInvalidDeposit)
		return
	}

	stored, err := h.inboxes.Deposit(r.Context(), inbox.Deposit{
		InboxID:        req.InboxID,
		Recipient:      req.Recipient,
		IdempotencyKey: req.IdempotencyKey,
		ReceivedAt:     req.ReceivedAt,
		Ciphertext:     req.Ciphertext,
	})
	if err != nil {
		h.failDeposit(w, r, req.InboxID, err)
		return
	}

	h.logOutcome(r, "ok")
	status := http.StatusOK
	if stored {
		status = http.StatusCreated
	}
	writeJSON(w, status, depositResponse{Stored: stored})
}

// failDeposit answers a failed deposit. An unmapped error is logged at Error
// like fail does, but by its safecause label: the smtp role only learns that
// the API was unavailable, so this line is the one record of why.
func (h *handler) failDeposit(w http.ResponseWriter, r *http.Request, inboxID string, err error) {
	status, code, msg := mapError(err)
	if status == http.StatusInternalServerError {
		h.log.ErrorContext(r.Context(), "inbox deposit failed",
			"inbox_id", inboxID, "code", code, "cause", safecause.Label(err))
	} else {
		h.logOutcome(r, code)
	}
	writeError(w, status, code, msg)
}

// logOutcome records that this request happened and how it ended, and
// nothing else. code is always one of the stable error-code constants (or
// "ok"): never the domain, the local part, the endpoint id, or anything
// derived from them. Shared verbatim by every /internal/v1/* handler
// (resolve, endpointHealth and depositInbox alike) so this one place is the
// only place that discipline has to be maintained. The one line written
// elsewhere is failDeposit's, for a deposit that failed on our side.
func (h *handler) logOutcome(r *http.Request, code string) {
	h.log.InfoContext(r.Context(), "internal request", "code", code)
}

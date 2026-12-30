package api

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"time"

	"github.com/mailvault/mailvault/domain/endpoint"
	"github.com/mailvault/mailvault/internal/listing"
)

// endpointJSON is the wire shape of an HTTP delivery endpoint.
//
// There is deliberately no verify_token field, at any level of this API. The
// token proves an endpoint accepted a challenge; exposing it would let
// anyone who can read one response replay a verification.
type endpointJSON struct {
	ID           string     `json:"id"`
	Name         string     `json:"name"`
	URL          string     `json:"url"`
	AgeRecipient string     `json:"age_recipient"`
	Encrypt      bool       `json:"encrypt"`
	Format       string     `json:"format"`
	State        string     `json:"state"`
	VerifiedAt   *time.Time `json:"verified_at"`

	ConsecutiveFailures int        `json:"consecutive_failures"`
	LastSuccessAt       *time.Time `json:"last_success_at"`
	LastFailureAt       *time.Time `json:"last_failure_at"`
	LastError           string     `json:"last_error"`

	// Version counts edits to the configuration. A client sends it back on
	// PATCH to have its edit refused if someone else edited first.
	Version int64 `json:"version"`

	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

func toEndpointJSON(e endpoint.Endpoint) endpointJSON {
	return endpointJSON{
		ID:           e.ID,
		Name:         e.Name,
		URL:          e.URL,
		AgeRecipient: e.AgeRecipient,
		Encrypt:      e.Encrypt,
		Format:       e.Format,
		State:        e.State,
		VerifiedAt:   e.VerifiedAt,

		ConsecutiveFailures: e.ConsecutiveFailures,
		LastSuccessAt:       e.LastSuccessAt,
		LastFailureAt:       e.LastFailureAt,
		LastError:           e.LastError,

		Version: e.Version,

		CreatedAt: e.CreatedAt,
		UpdatedAt: e.UpdatedAt,
	}
}

// endpointRequest is the wire shape of a create request.
//
// Encrypt is a pointer so that leaving it out can be told from false, and
// leaving it out is refused: see requireEncrypt.
type endpointRequest struct {
	Name         string `json:"name"`
	URL          string `json:"url"`
	AgeRecipient string `json:"age_recipient"`
	Encrypt      *bool  `json:"encrypt"`
	Format       string `json:"format"`
}

func (req endpointRequest) input() endpoint.Input {
	return endpoint.Input{
		Name:         req.Name,
		URL:          req.URL,
		AgeRecipient: req.AgeRecipient,
		Encrypt:      req.Encrypt != nil && *req.Encrypt,
		Format:       req.Format,
	}
}

// updateEndpointRequest is the full replacement body for
// PATCH /v1/endpoints/{id}. The use case preserves the existing name itself
// (renaming is not supported), so name is accepted and ignored: the SDK
// sends the whole object back.
//
// Version is a consequence of replacing everything: a client that read the
// endpoint, changed one field and sends the rest back as it read it undoes
// whatever was edited in between. Sending the version it read makes that a
// 409 instead. It is optional, and omitted or zero means "replace whatever
// is there".
type updateEndpointRequest struct {
	Name         string `json:"name"`
	URL          string `json:"url"`
	AgeRecipient string `json:"age_recipient"`
	Encrypt      *bool  `json:"encrypt"`
	Format       string `json:"format"`
	Version      int64  `json:"version"`
}

func (req updateEndpointRequest) input() endpoint.Input {
	return endpoint.Input{
		Name:         req.Name,
		URL:          req.URL,
		AgeRecipient: req.AgeRecipient,
		Encrypt:      req.Encrypt != nil && *req.Encrypt,
		Format:       req.Format,
	}
}

// requireEncrypt refuses a create or an update that does not say whether
// the payload is to be encrypted, and reports whether it did.
//
// Whether mail leaves this server readable is never chosen for a caller.
// Reading an absent field as false posts in the clear to someone who sent
// only a key, or who sent a PATCH meaning "just change the format": this
// route replaces the whole configuration. Reading it as true would demand a
// key the caller never mentioned. The two contradictory answers a caller can
// still give (true with no key, false with one) are the use case's to
// refuse: endpoint.ErrKeyRequired and endpoint.ErrKeyUnused.
func requireEncrypt(w http.ResponseWriter, encrypt *bool) bool {
	if encrypt == nil {
		writeError(w, http.StatusBadRequest, codeValidation,
			"encrypt is required: true with an age_recipient, or false to post the payload in the clear")
		return false
	}
	return true
}

func (h *handler) createEndpoint(w http.ResponseWriter, r *http.Request) {
	user, ok := h.user(w, r)
	if !ok {
		return
	}
	var req endpointRequest
	if !h.decode(w, r, &req) || !requireEncrypt(w, req.Encrypt) {
		return
	}
	e, err := h.endpoints.Add(r.Context(), user.ID, req.input())
	if err != nil {
		h.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, toEndpointJSON(e))
}

// listEndpoints returns the caller's endpoints as a JSON array, oldest
// first.
//
// ?name=<name> narrows the list to the endpoint of that name, which is how a
// client finds one without reading them all.
//
// ?limit=<n> asks for a page of at most n, and ?cursor= continues from the
// Next-Cursor header of the page before, exactly as for addresses: see
// listAddresses and writePage. Without either the whole list is returned in
// one response, or refused when it does not fit in one. Nothing bounds how
// many endpoints an account creates, so that list has no bound either.
func (h *handler) listEndpoints(w http.ResponseWriter, r *http.Request) {
	user, ok := h.user(w, r)
	if !ok {
		return
	}

	// Not r.URL.Query(), which drops the pairs it cannot decode: a lost
	// filter would answer with endpoints the caller did not ask about.
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		writeError(w, http.StatusBadRequest, codeValidation, "the query string is malformed")
		return
	}
	limit, after, problem := pageQuery(query)
	if problem == "" && query.Has("name") && query.Get("name") == "" {
		// Not every endpoint, which is what dropping the filter would answer.
		problem = "name must not be empty"
	}
	if problem != "" {
		writeError(w, http.StatusBadRequest, codeValidation, problem)
		return
	}
	paged := query.Has("limit") || query.Has("cursor")

	var items []endpoint.Endpoint
	if query.Has("name") {
		items, err = h.endpointNamed(r.Context(), user.ID, query.Get("name"), after)
	} else {
		// One more than the page holds: whether it comes back is whether
		// there is a next page, with no second query to count.
		items, err = h.endpoints.List(r.Context(), user.ID, endpoint.Query{After: after, Limit: limit + 1})
	}
	if err != nil {
		h.fail(w, r, err)
		return
	}

	page, next, err := pageOf(items, limit,
		func(e endpoint.Endpoint) any { return toEndpointJSON(e) }, endpoint.Endpoint.Position)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	writePage(w, page, next, paged, "endpoints")
}

// endpointNamed is the listing ?name= asks for: the caller's endpoint of
// that name when there is one and it lies past after, and nothing otherwise.
// A name is unique within an account, so it is never more than one.
func (h *handler) endpointNamed(ctx context.Context, userID, name string, after *listing.Position) ([]endpoint.Endpoint, error) {
	e, err := h.endpoints.GetByName(ctx, userID, name)
	switch {
	case errors.Is(err, endpoint.ErrNotFound):
		return nil, nil
	case err != nil:
		return nil, err
	}
	if after != nil && !after.Before(e.Position()) {
		return nil, nil
	}
	return []endpoint.Endpoint{e}, nil
}

func (h *handler) getEndpoint(w http.ResponseWriter, r *http.Request) {
	user, ok := h.user(w, r)
	if !ok {
		return
	}
	e, err := h.endpoints.Get(r.Context(), user.ID, r.PathValue("id"))
	if err != nil {
		h.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, toEndpointJSON(e))
}

func (h *handler) updateEndpoint(w http.ResponseWriter, r *http.Request) {
	user, ok := h.user(w, r)
	if !ok {
		return
	}
	var req updateEndpointRequest
	if !h.decode(w, r, &req) {
		return
	}
	if !requireEncrypt(w, req.Encrypt) {
		return
	}
	if req.Version < 0 {
		writeError(w, http.StatusBadRequest, codeValidation, "version must be the version of the endpoint that was read")
		return
	}
	e, err := h.endpoints.Update(r.Context(), user.ID, r.PathValue("id"), req.input(), req.Version)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, toEndpointJSON(e))
}

// verifyEndpoint re-runs the verification handshake on demand. A failure
// here maps through mapError to endpoint.ErrNotVerified, whose message is
// the one place this package deliberately breaks from fixed error text: see
// respond.go for why the challenge failure text belongs in this response.
func (h *handler) verifyEndpoint(w http.ResponseWriter, r *http.Request) {
	user, ok := h.user(w, r)
	if !ok {
		return
	}
	e, err := h.endpoints.Verify(r.Context(), user.ID, r.PathValue("id"))
	if err != nil {
		h.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, toEndpointJSON(e))
}

func (h *handler) deleteEndpoint(w http.ResponseWriter, r *http.Request) {
	user, ok := h.user(w, r)
	if !ok {
		return
	}
	if err := h.endpoints.Delete(r.Context(), user.ID, r.PathValue("id")); err != nil {
		h.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// SigningKey is one published verification key: an id, an alg, and the
// base64-encoded public half of a websign.Signer. Never anything that could
// sign — see Config.SigningKeys.
type SigningKey struct {
	ID        string `json:"id"`
	Alg       string `json:"alg"`
	PublicKey string `json:"public_key"`
}

// webhookKeys answers GET /.well-known/mailvault-webhook-keys. It is
// unauthenticated on purpose: a receiver must be able to fetch the key that
// verifies our signatures before it has an account, and a public key is
// public. See router.go for why it sits outside every auth middleware.
func (h *handler) webhookKeys(w http.ResponseWriter, r *http.Request) {
	keys := h.signingKeys
	if keys == nil {
		keys = []SigningKey{}
	}
	writeJSON(w, http.StatusOK, struct {
		Keys []SigningKey `json:"keys"`
	}{Keys: keys})
}

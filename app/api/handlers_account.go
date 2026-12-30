package api

import (
	"net/http"
	"net/url"
	"time"

	"github.com/mailvault/mailvault/domain/account"
)

// userJSON is the wire shape of an account holder.
type userJSON struct {
	ID        string    `json:"id"`
	Email     string    `json:"email"`
	CreatedAt time.Time `json:"created_at"`
}

func toUserJSON(u account.User) userJSON {
	return userJSON{ID: u.ID, Email: u.Email, CreatedAt: u.CreatedAt}
}

// apiKeyJSON is the wire shape of an API key. APIKey holds the plaintext and
// is populated on exactly two responses — registration and key creation —
// because those are the only two moments the plaintext exists; `omitempty`
// keeps it out of every listing.
type apiKeyJSON struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	CreatedAt  time.Time  `json:"created_at"`
	LastUsedAt *time.Time `json:"last_used_at"`
	APIKey     string     `json:"api_key,omitempty"`
}

func toAPIKeyJSON(k account.APIKey) apiKeyJSON {
	return apiKeyJSON{ID: k.ID, Name: k.Name, CreatedAt: k.CreatedAt, LastUsedAt: k.LastUsedAt}
}

type registerRequest struct {
	Email string `json:"email"`
}

type registerResponse struct {
	User   userJSON `json:"user"`
	APIKey string   `json:"api_key"`
}

type meResponse struct {
	User userJSON `json:"user"`
}

type createKeyRequest struct {
	Name string `json:"name"`
}

// register creates an account and hands back its first key.
func (h *handler) register(w http.ResponseWriter, r *http.Request) {
	var req registerRequest
	if !h.decode(w, r, &req) {
		return
	}

	user, key, err := h.accounts.Register(r.Context(), req.Email)
	if err != nil {
		h.fail(w, r, err)
		return
	}

	writeJSON(w, http.StatusCreated, registerResponse{User: toUserJSON(user), APIKey: key})
}

// me returns the account the presented key belongs to.
func (h *handler) me(w http.ResponseWriter, r *http.Request) {
	user, ok := h.user(w, r)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, meResponse{User: toUserJSON(user)})
}

// listKeys returns the caller's non-revoked keys as a JSON array, oldest
// first, and never their plaintext.
//
// ?limit=<n> asks for a page of at most n, and ?cursor= continues from the
// Next-Cursor header of the page before, exactly as for addresses: see
// listAddresses and writePage. Without either the whole list is returned in
// one response, or refused when it does not fit in one. Nothing bounds how
// many keys an account creates, so that list has no bound either.
func (h *handler) listKeys(w http.ResponseWriter, r *http.Request) {
	user, ok := h.user(w, r)
	if !ok {
		return
	}

	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		writeError(w, http.StatusBadRequest, codeValidation, "the query string is malformed")
		return
	}
	limit, after, problem := pageQuery(query)
	if problem != "" {
		writeError(w, http.StatusBadRequest, codeValidation, problem)
		return
	}
	paged := query.Has("limit") || query.Has("cursor")

	// One more than the page holds: whether it comes back is whether there
	// is a next page, with no second query to count.
	keys, err := h.accounts.ListKeys(r.Context(), user.ID, account.KeyQuery{After: after, Limit: limit + 1})
	if err != nil {
		h.fail(w, r, err)
		return
	}

	page, next, err := pageOf(keys, limit,
		func(k account.APIKey) any { return toAPIKeyJSON(k) }, account.APIKey.Position)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	writePage(w, page, next, paged, "keys")
}

// createKey mints an additional key. The plaintext in this response is the
// only copy that will ever exist.
func (h *handler) createKey(w http.ResponseWriter, r *http.Request) {
	user, ok := h.user(w, r)
	if !ok {
		return
	}

	var req createKeyRequest
	if !h.decode(w, r, &req) {
		return
	}

	key, plaintext, err := h.accounts.CreateKey(r.Context(), user.ID, req.Name)
	if err != nil {
		h.fail(w, r, err)
		return
	}

	out := toAPIKeyJSON(key)
	out.APIKey = plaintext
	writeJSON(w, http.StatusCreated, out)
}

// revokeKey revokes one of the caller's keys, including the one in use.
//
// The account's last key is the exception: revoking it leaves an account
// nobody can sign in to, so it is refused with codeLastKey unless the request
// carries ?force=true. Force is not a second confirmation for its own sake.
// It is what keeps a leaked key revocable at once when it is the only one.
func (h *handler) revokeKey(w http.ResponseWriter, r *http.Request) {
	user, ok := h.user(w, r)
	if !ok {
		return
	}

	// Not r.URL.Query(), which drops the pairs it cannot decode: a mangled
	// force must not be read as "not forced" any more than as "forced".
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		writeError(w, http.StatusBadRequest, codeValidation, "the query string is malformed")
		return
	}
	force := false
	if values, present := query["force"]; present {
		if len(values) != 1 || (values[0] != "true" && values[0] != "false") {
			writeError(w, http.StatusBadRequest, codeValidation, "force must be true or false")
			return
		}
		force = values[0] == "true"
	}

	if err := h.accounts.RevokeKey(r.Context(), user.ID, r.PathValue("id"), force); err != nil {
		h.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

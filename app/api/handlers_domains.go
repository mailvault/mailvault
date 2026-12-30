package api

import (
	"errors"
	"net/http"
	"net/url"
	"time"

	"github.com/mailvault/mailvault/domain/routing"
	"github.com/mailvault/mailvault/internal/mailaddr"
)

// normalizedNameHeader carries, on a listing narrowed by ?name=, that name
// written the way a domain's name is stored: in lower case, without a root
// dot and, for a name outside ASCII, as Punycode. See listDomains.
const normalizedNameHeader = "Normalized-Name"

// dnsJSON is the record the owner has to publish. It is derived, not stored:
// routing.TXTName and routing.TXTValue are the same two functions
// VerifyDomain checks against, so the instructions can never drift from what
// verification actually looks for.
type dnsJSON struct {
	TXTName  string `json:"txt_name"`
	TXTValue string `json:"txt_value"`

	// MXHost is where this deployment receives mail, so a client can tell the
	// owner what MX record to publish. Empty when the deployment has not
	// declared one — see Config.MXHost for why a guess would be worse.
	MXHost string `json:"mx_host"`
}

// domainJSON is the wire shape of a claimed domain. The verification token
// appears only inside dns.txt_value, where it is a value the user is being
// asked to publish anyway.
type domainJSON struct {
	ID         string     `json:"id"`
	Domain     string     `json:"domain"`
	Status     string     `json:"status"`
	VerifiedAt *time.Time `json:"verified_at"`
	// TXTMissingSince is set on a verified domain whose TXT record the
	// server has stopped finding. It is a warning, not a penalty: the
	// domain stays verified unless another account then proves its own
	// record, which is what ContestedUntil reports.
	TXTMissingSince *time.Time `json:"txt_missing_since"`
	// ContestedUntil is set while another account's record is published
	// and this one's is not. No mail is delivered for the domain until the
	// record is back, and from this time on the domain goes to the other
	// account if it is still missing.
	ContestedUntil *time.Time `json:"contested_until"`
	CreatedAt      time.Time  `json:"created_at"`
	DNS            dnsJSON    `json:"dns"`
}

func toDomainJSON(d routing.Domain, mxHost string) domainJSON {
	return domainJSON{
		ID:              d.ID,
		Domain:          d.Name,
		Status:          d.Status,
		VerifiedAt:      d.VerifiedAt,
		TXTMissingSince: d.TXTMissingSince,
		ContestedUntil:  d.ContestedUntil,
		CreatedAt:       d.CreatedAt,
		DNS: dnsJSON{
			TXTName:  routing.TXTName(d.Name),
			TXTValue: routing.TXTValue(d.VerificationToken),
			MXHost:   mxHost,
		},
	}
}

type addDomainRequest struct {
	Domain string `json:"domain"`
}

// listDomains returns the caller's domains as a JSON array, oldest first.
//
// ?name=<domain> narrows the list to the claim on that name, which is how a
// client finds one domain without reading them all. The name is taken in
// any spelling AddDomain takes, and the Normalized-Name header of the answer
// says which stored name that is. A client is not asked to work it out:
// turning "bücher.test" into "xn--bcher-kva.test" takes the tables of IDNA,
// and a client with its own copy of that rule could disagree with this one
// about a name. With the header it can check that the domain it got is the
// one it asked for, and that the filter was applied at all.
//
// ?limit=<n> asks for a page of at most n, and ?cursor= continues from the
// Next-Cursor header of the page before, exactly as for addresses: see
// listAddresses and writePage. Without either the whole list is returned in
// one response, or refused when it does not fit in one.
func (h *handler) listDomains(w http.ResponseWriter, r *http.Request) {
	user, ok := h.user(w, r)
	if !ok {
		return
	}

	// Not r.URL.Query(), which drops the pairs it cannot decode: a lost
	// filter would answer with domains the caller did not ask about.
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		writeError(w, http.StatusBadRequest, codeValidation, "the query string is malformed")
		return
	}
	var q routing.DomainQuery
	if query.Has("name") {
		// Not every domain, which is what dropping the filter would answer.
		if query.Get("name") == "" {
			writeError(w, http.StatusBadRequest, codeValidation, "name must not be empty")
			return
		}
		name, err := mailaddr.NormalizeDomain(query.Get("name"))
		if err != nil {
			h.fail(w, r, routing.ErrInvalidDomain)
			return
		}
		q.Name = &name
	}
	limit, after, problem := pageQuery(query)
	if problem != "" {
		writeError(w, http.StatusBadRequest, codeValidation, problem)
		return
	}
	paged := query.Has("limit") || query.Has("cursor")

	// One more than the page holds: whether it comes back is whether there
	// is a next page, with no second query to count.
	q.After, q.Limit = after, limit+1
	domains, err := h.routing.ListDomains(r.Context(), user.ID, q)
	if err != nil {
		h.fail(w, r, err)
		return
	}

	page, next, err := pageOf(domains, limit,
		func(d routing.Domain) any { return toDomainJSON(d, h.mxHost) }, routing.Domain.Position)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	if q.Name != nil {
		w.Header().Set(normalizedNameHeader, *q.Name)
	}
	writePage(w, page, next, paged, "domains")
}

// addDomain claims a domain and returns the DNS record proving it.
func (h *handler) addDomain(w http.ResponseWriter, r *http.Request) {
	user, ok := h.user(w, r)
	if !ok {
		return
	}

	var req addDomainRequest
	if !h.decode(w, r, &req) {
		return
	}

	d, err := h.routing.AddDomain(r.Context(), user.ID, req.Domain)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, toDomainJSON(d, h.mxHost))
}

func (h *handler) getDomain(w http.ResponseWriter, r *http.Request) {
	user, ok := h.user(w, r)
	if !ok {
		return
	}

	d, err := h.routing.GetDomain(r.Context(), user.ID, r.PathValue("id"))
	if err != nil {
		h.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, toDomainJSON(d, h.mxHost))
}

func (h *handler) deleteDomain(w http.ResponseWriter, r *http.Request) {
	user, ok := h.user(w, r)
	if !ok {
		return
	}

	if err := h.routing.DeleteDomain(r.Context(), user.ID, r.PathValue("id")); err != nil {
		h.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// verifyDomain re-checks the TXT record. A failed check (422) and an
// unreachable resolver (503) are deliberately different statuses: only the
// first says anything about the domain.
func (h *handler) verifyDomain(w http.ResponseWriter, r *http.Request) {
	user, ok := h.user(w, r)
	if !ok {
		return
	}

	d, err := h.routing.VerifyDomain(r.Context(), user.ID, r.PathValue("id"))
	if err != nil {
		// routing.ErrDomainTaken means two different things depending on
		// which call produced it, and this is the only route where it is not
		// "you already added this domain": here the TXT record matched but
		// another account already holds the one verified claim on the name.
		// mapError's generic wording would send the caller hunting for a
		// duplicate of their own that does not exist, so this route says what
		// actually happened. The status and stable code are unchanged — only
		// the human-readable message differs.
		if errors.Is(err, routing.ErrDomainTaken) {
			writeError(w, http.StatusConflict, codeConflict,
				"another account has already verified this domain")
			return
		}
		h.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, toDomainJSON(d, h.mxHost))
}

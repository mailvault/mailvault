package mailvault

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

type addDomainRequest struct {
	Domain string `json:"domain"`
}

type addAddressRequest struct {
	DomainID string `json:"domain_id"`
	// LocalPart has no omitempty: a catch-all is an explicit null, and an
	// omitted field would be a validation error rather than a catch-all.
	LocalPart    *string  `json:"local_part"`
	Destinations []string `json:"destinations"`
	EndpointIDs  []string `json:"endpoint_ids"`
	InboxID      *string  `json:"inbox_id"`
}

type updateAddressRequest struct {
	Destinations []string `json:"destinations"`
	EndpointIDs  []string `json:"endpoint_ids"`
	InboxID      *string  `json:"inbox_id"`
	// Enabled has no omitempty for the same reason: the API rejects a body
	// that omits it, because PUT replaces the alias wholesale.
	Enabled bool `json:"enabled"`
	// Version is omitted when unset: the API refuses fields it does not
	// document, so a server that predates it would reject "version":0.
	Version int64 `json:"version,omitempty"`
}

// UpdateAddressOption adjusts one ReplaceAddress or UpdateAddress call.
type UpdateAddressOption func(*updateAddressRequest)

// IfAddressVersion makes an address update conditional on the address still
// being at version, the Address.Version of the address the edit was based
// on. If it has been edited since, the update fails with an *Error whose
// Code is CodeConflict and nothing is written.
//
// Use it whenever the arguments were built from an Address that was read:
// UpdateAddress replaces the whole alias, so sending back what was read
// undoes any edit made in between.
func IfAddressVersion(version int64) UpdateAddressOption {
	return func(req *updateAddressRequest) { req.Version = version }
}

// ListDomainsOptions narrows a listing of domains and says which page of it
// to read. A zero field is not sent.
type ListDomainsOptions struct {
	// Name narrows to the claim on exactly this name: one at most.
	Name string
	// Limit is the most domains to return; 0 asks for as many as the server
	// gives in one response. A page may hold fewer than Limit and still not
	// be the last: only DomainPage.NextCursor says.
	Limit int
	// Cursor is the NextCursor of the page before; empty starts at the
	// beginning. Send the same filters with it.
	Cursor string
}

// DomainPage is one page of a listing, oldest claim first. NextCursor is the
// Cursor of the page after it, and is empty on the last page.
type DomainPage struct {
	Domains    []Domain
	NextCursor string
}

// ListDomainsPage returns one page of the domains the caller has claimed.
//
// It always asks for a page by size. The request with no limit is answered
// with the whole list or, once that no longer fits in one response, refused.
func (c *Client) ListDomainsPage(ctx context.Context, o ListDomainsOptions) (DomainPage, error) {
	page, _, err := c.listDomainsPage(ctx, o)
	return page, err
}

// listDomainsPage is ListDomainsPage with the headers of the answer.
func (c *Client) listDomainsPage(ctx context.Context, o ListDomainsOptions) (DomainPage, http.Header, error) {
	q := pageQuery(o.Limit, o.Cursor)
	if o.Name != "" {
		q.Set("name", o.Name)
	}

	var page DomainPage
	var header http.Header
	req := request{method: http.MethodGet, path: "/v1/domains", query: q, respHeader: &header}
	if err := c.do(ctx, req, &page.Domains); err != nil {
		return DomainPage{}, nil, err
	}
	page.NextCursor = header.Get(nextCursorHeader)
	return page, header, nil
}

// ListDomains returns every domain the caller has claimed, oldest first,
// reading as many pages as that takes.
//
// The result is the whole list or an error, never part of it. A domain added
// or removed while the pages are read may or may not appear, and every other
// domain appears once.
func (c *Client) ListDomains(ctx context.Context) ([]Domain, error) {
	return everyPage(ctx, "domains", func(x Domain) string { return x.ID }, func(cursor string) ([]Domain, string, error) {
		page, err := c.ListDomainsPage(ctx, ListDomainsOptions{Cursor: cursor})
		return page.Domains, page.NextCursor, err
	})
}

// normalizedNameHeader is where the server says how it writes the name a
// listing of domains was narrowed to.
const normalizedNameHeader = "Normalized-Name"

// FindDomain returns the caller's claim on a domain name. found is false
// when the caller has not claimed it.
//
// The name may be written any way AddDomain takes it: in Unicode or as
// Punycode, in either case, with a root dot. All of them are one domain. A
// name no domain could have fails with an *Error whose Code is
// CodeValidation, as it does on AddDomain.
//
// It asks the server for that claim alone, so it costs the same on an
// account of ten domains and of ten thousand.
func (c *Client) FindDomain(ctx context.Context, name string) (d Domain, found bool, err error) {
	// For a name in ASCII this client knows how the server stores it:
	// lower case, without the root dot. That is the name sent and the name
	// compared below, so the check does not rest on the answer it checks.
	//
	// For any other name, bücher.test, the stored form is Punycode, which
	// takes the tables of IDNA to work out. This package imports nothing
	// outside the standard library and holds no second copy of that rule,
	// which could disagree with the server's about a name. The name is
	// sent as written, and the server's word is taken for how it is
	// stored: the Normalized-Name header of its answer.
	asked := strings.TrimSpace(name)
	ascii := isASCII(asked)
	if ascii {
		asked = strings.ToLower(strings.TrimSuffix(asked, "."))
	}
	if asked == "" {
		// An empty filter is no filter, and would be answered with every
		// domain of the account.
		return Domain{}, false, &Error{
			StatusCode: http.StatusBadRequest,
			Code:       CodeValidation,
			Message:    "domain is not a valid domain name",
		}
	}

	page, header, err := c.listDomainsPage(ctx, ListDomainsOptions{Name: asked})
	if err != nil {
		return Domain{}, false, err
	}
	stored := asked
	if !ascii {
		stored = header.Get(normalizedNameHeader)
		if stored == "" {
			return Domain{}, false, &Error{
				StatusCode: http.StatusOK,
				Code:       CodeInternal,
				Message:    "the server did not say how it stores the domain name asked for, so its answer cannot be checked",
			}
		}
	}

	// Checked, not assumed: a caller about to verify or remove what this
	// returns must get that domain or none, and a server or a proxy that
	// dropped the filter answers with some other.
	for _, d := range page.Domains {
		if d.Domain == stored {
			return d, true, nil
		}
	}
	return Domain{}, false, nil
}

// isASCII reports whether s holds no byte outside ASCII.
func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

// AddDomain claims a domain. The returned Domain carries the TXT record that
// proves ownership, in its DNS field.
func (c *Client) AddDomain(ctx context.Context, domain string) (Domain, error) {
	var out Domain
	err := c.do(ctx, request{
		method: http.MethodPost,
		path:   "/v1/domains",
		body:   addDomainRequest{Domain: domain},
	}, &out)
	if err != nil {
		return Domain{}, err
	}
	return out, nil
}

// GetDomain returns one claimed domain by id.
func (c *Client) GetDomain(ctx context.Context, id string) (Domain, error) {
	var out Domain
	err := c.do(ctx, request{method: http.MethodGet, path: "/v1/domains/" + url.PathEscape(id)}, &out)
	if err != nil {
		return Domain{}, err
	}
	return out, nil
}

// VerifyDomain re-checks the domain's TXT record and returns its new state.
// A missing record is CodeVerificationFailed; an unreachable resolver is
// CodeDNSUnavailable, and only the first says anything about the domain.
func (c *Client) VerifyDomain(ctx context.Context, id string) (Domain, error) {
	var out Domain
	err := c.do(ctx, request{
		method: http.MethodPost,
		path:   "/v1/domains/" + url.PathEscape(id) + "/verify",
	}, &out)
	if err != nil {
		return Domain{}, err
	}
	return out, nil
}

// DeleteDomain removes a domain and every address under it.
func (c *Client) DeleteDomain(ctx context.Context, id string) error {
	return c.do(ctx, request{method: http.MethodDelete, path: "/v1/domains/" + url.PathEscape(id)}, nil)
}

// ListAddressesOptions narrows a listing of addresses and says which page
// of it to read. A zero field is not sent.
type ListAddressesOptions struct {
	// DomainID narrows to one domain.
	DomainID string
	// LocalPart narrows to the aliases with exactly this local part: one
	// per domain at most.
	LocalPart string
	// CatchAll narrows to catch-alls when true, to aliases when false.
	CatchAll *bool
	// Limit is the most addresses to return; 0 asks for as many as the
	// server gives in one response. A page may hold fewer than Limit and
	// still not be the last: only AddressPage.NextCursor says.
	Limit int
	// Cursor is the NextCursor of the page before; empty starts at the
	// beginning. Send the same filters with it.
	Cursor string
}

// AddressPage is one page of a listing, oldest address first. NextCursor is
// the Cursor of the page after it, and is empty on the last page.
type AddressPage struct {
	Addresses  []Address
	NextCursor string
}

// ListAddressesPage returns one page of the caller's addresses.
//
// It always asks for a page by size. The request with no limit is the one
// from before pages existed, which the server answers with the whole list
// or, once that no longer fits in one response, refuses.
func (c *Client) ListAddressesPage(ctx context.Context, o ListAddressesOptions) (AddressPage, error) {
	q := pageQuery(o.Limit, o.Cursor)
	if o.DomainID != "" {
		q.Set("domain", o.DomainID)
	}
	if o.LocalPart != "" {
		q.Set("local_part", o.LocalPart)
	}
	if o.CatchAll != nil {
		q.Set("catch_all", strconv.FormatBool(*o.CatchAll))
	}

	var page AddressPage
	var header http.Header
	req := request{method: http.MethodGet, path: "/v1/addresses", query: q, respHeader: &header}
	if err := c.do(ctx, req, &page.Addresses); err != nil {
		return AddressPage{}, err
	}
	page.NextCursor = header.Get(nextCursorHeader)
	return page, nil
}

// ListAddresses returns all of the caller's addresses, oldest first, reading
// as many pages as that takes. An empty domainID means every domain.
//
// The result is the whole list or an error, never part of it. An address
// added or deleted while the pages are read may or may not appear, and every
// other address appears once.
func (c *Client) ListAddresses(ctx context.Context, domainID string) ([]Address, error) {
	return everyPage(ctx, "addresses", func(x Address) string { return x.ID }, func(cursor string) ([]Address, string, error) {
		page, err := c.ListAddressesPage(ctx, ListAddressesOptions{DomainID: domainID, Cursor: cursor})
		return page.Addresses, page.NextCursor, err
	})
}

// FindAddress returns one address of a domain by name: the alias with that
// local part, or the domain's catch-all when localPart is nil. found is
// false when the domain has no such address.
//
// It asks the server for that address alone, so it costs the same on a
// domain of ten addresses and of ten thousand.
func (c *Client) FindAddress(ctx context.Context, domainID string, localPart *string) (a Address, found bool, err error) {
	o := ListAddressesOptions{DomainID: domainID}
	var want string
	if localPart == nil {
		catchAll := true
		o.CatchAll = &catchAll
	} else {
		// As the server stores a local part, so the name sent is the name
		// compared below.
		want = strings.ToLower(strings.TrimSpace(*localPart))
		o.LocalPart = want
	}

	page, err := c.ListAddressesPage(ctx, o)
	if err != nil {
		return Address{}, false, err
	}
	// Checked, not assumed. A server from before these filters existed
	// ignores them and answers with every address of the domain, and the
	// first of those is not the one asked for: a caller about to edit or
	// delete what this returns must get that address or none.
	for _, a := range page.Addresses {
		switch {
		case localPart == nil && a.LocalPart == nil:
			return a, true, nil
		case localPart != nil && a.LocalPart != nil && strings.EqualFold(*a.LocalPart, want):
			return a, true, nil
		}
	}
	return Address{}, false, nil
}

// optionalID is nil for "", which the API reads as none.
func optionalID(id string) *string {
	if id == "" {
		return nil
	}
	return &id
}

// AddAddressInput describes a new alias. A nil LocalPart creates a catch-all,
// which can deliver only to endpoints and inboxes. An empty InboxID attaches no inbox.
type AddAddressInput struct {
	DomainID     string
	LocalPart    *string
	Destinations []string
	EndpointIDs  []string
	InboxID      string
}

// AddAddress is the positional form of CreateAddress retained for rc.1 clients.
func (c *Client) AddAddress(ctx context.Context, domainID string, localPart *string, destinations, endpointIDs []string, inboxID string) (Address, error) {
	return c.CreateAddress(ctx, AddAddressInput{
		DomainID: domainID, LocalPart: localPart, Destinations: destinations, EndpointIDs: endpointIDs, InboxID: inboxID,
	})
}

// CreateAddress creates an alias or a catch-all on a domain.
func (c *Client) CreateAddress(ctx context.Context, in AddAddressInput) (Address, error) {
	var out Address
	err := c.do(ctx, request{
		method: http.MethodPost,
		path:   "/v1/addresses",
		body: addAddressRequest{
			DomainID: in.DomainID, LocalPart: in.LocalPart,
			Destinations: in.Destinations, EndpointIDs: in.EndpointIDs, InboxID: optionalID(in.InboxID),
		},
	}, &out)
	if err != nil {
		return Address{}, err
	}
	return out, nil
}

// GetAddress returns one address by id.
func (c *Client) GetAddress(ctx context.Context, id string) (Address, error) {
	var out Address
	err := c.do(ctx, request{method: http.MethodGet, path: "/v1/addresses/" + url.PathEscape(id)}, &out)
	if err != nil {
		return Address{}, err
	}
	return out, nil
}

// UpdateAddressInput holds the complete editable state of an address.
// An empty InboxID detaches the inbox. Leaving Enabled false disables delivery.
type UpdateAddressInput struct {
	Destinations []string
	EndpointIDs  []string
	InboxID      string
	Enabled      bool
}

// UpdateAddress is the positional form of ReplaceAddress retained for rc.1 clients.
func (c *Client) UpdateAddress(ctx context.Context, id string, destinations, endpointIDs []string, inboxID string, enabled bool, opts ...UpdateAddressOption) (Address, error) {
	return c.ReplaceAddress(ctx, id, UpdateAddressInput{
		Destinations: destinations, EndpointIDs: endpointIDs, InboxID: inboxID, Enabled: enabled,
	}, opts...)
}

// ReplaceAddress replaces all editable fields. Pass IfAddressVersion to
// reject an update if the address has changed since it was read.
func (c *Client) ReplaceAddress(ctx context.Context, id string, in UpdateAddressInput, opts ...UpdateAddressOption) (Address, error) {
	body := updateAddressRequest{
		Destinations: in.Destinations, EndpointIDs: in.EndpointIDs, InboxID: optionalID(in.InboxID), Enabled: in.Enabled,
	}
	for _, opt := range opts {
		opt(&body)
	}
	var out Address
	err := c.do(ctx, request{
		method: http.MethodPut,
		path:   "/v1/addresses/" + url.PathEscape(id),
		body:   body,
	}, &out)
	if err != nil {
		return Address{}, err
	}
	return out, nil
}

// DeleteAddress removes an address, after which mail to it is rejected.
func (c *Client) DeleteAddress(ctx context.Context, id string) error {
	return c.do(ctx, request{method: http.MethodDelete, path: "/v1/addresses/" + url.PathEscape(id)}, nil)
}

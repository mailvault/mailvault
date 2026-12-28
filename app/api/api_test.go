package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mailvault/mailvault/domain/account"
	"github.com/mailvault/mailvault/domain/endpoint"
	"github.com/mailvault/mailvault/domain/forward"
	"github.com/mailvault/mailvault/domain/routing"
	"github.com/mailvault/mailvault/internal/agecrypt"
	"github.com/mailvault/mailvault/internal/listing"
	"github.com/stretchr/testify/require"
)

// parseAgeRecipient is the real age parser, which every endpoint use case in
// these tests is built with, exactly as the daemon builds its own. This
// package's endpoint tests need real validation to be meaningful: a fake
// that accepted every recipient behind handlers that accepted every
// recipient would make TestEndpoints_RejectBadInput vacuous.
func parseAgeRecipient(s string) error {
	_, err := agecrypt.ParseRecipient(s)
	return err
}

// testEndpointRecipient is a valid age X25519 recipient, used wherever a
// test needs an endpoint with encryption on.
const testEndpointRecipient = "age1ql3z7hjy54pw3hyww5ayyfg7zqgvc7w3j2elw8zmrj2kg5sfn9aqmcac8p"

// testTime is the single timestamp every fake stamps on the rows it makes,
// so a test can assert on a rendered time without freezing the clock.
var testTime = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// --- fakes ------------------------------------------------------------------

// fakeAccounts is a map-backed Accounts. It mints keys whose plaintext is
// derived from the key id so a test can map a token back to the id it should
// see in TouchKey without reaching into the map.
type fakeAccounts struct {
	mu      sync.Mutex
	seq     int
	users   map[string]account.User
	keys    map[string]account.APIKey
	tokens  map[string]string // plaintext key -> key id
	touched []string

	registerErr  error
	createKeyErr error
	listKeysErr  error
	panicOnCall  bool
}

func newFakeAccounts() *fakeAccounts {
	return &fakeAccounts{
		users:  map[string]account.User{},
		keys:   map[string]account.APIKey{},
		tokens: map[string]string{},
	}
}

// next returns the next id with the given prefix. Callers hold f.mu.
func (f *fakeAccounts) next(prefix string) string {
	f.seq++
	return fmt.Sprintf("%s-%d", prefix, f.seq)
}

// mint creates a key and its plaintext. Callers hold f.mu.
func (f *fakeAccounts) mint(userID, name string) (account.APIKey, string) {
	k := account.APIKey{ID: f.next("key"), UserID: userID, Name: name, CreatedAt: testTime}
	plaintext := account.KeyPrefix + k.ID
	f.keys[k.ID] = k
	f.tokens[plaintext] = k.ID
	return k, plaintext
}

// seedKeys gives userID n more keys, s0000 onwards, each created a second
// after the one before and all after the key the account registered with,
// with ids a cursor can carry.
func (f *fakeAccounts) seedKeys(userID string, n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range n {
		f.seq++
		k := account.APIKey{
			ID:        fmt.Sprintf("00000000-0000-4000-8000-%012d", f.seq),
			UserID:    userID,
			Name:      fmt.Sprintf("s%04d", i),
			CreatedAt: testTime.Add(time.Duration(i+1) * time.Second),
		}
		f.keys[k.ID] = k
	}
}

// setRegisterErr makes the next Register fail with err. It takes the lock so
// the race detector stays quiet about tests that flip it between requests.
func (f *fakeAccounts) setRegisterErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.registerErr = err
}

func (f *fakeAccounts) setPanic() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.panicOnCall = true
}

func (f *fakeAccounts) Register(_ context.Context, email string) (account.User, string, error) {
	f.mu.Lock()
	if f.panicOnCall {
		f.mu.Unlock()
		panic("fakeAccounts: boom")
	}
	defer f.mu.Unlock()
	if f.registerErr != nil {
		return account.User{}, "", f.registerErr
	}
	u := account.User{ID: f.next("user"), Email: strings.ToLower(email), CreatedAt: testTime}
	f.users[u.ID] = u
	_, plaintext := f.mint(u.ID, "default")
	return u, plaintext, nil
}

func (f *fakeAccounts) Authenticate(_ context.Context, key string) (account.User, account.APIKey, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id, ok := f.tokens[key]
	if !ok {
		return account.User{}, account.APIKey{}, account.ErrUnauthorized
	}
	k := f.keys[id]
	if k.RevokedAt != nil {
		return account.User{}, account.APIKey{}, account.ErrUnauthorized
	}
	return f.users[k.UserID], k, nil
}

func (f *fakeAccounts) TouchKey(_ context.Context, keyID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.touched = append(f.touched, keyID)
	return nil
}

func (f *fakeAccounts) CreateKey(_ context.Context, userID, name string) (account.APIKey, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.createKeyErr != nil {
		return account.APIKey{}, "", f.createKeyErr
	}
	k, plaintext := f.mint(userID, name)
	return k, plaintext, nil
}

func (f *fakeAccounts) ListKeys(_ context.Context, userID string, q account.KeyQuery) ([]account.APIKey, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.listKeysErr != nil {
		return nil, f.listKeysErr
	}
	out := []account.APIKey{}
	for _, k := range f.keys {
		if k.UserID == userID && k.RevokedAt == nil {
			out = append(out, k)
		}
	}
	return listing.Page(out, account.APIKey.Position, q.After, q.Limit), nil
}

func (f *fakeAccounts) RevokeKey(_ context.Context, userID, keyID string, force bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	k, ok := f.keys[keyID]
	if !ok || k.UserID != userID || k.RevokedAt != nil {
		return account.ErrKeyNotFound
	}
	live := 0
	for _, other := range f.keys {
		if other.UserID == userID && other.RevokedAt == nil {
			live++
		}
	}
	if live == 1 && !force {
		return account.ErrLastKey
	}
	now := testTime
	k.RevokedAt = &now
	f.keys[keyID] = k
	return nil
}

// keyIDFor maps a plaintext token back to its key id.
func (f *fakeAccounts) keyIDFor(token string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.tokens[token]
}

func (f *fakeAccounts) touchedKeys() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.touched...)
}

// fakeRouting is a map-backed Routing with per-method error overrides.
type fakeRouting struct {
	mu        sync.Mutex
	seq       int
	domains   map[string]routing.Domain
	addresses map[string]routing.Address

	addDomainErr  error
	verifyErr     error
	addAddressErr error
	updateErr     error

	listAddrCalled bool
	listAddrQuery  routing.AddressQuery
	// listDomainQueries is every query ListDomains was given.
	listDomainQueries []routing.DomainQuery

	// inboxID is the pointer the last AddAddress or UpdateAddress was given.
	inboxID *string
}

func (f *fakeRouting) setVerifyErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.verifyErr = err
}

func (f *fakeRouting) setAddAddressErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.addAddressErr = err
}

func newFakeRouting() *fakeRouting {
	return &fakeRouting{
		domains:   map[string]routing.Domain{},
		addresses: map[string]routing.Address{},
	}
}

func (f *fakeRouting) next(prefix string) string {
	f.seq++
	return fmt.Sprintf("%s-%d", prefix, f.seq)
}

func (f *fakeRouting) AddDomain(_ context.Context, userID, name string) (routing.Domain, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.addDomainErr != nil {
		return routing.Domain{}, f.addDomainErr
	}
	d := routing.Domain{
		ID:     f.next("dom"),
		UserID: userID,
		Name:   strings.ToLower(name),
		Status: routing.StatusPending,
		// A fixed token keeps the DNS instructions assertable.
		VerificationToken: "tok0123456789",
		CreatedAt:         testTime,
		UpdatedAt:         testTime,
	}
	f.domains[d.ID] = d
	return d, nil
}

// ListDomains keeps the listing order, the paging and the name filter of
// the real repository.
func (f *fakeRouting) ListDomains(_ context.Context, userID string, q routing.DomainQuery) ([]routing.Domain, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listDomainQueries = append(f.listDomainQueries, q)
	out := []routing.Domain{}
	for _, d := range f.domains {
		if d.UserID != userID || (q.Name != nil && d.Name != *q.Name) {
			continue
		}
		if q.After != nil && !q.After.Before(d.Position()) {
			continue
		}
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Position().Before(out[j].Position()) })
	if len(out) > q.Limit {
		out = out[:q.Limit]
	}
	return out, nil
}

func (f *fakeRouting) GetDomain(_ context.Context, userID, id string) (routing.Domain, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	d, ok := f.domains[id]
	if !ok || d.UserID != userID {
		return routing.Domain{}, routing.ErrNotFound
	}
	return d, nil
}

func (f *fakeRouting) DeleteDomain(_ context.Context, userID, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	d, ok := f.domains[id]
	if !ok || d.UserID != userID {
		return routing.ErrNotFound
	}
	delete(f.domains, id)
	return nil
}

func (f *fakeRouting) VerifyDomain(_ context.Context, userID, id string) (routing.Domain, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.verifyErr != nil {
		return routing.Domain{}, f.verifyErr
	}
	d, ok := f.domains[id]
	if !ok || d.UserID != userID {
		return routing.Domain{}, routing.ErrNotFound
	}
	now := testTime
	d.Status = routing.StatusVerified
	d.VerifiedAt = &now
	f.domains[id] = d
	return d, nil
}

func (f *fakeRouting) AddAddress(_ context.Context, userID, domainID string, localPart *string, destinations, endpointIDs []string, inboxID *string) (routing.Address, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.addAddressErr != nil {
		return routing.Address{}, f.addAddressErr
	}
	f.inboxID = inboxID
	d, ok := f.domains[domainID]
	if !ok || d.UserID != userID {
		return routing.Address{}, routing.ErrNotFound
	}
	a := routing.Address{
		ID:           f.next("addr"),
		DomainID:     domainID,
		Domain:       d.Name,
		LocalPart:    localPart,
		Destinations: destinations,
		EndpointIDs:  endpointIDs,
		InboxID:      inboxID,
		Enabled:      true,
		Version:      1,
		CreatedAt:    testTime,
		UpdatedAt:    testTime,
	}
	f.addresses[a.ID] = a
	return a, nil
}

// ListAddresses keeps the listing order and the paging of the real
// repository, and the domain filter. The other filters are only recorded:
// what they select is the repository's to get right, and its tests'.
func (f *fakeRouting) ListAddresses(_ context.Context, userID string, q routing.AddressQuery) ([]routing.Address, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listAddrCalled = true
	f.listAddrQuery = q
	out := []routing.Address{}
	for _, a := range f.addresses {
		if d, ok := f.domains[a.DomainID]; !ok || d.UserID != userID {
			continue
		}
		if q.DomainID != nil && a.DomainID != *q.DomainID {
			continue
		}
		if q.After != nil && !q.After.Before(a.Position()) {
			continue
		}
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Position().Before(out[j].Position()) })
	if len(out) > q.Limit {
		out = out[:q.Limit]
	}
	return out, nil
}

func (f *fakeRouting) GetAddress(_ context.Context, userID, id string) (routing.Address, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	a, ok := f.addresses[id]
	if !ok {
		return routing.Address{}, routing.ErrNotFound
	}
	if d, ok := f.domains[a.DomainID]; !ok || d.UserID != userID {
		return routing.Address{}, routing.ErrNotFound
	}
	return a, nil
}

func (f *fakeRouting) UpdateAddress(_ context.Context, userID, id string, c routing.AddressChange) (routing.Address, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.updateErr != nil {
		return routing.Address{}, f.updateErr
	}
	a, ok := f.addresses[id]
	if !ok {
		return routing.Address{}, routing.ErrNotFound
	}
	if d, ok := f.domains[a.DomainID]; !ok || d.UserID != userID {
		return routing.Address{}, routing.ErrNotFound
	}
	if c.IfVersion != 0 && c.IfVersion != a.Version {
		return routing.Address{}, routing.ErrVersionMismatch
	}
	a.Version++
	a.Destinations = c.Destinations
	a.EndpointIDs = c.EndpointIDs
	a.InboxID = c.InboxID
	f.inboxID = c.InboxID
	a.Enabled = c.Enabled
	a.UpdatedAt = testTime
	f.addresses[id] = a
	return a, nil
}

func (f *fakeRouting) DeleteAddress(_ context.Context, userID, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	a, ok := f.addresses[id]
	if !ok {
		return routing.ErrNotFound
	}
	if d, ok := f.domains[a.DomainID]; !ok || d.UserID != userID {
		return routing.ErrNotFound
	}
	delete(f.addresses, id)
	return nil
}

func (f *fakeRouting) listArgs() (called bool, domainID *string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.listAddrCalled, f.listAddrQuery.DomainID
}

// domainQueries is every query ListDomains was given.
func (f *fakeRouting) domainQueries() []routing.DomainQuery {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]routing.DomainQuery(nil), f.listDomainQueries...)
}

// listQuery is the query the last ListAddresses was given.
func (f *fakeRouting) listQuery() routing.AddressQuery {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.listAddrQuery
}

// seedDomains gives userID n claims, s0000.test onwards, all made at the
// same instant, with ids a cursor can carry.
func (f *fakeRouting) seedDomains(userID string, n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range n {
		f.seq++
		d := routing.Domain{
			ID:                fmt.Sprintf("00000000-0000-4000-8000-%012d", f.seq),
			UserID:            userID,
			Name:              fmt.Sprintf("s%04d.test", i),
			Status:            routing.StatusPending,
			VerificationToken: fmt.Sprintf("%064x", f.seq),
			CreatedAt:         testTime,
			UpdatedAt:         testTime,
		}
		f.domains[d.ID] = d
	}
}

// seedAddresses puts n aliases on domainID, s0000 onwards, all created at
// the same instant and each forwarding to destinations.
func (f *fakeRouting) seedAddresses(domainID string, n int, destinations []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range n {
		f.seq++
		lp := fmt.Sprintf("s%04d", i)
		a := routing.Address{
			ID:           fmt.Sprintf("00000000-0000-4000-8000-%012d", f.seq),
			DomainID:     domainID,
			Domain:       f.domains[domainID].Name,
			LocalPart:    &lp,
			Destinations: destinations,
			Enabled:      true,
			Version:      1,
			CreatedAt:    testTime,
			UpdatedAt:    testTime,
		}
		f.addresses[a.ID] = a
	}
}

// fakeResolver is a map-backed forward.Repository. It is keyed exactly the
// way forward.UseCase.Resolve and the internal resolve handler both key it:
// "localPart@domain", already normalised — TestInternalResolve_
// NormalisesAndValidates is what proves the handler normalises before this
// map ever sees a lookup. A key with no entry behaves like an unknown
// recipient (forward.ErrRecipientNotFound), matching the real repository's
// "no route" outcome rather than panicking on a test's missing setup.
type fakeResolver struct {
	mu     sync.Mutex
	routes map[string]any // forward.Route on success, error on failure
}

func newFakeResolver() *fakeResolver {
	return &fakeResolver{routes: map[string]any{}}
}

// set registers the outcome ResolveRecipient should produce for
// "localPart@domain": pass a forward.Route for success or an error
// (typically one of the three forward sentinels) for failure.
func (f *fakeResolver) set(localPart, domain string, outcome any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.routes[localPart+"@"+domain] = outcome
}

func (f *fakeResolver) ResolveRecipient(_ context.Context, domain, localPart string) (forward.Route, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch v := f.routes[localPart+"@"+domain].(type) {
	case forward.Route:
		return v, nil
	case error:
		return forward.Route{}, v
	default:
		return forward.Route{}, forward.ErrRecipientNotFound
	}
}

// healthCall is one recorded RecordOutcome invocation, captured so a test
// can assert on exactly what the handler forwarded.
type healthCall struct {
	Version    int64
	EndpointID string
	OK         bool
	Reason     string
	At         time.Time
}

// fakeHealthRecorder is a slice-backed EndpointHealthRecorder, mirroring
// fakeResolver's shape: every call is captured, and setErr lets a test force
// the next call (and every call after it) to fail, the same way
// fakeRouting's per-method error fields do.
type fakeHealthRecorder struct {
	mu    sync.Mutex
	calls []healthCall
	err   error
}

func newFakeHealthRecorder() *fakeHealthRecorder {
	return &fakeHealthRecorder{}
}

func (f *fakeHealthRecorder) RecordOutcome(_ context.Context, endpointID string, version int64, ok bool, reason string, at time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return f.err
	}
	f.calls = append(f.calls, healthCall{EndpointID: endpointID, Version: version, OK: ok, Reason: reason, At: at})
	return nil
}

func (f *fakeHealthRecorder) setErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
}

// callsFor returns every recorded call for endpointID, in call order.
func (f *fakeHealthRecorder) callsFor(endpointID string) []healthCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []healthCall
	for _, c := range f.calls {
		if c.EndpointID == endpointID {
			out = append(out, c)
		}
	}
	return out
}

// count returns how many calls have been recorded in total, so a test can
// assert that a rejected request never reached RecordOutcome at all.
func (f *fakeHealthRecorder) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

// fakeEndpointRepo is a minimal, map-backed endpoint.Repository. It exists so
// this package's tests can wire the REAL endpoint.UseCase (see newEndpoints
// below) rather than hand-rolling a second implementation of its validation
// rules — a Store that validated nothing behind handlers that validated
// nothing would make TestEndpoints_RejectBadInput vacuous. Mirrors
// domain/endpoint/usecase_test.go's own fakeRepo.
type fakeEndpointRepo struct {
	mu    sync.Mutex
	seq   int
	items map[string]endpoint.Endpoint
}

func newFakeEndpointRepo() *fakeEndpointRepo {
	return &fakeEndpointRepo{items: map[string]endpoint.Endpoint{}}
}

func (f *fakeEndpointRepo) Create(_ context.Context, e endpoint.Endpoint) (endpoint.Endpoint, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, x := range f.items {
		if x.UserID == e.UserID && x.Name == e.Name {
			return endpoint.Endpoint{}, endpoint.ErrNameTaken
		}
	}
	f.seq++
	e.ID = fmt.Sprintf("ep-%d", f.seq)
	e.Version = 1
	e.CreatedAt, e.UpdatedAt = testTime, testTime
	f.items[e.ID] = e
	return e, nil
}

// seed gives userID n endpoints, s0000 onwards, each created a second after
// the one before, with ids a cursor can carry and urls of urlBytes bytes.
func (f *fakeEndpointRepo) seed(userID string, n, urlBytes int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	const base = "https://hooks.example.test/"
	for i := range n {
		f.seq++
		at := testTime.Add(time.Duration(i) * time.Second)
		e := endpoint.Endpoint{
			ID:          fmt.Sprintf("00000000-0000-4000-8000-%012d", f.seq),
			UserID:      userID,
			Name:        fmt.Sprintf("s%04d", i),
			URL:         base + strings.Repeat("p", max(urlBytes-len(base), 1)),
			Format:      endpoint.FormatRaw,
			State:       endpoint.StatePending,
			VerifyToken: fmt.Sprintf("%064x", f.seq),
			Version:     1,
			CreatedAt:   at,
			UpdatedAt:   at,
		}
		f.items[e.ID] = e
	}
}

func (f *fakeEndpointRepo) List(_ context.Context, userID string, q endpoint.Query) ([]endpoint.Endpoint, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := []endpoint.Endpoint{}
	for _, e := range f.items {
		if e.UserID == userID {
			out = append(out, e)
		}
	}
	return listing.Page(out, endpoint.Endpoint.Position, q.After, q.Limit), nil
}

func (f *fakeEndpointRepo) Get(_ context.Context, userID, id string) (endpoint.Endpoint, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	e, ok := f.items[id]
	if !ok || e.UserID != userID {
		return endpoint.Endpoint{}, endpoint.ErrNotFound
	}
	return e, nil
}

func (f *fakeEndpointRepo) GetByName(_ context.Context, userID, name string) (endpoint.Endpoint, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, e := range f.items {
		if e.UserID == userID && e.Name == name {
			return e, nil
		}
	}
	return endpoint.Endpoint{}, endpoint.ErrNotFound
}

func (f *fakeEndpointRepo) Update(_ context.Context, userID, id string, in endpoint.Change) (endpoint.Endpoint, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	e, ok := f.items[id]
	if !ok || e.UserID != userID {
		return endpoint.Endpoint{}, endpoint.ErrNotFound
	}
	if in.IfVersion != 0 && in.IfVersion != e.Version {
		return endpoint.Endpoint{}, endpoint.ErrVersionMismatch
	}
	if e.URL != in.URL {
		e.ConsecutiveFailures, e.LastError, e.LastSuccessAt, e.LastFailureAt = 0, "", nil, nil
		e.State, e.VerifyToken, e.VerifiedAt = endpoint.StatePending, in.Token, nil
	}
	e.URL, e.AgeRecipient, e.Encrypt, e.Format = in.URL, in.AgeRecipient, in.Encrypt, in.Format
	e.Version++
	e.UpdatedAt = testTime
	f.items[id] = e
	return e, nil
}

func (f *fakeEndpointRepo) Delete(_ context.Context, userID, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	e, ok := f.items[id]
	if !ok || e.UserID != userID {
		return endpoint.ErrNotFound
	}
	delete(f.items, id)
	return nil
}

func (f *fakeEndpointRepo) MarkVerified(_ context.Context, id, url, token string, at time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	e, ok := f.items[id]
	if !ok {
		return endpoint.ErrNotFound
	}
	if e.URL != url || e.VerifyToken != token {
		return endpoint.ErrVerificationStale
	}
	e.State, e.VerifiedAt = endpoint.StateVerified, &at
	f.items[id] = e
	return nil
}

func (f *fakeEndpointRepo) RecordOutcome(_ context.Context, id string, version int64, ok bool, reason string, at time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	e, found := f.items[id]
	if !found {
		return endpoint.ErrNotFound
	}
	if version == 0 {
		version = 1
	}
	if version != e.Version {
		return nil
	}
	if ok {
		e.ConsecutiveFailures, e.LastError, e.LastSuccessAt = 0, "", &at
	} else {
		e.ConsecutiveFailures++
		e.LastError, e.LastFailureAt = reason, &at
	}
	f.items[id] = e
	return nil
}

// fakeEndpointChallenger always succeeds: this package tests the HTTP layer,
// not the verification handshake, which domain/endpoint already tests on
// its own.
type fakeEndpointChallenger struct{}

func (fakeEndpointChallenger) Challenge(context.Context, string, string, string) error { return nil }

// fakeEndpointURLChecker always passes, for the same reason — and so a test
// URL like "https://h.test/m" never depends on real DNS.
type fakeEndpointURLChecker struct{}

func (fakeEndpointURLChecker) CheckURL(context.Context, string) error { return nil }

// newEndpoints builds the real endpoint.UseCase around a fresh in-memory
// repo, so TestEndpoints_RejectBadInput exercises the actual validation
// rules rather than a second copy of them.
func newEndpoints() EndpointService {
	return endpointsOver(newFakeEndpointRepo())
}

// endpointsOver is newEndpoints around a repo the test keeps, to put
// endpoints in it without a request for each.
func endpointsOver(repo *fakeEndpointRepo) EndpointService {
	return endpoint.New(repo, fakeEndpointChallenger{}, fakeEndpointURLChecker{}, parseAgeRecipient, testLogger())
}

// --- harness ----------------------------------------------------------------

type testServer struct {
	*httptest.Server
	accounts  *fakeAccounts
	routing   *fakeRouting
	endpoints *fakeEndpointRepo
	resolver  *fakeResolver
	health    *fakeHealthRecorder
}

// newTestServer builds a server with a non-nil fake resolver and a non-nil
// fake health recorder already wired in, so any test can reach /internal/*
// simply by setting cfg.InternalToken and populating ts.resolver / ts.health.
// The handful of tests proving the *absence* of one internal route when its
// own collaborator is not supplied use newTestServerNoResolver or
// newTestServerNoHealthRecorder instead, since those need a literal nil
// passed to NewRouter, not a non-nil fake with nothing recorded.
func newTestServer(t *testing.T, cfg Config) *testServer {
	t.Helper()
	accounts := newFakeAccounts()
	routes := newFakeRouting()
	resolver := newFakeResolver()
	health := newFakeHealthRecorder()
	endpoints := newFakeEndpointRepo()
	srv := httptest.NewServer(NewRouter(cfg, Services{Accounts: accounts, Routing: routes, Resolver: resolver, EndpointHealth: health, Endpoints: endpointsOver(endpoints)}, testLogger()))
	t.Cleanup(srv.Close)
	return &testServer{Server: srv, accounts: accounts, routing: routes, endpoints: endpoints, resolver: resolver, health: health}
}

// newTestServerNoResolver builds a server with a literal nil resolver, for
// TestInternalResolve_NotMountedWithoutResolver.
func newTestServerNoResolver(t *testing.T, cfg Config) *testServer {
	t.Helper()
	accounts := newFakeAccounts()
	routes := newFakeRouting()
	health := newFakeHealthRecorder()
	srv := httptest.NewServer(NewRouter(cfg, Services{Accounts: accounts, Routing: routes, EndpointHealth: health, Endpoints: newEndpoints()}, testLogger()))
	t.Cleanup(srv.Close)
	return &testServer{Server: srv, accounts: accounts, routing: routes, health: health}
}

// newTestServerNoHealthRecorder builds a server with a literal nil health
// recorder, for TestInternalEndpointHealth_NotMountedWithoutRecorder — the
// health-route mirror of newTestServerNoResolver above.
func newTestServerNoHealthRecorder(t *testing.T, cfg Config) *testServer {
	t.Helper()
	accounts := newFakeAccounts()
	routes := newFakeRouting()
	resolver := newFakeResolver()
	srv := httptest.NewServer(NewRouter(cfg, Services{Accounts: accounts, Routing: routes, Resolver: resolver, Endpoints: newEndpoints()}, testLogger()))
	t.Cleanup(srv.Close)
	return &testServer{Server: srv, accounts: accounts, routing: routes, resolver: resolver}
}

// request issues one request. A string body is sent verbatim (for malformed
// JSON); anything else is marshalled.
func (ts *testServer) request(t *testing.T, method, path string, headers map[string]string, body any) (int, []byte) {
	t.Helper()
	var rdr io.Reader
	switch b := body.(type) {
	case nil:
	case string:
		rdr = strings.NewReader(b)
	default:
		raw, err := json.Marshal(b)
		require.NoError(t, err)
		rdr = bytes.NewReader(raw)
	}

	req, err := http.NewRequestWithContext(context.Background(), method, ts.URL+path, rdr)
	require.NoError(t, err)
	if rdr != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}

	resp, err := ts.Client().Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	out, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, out
}

func (ts *testServer) raw(t *testing.T, method, path, token string, body any) (int, []byte) {
	t.Helper()
	headers := map[string]string{}
	if token != "" {
		headers["Authorization"] = "Bearer " + token
	}
	return ts.request(t, method, path, headers, body)
}

func (ts *testServer) do(t *testing.T, method, path, token string, body any) (int, map[string]any) {
	t.Helper()
	status, raw := ts.raw(t, method, path, token, body)
	if len(bytes.TrimSpace(raw)) == 0 {
		return status, nil
	}
	var out map[string]any
	require.NoError(t, json.Unmarshal(raw, &out), "body: %s", raw)
	return status, out
}

func (ts *testServer) doList(t *testing.T, method, path, token string, body any) (int, []map[string]any) {
	t.Helper()
	status, raw := ts.raw(t, method, path, token, body)
	var out []map[string]any
	require.NoError(t, json.Unmarshal(raw, &out), "body: %s", raw)
	return status, out
}

// registerUser registers email and returns its plaintext API key.
func (ts *testServer) registerUser(t *testing.T, email string) string {
	t.Helper()
	status, body := ts.do(t, http.MethodPost, "/v1/register", "", map[string]any{"email": email})
	require.Equal(t, http.StatusCreated, status)
	key, ok := body["api_key"].(string)
	require.True(t, ok, "api_key missing from register response: %v", body)
	return key
}

// addDomain registers a domain and returns its id.
func (ts *testServer) addDomain(t *testing.T, token, name string) string {
	t.Helper()
	status, body := ts.do(t, http.MethodPost, "/v1/domains", token, map[string]any{"domain": name})
	require.Equal(t, http.StatusCreated, status)
	id, ok := body["id"].(string)
	require.True(t, ok, "id missing from domain response: %v", body)
	return id
}

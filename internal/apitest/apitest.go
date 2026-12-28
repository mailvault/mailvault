// Package apitest runs the real management API over an in-memory store, so a
// client or CLI test exercises the true routing, middleware, status codes and
// error envelope without a database.
//
// It is deliberately not a mock of the HTTP layer: app/api's handlers, its
// auth middleware and its error mapping are the production ones, and only the
// account and routing interfaces behind them are replaced. A change to a route or a
// status code therefore breaks the tests that depend on it, which is the
// entire reason this exists rather than a hand-written fake client.
//
// The store implements enough of each use case's behaviour to produce the
// outcomes a client must handle — taken emails, unknown ids, occupied local
// parts, failed verification — and no more. It is not a second implementation
// of the domain rules and must not grow into one.
package apitest

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"log/slog"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/mailvault/mailvault/app/api"
	"github.com/mailvault/mailvault/domain/account"
	"github.com/mailvault/mailvault/domain/endpoint"
	"github.com/mailvault/mailvault/domain/inbox"
	"github.com/mailvault/mailvault/domain/routing"
	"github.com/mailvault/mailvault/internal/agecrypt"
	"github.com/mailvault/mailvault/internal/listing"
	"github.com/mailvault/mailvault/internal/mailaddr"
)

// The two verification outcomes a test can force, re-exported so a caller
// does not have to import domain/routing just to drive them.
var (
	ErrVerificationFailed = routing.ErrVerificationFailed
	ErrDNSUnavailable     = routing.ErrDNSUnavailable
)

// Contested is the third: the record was found, but another account holds
// the domain and the contest cannot be settled before until.
func Contested(until time.Time) error { return &routing.ContestedError{Until: until} }

// Config is the API's deployment configuration, aliased for the same reason:
// a CLI test should be able to stand up a server without importing app/api,
// which app/cli is otherwise forbidden to depend on. An alias rather than a
// wrapper, so it stays the same type api.NewRouter takes.
type Config = api.Config

// InboxConfig bounds the inboxes of a server started with NewWith.
type InboxConfig = inbox.Config

// baseTime makes timestamps deterministic, so table output is stable across
// runs and a test can assert on a rendered row.
var baseTime = time.Date(2026, 9, 7, 10, 0, 0, 0, time.UTC)

// Store is the in-memory state behind the API. Every method is safe for
// concurrent use: the handlers run on the server's goroutines.
type Store struct {
	mu sync.Mutex

	users     map[string]account.User
	emails    map[string]string // email -> user id
	keys      map[string]account.APIKey
	plaintext map[string]string // plaintext key -> key id
	firstKey  map[string]string // email -> plaintext of the registration key
	domains   map[string]routing.Domain
	addresses map[string]routing.Address
	endpoints map[string]endpoint.Endpoint
	inboxes   map[string]*storedInbox

	// inboxUC is the real inbox use case, over this store.
	inboxUC *inbox.UseCase

	// verifyErr, when non-nil, is what VerifyDomain returns instead of
	// succeeding, so a test can drive the two failures that matter: a missing
	// TXT record and an unreachable resolver.
	verifyErr error

	clock time.Time
}

// New starts a server with the default inbox limits, polling often enough that
// a waiting test is not slow. See NewWith.
func New(cfg Config) (*httptest.Server, *Store) {
	return NewWith(cfg, InboxConfig{
		MaxMessageBytes: 5 << 20,
		MaxMessages:     1000,
		MaxBytes:        100 << 20,
		Retention:       7 * 24 * time.Hour,
		MaxWait:         30 * time.Second,
		PollInterval:    10 * time.Millisecond,
		MaxWaitsPerUser: 20,
		MaxPerUser:      10,
	})
}

// NewWith starts a server running the real api.NewRouter over a fresh store.
// The caller closes the server.
//
// The resolver and health-recorder arguments are both nil and cfg.InternalToken
// is whatever the caller passes: with an empty token the /internal/v1/*
// routes stay unmounted, which is what a client of the public API should see.
//
// /v1/endpoints is mounted behind the REAL endpoint.UseCase, wrapped around
// this Store — not a second, hand-rolled copy of its validation rules. A
// Store that validated nothing behind handlers that validate nothing would
// make a client's bad-input tests pass for the wrong reason. The Challenger
// always succeeds and the URLChecker always passes: this package tests the
// CLI's use of the wire protocol, not the verification handshake or egress
// policy, which domain/endpoint and internal/egress already test on their
// own. The endpoint use case is built with the real age parser for the
// same reason — it fails closed without one, and an apitest server that
// forgot this would reject every age recipient for a reason that has
// nothing to do with whatever it is actually testing.
//
// /v1/inboxes is likewise the real inbox.UseCase, built from ic with its
// ValidateRecipient wired to the age parser.
// parseAgeRecipient is the validator the daemon gives both use cases.
func parseAgeRecipient(s string) error {
	_, err := agecrypt.ParseRecipient(s)
	return err
}

func NewWith(cfg Config, ic InboxConfig) (*httptest.Server, *Store) {

	s := &Store{
		users:     map[string]account.User{},
		emails:    map[string]string{},
		keys:      map[string]account.APIKey{},
		plaintext: map[string]string{},
		firstKey:  map[string]string{},
		domains:   map[string]routing.Domain{},
		addresses: map[string]routing.Address{},
		endpoints: map[string]endpoint.Endpoint{},
		inboxes:   map[string]*storedInbox{},
		clock:     baseTime,
	}
	log := slog.New(slog.DiscardHandler)
	endpoints := endpoint.New(s, alwaysSucceedsChallenger{}, alwaysPassesURLChecker{}, parseAgeRecipient, log)

	ic.ValidateRecipient = parseAgeRecipient
	s.inboxUC = inbox.New(inboxRepo{s}, ic, log)

	if cfg.SigningKeys == nil {
		cfg.SigningKeys = []api.SigningKey{signingKey()}
	}

	h := api.NewRouter(cfg, api.Services{Accounts: s, Routing: s, Endpoints: endpoints, Inboxes: s.inboxUC}, log)
	return httptest.NewServer(h), s
}

// alwaysSucceedsChallenger satisfies endpoint.Challenger without a network:
// every endpoint this Store creates comes back verified immediately, which
// is what lets a CLI test assert on the shape of a verified endpoint without
// standing up a real HTTP receiver.
type alwaysSucceedsChallenger struct{}

func (alwaysSucceedsChallenger) Challenge(context.Context, string, string, string) error {
	return nil
}

// alwaysPassesURLChecker satisfies endpoint.URLChecker without a network,
// for the same reason: this package tests the wire protocol, not egress
// policy.
type alwaysPassesURLChecker struct{}

func (alwaysPassesURLChecker) CheckURL(context.Context, string) error { return nil }

// signingKey mints one real Ed25519 key pair and returns its public half, so
// GET /.well-known/mailvault-webhook-keys has something to serve. A fresh
// key per server is fine: nothing in the CLI signs or verifies against it,
// this only needs to exist and decode to 32 bytes.
func signingKey() api.SigningKey {
	pub, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		panic("apitest: generating signing key: " + err.Error())
	}
	return api.SigningKey{
		ID:        "apitest",
		Alg:       "ed25519",
		PublicKey: base64.StdEncoding.EncodeToString(pub),
	}
}

// SetVerifyError makes every later VerifyDomain return err. Pass nil to go
// back to verifying successfully.
func (s *Store) SetVerifyError(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.verifyErr = err
}

// RegistrationKey returns the plaintext key handed out when email registered,
// so a test can authenticate without re-reading the registration response.
// SetDomainRecord sets what the server knows about a domain's TXT record:
// since when it has been missing, and until when the claim is contested.
// Verification here never looks at DNS, so this is the only way a test gets
// a holder into either state.
func (s *Store) SetDomainRecord(id string, missingSince, contestedUntil *time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d := s.domains[id]
	d.TXTMissingSince, d.ContestedUntil = missingSince, contestedUntil
	s.domains[id] = d
}

// SetDomainStatus sets a domain's verification status outright, for the
// ones VerifyDomain here never produces.
func (s *Store) SetDomainStatus(id, status string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d := s.domains[id]
	d.Status = status
	s.domains[id] = d
}

func (s *Store) RegistrationKey(email string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.firstKey[strings.ToLower(email)]
}

// tick returns a fresh, monotonically increasing timestamp.
func (s *Store) tick() time.Time {
	s.clock = s.clock.Add(time.Second)
	return s.clock
}

// newID returns a random UUID, matching the id format the real schema
// produces with gen_random_uuid().
func newID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("apitest: " + err.Error())
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// --- api.Accounts ---------------------------------------------------------

func (s *Store) Register(_ context.Context, email string) (account.User, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	email = strings.ToLower(strings.TrimSpace(email))
	if !strings.Contains(email, "@") || strings.HasPrefix(email, "@") || strings.HasSuffix(email, "@") {
		return account.User{}, "", account.ErrInvalidEmail
	}
	if _, taken := s.emails[email]; taken {
		return account.User{}, "", account.ErrEmailTaken
	}

	u := account.User{ID: newID(), Email: email, CreatedAt: s.tick()}
	s.users[u.ID] = u
	s.emails[email] = u.ID

	plain := s.mintKey(u.ID, "default")
	s.firstKey[email] = plain
	return u, plain, nil
}

// mintKey records a new key for userID and returns its plaintext. The caller
// holds the lock.
func (s *Store) mintKey(userID, name string) string {
	k := account.APIKey{ID: newID(), UserID: userID, Name: name, CreatedAt: s.tick()}
	plain := "mv_" + newID()
	s.keys[k.ID] = k
	s.plaintext[plain] = k.ID
	return plain
}

func (s *Store) Authenticate(_ context.Context, key string) (account.User, account.APIKey, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	id, ok := s.plaintext[key]
	if !ok {
		return account.User{}, account.APIKey{}, account.ErrUnauthorized
	}
	k := s.keys[id]
	if k.RevokedAt != nil {
		return account.User{}, account.APIKey{}, account.ErrUnauthorized
	}
	return s.users[k.UserID], k, nil
}

func (s *Store) TouchKey(_ context.Context, keyID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	k, ok := s.keys[keyID]
	if !ok {
		return account.ErrKeyNotFound
	}
	t := s.tick()
	k.LastUsedAt = &t
	s.keys[keyID] = k
	return nil
}

func (s *Store) CreateKey(_ context.Context, userID, name string) (account.APIKey, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if name == "" || len(name) > 100 {
		return account.APIKey{}, "", account.ErrInvalidKeyName
	}
	plain := s.mintKey(userID, name)
	return s.keys[s.plaintext[plain]], plain, nil
}

func (s *Store) ListKeys(_ context.Context, userID string, q account.KeyQuery) ([]account.APIKey, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var out []account.APIKey
	for _, k := range s.keys {
		if k.UserID == userID && k.RevokedAt == nil {
			out = append(out, k)
		}
	}
	return listing.Page(out, account.APIKey.Position, q.After, q.Limit), nil
}

func (s *Store) RevokeKey(_ context.Context, userID, keyID string, force bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	k, ok := s.keys[keyID]
	if !ok || k.UserID != userID || k.RevokedAt != nil {
		return account.ErrKeyNotFound
	}
	live := 0
	for _, other := range s.keys {
		if other.UserID == userID && other.RevokedAt == nil {
			live++
		}
	}
	if live == 1 && !force {
		return account.ErrLastKey
	}
	t := s.tick()
	k.RevokedAt = &t
	s.keys[keyID] = k
	return nil
}

// --- api.Routing ----------------------------------------------------------

func (s *Store) AddDomain(_ context.Context, userID, name string) (routing.Domain, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Written the way the real use case writes it, by the same function: a
	// fake with a rule of its own lets a client pass here and fail against
	// the server.
	name, err := mailaddr.NormalizeDomain(name)
	if err != nil || !strings.Contains(name, ".") {
		return routing.Domain{}, routing.ErrInvalidDomain
	}
	for _, d := range s.domains {
		if d.Name == name {
			return routing.Domain{}, routing.ErrDomainTaken
		}
	}

	d := routing.Domain{
		ID:                newID(),
		UserID:            userID,
		Name:              name,
		Status:            routing.StatusPending,
		VerificationToken: newID(),
		CreatedAt:         s.tick(),
	}
	d.UpdatedAt = d.CreatedAt
	s.domains[d.ID] = d
	return d, nil
}

func (s *Store) ListDomains(_ context.Context, userID string, q routing.DomainQuery) ([]routing.Domain, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var out []routing.Domain
	for _, d := range s.domains {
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

// domainFor returns the caller's domain. The caller holds the lock.
func (s *Store) domainFor(userID, id string) (routing.Domain, error) {
	d, ok := s.domains[id]
	if !ok || d.UserID != userID {
		return routing.Domain{}, routing.ErrNotFound
	}
	return d, nil
}

func (s *Store) GetDomain(_ context.Context, userID, id string) (routing.Domain, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.domainFor(userID, id)
}

func (s *Store) DeleteDomain(_ context.Context, userID, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, err := s.domainFor(userID, id); err != nil {
		return err
	}
	delete(s.domains, id)
	for aid, a := range s.addresses {
		if a.DomainID == id {
			delete(s.addresses, aid)
		}
	}
	return nil
}

func (s *Store) VerifyDomain(_ context.Context, userID, id string) (routing.Domain, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	d, err := s.domainFor(userID, id)
	if err != nil {
		return routing.Domain{}, err
	}
	if s.verifyErr != nil {
		return routing.Domain{}, s.verifyErr
	}
	t := s.tick()
	d.Status = routing.StatusVerified
	d.VerifiedAt = &t
	d.UpdatedAt = t
	s.domains[id] = d
	return d, nil
}

func (s *Store) AddAddress(_ context.Context, userID, domainID string, localPart *string, destinations, endpointIDs []string, inboxID *string) (routing.Address, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	d, err := s.domainFor(userID, domainID)
	if err != nil {
		return routing.Address{}, err
	}
	if localPart == nil && len(destinations) > 0 {
		return routing.Address{}, routing.ErrCatchAllDestinations
	}
	eps, err := validateEndpointIDs(endpointIDs)
	if err != nil {
		return routing.Address{}, err
	}
	box, err := s.sinkInbox(userID, inboxID, len(destinations)+len(eps))
	if err != nil {
		return routing.Address{}, err
	}
	if len(destinations) > routing.MaxDestinations {
		return routing.Address{}, routing.ErrTooManyDestinations
	}

	var lp *string
	if localPart != nil {
		v := strings.ToLower(*localPart)
		lp = &v
	}
	for _, a := range s.addresses {
		if a.DomainID != domainID {
			continue
		}
		if (a.LocalPart == nil) == (lp == nil) && (lp == nil || *a.LocalPart == *lp) {
			return routing.Address{}, routing.ErrAddressTaken
		}
	}

	a := routing.Address{
		ID:           newID(),
		DomainID:     domainID,
		Domain:       d.Name,
		LocalPart:    lp,
		Destinations: destinations,
		EndpointIDs:  eps,
		InboxID:      box,
		Enabled:      true,
		Version:      1,
		CreatedAt:    s.tick(),
	}
	a.UpdatedAt = a.CreatedAt
	s.addresses[a.ID] = a
	return a, nil
}

// validateEndpointIDs dedupes (first occurrence wins) and bounds the
// endpoint list the same way domain/routing's use case does. This is a
// second implementation of that one rule, kept deliberately tiny and
// synced to routing.MaxEndpoints rather than reimplementing every rule the
// real use case enforces.
func validateEndpointIDs(in []string) ([]string, error) {
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, id := range in {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	if len(out) > routing.MaxEndpoints {
		return nil, routing.ErrTooManyEndpoints
	}
	return out, nil
}

// sinkInbox returns the inbox an address is to store mail in, nil for none,
// given how many destinations and endpoints it has. An inbox userID does not
// own is not found. The caller holds the lock.
func (s *Store) sinkInbox(userID string, inboxID *string, otherSinks int) (*string, error) {
	var id string
	if inboxID != nil {
		id = strings.TrimSpace(*inboxID)
	}
	if id == "" {
		if otherSinks == 0 {
			return nil, routing.ErrNoSinks
		}
		return nil, nil
	}
	if b, ok := s.inboxes[id]; !ok || b.UserID != userID {
		return nil, routing.ErrNotFound
	}
	return &id, nil
}

// SeedDomains gives the account registered as email n more claims,
// s00000.example onwards, none of them verified. It is for a test that
// needs more domains than are worth claiming one request at a time; nothing
// is validated.
func (s *Store) SeedDomains(email string, n int) {
	s.mu.Lock()
	defer s.mu.Unlock()

	userID := s.userIDOf(email)
	for i := range n {
		d := routing.Domain{
			ID:                newID(),
			UserID:            userID,
			Name:              fmt.Sprintf("s%05d.example", i),
			Status:            routing.StatusPending,
			VerificationToken: fmt.Sprintf("%064x", i),
			CreatedAt:         s.tick(),
		}
		d.UpdatedAt = d.CreatedAt
		s.domains[d.ID] = d
	}
}

// userIDOf returns the id of the account registered as email, or "" when
// there is none. The caller holds the lock.
func (s *Store) userIDOf(email string) string {
	for _, u := range s.users {
		if u.Email == email {
			return u.ID
		}
	}
	return ""
}

// SeedEndpoints gives the account registered as email n more endpoints,
// s00000 onwards, none of them verified and none encrypting. Like
// SeedDomains, it is for a test that needs more than are worth creating one
// request at a time; nothing is validated.
func (s *Store) SeedEndpoints(email string, n int) {
	s.mu.Lock()
	defer s.mu.Unlock()

	userID := s.userIDOf(email)
	for i := range n {
		e := endpoint.Endpoint{
			ID:          newID(),
			UserID:      userID,
			Name:        fmt.Sprintf("s%05d", i),
			URL:         fmt.Sprintf("https://hooks.example/s%05d", i),
			Format:      endpoint.FormatRaw,
			State:       endpoint.StatePending,
			VerifyToken: fmt.Sprintf("%064x", i),
			Version:     1,
			CreatedAt:   s.tick(),
		}
		e.UpdatedAt = e.CreatedAt
		s.endpoints[e.ID] = e
	}
}

// SeedKeys gives the account registered as email n more API keys, s00000
// onwards, for a test that needs more than are worth creating one request
// at a time.
func (s *Store) SeedKeys(email string, n int) {
	s.mu.Lock()
	defer s.mu.Unlock()

	userID := s.userIDOf(email)
	for i := range n {
		s.mintKey(userID, fmt.Sprintf("s%05d", i))
	}
}

// SeedAliases gives domainID n aliases, a00000 onwards, each forwarding to
// one address. It is for a test that needs more addresses than are worth
// creating one request at a time; nothing is validated.
func (s *Store) SeedAliases(domainID string, n int) {
	s.mu.Lock()
	defer s.mu.Unlock()

	d := s.domains[domainID]
	for i := range n {
		lp := fmt.Sprintf("a%05d", i)
		a := routing.Address{
			ID:           newID(),
			DomainID:     domainID,
			Domain:       d.Name,
			LocalPart:    &lp,
			Destinations: []string{"someone@elsewhere.example"},
			Enabled:      true,
			Version:      1,
			CreatedAt:    s.tick(),
		}
		a.UpdatedAt = a.CreatedAt
		s.addresses[a.ID] = a
	}
}

// ListAddresses is routing.Repository's listing, in memory: the same
// filters, the same order (oldest first, the id breaking a tie), the same
// meaning of After and Limit. The local part is matched as AddAddress above
// stores one.
func (s *Store) ListAddresses(_ context.Context, userID string, q routing.AddressQuery) ([]routing.Address, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var localPart string
	if q.LocalPart != nil {
		localPart = strings.ToLower(strings.TrimSpace(*q.LocalPart))
	}

	var out []routing.Address
	for _, a := range s.addresses {
		d, ok := s.domains[a.DomainID]
		switch {
		case !ok || d.UserID != userID:
		case q.DomainID != nil && a.DomainID != *q.DomainID:
		case q.LocalPart != nil && (a.LocalPart == nil || *a.LocalPart != localPart):
		case q.CatchAll != nil && *q.CatchAll != (a.LocalPart == nil):
		case q.After != nil && !q.After.Before(a.Position()):
		default:
			out = append(out, a)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Position().Before(out[j].Position()) })
	if len(out) > q.Limit {
		out = out[:q.Limit]
	}
	return out, nil
}

// addressFor returns the caller's address. The caller holds the lock.
func (s *Store) addressFor(userID, id string) (routing.Address, error) {
	a, ok := s.addresses[id]
	if !ok {
		return routing.Address{}, routing.ErrNotFound
	}
	if d, ok := s.domains[a.DomainID]; !ok || d.UserID != userID {
		return routing.Address{}, routing.ErrNotFound
	}
	return a, nil
}

func (s *Store) GetAddress(_ context.Context, userID, id string) (routing.Address, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.addressFor(userID, id)
}

func (s *Store) UpdateAddress(_ context.Context, userID, id string, c routing.AddressChange) (routing.Address, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	a, err := s.addressFor(userID, id)
	if err != nil {
		return routing.Address{}, err
	}
	if c.IfVersion != 0 && c.IfVersion != a.Version {
		return routing.Address{}, routing.ErrVersionMismatch
	}
	if a.LocalPart == nil && len(c.Destinations) > 0 {
		return routing.Address{}, routing.ErrCatchAllDestinations
	}
	eps, err := validateEndpointIDs(c.EndpointIDs)
	if err != nil {
		return routing.Address{}, err
	}
	box, err := s.sinkInbox(userID, c.InboxID, len(c.Destinations)+len(eps))
	if err != nil {
		return routing.Address{}, err
	}
	if len(c.Destinations) > routing.MaxDestinations {
		return routing.Address{}, routing.ErrTooManyDestinations
	}
	a.Destinations = c.Destinations
	a.EndpointIDs = eps
	a.InboxID = box
	a.Enabled = c.Enabled
	a.Version++
	a.UpdatedAt = s.tick()
	s.addresses[id] = a
	return a, nil
}

func (s *Store) DeleteAddress(_ context.Context, userID, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, err := s.addressFor(userID, id); err != nil {
		return err
	}
	delete(s.addresses, id)
	return nil
}

// --- endpoint.Repository ---------------------------------------------------
//
// This Store implements endpoint.Repository directly, and leaves every
// validation rule to the real endpoint.UseCase built in New: it mints an id,
// enforces the one uniqueness constraint (user_id, name) a repository is
// responsible for, and otherwise stores exactly what it is given.

// Create inserts e, minting an id, or reports endpoint.ErrNameTaken on a
// duplicate (userID, name).
func (s *Store) Create(_ context.Context, e endpoint.Endpoint) (endpoint.Endpoint, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	for _, x := range s.endpoints {
		if x.UserID == e.UserID && x.Name == e.Name {
			return endpoint.Endpoint{}, endpoint.ErrNameTaken
		}
	}
	e.ID = newID()
	e.Version = 1
	e.CreatedAt = s.tick()
	e.UpdatedAt = e.CreatedAt
	s.endpoints[e.ID] = e
	return e, nil
}

// List returns the endpoints of userID that q selects, oldest first.
func (s *Store) List(_ context.Context, userID string, q endpoint.Query) ([]endpoint.Endpoint, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var out []endpoint.Endpoint
	for _, e := range s.endpoints {
		if e.UserID == userID {
			out = append(out, e)
		}
	}
	return listing.Page(out, endpoint.Endpoint.Position, q.After, q.Limit), nil
}

// endpointFor returns userID's endpoint id, or ErrNotFound. The caller holds
// the lock.
func (s *Store) endpointFor(userID, id string) (endpoint.Endpoint, error) {
	e, ok := s.endpoints[id]
	if !ok || e.UserID != userID {
		return endpoint.Endpoint{}, endpoint.ErrNotFound
	}
	return e, nil
}

// Get returns one endpoint owned by userID, or ErrNotFound.
func (s *Store) Get(_ context.Context, userID, id string) (endpoint.Endpoint, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.endpointFor(userID, id)
}

// GetByName returns userID's endpoint named name, or ErrNotFound.
func (s *Store) GetByName(_ context.Context, userID, name string) (endpoint.Endpoint, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range s.endpoints {
		if e.UserID == userID && e.Name == name {
			return e, nil
		}
	}
	return endpoint.Endpoint{}, endpoint.ErrNotFound
}

// Update replaces id's mutable configuration, matching
// pg.EndpointRepository.Update's contract: verification resets, and
// in.Token is stored, only when the URL differs from the stored one, and a
// non-zero in.IfVersion must be the stored version. Name is not among the
// fields touched: endpoint.UseCase.Update preserves it itself.
func (s *Store) Update(_ context.Context, userID, id string, in endpoint.Change) (endpoint.Endpoint, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	e, err := s.endpointFor(userID, id)
	if err != nil {
		return endpoint.Endpoint{}, err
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
	e.UpdatedAt = s.tick()
	s.endpoints[id] = e
	return e, nil
}

// Delete removes id, provided userID owns it.
func (s *Store) Delete(_ context.Context, userID, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, err := s.endpointFor(userID, id); err != nil {
		return err
	}
	delete(s.endpoints, id)
	return nil
}

// MarkVerified moves id to verified, provided it still stores the url and
// token the handshake proved, and reports endpoint.ErrVerificationStale
// otherwise. It takes no userID, matching
// pg.EndpointRepository.MarkVerified: it is called from the verification
// handshake, which already resolved the row.
func (s *Store) MarkVerified(_ context.Context, id, url, token string, at time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	e, ok := s.endpoints[id]
	if !ok {
		return endpoint.ErrNotFound
	}
	if e.URL != url || e.VerifyToken != token {
		return endpoint.ErrVerificationStale
	}
	e.State, e.VerifiedAt = endpoint.StateVerified, &at
	s.endpoints[id] = e
	return nil
}

// RecordOutcome updates the health columns for id.
func (s *Store) RecordOutcome(_ context.Context, id string, version int64, ok bool, reason string, at time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	e, ok2 := s.endpoints[id]
	if !ok2 {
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
	s.endpoints[id] = e
	return nil
}

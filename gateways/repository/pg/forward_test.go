package pg

import (
	"context"
	"testing"
	"time"

	"github.com/mailvault/mailvault/domain/forward"
	"github.com/mailvault/mailvault/domain/routing"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResolveRecipient_Outcomes(t *testing.T) {
	if testing.Short() {
		t.Skip("requires docker")
	}
	pool := startPostgresPool(t)
	ctx := context.Background()
	repo := NewForwardRepository(pool)

	userID := insertUser(t, pool, "o@example.com")
	verified := insertDomain(t, pool, userID, "example.com", "verified")
	pending := insertDomain(t, pool, userID, "pending.test", "pending")
	exactID := insertAddress(t, pool, verified, str("hello"), []string{"me@dest.test"}, true)
	insertAddress(t, pool, verified, str("off"), []string{"me@dest.test"}, false)
	caID := insertAddress(t, pool, verified, nil, []string{}, true)

	r, err := repo.ResolveRecipient(ctx, "example.com", "hello")
	require.NoError(t, err)
	assert.Equal(t, exactID, r.AddressID)
	assert.False(t, r.ViaCatchAll)
	assert.Equal(t, []string{"me@dest.test"}, r.Destinations)

	r, err = repo.ResolveRecipient(ctx, "example.com", "anything")
	require.NoError(t, err)
	assert.Equal(t, caID, r.AddressID)
	assert.True(t, r.ViaCatchAll)

	_, err = repo.ResolveRecipient(ctx, "example.com", "off")
	assert.ErrorIs(t, err, forward.ErrRecipientNotFound, "disabled alias must not fall through to catch-all")

	_, err = repo.ResolveRecipient(ctx, "pending.test", "x")
	assert.ErrorIs(t, err, forward.ErrDomainNotVerified)

	_, err = repo.ResolveRecipient(ctx, "nope.test", "x")
	assert.ErrorIs(t, err, forward.ErrDomainNotFound)
	_ = pending
}

func TestResolveRecipient_DisabledCatchAllIsAbsent(t *testing.T) {
	if testing.Short() {
		t.Skip("requires docker")
	}
	pool := startPostgresPool(t)
	repo := NewForwardRepository(pool)
	userID := insertUser(t, pool, "o@example.com")
	d := insertDomain(t, pool, userID, "example.com", "verified")
	insertAddress(t, pool, d, nil, []string{}, false)
	_, err := repo.ResolveRecipient(context.Background(), "example.com", "anything")
	assert.ErrorIs(t, err, forward.ErrRecipientNotFound)
}

// TestForwardRepository_ResolveReturnsOnlyVerifiedEndpoints pins the one
// place the "only verified endpoints are ever delivered to" rule is
// enforced: an endpoint that has not answered its verification challenge
// must never come back from resolve, because every delivery path (the
// in-process "all" role and the /internal/v1/resolve hop alike) trusts this
// query to have already filtered it out.
func TestForwardRepository_ResolveReturnsOnlyVerifiedEndpoints(t *testing.T) {
	if testing.Short() {
		t.Skip("requires docker")
	}
	pool := startPostgresPool(t)
	ctx := context.Background()
	userID := insertUser(t, pool, "resolve-endpoints@example.test")

	endpoints := NewEndpointRepository(pool)
	verified, err := endpoints.Create(ctx, sampleTestEndpoint(userID, "prod"))
	require.NoError(t, err)
	at := time.Now().UTC()
	require.NoError(t, endpoints.MarkVerified(ctx, verified.ID, verified.URL, verified.VerifyToken, at))

	pending, err := endpoints.Create(ctx, sampleTestEndpoint(userID, "pending"))
	require.NoError(t, err)

	routingRepo := NewRoutingRepository(pool)
	dom, err := routingRepo.CreateDomain(ctx, userID, "example.test", "token")
	require.NoError(t, err)
	now := time.Now()
	require.NoError(t, routingRepo.SetDomainStatus(ctx, dom.ID, routing.StatusVerified, &now))

	_, err = routingRepo.CreateAddress(ctx, userID, dom.ID, str("hi"), []string{"you@elsewhere.test"},
		[]string{verified.ID, pending.ID}, nil)
	require.NoError(t, err)

	route, err := NewForwardRepository(pool).ResolveRecipient(ctx, "example.test", "hi")
	require.NoError(t, err)

	// An unverified endpoint receives nothing. This is the only place that
	// rule is enforced, so every delivery path inherits it.
	require.Len(t, route.Endpoints, 1)
	assert.Equal(t, verified.ID, route.Endpoints[0].ID)
	assert.Equal(t, verified.Version, route.Endpoints[0].Version)
	assert.Equal(t, verified.URL, route.Endpoints[0].URL)
	assert.Equal(t, "json", route.Endpoints[0].Format)
	assert.True(t, route.Endpoints[0].Encrypt)
	assert.NotEmpty(t, route.Endpoints[0].AgeRecipient)
}

// TestForwardRepository_ResolveReturnsNoEndpointsWhenNoneAreAttached proves
// the aggregate degrades to an empty, non-nil-shaped result rather than
// erroring or panicking when an address has no endpoints at all — the
// common case for a forwarding-only address.
func TestForwardRepository_ResolveReturnsNoEndpointsWhenNoneAreAttached(t *testing.T) {
	if testing.Short() {
		t.Skip("requires docker")
	}
	pool := startPostgresPool(t)
	ctx := context.Background()
	userID := insertUser(t, pool, "no-endpoints@example.test")

	routingRepo := NewRoutingRepository(pool)
	dom, err := routingRepo.CreateDomain(ctx, userID, "example.test", "token")
	require.NoError(t, err)
	now := time.Now()
	require.NoError(t, routingRepo.SetDomainStatus(ctx, dom.ID, routing.StatusVerified, &now))
	_, err = routingRepo.CreateAddress(ctx, userID, dom.ID, str("hi"), []string{"you@elsewhere.test"}, nil, nil)
	require.NoError(t, err)

	route, err := NewForwardRepository(pool).ResolveRecipient(ctx, "example.test", "hi")
	require.NoError(t, err)
	assert.Empty(t, route.Endpoints)
}

// TestForwardRepository_ResolveCatchAllCarriesEndpoints pins that the
// endpoint aggregate is needed on BOTH the exact-match and the catch-all
// branch. Only exercising the exact-match branch (as the other endpoint
// test does) would leave a catch-all address that silently posts to
// nothing uncaught.
func TestForwardRepository_ResolveCatchAllCarriesEndpoints(t *testing.T) {
	if testing.Short() {
		t.Skip("requires docker")
	}
	pool := startPostgresPool(t)
	ctx := context.Background()
	userID := insertUser(t, pool, "catch-all-endpoints@example.test")

	endpoints := NewEndpointRepository(pool)
	verified, err := endpoints.Create(ctx, sampleTestEndpoint(userID, "prod"))
	require.NoError(t, err)
	at := time.Now().UTC()
	require.NoError(t, endpoints.MarkVerified(ctx, verified.ID, verified.URL, verified.VerifyToken, at))

	routingRepo := NewRoutingRepository(pool)
	dom, err := routingRepo.CreateDomain(ctx, userID, "example.test", "token")
	require.NoError(t, err)
	now := time.Now()
	require.NoError(t, routingRepo.SetDomainStatus(ctx, dom.ID, routing.StatusVerified, &now))
	// A catch-all: local part nil.
	_, err = routingRepo.CreateAddress(ctx, userID, dom.ID, nil, nil, []string{verified.ID}, nil)
	require.NoError(t, err)

	route, err := NewForwardRepository(pool).ResolveRecipient(ctx, "example.test", "anything")
	require.NoError(t, err)
	assert.True(t, route.ViaCatchAll)
	require.Len(t, route.Endpoints, 1)
	assert.Equal(t, verified.ID, route.Endpoints[0].ID)
	assert.Equal(t, verified.Version, route.Endpoints[0].Version)
}

// TestForwardRepository_ResolveCarriesTheInbox covers both branches of the
// query, for the reason the catch-all endpoint test above gives.
func TestForwardRepository_ResolveCarriesTheInbox(t *testing.T) {
	if testing.Short() {
		t.Skip("requires docker")
	}
	pool := startPostgresPool(t)
	ctx := context.Background()
	repo := NewForwardRepository(pool)
	userID := insertUser(t, pool, "inbox-resolve@example.test")

	const (
		exactKey    = "age1ql3z7hjy54pw3hyww5ayyfg7zqgvc7w3j2elw8zmrj2kg5sfn9aqmcac8p"
		catchAllKey = "age1catchallkey"
	)
	exactInbox := insertInbox(t, pool, userID, "main", exactKey)
	catchAllInbox := insertInbox(t, pool, userID, "rest", catchAllKey)

	domainID := insertDomain(t, pool, userID, "example.test", "verified")
	attach := func(addressID, inboxID string) {
		t.Helper()
		_, err := pool.Exec(ctx, `UPDATE addresses SET inbox_id = $2 WHERE id = $1`, addressID, inboxID)
		require.NoError(t, err)
	}
	attach(insertAddress(t, pool, domainID, str("hi"), []string{}, true), exactInbox)
	attach(insertAddress(t, pool, domainID, nil, []string{}, true), catchAllInbox)
	insertAddress(t, pool, domainID, str("plain"), []string{"you@elsewhere.test"}, true)

	route, err := repo.ResolveRecipient(ctx, "example.test", "hi")
	require.NoError(t, err)
	assert.False(t, route.ViaCatchAll)
	assert.Equal(t, &forward.Inbox{ID: exactInbox, AgeRecipient: exactKey}, route.Inbox)

	route, err = repo.ResolveRecipient(ctx, "example.test", "anything")
	require.NoError(t, err)
	assert.True(t, route.ViaCatchAll)
	assert.Equal(t, &forward.Inbox{ID: catchAllInbox, AgeRecipient: catchAllKey}, route.Inbox)

	// The catch-all's inbox must not leak onto an exact match without one.
	route, err = repo.ResolveRecipient(ctx, "example.test", "plain")
	require.NoError(t, err)
	assert.Nil(t, route.Inbox)
}

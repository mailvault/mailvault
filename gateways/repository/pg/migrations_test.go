package pg

import (
	"context"
	"database/sql"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMigrationsUpDownUp(t *testing.T) {
	if testing.Short() {
		t.Skip("requires docker")
	}
	db := startPostgres(t)

	require.NoError(t, MigrateUp(db))

	var count int
	require.NoError(t, db.QueryRow(
		`SELECT count(*) FROM information_schema.tables
		 WHERE table_schema = 'public' AND table_name = 'addresses'`,
	).Scan(&count))
	require.Equal(t, 1, count, "addresses table should exist after up")

	require.NoError(t, MigrateDown(db))

	require.NoError(t, db.QueryRow(
		`SELECT count(*) FROM information_schema.tables
		 WHERE table_schema = 'public' AND table_name = 'addresses'`,
	).Scan(&count))
	require.Equal(t, 0, count, "addresses table should be gone after down")

	require.NoError(t, db.QueryRow(
		`SELECT count(*) FROM pg_type WHERE typname = 'domain_verification_status'`,
	).Scan(&count))
	require.Equal(t, 0, count, "domain_verification_status enum should be gone after down")

	require.NoError(t, MigrateUp(db), "up must be re-runnable after down")
}

func TestAddressesAllowOneCatchAllPerDomain(t *testing.T) {
	if testing.Short() {
		t.Skip("requires docker")
	}
	db := startPostgres(t)
	require.NoError(t, MigrateUp(db))
	domainID := domainFixture(t, db, "example.com")
	_, err := db.Exec(`INSERT INTO addresses (domain_id, local_part, destinations) VALUES ($1, NULL, '{}')`, domainID)
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO addresses (domain_id, local_part, destinations) VALUES ($1, NULL, '{}')`, domainID)
	require.Error(t, err, "second catch-all must violate idx_addresses_one_catch_all")
}

// TestAddressesCatchAllHasNoDestinations pins the 000003 backstop behind
// routing.ErrCatchAllDestinations: a catch-all delivers to endpoints only, so
// the schema refuses one that forwards to a mailbox even if a write path
// forgets the use-case check.
func TestAddressesCatchAllHasNoDestinations(t *testing.T) {
	if testing.Short() {
		t.Skip("requires docker")
	}
	db := startPostgres(t)
	require.NoError(t, MigrateUp(db))
	domainID := domainFixture(t, db, "example.com")
	_, err := db.Exec(`INSERT INTO addresses (domain_id, local_part, destinations) VALUES ($1, NULL, '{a@b.test}')`, domainID)
	require.ErrorContains(t, err, "addresses_catch_all_endpoints_only")
	_, err = db.Exec(`INSERT INTO addresses (domain_id, local_part, destinations) VALUES ($1, 'hi', '{a@b.test}')`, domainID)
	require.NoError(t, err, "an alias still forwards to mailboxes")
}

// TestAddressesDestinationsBounds pins addresses_destinations_bounds as the
// 000002_endpoints migration leaves it: the floor dropped from one to zero
// (an address that delivers only to an endpoint has no destinations — see
// that migration's comment), so an empty destinations array is now accepted
// by the schema. The ceiling of ten is unchanged. "At least one sink" still
// holds as a product rule, but it now spans addresses and address_endpoints
// together, so it lives in domain/routing (ErrNoSinks) instead of a CHECK.
func TestAddressesDestinationsBounds(t *testing.T) {
	if testing.Short() {
		t.Skip("requires docker")
	}
	db := startPostgres(t)
	require.NoError(t, MigrateUp(db))
	domainID := domainFixture(t, db, "example.com")
	_, err := db.Exec(`INSERT INTO addresses (domain_id, local_part, destinations) VALUES ($1, 'a', '{}')`, domainID)
	require.NoError(t, err, "empty destinations is now schema-legal; the floor moved to domain/routing")
	eleven := "{" + strings.TrimSuffix(strings.Repeat("x@d.test,", 11), ",") + "}"
	_, err = db.Exec(`INSERT INTO addresses (domain_id, local_part, destinations) VALUES ($1, 'b', $2)`, domainID, eleven)
	require.Error(t, err, "eleven destinations")
}

// testAgeRecipient is a well-formed X25519 age recipient.
const testAgeRecipient = "age1ql3z7hjy54pw3hyww5ayyfg7zqgvc7w3j2elw8zmrj2kg5sfn9aqmcac8p"

func TestInboxesRequireAnAgeRecipient(t *testing.T) {
	if testing.Short() {
		t.Skip("requires docker")
	}
	pool := migratedPool(t, startPostgresContainer(t))
	ctx := context.Background()
	userID := insertUser(t, pool, "owner@example.com")

	_, err := pool.Exec(ctx, `INSERT INTO inboxes (user_id, name, age_recipient) VALUES ($1, 'none', NULL)`, userID)
	require.ErrorContains(t, err, "age_recipient")
	_, err = pool.Exec(ctx, `INSERT INTO inboxes (user_id, name, age_recipient) VALUES ($1, 'bad', 'not-a-key')`, userID)
	require.ErrorContains(t, err, "inboxes_age_recipient_shape")
	insertInbox(t, pool, userID, "main", testAgeRecipient)
}

// TestCatchAllMayHaveAnInboxButNoDestinations pins that attaching an inbox
// does not loosen addresses_catch_all_endpoints_only.
func TestCatchAllMayHaveAnInboxButNoDestinations(t *testing.T) {
	if testing.Short() {
		t.Skip("requires docker")
	}
	pool := migratedPool(t, startPostgresContainer(t))
	ctx := context.Background()
	userID := insertUser(t, pool, "owner@example.com")
	inboxID := insertInbox(t, pool, userID, "main", testAgeRecipient)

	_, err := pool.Exec(ctx,
		`INSERT INTO addresses (domain_id, local_part, destinations, inbox_id) VALUES ($1, NULL, '{}', $2)`,
		insertDomain(t, pool, userID, "example.com", "verified"), inboxID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx,
		`INSERT INTO addresses (domain_id, local_part, destinations, inbox_id) VALUES ($1, NULL, '{a@b.test}', $2)`,
		insertDomain(t, pool, userID, "example.org", "verified"), inboxID)
	require.ErrorContains(t, err, "addresses_catch_all_endpoints_only")
}

func TestDeletingAnInboxDeletesItsMailAndDetachesAddresses(t *testing.T) {
	if testing.Short() {
		t.Skip("requires docker")
	}
	pool := migratedPool(t, startPostgresContainer(t))
	ctx := context.Background()
	userID := insertUser(t, pool, "owner@example.com")
	inboxID := insertInbox(t, pool, userID, "main", testAgeRecipient)
	domainID := insertDomain(t, pool, userID, "example.com", "verified")
	addressID := insertAddress(t, pool, domainID, str("hi"), []string{}, true)

	_, err := pool.Exec(ctx, `UPDATE addresses SET inbox_id = $1 WHERE id = $2`, inboxID, addressID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx,
		`INSERT INTO inbox_messages (inbox_id, seq, recipient, received_at, size_bytes, idempotency_key, ciphertext)
		 VALUES ($1, 1, 'hi@example.com', now(), 3, $2, 'abc')`,
		inboxID, strings.Repeat("a", 64))
	require.NoError(t, err)

	_, err = pool.Exec(ctx, `DELETE FROM inboxes WHERE id = $1`, inboxID)
	require.NoError(t, err)

	var messages int
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT count(*) FROM inbox_messages WHERE inbox_id = $1`, inboxID).Scan(&messages))
	require.Zero(t, messages)

	var attached *string
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT inbox_id::text FROM addresses WHERE id = $1`, addressID).Scan(&attached),
		"the address must survive its inbox")
	require.Nil(t, attached)
}

func TestInboxMessagesRejectAStoredSizeThatDisagrees(t *testing.T) {
	if testing.Short() {
		t.Skip("requires docker")
	}
	pool := migratedPool(t, startPostgresContainer(t))
	ctx := context.Background()
	userID := insertUser(t, pool, "owner@example.com")
	inboxID := insertInbox(t, pool, userID, "main", testAgeRecipient)

	insert := func(seq, size int, key string) error {
		_, err := pool.Exec(ctx,
			`INSERT INTO inbox_messages (inbox_id, seq, recipient, received_at, size_bytes, idempotency_key, ciphertext)
			 VALUES ($1, $2, 'hi@example.com', now(), $3, $4, 'abc')`,
			inboxID, seq, size, strings.Repeat(key, 64))
		return err
	}

	require.ErrorContains(t, insert(1, 4, "a"), "inbox_messages_size")
	require.NoError(t, insert(1, 3, "a"))
	require.ErrorContains(t, insert(2, 3, "a"), "inbox_messages_idempotency")
}

// domainFixture inserts a user and a verified domain and returns the domain id.
func domainFixture(t *testing.T, db *sql.DB, name string) string {
	t.Helper()
	var userID, domainID string
	require.NoError(t, db.QueryRow(`INSERT INTO users (email) VALUES ($1) RETURNING id::text`, "owner@"+name).Scan(&userID))
	require.NoError(t, db.QueryRow(
		`INSERT INTO domains (user_id, domain, verification_status, verification_token) VALUES ($1,$2,'verified','tok') RETURNING id::text`,
		userID, name).Scan(&domainID))
	return domainID
}

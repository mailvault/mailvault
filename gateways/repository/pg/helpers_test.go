package pg

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/ory/dockertest/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Start lazily so -short and focused unit tests need no Docker. Only this
// package's migrated databases share a server. Migration tests still own
// their container from the first connection.
var (
	serverOnce     sync.Once
	serverDSN      string
	stopServer     func()
	databaseNumber atomic.Uint64
)

func TestMain(m *testing.M) {
	m.Run()
	if stopServer != nil {
		stopServer()
	}
}

func startPostgresContainer(t *testing.T) string {
	t.Helper()
	dsn, stop := launchPostgres(t)
	t.Cleanup(stop)
	return dsn
}

// launchPostgres returns a fresh server and the cleanup its owner must run.
func launchPostgres(t *testing.T) (string, func()) {
	t.Helper()

	pool, err := dockertest.NewPool("")
	require.NoError(t, err)
	require.NoError(t, pool.Client.Ping())

	res, err := pool.Run("postgres", "16-alpine", []string{
		"POSTGRES_PASSWORD=secret",
		"POSTGRES_DB=mailvault_test",
	})
	require.NoError(t, err)
	stop := func() { _ = pool.Purge(res) }
	ready := false
	defer func() {
		if !ready {
			stop()
		}
	}()

	dsn := fmt.Sprintf(
		"postgres://postgres:secret@localhost:%s/mailvault_test?sslmode=disable",
		res.GetPort("5432/tcp"),
	)

	require.NoError(t, pool.Retry(func() error {
		db, err := sql.Open("pgx", dsn)
		if err != nil {
			return err
		}
		defer func() { _ = db.Close() }()
		return db.Ping()
	}))

	ready = true
	return dsn, stop
}

// startPostgres returns a migration-capable *sql.DB on a fresh container. The
// schema is NOT applied; callers run MigrateUp themselves so they can test the
// migration itself.
func startPostgres(t *testing.T) *sql.DB {
	t.Helper()

	db, err := sql.Open("pgx", startPostgresContainer(t))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	return db
}

func isolatedDatabase(t *testing.T) string {
	t.Helper()
	serverOnce.Do(func() { serverDSN, stopServer = launchPostgres(t) })
	require.NotEmpty(t, serverDSN, "starting the shared PostgreSQL failed")
	admin, err := sql.Open("pgx", serverDSN)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, admin.Close()) })
	name := fmt.Sprintf("fixture_%d", databaseNumber.Add(1))
	_, err = admin.ExecContext(t.Context(), "CREATE DATABASE "+name)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := admin.ExecContext(context.Background(), "DROP DATABASE "+name+" WITH (FORCE)")
		assert.NoError(t, err)
	})
	u, err := url.Parse(serverDSN)
	require.NoError(t, err)
	u.Path = "/" + name
	return u.String()
}

// startPostgresPool returns a fully migrated database as a pgxpool, which is
// what the repository types take.
func startPostgresPool(t *testing.T) *pgxpool.Pool {
	t.Helper()

	return migratedPool(t, isolatedDatabase(t))
}

func migratedPool(t *testing.T, dsn string) *pgxpool.Pool {
	t.Helper()

	// MigrateUp's contract requires a dedicated, short-lived *sql.DB that the
	// caller closes; see its doc comment.
	migrateDB, err := sql.Open("pgx", dsn)
	require.NoError(t, err)
	require.NoError(t, MigrateUp(migrateDB))
	require.NoError(t, migrateDB.Close())

	pool, err := pgxpool.New(context.Background(), dsn)
	require.NoError(t, err)
	t.Cleanup(pool.Close)

	return pool
}

// str returns a pointer to s, for tests that need a *string local part.
func str(s string) *string { return &s }

// insertUser inserts a user and returns its id.
func insertUser(t *testing.T, pool *pgxpool.Pool, email string) string {
	t.Helper()

	var id string
	require.NoError(t, pool.QueryRow(context.Background(),
		`INSERT INTO users (email) VALUES ($1) RETURNING id::text`, email,
	).Scan(&id))
	return id
}

// insertDomain inserts a domain owned by userID with the given verification
// status and returns its id.
func insertDomain(t *testing.T, pool *pgxpool.Pool, userID, domain, status string) string {
	t.Helper()

	var id string
	require.NoError(t, pool.QueryRow(context.Background(),
		`INSERT INTO domains (user_id, domain, verification_status, verification_token)
		 VALUES ($1, $2, $3, 'tok') RETURNING id::text`,
		userID, domain, status,
	).Scan(&id))
	return id
}

// insertAddress inserts an address under domainID and returns its id.
// localPart is nil for a catch-all.
func insertAddress(t *testing.T, pool *pgxpool.Pool, domainID string, localPart *string, destinations []string, enabled bool) string {
	t.Helper()

	var id string
	require.NoError(t, pool.QueryRow(context.Background(),
		`INSERT INTO addresses (domain_id, local_part, destinations, enabled)
		 VALUES ($1, $2, $3, $4) RETURNING id::text`,
		domainID, localPart, destinations, enabled,
	).Scan(&id))
	return id
}

// insertInbox inserts an inbox owned by userID and returns its id.
func insertInbox(t *testing.T, pool *pgxpool.Pool, userID, name, ageRecipient string) string {
	t.Helper()

	var id string
	require.NoError(t, pool.QueryRow(context.Background(),
		`INSERT INTO inboxes (user_id, name, age_recipient)
		 VALUES ($1, $2, $3) RETURNING id::text`,
		userID, name, ageRecipient,
	).Scan(&id))
	return id
}

func TestPostgresFixturesIsolateWrites(t *testing.T) {
	if testing.Short() {
		t.Skip("requires docker")
	}
	first, second := startPostgresPool(t), startPostgresPool(t)
	insertUser(t, first, "same@example.test")
	insertUser(t, second, "same@example.test")
}

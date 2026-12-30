// Package pg holds the PostgreSQL persistence layer and its embedded migrations.
package pg

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"

	"github.com/golang-migrate/migrate/v4"
	migratepg "github.com/golang-migrate/migrate/v4/database/postgres"
	"github.com/golang-migrate/migrate/v4/source/iofs"
	"github.com/guilhermebr/gox/postgres/pgmigrate"
)

//go:embed all:migrations
var migrationFiles embed.FS

func newMigrator(db *sql.DB) (*migrate.Migrate, error) {
	src, err := iofs.New(migrationFiles, "migrations")
	if err != nil {
		return nil, fmt.Errorf("loading embedded migrations: %w", err)
	}
	driver, err := migratepg.WithInstance(db, &migratepg.Config{})
	if err != nil {
		return nil, fmt.Errorf("creating migrate driver: %w", err)
	}
	m, err := migrate.NewWithInstance("iofs", src, "postgres", driver)
	if err != nil {
		return nil, fmt.Errorf("creating migrate instance: %w", err)
	}
	return m, nil
}

// MigrateUp applies all pending migrations.
//
// The caller MUST pass a dedicated, short-lived *sql.DB used only for
// running migrations (e.g. with a small MaxOpenConns), and is responsible
// for closing that *sql.DB once migrations finish. Do not pass a shared,
// long-lived application connection pool.
//
// This function deliberately does not call the underlying migrate.Migrate's
// Close method: golang-migrate's postgres driver, when built via
// WithInstance, wraps the *sql.DB you passed in rather than opening its
// own — calling Close on the migrate instance closes that same *sql.DB out
// from under the caller, not just a private connection the migrator owns.
// The tradeoff is that each call to MigrateUp/MigrateDown leaves one
// *sql.Conn checked out of the pool (held for advisory locking) for the
// lifetime of the *sql.DB. On a shared application pool this leaks a
// connection per call and can eventually starve it under a rolling deploy,
// which shows as a crash loop on `53300 too many connections`; on a
// dedicated short-lived *sql.DB that the caller closes when done, the leak
// is bounded and harmless.
func MigrateUp(db *sql.DB) error {
	m, err := newMigrator(db)
	if err != nil {
		return err
	}
	if err := m.Up(); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		return fmt.Errorf("running migrations up: %w", err)
	}
	return nil
}

// MigrateDown reverts all migrations. Intended for tests and local resets.
//
// The same connection-pool contract as MigrateUp applies: pass a dedicated,
// short-lived *sql.DB that you close yourself once this returns, never a
// shared application pool. See MigrateUp's doc comment for why this
// function does not call the underlying migrate.Migrate's Close method.
func MigrateDown(db *sql.DB) error {
	m, err := newMigrator(db)
	if err != nil {
		return err
	}
	if err := m.Down(); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		return fmt.Errorf("running migrations down: %w", err)
	}
	return nil
}

// ApplyMigrations runs the embedded schema on a dedicated connection before startup.
func ApplyMigrations(ctx context.Context, dsn string) error {
	return pgmigrate.Up(ctx, dsn, migrationFiles)
}

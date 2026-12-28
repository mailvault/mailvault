package pg

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/mailvault/mailvault/domain/account"
	"github.com/mailvault/mailvault/domain/endpoint"
	"github.com/mailvault/mailvault/domain/inbox"
	"github.com/mailvault/mailvault/domain/routing"
	"github.com/stretchr/testify/assert"
)

// isUnreadableID is what turns a Postgres error into "not found", so what
// it does not match matters as much as what it does: a fault of the
// database or the connection reported as a missing row would hide an outage
// behind a 404.
func TestIsUnreadableID_MatchesOnlyTextPostgresCouldNotRead(t *testing.T) {
	pgErr := func(code string) error {
		return fmt.Errorf("getting row: %w", &pgconn.PgError{Code: code})
	}

	assert.True(t, isUnreadableID(pgErr("22P02")), "not a UUID")
	assert.True(t, isUnreadableID(pgErr("22021")), "a NUL, or not UTF-8")

	for name, err := range map[string]error{
		"nil":                      nil,
		"no rows":                  pgx.ErrNoRows,
		"a cancelled request":      context.Canceled,
		"a timeout":                context.DeadlineExceeded,
		"a dropped connection":     errors.New("unexpected EOF"),
		"query cancelled":          pgErr("57014"),
		"server shutting down":     pgErr("57P01"),
		"too many connections":     pgErr("53300"),
		"serialization failure":    pgErr("40001"),
		"undefined column":         pgErr("42703"),
		"unique violation":         pgErr("23505"),
		"foreign key violation":    pgErr("23503"),
		"value too long":           pgErr("22001"),
		"another data exception":   pgErr("22003"),
		"untranslatable character": pgErr("22P05"),
	} {
		assert.False(t, isUnreadableID(err), name)
	}
}

// TestRepositories_AFaultIsNotReportedAsNotFound calls, with a request that
// has already been cancelled, the methods that turn an unreadable id into
// "not found". A fault is not that: each must return an error that is none
// of the not-found sentinels, so the API answers 5xx and logs it.
func TestRepositories_AFaultIsNotReportedAsNotFound(t *testing.T) {
	if testing.Short() {
		t.Skip("requires docker")
	}
	pool := startPostgresPool(t)
	accounts := NewAccountRepository(pool)
	routes := NewRoutingRepository(pool)
	endpoints := NewEndpointRepository(pool)
	inboxes := NewInboxRepository(pool)

	const id = "00000000-0000-0000-0000-000000000000"
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	calls := map[string]func() error{
		"RevokeKey":    func() error { return accounts.RevokeKey(ctx, id, id, false) },
		"TouchKey":     func() error { return accounts.TouchKey(ctx, id) },
		"GetDomain":    func() error { _, err := routes.GetDomain(ctx, id, id); return err },
		"DeleteDomain": func() error { return routes.DeleteDomain(ctx, id, id) },
		"GetAddress":   func() error { _, err := routes.GetAddress(ctx, id, id); return err },
		"ListAddresses": func() error {
			_, err := routes.ListAddresses(ctx, id, routing.AddressQuery{DomainID: new(id), Limit: 100})
			return err
		},
		"UpdateAddress": func() error {
			_, err := routes.UpdateAddress(ctx, id, id, routing.AddressChange{Destinations: []string{"a@x.test"}, Enabled: true})
			return err
		},
		"DeleteAddress":          func() error { return routes.DeleteAddress(ctx, id, id) },
		"endpoint Get":           func() error { _, err := endpoints.Get(ctx, id, id); return err },
		"endpoint Delete":        func() error { return endpoints.Delete(ctx, id, id) },
		"endpoint RecordOutcome": func() error { return endpoints.RecordOutcome(ctx, id, 1, false, "timeout", time.Now()) },
		"inbox Get":              func() error { _, err := inboxes.Get(ctx, id, id); return err },
		"inbox Delete":           func() error { return inboxes.Delete(ctx, id, id) },
	}
	for name, call := range calls {
		err := call()
		if !assert.Error(t, err, name) {
			continue
		}
		for _, notFound := range []error{account.ErrKeyNotFound, routing.ErrNotFound, endpoint.ErrNotFound, inbox.ErrNotFound} {
			assert.NotErrorIs(t, err, notFound, name)
		}
	}
}

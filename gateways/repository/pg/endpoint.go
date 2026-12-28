package pg

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/mailvault/mailvault/domain/endpoint"
	"github.com/mailvault/mailvault/internal/listing"
)

// EndpointRepository implements endpoint.Repository over Postgres.
//
// Every method that takes a userID enforces ownership in SQL, the same way
// RoutingRepository does, and reports a mismatch as endpoint.ErrNotFound —
// including for a caller-supplied id that is not a UUID at all, which
// Postgres refuses to parse (22P02) before any WHERE clause runs.
type EndpointRepository struct{ pool *pgxpool.Pool }

// Compile-time proof that the gateway satisfies the domain's interface.
var _ endpoint.Repository = (*EndpointRepository)(nil)

// NewEndpointRepository builds the repository.
func NewEndpointRepository(pool *pgxpool.Pool) *EndpointRepository {
	return &EndpointRepository{pool: pool}
}

// endpointColumns is the single column list every read shares, so a new
// column cannot be added to one query and forgotten in another. Every column
// is qualified against the alias "e", which every query using this list must
// therefore declare: an unqualified list works only until the first query
// joins a table sharing a column name with endpoints (created_at, say), and
// one shared list is worth more than the two characters.
const endpointColumns = `e.id::text, e.user_id::text, e.name, e.url, coalesce(e.age_recipient, ''), e.encrypt,
	e.format::text, e.state::text, e.verify_token, e.verified_at,
	e.consecutive_failures, e.last_success_at, e.last_failure_at, coalesce(e.last_error, ''),
	e.config_version, e.created_at, e.updated_at`

func scanEndpoint(row pgx.Row) (endpoint.Endpoint, error) {
	var e endpoint.Endpoint
	err := row.Scan(&e.ID, &e.UserID, &e.Name, &e.URL, &e.AgeRecipient, &e.Encrypt,
		&e.Format, &e.State, &e.VerifyToken, &e.VerifiedAt,
		&e.ConsecutiveFailures, &e.LastSuccessAt, &e.LastFailureAt, &e.LastError,
		&e.Version, &e.CreatedAt, &e.UpdatedAt)
	return e, err
}

// nullableString turns "" into a NULL, which is what age_recipient stores
// when encryption is off — the endpoints_key_present CHECK distinguishes
// NULL from empty, so an empty string must not silently become one.
func nullableString(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

const createEndpointSQL = `
INSERT INTO endpoints AS e (user_id, name, url, age_recipient, encrypt, format, state, verify_token)
VALUES ($1, $2, $3, $4, $5, $6::endpoint_format, $7::endpoint_state, $8)
RETURNING ` + endpointColumns

// Create inserts a new endpoint for e.UserID. It maps a violation of
// endpoints_user_id_name_key to endpoint.ErrNameTaken.
func (r *EndpointRepository) Create(ctx context.Context, e endpoint.Endpoint) (endpoint.Endpoint, error) {
	out, err := scanEndpoint(r.pool.QueryRow(ctx, createEndpointSQL,
		e.UserID, e.Name, e.URL, nullableString(e.AgeRecipient), e.Encrypt, e.Format, e.State, e.VerifyToken))
	switch {
	case isUniqueViolation(err, "endpoints_user_id_name_key"):
		return endpoint.Endpoint{}, endpoint.ErrNameTaken
	case err != nil:
		return endpoint.Endpoint{}, fmt.Errorf("creating endpoint: %w", err)
	}
	return out, nil
}

// A row comparison, so the page after ($2, $3) starts at the first endpoint
// past it in the order the listing is read in. A listing from the beginning
// passes the two as NULL.
const listEndpointsSQL = `
SELECT ` + endpointColumns + `
FROM endpoints e
WHERE e.user_id = $1
  AND ($2::timestamptz IS NULL OR (e.created_at, e.id) > ($2::timestamptz, $3::uuid))
ORDER BY e.created_at, e.id
LIMIT $4`

// List returns the endpoints of userID that q selects: see
// endpoint.Repository.
func (r *EndpointRepository) List(ctx context.Context, userID string, q endpoint.Query) ([]endpoint.Endpoint, error) {
	// Without a limit this is every endpoint of a user who may have made
	// any number of them. No caller means that, so it is a bug to say so.
	if q.Limit <= 0 {
		return nil, fmt.Errorf("listing endpoints: limit must be positive, got %d", q.Limit)
	}
	afterAt, afterID := afterArgs(q.After)

	rows, err := r.pool.Query(ctx, listEndpointsSQL, userID, afterAt, afterID, q.Limit)
	switch {
	case isUnreadableID(err):
		// A position Postgres cannot read names nothing.
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("listing endpoints: %w", err)
	}
	defer rows.Close()

	var out []endpoint.Endpoint
	for rows.Next() {
		e, err := scanEndpoint(rows)
		if err != nil {
			return nil, fmt.Errorf("scanning endpoint: %w", err)
		}
		out = append(out, e)
	}
	switch err := rows.Err(); {
	case isUnreadableID(err):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("listing endpoints: %w", err)
	}
	return out, nil
}

// afterArgs gives a listing's position as the two parameters its statement
// takes: both NULL when the listing starts at the beginning.
func afterArgs(after *listing.Position) (at *time.Time, id *string) {
	if after == nil {
		return nil, nil
	}
	return &after.CreatedAt, &after.ID
}

const getEndpointSQL = `
SELECT ` + endpointColumns + `
FROM endpoints e
WHERE e.user_id = $1 AND e.id = $2`

// Get returns a single endpoint owned by userID, or ErrNotFound.
func (r *EndpointRepository) Get(ctx context.Context, userID, id string) (endpoint.Endpoint, error) {
	return r.getOne(ctx, getEndpointSQL, userID, id)
}

const getEndpointByNameSQL = `
SELECT ` + endpointColumns + `
FROM endpoints e
WHERE e.user_id = $1 AND e.name = $2`

// GetByName returns a single endpoint owned by userID, or ErrNotFound.
func (r *EndpointRepository) GetByName(ctx context.Context, userID, name string) (endpoint.Endpoint, error) {
	return r.getOne(ctx, getEndpointByNameSQL, userID, name)
}

func (r *EndpointRepository) getOne(ctx context.Context, q, userID, key string) (endpoint.Endpoint, error) {
	e, err := scanEndpoint(r.pool.QueryRow(ctx, q, userID, key))
	switch {
	case errors.Is(err, pgx.ErrNoRows), isUnreadableID(err):
		return endpoint.Endpoint{}, endpoint.ErrNotFound
	case err != nil:
		return endpoint.Endpoint{}, fmt.Errorf("reading endpoint: %w", err)
	}
	return e, nil
}

// Whether this edit moves the endpoint is decided here, by comparing $3 with
// the url of the row being written (on the right-hand side of SET, e.url is
// still the old value), and not by the caller: the caller's read can be
// seconds old, and writing back the state and token it saw would restore a
// proof the row no longer holds. If another edit commits while this one
// waits for the row, Postgres re-evaluates both the WHERE and these
// expressions against the row that edit left.
//
// config_version advances on every edit and on nothing else; see the
// migration that adds it.
const updateEndpointSQL = `
UPDATE endpoints AS e
SET url = $3, age_recipient = $4, encrypt = $5, format = $6::endpoint_format,
    state        = CASE WHEN e.url = $3 THEN e.state ELSE 'pending'::endpoint_state END,
    verify_token = CASE WHEN e.url = $3 THEN e.verify_token ELSE $7 END,
    verified_at  = CASE WHEN e.url = $3 THEN e.verified_at END,
    consecutive_failures = CASE WHEN e.url = $3 THEN e.consecutive_failures ELSE 0 END,
    last_success_at = CASE WHEN e.url = $3 THEN e.last_success_at END,
    last_failure_at = CASE WHEN e.url = $3 THEN e.last_failure_at END,
    last_error = CASE WHEN e.url = $3 THEN e.last_error END,
    config_version = e.config_version + 1,
    updated_at = now()
WHERE e.user_id = $1 AND e.id = $2 AND ($8::bigint = 0 OR e.config_version = $8)
RETURNING ` + endpointColumns

const endpointExistsSQL = `SELECT EXISTS (SELECT 1 FROM endpoints WHERE user_id = $1 AND id = $2)`

// Update replaces id's mutable configuration, provided it is owned by
// userID, or reports ErrNotFound. With c.IfVersion set it also requires the
// endpoint to still be at that version, and reports ErrVersionMismatch
// otherwise.
func (r *EndpointRepository) Update(ctx context.Context, userID, id string, c endpoint.Change) (endpoint.Endpoint, error) {
	out, err := scanEndpoint(r.pool.QueryRow(ctx, updateEndpointSQL, userID, id,
		c.URL, nullableString(c.AgeRecipient), c.Encrypt, c.Format, c.Token, c.IfVersion))
	switch {
	case isUnreadableID(err):
		return endpoint.Endpoint{}, endpoint.ErrNotFound
	case errors.Is(err, pgx.ErrNoRows):
		return endpoint.Endpoint{}, r.whyNotUpdated(ctx, userID, id, c.IfVersion)
	case err != nil:
		return endpoint.Endpoint{}, fmt.Errorf("updating endpoint: %w", err)
	}
	return out, nil
}

// whyNotUpdated names the reason an update matched no row. The update itself
// already wrote nothing; this second read only chooses between two honest
// answers, so it does not need to be atomic with it.
func (r *EndpointRepository) whyNotUpdated(ctx context.Context, userID, id string, ifVersion int64) error {
	if ifVersion == 0 {
		return endpoint.ErrNotFound
	}
	var exists bool
	if err := r.pool.QueryRow(ctx, endpointExistsSQL, userID, id).Scan(&exists); err != nil {
		return fmt.Errorf("updating endpoint: %w", err)
	}
	if exists {
		return endpoint.ErrVersionMismatch
	}
	return endpoint.ErrNotFound
}

const deleteEndpointSQL = `DELETE FROM endpoints WHERE user_id = $1 AND id = $2`

// Delete removes id, provided it is owned by userID, or reports ErrNotFound.
func (r *EndpointRepository) Delete(ctx context.Context, userID, id string) error {
	tag, err := r.pool.Exec(ctx, deleteEndpointSQL, userID, id)
	switch {
	case isUnreadableID(err):
		return endpoint.ErrNotFound
	case err != nil:
		return fmt.Errorf("deleting endpoint: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return endpoint.ErrNotFound
	}
	return nil
}

// The approval and the check that it still applies are one UPDATE: a
// concurrent edit either commits first, and this statement re-evaluates its
// WHERE against the new row and matches nothing, or commits second and
// resets the row to pending itself. A read-then-write would leave a window
// between the two for exactly the edit this guards against.
//
// The second column only tells the two reasons for "nothing matched" apart.
// It reads the statement's own snapshot, so a delete racing this call may be
// reported as stale rather than not found; nothing was written either way.
const markEndpointVerifiedSQL = `
WITH marked AS (
    UPDATE endpoints
    SET state = 'verified', verified_at = $4, updated_at = now()
    WHERE id = $1 AND url = $2 AND verify_token = $3
    RETURNING 1
)
SELECT EXISTS (SELECT 1 FROM marked), EXISTS (SELECT 1 FROM endpoints WHERE id = $1)`

// MarkVerified moves id to verified, provided it still stores url and token:
// the pair a handshake just proved. It reports ErrVerificationStale when the
// row holds anything else, and ErrNotFound when there is no such row. It
// takes no userID: it is called from the verification path once the caller
// already resolved the endpoint via Get.
func (r *EndpointRepository) MarkVerified(ctx context.Context, id, url, token string, at time.Time) error {
	var marked, exists bool
	err := r.pool.QueryRow(ctx, markEndpointVerifiedSQL, id, url, token, at).Scan(&marked, &exists)
	switch {
	case isUnreadableID(err):
		return endpoint.ErrNotFound
	case err != nil:
		return fmt.Errorf("marking endpoint verified: %w", err)
	case marked:
		return nil
	case exists:
		return endpoint.ErrVerificationStale
	default:
		return endpoint.ErrNotFound
	}
}

const recordEndpointOutcomeSQL = `
UPDATE endpoints SET
    consecutive_failures = CASE WHEN $2 THEN 0 ELSE consecutive_failures + 1 END,
    last_success_at      = CASE WHEN $2 THEN $4 ELSE last_success_at END,
    last_failure_at      = CASE WHEN $2 THEN last_failure_at ELSE $4 END,
    last_error           = CASE WHEN $2 THEN NULL ELSE left($3, 200) END,
    updated_at           = now()
WHERE id = $1 AND config_version = $5`

// RecordOutcome writes only the health columns. A success resets the
// failure counter and clears last_error, so health describes now rather
// than history. reason must never be a response body — see the migration
// comment on last_error.
func (r *EndpointRepository) RecordOutcome(ctx context.Context, id string, version int64, ok bool, reason string, at time.Time) error {
	// reason is made storable first, which leaves id as the only parameter
	// Postgres can refuse to read.
	// An older smtp role sends no version. Only a never-edited endpoint
	// can still be known to match the configuration it resolved.
	if version == 0 {
		version = 1
	}
	tag, err := r.pool.Exec(ctx, recordEndpointOutcomeSQL, id, ok, storableText(reason), at, version)
	switch {
	case isUnreadableID(err):
		return endpoint.ErrNotFound
	case err != nil:
		return fmt.Errorf("recording endpoint outcome: %w", err)
	}
	if tag.RowsAffected() == 0 {
		// A late report for an earlier edit has nothing left to record.
		var exists bool
		if err := r.pool.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM endpoints WHERE id = $1)", id).Scan(&exists); err != nil {
			return fmt.Errorf("checking endpoint after recording health: %w", err)
		}
		if !exists {
			return endpoint.ErrNotFound
		}
	}
	return nil
}

// EndpointHealth adapts EndpointRepository's RecordOutcome to the narrower,
// clockless Recorder gateways/poster/http's delivery path uses, supplying
// the timestamp itself. EndpointRepository keeps the explicit `at
// time.Time` parameter so tests can pin it (see RecordOutcome above); the
// poster is on the SMTP hot path and should not have to care about clocks
// at all.
type EndpointHealth struct{ repo *EndpointRepository }

// NewEndpointHealth builds the adapter over repo.
func NewEndpointHealth(repo *EndpointRepository) *EndpointHealth {
	return &EndpointHealth{repo: repo}
}

// RecordOutcome reports one delivery outcome, stamped with the current time.
func (h *EndpointHealth) RecordOutcome(ctx context.Context, endpointID string, version int64, ok bool, reason string) error {
	return h.repo.RecordOutcome(ctx, endpointID, version, ok, reason, time.Now().UTC())
}

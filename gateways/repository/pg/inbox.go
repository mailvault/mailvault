package pg

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/mailvault/mailvault/domain/inbox"
)

// InboxRepository implements inbox.Repository over PostgreSQL.
//
// Every method that takes a userID enforces ownership in SQL and reports a
// mismatch as inbox.ErrNotFound — including for a caller-supplied id that is
// not a UUID, which Postgres refuses to read (22P02 or 22021) before any WHERE
// clause runs.
type InboxRepository struct{ pool *pgxpool.Pool }

// Compile-time proof that the gateway satisfies the domain's interface.
var _ inbox.Repository = (*InboxRepository)(nil)

// NewInboxRepository builds the repository.
func NewInboxRepository(pool *pgxpool.Pool) *InboxRepository {
	return &InboxRepository{pool: pool}
}

// selectInboxes is the start of every inbox read. What an inbox holds is
// counted from its messages rather than kept in counters, so expiry and
// deletion have nothing to keep in step.
const selectInboxes = `
SELECT i.id::text, i.user_id::text, i.name, i.age_recipient,
       i.next_seq - 1, held.messages, held.bytes,
       i.created_at, i.updated_at
FROM inboxes i
CROSS JOIN LATERAL (
    SELECT count(*) AS messages, coalesce(sum(m.size_bytes), 0) AS bytes
    FROM inbox_messages m WHERE m.inbox_id = i.id
) held`

func scanInbox(row pgx.Row) (inbox.Inbox, error) {
	var i inbox.Inbox
	err := row.Scan(&i.ID, &i.UserID, &i.Name, &i.AgeRecipient,
		&i.LastSeq, &i.Messages, &i.Bytes,
		&i.CreatedAt, &i.UpdatedAt)
	return i, err
}

const (
	lockUserSQL     = `SELECT 1 FROM users WHERE id = $1 FOR UPDATE`
	countInboxesSQL = `SELECT count(*) FROM inboxes WHERE user_id = $1`
	insertInboxSQL  = `
INSERT INTO inboxes (user_id, name, age_recipient)
VALUES ($1, $2, $3)
RETURNING id::text`
)

// Create adds an inbox for userID, who may own at most maxPerUser. Locking
// the user's row makes the count and the insert one step, so concurrent
// creates cannot pass the limit together.
func (r *InboxRepository) Create(ctx context.Context, userID, name, ageRecipient string, maxPerUser int) (inbox.Inbox, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return inbox.Inbox{}, fmt.Errorf("beginning inbox transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var locked int
	if err := tx.QueryRow(ctx, lockUserSQL, userID).Scan(&locked); err != nil {
		return inbox.Inbox{}, fmt.Errorf("locking user: %w", err)
	}
	var owned int
	if err := tx.QueryRow(ctx, countInboxesSQL, userID).Scan(&owned); err != nil {
		return inbox.Inbox{}, fmt.Errorf("counting inboxes: %w", err)
	}
	if owned >= maxPerUser {
		return inbox.Inbox{}, inbox.ErrTooManyInboxes
	}

	var id string
	err = tx.QueryRow(ctx, insertInboxSQL, userID, name, ageRecipient).Scan(&id)
	switch {
	case isUniqueViolation(err, "inboxes_user_id_name_key"):
		return inbox.Inbox{}, inbox.ErrNameTaken
	case err != nil:
		return inbox.Inbox{}, fmt.Errorf("creating inbox: %w", err)
	}

	created, err := scanInbox(tx.QueryRow(ctx, getInboxSQL, userID, id))
	if err != nil {
		return inbox.Inbox{}, fmt.Errorf("reading created inbox: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return inbox.Inbox{}, fmt.Errorf("committing inbox transaction: %w", err)
	}
	return created, nil
}

const listInboxesSQL = selectInboxes + `
WHERE i.user_id = $1
ORDER BY i.name`

// List returns userID's inboxes.
func (r *InboxRepository) List(ctx context.Context, userID string) ([]inbox.Inbox, error) {
	rows, err := r.pool.Query(ctx, listInboxesSQL, userID)
	if err != nil {
		return nil, fmt.Errorf("listing inboxes: %w", err)
	}
	defer rows.Close()

	var out []inbox.Inbox
	for rows.Next() {
		i, err := scanInbox(rows)
		if err != nil {
			return nil, fmt.Errorf("scanning inbox: %w", err)
		}
		out = append(out, i)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("listing inboxes: %w", err)
	}
	return out, nil
}

const getInboxSQL = selectInboxes + `
WHERE i.user_id = $1 AND i.id = $2`

// Get returns a single inbox owned by userID, or ErrNotFound.
func (r *InboxRepository) Get(ctx context.Context, userID, id string) (inbox.Inbox, error) {
	i, err := scanInbox(r.pool.QueryRow(ctx, getInboxSQL, userID, id))
	switch {
	case errors.Is(err, pgx.ErrNoRows), isUnreadableID(err):
		return inbox.Inbox{}, inbox.ErrNotFound
	case err != nil:
		return inbox.Inbox{}, fmt.Errorf("reading inbox: %w", err)
	}
	return i, nil
}

const deleteInboxSQL = `DELETE FROM inboxes WHERE user_id = $1 AND id = $2`

// Delete removes id and, via the FK, its mail, provided it is owned by
// userID, or reports ErrNotFound.
func (r *InboxRepository) Delete(ctx context.Context, userID, id string) error {
	tag, err := r.pool.Exec(ctx, deleteInboxSQL, userID, id)
	switch {
	case isUnreadableID(err):
		return inbox.ErrNotFound
	case err != nil:
		return fmt.Errorf("deleting inbox: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return inbox.ErrNotFound
	}
	return nil
}

const (
	lockInboxSQL     = `SELECT next_seq FROM inboxes WHERE id = $1 FOR UPDATE`
	depositExistsSQL = `SELECT EXISTS(SELECT 1 FROM inbox_messages WHERE inbox_id = $1 AND idempotency_key = $2)`
	inboxUsageSQL    = `SELECT count(*), coalesce(sum(size_bytes), 0) FROM inbox_messages WHERE inbox_id = $1`
	insertMessageSQL = `
INSERT INTO inbox_messages (inbox_id, seq, recipient, received_at, size_bytes, idempotency_key, ciphertext)
VALUES ($1, $2, $3, $4, $5, $6, $7)`
	advanceSeqSQL = `UPDATE inboxes SET next_seq = next_seq + 1 WHERE id = $1`
)

// Deposit stores d under the inbox's next seq, or reports stored=false when
// its idempotency key is already there.
//
// The inbox row stays locked until commit, so deposits to one inbox happen
// one at a time. Two properties rest on that: seq order is commit order, so
// a reader whose cursor is at seq n can never be passed by a lower seq
// committing later; and the quota check still holds when the row is inserted.
//
// The duplicate check comes before the quota check: a retransmission of a
// stored message needs no room, so a full inbox must not refuse it.
func (r *InboxRepository) Deposit(ctx context.Context, d inbox.Deposit, lim inbox.Limits) (stored bool, err error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("beginning deposit transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var seq int64
	err = tx.QueryRow(ctx, lockInboxSQL, d.InboxID).Scan(&seq)
	switch {
	case errors.Is(err, pgx.ErrNoRows), isUnreadableID(err):
		return false, inbox.ErrNotFound
	case err != nil:
		return false, fmt.Errorf("locking inbox: %w", err)
	}

	var exists bool
	if err := tx.QueryRow(ctx, depositExistsSQL, d.InboxID, d.IdempotencyKey).Scan(&exists); err != nil {
		return false, fmt.Errorf("checking for a duplicate deposit: %w", err)
	}
	if exists {
		return false, nil
	}

	var (
		messages int
		held     int64
	)
	if err := tx.QueryRow(ctx, inboxUsageSQL, d.InboxID).Scan(&messages, &held); err != nil {
		return false, fmt.Errorf("measuring inbox: %w", err)
	}
	size := len(d.Ciphertext)
	if messages+1 > lim.MaxMessages || held+int64(size) > lim.MaxBytes {
		return false, inbox.ErrFull
	}

	if _, err := tx.Exec(ctx, insertMessageSQL,
		d.InboxID, seq, d.Recipient, d.ReceivedAt, size, d.IdempotencyKey, d.Ciphertext); err != nil {
		return false, fmt.Errorf("storing message: %w", err)
	}
	if _, err := tx.Exec(ctx, advanceSeqSQL, d.InboxID); err != nil {
		return false, fmt.Errorf("advancing inbox seq: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("committing deposit: %w", err)
	}
	return true, nil
}

// One snapshot distinguishes a missing inbox (no rows) from an owned
// inbox with no matches (one row with NULL message columns).
const listMessagesSQL = `
SELECT m.inbox_id::text, m.seq, m.recipient, m.received_at, m.size_bytes
FROM inboxes i
LEFT JOIN LATERAL (
    SELECT inbox_id, seq, recipient, received_at, size_bytes
    FROM inbox_messages
    WHERE inbox_id = i.id AND seq > $3 AND ($4 = '' OR recipient = $4)
    ORDER BY seq
    LIMIT $5
) m ON true
WHERE i.user_id = $1 AND i.id = $2
ORDER BY m.seq`

// ListMessages returns the messages q selects, without their ciphertext. An
// inbox userID does not own is ErrNotFound rather than an empty list.
func (r *InboxRepository) ListMessages(ctx context.Context, userID, inboxID string, q inbox.Query) ([]inbox.Message, error) {
	rows, err := r.pool.Query(ctx, listMessagesSQL, userID, inboxID, q.Since, q.To, q.Limit)
	if err != nil {
		return nil, listMessagesError(err)
	}
	defer rows.Close()

	var out []inbox.Message
	owned := false
	for rows.Next() {
		owned = true
		if rows.RawValues()[0] == nil {
			continue
		}
		var m inbox.Message
		if err := rows.Scan(&m.InboxID, &m.Seq, &m.Recipient, &m.ReceivedAt, &m.Size); err != nil {
			return nil, fmt.Errorf("scanning message: %w", err)
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, listMessagesError(err)
	}
	if !owned {
		return nil, inbox.ErrNotFound
	}
	return out, nil
}

func listMessagesError(err error) error {
	if isUnreadableID(err) {
		return inbox.ErrNotFound
	}
	return fmt.Errorf("listing messages: %w", err)
}

const getMessageSQL = `
SELECT m.inbox_id::text, m.seq, m.recipient, m.received_at, m.size_bytes, m.ciphertext
FROM inbox_messages m
JOIN inboxes i ON i.id = m.inbox_id
WHERE i.user_id = $1 AND m.inbox_id = $2 AND m.seq = $3`

// GetMessage returns one message with its ciphertext, provided its inbox is
// owned by userID, or ErrNotFound.
func (r *InboxRepository) GetMessage(ctx context.Context, userID, inboxID string, seq int64) (inbox.Message, error) {
	var m inbox.Message
	err := r.pool.QueryRow(ctx, getMessageSQL, userID, inboxID, seq).
		Scan(&m.InboxID, &m.Seq, &m.Recipient, &m.ReceivedAt, &m.Size, &m.Ciphertext)
	switch {
	case errors.Is(err, pgx.ErrNoRows), isUnreadableID(err):
		return inbox.Message{}, inbox.ErrNotFound
	case err != nil:
		return inbox.Message{}, fmt.Errorf("reading message: %w", err)
	}
	return m, nil
}

const deleteMessageSQL = `
DELETE FROM inbox_messages m
USING inboxes i
WHERE i.id = m.inbox_id AND i.user_id = $1 AND m.inbox_id = $2 AND m.seq = $3`

// DeleteMessage removes one message, provided its inbox is owned by userID,
// or reports ErrNotFound. Its seq is not freed.
func (r *InboxRepository) DeleteMessage(ctx context.Context, userID, inboxID string, seq int64) error {
	tag, err := r.pool.Exec(ctx, deleteMessageSQL, userID, inboxID, seq)
	switch {
	case isUnreadableID(err):
		return inbox.ErrNotFound
	case err != nil:
		return fmt.Errorf("deleting message: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return inbox.ErrNotFound
	}
	return nil
}

const deleteExpiredSQL = `DELETE FROM inbox_messages WHERE received_at < $1`

// DeleteExpired deletes every message received before before, in any inbox,
// and returns how many it deleted.
func (r *InboxRepository) DeleteExpired(ctx context.Context, before time.Time) (int64, error) {
	tag, err := r.pool.Exec(ctx, deleteExpiredSQL, before)
	if err != nil {
		return 0, fmt.Errorf("deleting expired messages: %w", err)
	}
	return tag.RowsAffected(), nil
}

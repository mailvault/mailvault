package pg

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/mailvault/mailvault/domain/inbox"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// roomy is a quota no test reaches by accident.
var roomy = inbox.Limits{MaxMessages: 1000, MaxBytes: 1 << 20}

// deposit builds a message of size bytes. key names the message: the same key
// is the same message retransmitted.
func deposit(inboxID, key string, size int) inbox.Deposit {
	sum := sha256.Sum256([]byte(key))
	return inbox.Deposit{
		InboxID:        inboxID,
		Recipient:      "a@x.test",
		IdempotencyKey: hex.EncodeToString(sum[:]),
		ReceivedAt:     time.Now().UTC(),
		Ciphertext:     bytes.Repeat([]byte{'x'}, size),
	}
}

// mustDeposit stores d and fails the test if it was not newly stored.
func mustDeposit(t *testing.T, repo *InboxRepository, d inbox.Deposit) {
	t.Helper()
	stored, err := repo.Deposit(context.Background(), d, roomy)
	require.NoError(t, err)
	require.True(t, stored)
}

// openAllConns fills the pool. On a cold one the first deposits run one after
// another while connections are still being opened, and a concurrency test
// passes without any concurrency.
func openAllConns(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	conns := make([]*pgxpool.Conn, pool.Config().MaxConns)
	for i := range conns {
		conn, err := pool.Acquire(context.Background())
		require.NoError(t, err)
		conns[i] = conn
	}
	for _, conn := range conns {
		conn.Release()
	}
}

// listSeqs returns the seqs q selects, in the order they were returned.
func listSeqs(t *testing.T, repo *InboxRepository, userID, inboxID string, q inbox.Query) []int64 {
	t.Helper()
	msgs, err := repo.ListMessages(context.Background(), userID, inboxID, q)
	require.NoError(t, err)
	seqs := make([]int64, 0, len(msgs))
	for _, m := range msgs {
		seqs = append(seqs, m.Seq)
	}
	return seqs
}

func TestInboxCreate_NameTakenAndLimit(t *testing.T) {
	if testing.Short() {
		t.Skip("requires docker")
	}
	pool := startPostgresPool(t)
	ctx := context.Background()
	repo := NewInboxRepository(pool)
	owner := insertUser(t, pool, "o@x.test")
	other := insertUser(t, pool, "p@x.test")

	created, err := repo.Create(ctx, owner, "main", testAgeRecipient, 2)
	require.NoError(t, err)
	assert.NotEmpty(t, created.ID)
	assert.Equal(t, owner, created.UserID)
	assert.Equal(t, "main", created.Name)
	assert.Equal(t, testAgeRecipient, created.AgeRecipient)
	assert.False(t, created.CreatedAt.IsZero())

	_, err = repo.Create(ctx, owner, "main", testAgeRecipient, 2)
	assert.ErrorIs(t, err, inbox.ErrNameTaken)

	second, err := repo.Create(ctx, owner, "alerts", testAgeRecipient, 2)
	require.NoError(t, err)
	_, err = repo.Create(ctx, owner, "third", testAgeRecipient, 2)
	assert.ErrorIs(t, err, inbox.ErrTooManyInboxes)

	_, err = repo.Create(ctx, other, "main", testAgeRecipient, 2)
	require.NoError(t, err, "names and limits are per user")

	list, err := repo.List(ctx, owner)
	require.NoError(t, err)
	assert.Equal(t, []inbox.Inbox{second, created}, list, "the owner's inboxes only, by name")
}

func TestInboxGet_ReportsLastSeqCountAndBytes(t *testing.T) {
	if testing.Short() {
		t.Skip("requires docker")
	}
	pool := startPostgresPool(t)
	ctx := context.Background()
	repo := NewInboxRepository(pool)
	owner := insertUser(t, pool, "o@x.test")
	id := insertInbox(t, pool, owner, "main", testAgeRecipient)

	assertUsage := func(lastSeq int64, messages int, size int64) {
		t.Helper()
		got, err := repo.Get(ctx, owner, id)
		require.NoError(t, err)
		assert.Equal(t, lastSeq, got.LastSeq, "LastSeq")
		assert.Equal(t, messages, got.Messages, "Messages")
		assert.Equal(t, size, got.Bytes, "Bytes")
	}

	assertUsage(0, 0, 0)

	mustDeposit(t, repo, deposit(id, "one", 30))
	mustDeposit(t, repo, deposit(id, "two", 50))
	assertUsage(2, 2, 80)

	require.NoError(t, repo.DeleteMessage(ctx, owner, id, 2))
	assertUsage(2, 1, 30)
}

func TestInbox_AnotherUsersInboxIsNotFound(t *testing.T) {
	if testing.Short() {
		t.Skip("requires docker")
	}
	pool := startPostgresPool(t)
	ctx := context.Background()
	repo := NewInboxRepository(pool)
	owner := insertUser(t, pool, "o@x.test")
	other := insertUser(t, pool, "p@x.test")
	id := insertInbox(t, pool, owner, "main", testAgeRecipient)
	mustDeposit(t, repo, deposit(id, "one", 30))

	for _, tc := range []struct{ name, userID, inboxID string }{
		{"another user's inbox", other, id},
		{"id is not a UUID", owner, "not-a-uuid"},
		{"id holds a NUL", owner, "\x00"},
		{"id is not UTF-8", owner, "\xff"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := repo.Get(ctx, tc.userID, tc.inboxID)
			assert.ErrorIs(t, err, inbox.ErrNotFound, "Get")
			assert.ErrorIs(t, repo.Delete(ctx, tc.userID, tc.inboxID), inbox.ErrNotFound, "Delete")
			_, err = repo.ListMessages(ctx, tc.userID, tc.inboxID, inbox.Query{Limit: 10})
			assert.ErrorIs(t, err, inbox.ErrNotFound, "ListMessages")
			_, err = repo.GetMessage(ctx, tc.userID, tc.inboxID, 1)
			assert.ErrorIs(t, err, inbox.ErrNotFound, "GetMessage")
			assert.ErrorIs(t, repo.DeleteMessage(ctx, tc.userID, tc.inboxID, 1), inbox.ErrNotFound, "DeleteMessage")
		})
	}

	// None of the refused calls touched anything, and the owner's work.
	assert.Equal(t, []int64{1}, listSeqs(t, repo, owner, id, inbox.Query{Limit: 10}))
	require.NoError(t, repo.Delete(ctx, owner, id))
	_, err := repo.Get(ctx, owner, id)
	assert.ErrorIs(t, err, inbox.ErrNotFound)
}

func TestInboxDeposit_SeqIsIncreasingAndNeverReused(t *testing.T) {
	if testing.Short() {
		t.Skip("requires docker")
	}
	pool := startPostgresPool(t)
	repo := NewInboxRepository(pool)
	owner := insertUser(t, pool, "o@x.test")
	id := insertInbox(t, pool, owner, "main", testAgeRecipient)

	for _, key := range []string{"one", "two", "three"} {
		mustDeposit(t, repo, deposit(id, key, 10))
	}
	assert.Equal(t, []int64{1, 2, 3}, listSeqs(t, repo, owner, id, inbox.Query{Limit: 10}))

	require.NoError(t, repo.DeleteMessage(context.Background(), owner, id, 3))
	mustDeposit(t, repo, deposit(id, "four", 10))
	assert.Equal(t, []int64{1, 2, 4}, listSeqs(t, repo, owner, id, inbox.Query{Limit: 10}))
}

func TestInboxDeposit_SameKeyStoresOnce(t *testing.T) {
	if testing.Short() {
		t.Skip("requires docker")
	}
	pool := startPostgresPool(t)
	ctx := context.Background()
	repo := NewInboxRepository(pool)
	owner := insertUser(t, pool, "o@x.test")
	id := insertInbox(t, pool, owner, "main", testAgeRecipient)

	d := deposit(id, "one", 30)
	mustDeposit(t, repo, d)

	// The inbox is full by these limits. A retransmission still succeeds: it
	// needs no room, and refusing it would make the sender retry for days.
	stored, err := repo.Deposit(ctx, d, inbox.Limits{MaxMessages: 1, MaxBytes: 30})
	require.NoError(t, err)
	assert.False(t, stored)
	assert.Equal(t, []int64{1}, listSeqs(t, repo, owner, id, inbox.Query{Limit: 10}))

	mustDeposit(t, repo, deposit(id, "two", 30))
	assert.Equal(t, []int64{1, 2}, listSeqs(t, repo, owner, id, inbox.Query{Limit: 10}))
}

func TestInboxDeposit_ToAMissingInboxIsNotFound(t *testing.T) {
	if testing.Short() {
		t.Skip("requires docker")
	}
	repo := NewInboxRepository(startPostgresPool(t))

	for _, id := range []string{"00000000-0000-0000-0000-000000000000", "not-a-uuid", "\x00"} {
		stored, err := repo.Deposit(context.Background(), deposit(id, "one", 30), roomy)
		assert.ErrorIs(t, err, inbox.ErrNotFound, "%q", id)
		assert.False(t, stored, "%q", id)
	}
}

// TestInboxDeposit_AFailedCommitIsAnError: a nil error is what lets the sender
// be told 250, so it must not be returned for a message the database dropped.
func TestInboxDeposit_AFailedCommitIsAnError(t *testing.T) {
	if testing.Short() {
		t.Skip("requires docker")
	}
	pool := startPostgresPool(t)
	ctx := context.Background()
	repo := NewInboxRepository(pool)
	owner := insertUser(t, pool, "o@x.test")
	id := insertInbox(t, pool, owner, "main", testAgeRecipient)

	// Deferred, so every statement succeeds and only the commit fails.
	_, err := pool.Exec(ctx, `
		CREATE FUNCTION refuse_commit() RETURNS trigger LANGUAGE plpgsql AS
			$$ BEGIN RAISE EXCEPTION 'commit refused'; END $$;
		CREATE CONSTRAINT TRIGGER refuse_commit AFTER INSERT ON inbox_messages
			DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION refuse_commit();`)
	require.NoError(t, err)

	stored, err := repo.Deposit(ctx, deposit(id, "one", 30), roomy)
	require.ErrorContains(t, err, "commit refused")
	assert.False(t, stored)
	assert.Empty(t, listSeqs(t, repo, owner, id, inbox.Query{Limit: 10}))
}

func TestInboxDeposit_AFailedInsertIsAnError(t *testing.T) {
	if testing.Short() {
		t.Skip("requires docker")
	}
	pool := startPostgresPool(t)
	ctx := context.Background()
	repo := NewInboxRepository(pool)
	owner := insertUser(t, pool, "o@x.test")
	id := insertInbox(t, pool, owner, "main", testAgeRecipient)

	_, err := pool.Exec(ctx, `
		CREATE FUNCTION refuse_insert() RETURNS trigger LANGUAGE plpgsql AS
			$$ BEGIN RAISE EXCEPTION 'insert refused'; END $$;
		CREATE TRIGGER refuse_insert BEFORE INSERT ON inbox_messages
			FOR EACH ROW EXECUTE FUNCTION refuse_insert();`)
	require.NoError(t, err)

	stored, err := repo.Deposit(ctx, deposit(id, "one", 30), roomy)
	require.ErrorContains(t, err, "insert refused")
	assert.False(t, stored)
	assert.Empty(t, listSeqs(t, repo, owner, id, inbox.Query{Limit: 10}))
}

func TestInboxDeposit_QuotaIsAtomic(t *testing.T) {
	if testing.Short() {
		t.Skip("requires docker")
	}
	pool := startPostgresPool(t)
	repo := NewInboxRepository(pool)
	owner := insertUser(t, pool, "o@x.test")

	openAllConns(t, pool)

	const depositors = 20
	for _, tc := range []struct {
		name string
		lim  inbox.Limits
		want int
	}{
		{"messages", inbox.Limits{MaxMessages: 5, MaxBytes: 1 << 20}, 5},
		{"bytes", inbox.Limits{MaxMessages: 1000, MaxBytes: 100}, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := insertInbox(t, pool, owner, tc.name, testAgeRecipient)

			type result struct {
				stored bool
				err    error
			}
			results := make([]result, depositors)
			start := make(chan struct{})
			var wg sync.WaitGroup
			for i := range depositors {
				wg.Go(func() {
					<-start
					stored, err := repo.Deposit(context.Background(), deposit(id, fmt.Sprint(i), 30), tc.lim)
					results[i] = result{stored, err}
				})
			}
			close(start)
			wg.Wait()

			var stored, full int
			for _, r := range results {
				switch {
				case r.err == nil && r.stored:
					stored++
				case errors.Is(r.err, inbox.ErrFull):
					full++
				default:
					t.Errorf("unexpected outcome: stored=%v err=%v", r.stored, r.err)
				}
			}
			assert.Equal(t, tc.want, stored, "stored")
			assert.Equal(t, depositors-tc.want, full, "refused as full")
			assert.Len(t, listSeqs(t, repo, owner, id, inbox.Query{Limit: 100}), tc.want, "rows")
		})
	}
}

func TestInboxMessages_TheCursorNeverSkips(t *testing.T) {
	if testing.Short() {
		t.Skip("requires docker")
	}
	pool := startPostgresPool(t)
	repo := NewInboxRepository(pool)
	owner := insertUser(t, pool, "o@x.test")
	id := insertInbox(t, pool, owner, "main", testAgeRecipient)

	openAllConns(t, pool)

	const writers, perWriter = 8, 25
	errs := make(chan error, writers*perWriter)
	done := make(chan struct{})
	var wg sync.WaitGroup
	for w := range writers {
		wg.Go(func() {
			for i := range perWriter {
				stored, err := repo.Deposit(context.Background(), deposit(id, fmt.Sprintf("%d/%d", w, i), 10), roomy)
				if err == nil && !stored {
					err = errors.New("a new message was reported as already stored")
				}
				if err != nil {
					errs <- err
				}
			}
		})
	}
	go func() {
		wg.Wait()
		close(done)
	}()

	var seen []int64
	var cursor int64
	for {
		// Sampled before the read: an empty read proves nothing is left only
		// if every writer had already finished when it began.
		finished := false
		select {
		case <-done:
			finished = true
		default:
		}
		page := listSeqs(t, repo, owner, id, inbox.Query{Since: cursor, Limit: 7})
		if len(page) == 0 {
			if finished {
				break
			}
			continue
		}
		require.LessOrEqual(t, len(page), 7)
		seen = append(seen, page...)
		cursor = page[len(page)-1]
	}

	close(errs)
	for err := range errs {
		t.Errorf("deposit: %v", err)
	}
	want := make([]int64, 0, writers*perWriter)
	for seq := range int64(writers * perWriter) {
		want = append(want, seq+1)
	}
	assert.Equal(t, want, seen, "every seq exactly once, ascending")
}

func TestInboxMessages_ListCarriesNoCiphertextAndFiltersByRecipient(t *testing.T) {
	if testing.Short() {
		t.Skip("requires docker")
	}
	pool := startPostgresPool(t)
	ctx := context.Background()
	repo := NewInboxRepository(pool)
	owner := insertUser(t, pool, "o@x.test")
	id := insertInbox(t, pool, owner, "main", testAgeRecipient)

	for i, recipient := range []string{"a@x.test", "b@x.test", "a@x.test"} {
		d := deposit(id, fmt.Sprint(i), 10+i)
		d.Recipient = recipient
		mustDeposit(t, repo, d)
	}

	before := pool.Stat().AcquireCount()
	all, err := repo.ListMessages(ctx, owner, id, inbox.Query{Limit: 10})
	assert.Equal(t, int64(1), pool.Stat().AcquireCount()-before)
	require.NoError(t, err)
	require.Len(t, all, 3)
	for i, m := range all {
		assert.Nil(t, m.Ciphertext)
		assert.Equal(t, id, m.InboxID)
		assert.Equal(t, 10+i, m.Size)
		assert.False(t, m.ReceivedAt.IsZero())
	}

	onlyA, err := repo.ListMessages(ctx, owner, id, inbox.Query{To: "a@x.test", Limit: 10})
	require.NoError(t, err)
	assert.Equal(t, []inbox.Message{all[0], all[2]}, onlyA)

	none, err := repo.ListMessages(ctx, owner, id, inbox.Query{To: "c@x.test", Limit: 10})
	require.NoError(t, err, "no match in an inbox the user owns is not an error")
	assert.Empty(t, none)
}

func TestInboxMessage_ReturnsTheStoredBytes(t *testing.T) {
	if testing.Short() {
		t.Skip("requires docker")
	}
	pool := startPostgresPool(t)
	ctx := context.Background()
	repo := NewInboxRepository(pool)
	owner := insertUser(t, pool, "o@x.test")
	id := insertInbox(t, pool, owner, "main", testAgeRecipient)

	d := deposit(id, "one", 1)
	// Every byte value, so nothing on the way treats the body as text.
	d.Ciphertext = []byte(inbox.CiphertextMagic)
	for b := range 256 {
		d.Ciphertext = append(d.Ciphertext, byte(b))
	}
	mustDeposit(t, repo, d)

	got, err := repo.GetMessage(ctx, owner, id, 1)
	require.NoError(t, err)
	assert.True(t, bytes.Equal(d.Ciphertext, got.Ciphertext))
	assert.Equal(t, id, got.InboxID)
	assert.Equal(t, int64(1), got.Seq)
	assert.Equal(t, "a@x.test", got.Recipient)
	assert.Equal(t, len(d.Ciphertext), got.Size)
	assert.WithinDuration(t, d.ReceivedAt, got.ReceivedAt, time.Millisecond)

	_, err = repo.GetMessage(ctx, owner, id, 2)
	assert.ErrorIs(t, err, inbox.ErrNotFound)
	assert.ErrorIs(t, repo.DeleteMessage(ctx, owner, id, 2), inbox.ErrNotFound)
}

func TestInboxExpiry_DeletesOnlyOlderAndFreesQuota(t *testing.T) {
	if testing.Short() {
		t.Skip("requires docker")
	}
	pool := startPostgresPool(t)
	ctx := context.Background()
	repo := NewInboxRepository(pool)
	owner := insertUser(t, pool, "o@x.test")
	id := insertInbox(t, pool, owner, "main", testAgeRecipient)

	const day = 24 * time.Hour
	now := time.Now().UTC()
	older, newer := deposit(id, "older", 10), deposit(id, "newer", 10)
	older.ReceivedAt = now.Add(-8 * day)
	newer.ReceivedAt = now.Add(-1 * day)
	mustDeposit(t, repo, older)
	mustDeposit(t, repo, newer)

	lim := inbox.Limits{MaxMessages: 2, MaxBytes: 1 << 20}
	_, err := repo.Deposit(ctx, deposit(id, "next", 10), lim)
	require.ErrorIs(t, err, inbox.ErrFull)

	deleted, err := repo.DeleteExpired(ctx, now.Add(-7*day))
	require.NoError(t, err)
	assert.Equal(t, int64(1), deleted)
	assert.Equal(t, []int64{2}, listSeqs(t, repo, owner, id, inbox.Query{Limit: 10}))

	stored, err := repo.Deposit(ctx, deposit(id, "next", 10), lim)
	require.NoError(t, err)
	assert.True(t, stored)
	assert.Equal(t, []int64{2, 3}, listSeqs(t, repo, owner, id, inbox.Query{Limit: 10}))
}

package pg_test

import (
	"testing"

	"github.com/mailvault/mailvault/domain/inbox"
	"github.com/mailvault/mailvault/gateways/repository/pg"
	"github.com/mailvault/mailvault/internal/testpg"
	"github.com/stretchr/testify/require"
)

// BenchmarkEmptyInboxPoll measures one iteration of a held wait, without
// the sleep between queries. The database and pool are warm before timing.
func BenchmarkEmptyInboxPoll(b *testing.B) {
	pool, _ := testpg.Start(b)
	ctx := b.Context()
	user, err := pg.NewAccountRepository(pool).CreateUserWithKey(ctx, "poll@example.test", "default", "fixture-key-hash")
	require.NoError(b, err)
	repo := pg.NewInboxRepository(pool)
	box, err := repo.Create(ctx, user.ID, "poll", sampleEndpoint(user.ID).AgeRecipient, 1)
	require.NoError(b, err)
	q := inbox.Query{Limit: 1}
	_, err = repo.ListMessages(ctx, user.ID, box.ID, q)
	require.NoError(b, err)
	before := pool.Stat().AcquireCount()
	for b.Loop() {
		msgs, err := repo.ListMessages(ctx, user.ID, box.ID, q)
		if err != nil || len(msgs) != 0 {
			b.Fatalf("empty poll returned %d messages and %v", len(msgs), err)
		}
	}
	b.ReportMetric(float64(pool.Stat().AcquireCount()-before)/float64(b.N), "acquires/op")
}

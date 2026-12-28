package pg_test

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/mailvault/mailvault/domain/endpoint"
	pg "github.com/mailvault/mailvault/gateways/repository/pg"
	"github.com/mailvault/mailvault/internal/testpg"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newEndpointFixture(t *testing.T) (*pg.EndpointRepository, *pg.RoutingRepository, string, context.Context) {
	t.Helper()
	pool, _ := testpg.Start(t)
	ctx := context.Background()
	accounts := pg.NewAccountRepository(pool)
	user, err := accounts.CreateUserWithKey(ctx, "endpoints@example.test", "default", "fixture-key-hash")
	require.NoError(t, err)
	return pg.NewEndpointRepository(pool), pg.NewRoutingRepository(pool), user.ID, ctx
}

func sampleEndpoint(userID string) endpoint.Endpoint {
	return endpoint.Endpoint{
		UserID:       userID,
		Name:         "prod",
		URL:          "https://hooks.example.test/mail",
		AgeRecipient: "age1ql3z7hjy54pw3hyww5ayyfg7zqgvc7w3j2elw8zmrj2kg5sfn9aqmcac8p",
		Encrypt:      true,
		Format:       endpoint.FormatJSON,
		State:        endpoint.StatePending,
		VerifyToken:  "tok-0000000000000000000000000000",
	}
}

// sampleChange is an edit that keeps sampleEndpoint's key, encryption and
// format, and moves it to url. token is what the endpoint is challenged with
// if that turns out to be a move.
func sampleChange(url, token string) endpoint.Change {
	return endpoint.Change{
		URL:          url,
		AgeRecipient: "age1ql3z7hjy54pw3hyww5ayyfg7zqgvc7w3j2elw8zmrj2kg5sfn9aqmcac8p",
		Encrypt:      true,
		Format:       endpoint.FormatJSON,
		Token:        token,
	}
}

func TestEndpointRepository_CreateAndGet(t *testing.T) {
	if testing.Short() {
		t.Skip("requires docker")
	}
	repo, _, userID, ctx := newEndpointFixture(t)

	created, err := repo.Create(ctx, sampleEndpoint(userID))
	require.NoError(t, err)
	assert.NotEmpty(t, created.ID)
	assert.Equal(t, endpoint.StatePending, created.State)

	got, err := repo.Get(ctx, userID, created.ID)
	require.NoError(t, err)
	assert.Equal(t, created.URL, got.URL)
	assert.Equal(t, created.AgeRecipient, got.AgeRecipient)
	assert.True(t, got.Encrypt)

	byName, err := repo.GetByName(ctx, userID, "prod")
	require.NoError(t, err)
	assert.Equal(t, created.ID, byName.ID)
}

func TestEndpointRepository_DuplicateNameIsRejected(t *testing.T) {
	if testing.Short() {
		t.Skip("requires docker")
	}
	repo, _, userID, ctx := newEndpointFixture(t)
	_, err := repo.Create(ctx, sampleEndpoint(userID))
	require.NoError(t, err)

	_, err = repo.Create(ctx, sampleEndpoint(userID))
	assert.ErrorIs(t, err, endpoint.ErrNameTaken)
}

func TestEndpointRepository_AnotherUsersEndpointIsNotFound(t *testing.T) {
	if testing.Short() {
		t.Skip("requires docker")
	}
	repo, _, userID, ctx := newEndpointFixture(t)
	created, err := repo.Create(ctx, sampleEndpoint(userID))
	require.NoError(t, err)

	const otherUser = "00000000-0000-0000-0000-000000000000"
	_, err = repo.Get(ctx, otherUser, created.ID)
	assert.ErrorIs(t, err, endpoint.ErrNotFound)

	assert.ErrorIs(t, repo.Delete(ctx, otherUser, created.ID), endpoint.ErrNotFound)
}

func TestEndpointRepository_EncryptWithoutAKeyIsRefusedByTheSchema(t *testing.T) {
	if testing.Short() {
		t.Skip("requires docker")
	}
	repo, _, userID, ctx := newEndpointFixture(t)
	e := sampleEndpoint(userID)
	e.AgeRecipient = ""
	// encrypt stays true: this is the combination endpoints_key_present
	// exists to make impossible, and it must fail even if a use case bug
	// lets it through.
	_, err := repo.Create(ctx, e)
	assert.Error(t, err)
}

func TestEndpointRepository_RecordOutcomeTracksConsecutiveFailures(t *testing.T) {
	if testing.Short() {
		t.Skip("requires docker")
	}
	repo, _, userID, ctx := newEndpointFixture(t)
	created, err := repo.Create(ctx, sampleEndpoint(userID))
	require.NoError(t, err)

	now := time.Now().UTC()
	require.NoError(t, repo.RecordOutcome(ctx, created.ID, created.Version, false, "status 500", now))
	require.NoError(t, repo.RecordOutcome(ctx, created.ID, created.Version, false, "timeout", now))

	got, err := repo.Get(ctx, userID, created.ID)
	require.NoError(t, err)
	assert.Equal(t, 2, got.ConsecutiveFailures)
	assert.Equal(t, "timeout", got.LastError)
	assert.NotNil(t, got.LastFailureAt)

	// A success resets the counter and clears the error, so "unhealthy" is
	// about now rather than about history.
	require.NoError(t, repo.RecordOutcome(ctx, created.ID, created.Version, true, "", now))
	got, err = repo.Get(ctx, userID, created.ID)
	require.NoError(t, err)
	assert.Equal(t, 0, got.ConsecutiveFailures)
	assert.Equal(t, "", got.LastError)
	assert.NotNil(t, got.LastSuccessAt)
}

// TestEndpointHealth_RecordOutcomeWritesTheUnderlyingRepository pins the
// adapter gateways/poster/http's Recorder is built from: it takes no `at`
// and must still land on the exact same health columns
// EndpointRepository.RecordOutcome writes when called directly, just
// stamped with the adapter's own clock instead of a caller-supplied one.
func TestEndpointHealth_RecordOutcomeWritesTheUnderlyingRepository(t *testing.T) {
	if testing.Short() {
		t.Skip("requires docker")
	}
	repo, _, userID, ctx := newEndpointFixture(t)
	created, err := repo.Create(ctx, sampleEndpoint(userID))
	require.NoError(t, err)

	health := pg.NewEndpointHealth(repo)
	require.NoError(t, health.RecordOutcome(ctx, created.ID, created.Version, false, "endpoint replied 500"))

	got, err := repo.Get(ctx, userID, created.ID)
	require.NoError(t, err)
	assert.Equal(t, 1, got.ConsecutiveFailures)
	assert.Equal(t, "endpoint replied 500", got.LastError)
	assert.NotNil(t, got.LastFailureAt)

	require.NoError(t, health.RecordOutcome(ctx, created.ID, created.Version, true, ""))
	got, err = repo.Get(ctx, userID, created.ID)
	require.NoError(t, err)
	assert.Equal(t, 0, got.ConsecutiveFailures)
	assert.Equal(t, "", got.LastError)
	assert.NotNil(t, got.LastSuccessAt)
}

// The MarkVerified tests pin the consent guarantee behind verification: an
// endpoint becomes verified only for the URL that actually echoed its token.
// The handshake is a network round trip during which the row can be edited,
// deleted or verified by someone else, so the approval is conditional on the
// row still holding the pair the handshake proved, in one statement.

func TestEndpointRepository_MarkVerifiedApprovesTheChallengedConfiguration(t *testing.T) {
	if testing.Short() {
		t.Skip("requires docker")
	}
	repo, _, userID, ctx := newEndpointFixture(t)
	created, err := repo.Create(ctx, sampleEndpoint(userID))
	require.NoError(t, err)

	at := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	require.NoError(t, repo.MarkVerified(ctx, created.ID,
		"https://hooks.example.test/mail", "tok-0000000000000000000000000000", at))

	got, err := repo.Get(ctx, userID, created.ID)
	require.NoError(t, err)
	assert.Equal(t, endpoint.StateVerified, got.State)
	require.NotNil(t, got.VerifiedAt)
	assert.True(t, got.VerifiedAt.Equal(at))

	// A second handshake against the same configuration, finishing later,
	// proved the same thing: it is not a conflict.
	later := at.Add(time.Minute)
	require.NoError(t, repo.MarkVerified(ctx, created.ID,
		"https://hooks.example.test/mail", "tok-0000000000000000000000000000", later))
	got, err = repo.Get(ctx, userID, created.ID)
	require.NoError(t, err)
	assert.Equal(t, endpoint.StateVerified, got.State)
}

func TestEndpointRepository_MarkVerifiedRefusesAConfigurationThatIsNoLongerStored(t *testing.T) {
	if testing.Short() {
		t.Skip("requires docker")
	}
	const (
		oldURL, oldToken = "https://hooks.example.test/mail", "tok-0000000000000000000000000000"
		newURL, newToken = "https://hooks.example.test/new-mail", "tok-1111111111111111111111111111"
		thirdToken       = "tok-2222222222222222222222222222"
	)
	tests := []struct {
		name string
		// the edits that raced the handshake, and what they left in the row
		edits                  []endpoint.Change
		storedURL, storedToken string
		// what the handshake proved
		provenURL, provenToken string
	}{
		{"url and token replaced",
			[]endpoint.Change{sampleChange(newURL, newToken)},
			newURL, newToken, oldURL, oldToken},
		// Moved away and back: the URL matches again, but the proof on hand
		// predates the edits, and each edit asked for a fresh one.
		{"url restored under a new token",
			[]endpoint.Change{sampleChange(newURL, newToken), sampleChange(oldURL, thirdToken)},
			oldURL, thirdToken, oldURL, oldToken},
		// The token alone must not carry an approval over to another URL.
		{"url replaced under the same token",
			[]endpoint.Change{sampleChange(newURL, oldToken)},
			newURL, oldToken, oldURL, oldToken},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			repo, _, userID, ctx := newEndpointFixture(t)
			created, err := repo.Create(ctx, sampleEndpoint(userID))
			require.NoError(t, err)

			for _, edit := range tc.edits {
				_, err = repo.Update(ctx, userID, created.ID, edit)
				require.NoError(t, err)
			}

			err = repo.MarkVerified(ctx, created.ID, tc.provenURL, tc.provenToken, time.Now().UTC())
			assert.ErrorIs(t, err, endpoint.ErrVerificationStale)

			got, err := repo.Get(ctx, userID, created.ID)
			require.NoError(t, err)
			assert.Equal(t, endpoint.StatePending, got.State)
			assert.Nil(t, got.VerifiedAt)
			assert.Equal(t, tc.storedURL, got.URL)

			// The stored configuration is still verifiable on its own proof.
			require.NoError(t, repo.MarkVerified(ctx, created.ID, tc.storedURL, tc.storedToken, time.Now().UTC()))
			got, err = repo.Get(ctx, userID, created.ID)
			require.NoError(t, err)
			assert.Equal(t, endpoint.StateVerified, got.State)
		})
	}
}

func TestEndpointRepository_MarkVerifiedOnADeletedEndpointIsNotFound(t *testing.T) {
	if testing.Short() {
		t.Skip("requires docker")
	}
	repo, _, userID, ctx := newEndpointFixture(t)
	created, err := repo.Create(ctx, sampleEndpoint(userID))
	require.NoError(t, err)
	require.NoError(t, repo.Delete(ctx, userID, created.ID))

	// Deleted and created again under the same name, URL and token: a new
	// endpoint, which the old handshake says nothing about.
	recreated, err := repo.Create(ctx, sampleEndpoint(userID))
	require.NoError(t, err)

	err = repo.MarkVerified(ctx, created.ID, created.URL, created.VerifyToken, time.Now().UTC())
	assert.ErrorIs(t, err, endpoint.ErrNotFound)

	got, err := repo.Get(ctx, userID, recreated.ID)
	require.NoError(t, err)
	assert.Equal(t, endpoint.StatePending, got.State)
	assert.Nil(t, got.VerifiedAt)

	// An id Postgres cannot even parse is the same answer, not a 500.
	err = repo.MarkVerified(ctx, "not-a-uuid", created.URL, created.VerifyToken, time.Now().UTC())
	assert.ErrorIs(t, err, endpoint.ErrNotFound)
}

// TestEndpointRepository_MarkVerifiedRacingAnEditNeverApprovesTheNewURL runs
// the two writes for real, on separate connections. Whichever lands first,
// the row must end pending at the new URL: an approval that lands first is
// reset by the edit, and one that lands second must find the pair gone. A
// check made in a separate read before the write would pass every test above
// and fail this one.
func TestEndpointRepository_MarkVerifiedRacingAnEditNeverApprovesTheNewURL(t *testing.T) {
	if testing.Short() {
		t.Skip("requires docker")
	}
	repo, _, userID, ctx := newEndpointFixture(t)

	const rounds = 100
	for i := 0; i < rounds; i++ {
		e := sampleEndpoint(userID)
		e.Name = fmt.Sprintf("race-%d", i)
		created, err := repo.Create(ctx, e)
		require.NoError(t, err)

		edit := sampleChange("https://hooks.example.test/new-mail", "tok-1111111111111111111111111111")

		var (
			wg                 sync.WaitGroup
			start              = make(chan struct{})
			markErr, updateErr error
		)
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			markErr = repo.MarkVerified(ctx, created.ID, created.URL, created.VerifyToken, time.Now().UTC())
		}()
		go func() {
			defer wg.Done()
			<-start
			_, updateErr = repo.Update(ctx, userID, created.ID, edit)
		}()
		close(start)
		wg.Wait()

		require.NoError(t, updateErr)
		if markErr != nil {
			require.ErrorIs(t, markErr, endpoint.ErrVerificationStale)
		}
		got, err := repo.Get(ctx, userID, created.ID)
		require.NoError(t, err)
		require.Equal(t, "https://hooks.example.test/new-mail", got.URL)
		require.Equal(t, endpoint.StatePending, got.State, "round %d: the new URL never answered a challenge", i)
		require.Nil(t, got.VerifiedAt)
	}
}

// The Update tests pin two things. Verification follows the URL: it is the
// repository, looking at the row it is about to write, that decides whether
// an edit moves the endpoint, and never the caller, whose read may be old.
// And an edit can name the version it was based on, so that two edits from
// the same read cannot both land.

const (
	sampleURL   = "https://hooks.example.test/mail"
	sampleToken = "tok-0000000000000000000000000000"
	movedURL    = "https://hooks.example.test/new-mail"
	movedToken  = "tok-1111111111111111111111111111"
	spareToken  = "tok-2222222222222222222222222222"
)

// TestEndpointRepository_UpdateResetsVerificationWhenTheURLChanges pins the
// security property: moving an endpoint must clear its proof that it ever
// answered a challenge. Without this, a verified endpoint could be repointed
// at a URL that proved nothing while still reporting itself verified, and
// mail would start flowing to a destination that never asked for it.
func TestEndpointRepository_UpdateResetsVerificationWhenTheURLChanges(t *testing.T) {
	if testing.Short() {
		t.Skip("requires docker")
	}
	repo, _, userID, ctx := newEndpointFixture(t)
	created, err := repo.Create(ctx, sampleEndpoint(userID))
	require.NoError(t, err)
	require.NoError(t, repo.MarkVerified(ctx, created.ID, sampleURL, sampleToken, time.Now().UTC()))

	updated, err := repo.Update(ctx, userID, created.ID, sampleChange(movedURL, movedToken))
	require.NoError(t, err)
	assert.Equal(t, endpoint.StatePending, updated.State)
	assert.Nil(t, updated.VerifiedAt)
	assert.Equal(t, movedURL, updated.URL)
	assert.Equal(t, movedToken, updated.VerifyToken)

	// Re-Get so the assertion pins what was actually persisted, not just
	// what the RETURNING clause happened to compute.
	got, err := repo.Get(ctx, userID, created.ID)
	require.NoError(t, err)
	assert.Equal(t, endpoint.StatePending, got.State)
	assert.Nil(t, got.VerifiedAt)
	assert.Equal(t, movedURL, got.URL)
	assert.Equal(t, movedToken, got.VerifyToken)
}

// TestEndpointRepository_UpdateKeepsVerificationWhenTheURLStays is the other
// half: an edit that always reset verification would still pass the test
// above. Changing the format must leave the proof, and the token it was
// given against, exactly as they were.
func TestEndpointRepository_UpdateKeepsVerificationWhenTheURLStays(t *testing.T) {
	if testing.Short() {
		t.Skip("requires docker")
	}
	repo, _, userID, ctx := newEndpointFixture(t)
	created, err := repo.Create(ctx, sampleEndpoint(userID))
	require.NoError(t, err)

	at := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	require.NoError(t, repo.MarkVerified(ctx, created.ID, sampleURL, sampleToken, at))

	edit := sampleChange(sampleURL, spareToken)
	edit.Format = endpoint.FormatRaw
	updated, err := repo.Update(ctx, userID, created.ID, edit)
	require.NoError(t, err)
	assert.Equal(t, endpoint.StateVerified, updated.State)
	assert.Equal(t, endpoint.FormatRaw, updated.Format)

	got, err := repo.Get(ctx, userID, created.ID)
	require.NoError(t, err)
	assert.Equal(t, endpoint.StateVerified, got.State)
	require.NotNil(t, got.VerifiedAt)
	assert.True(t, got.VerifiedAt.Equal(at))
	assert.Equal(t, sampleToken, got.VerifyToken, "a token is replaced only when the URL is")
	assert.Equal(t, endpoint.FormatRaw, got.Format)
}

// TestEndpointRepository_UpdateCannotRestoreAProofTheRowNoLongerHolds is the
// stale writer: something that read the endpoint verified at its first URL,
// and writes that URL back after the endpoint has moved on. Whatever it
// read, the row it lands on is not at that URL, so this is a move like any
// other and the endpoint has to prove itself again.
func TestEndpointRepository_UpdateCannotRestoreAProofTheRowNoLongerHolds(t *testing.T) {
	if testing.Short() {
		t.Skip("requires docker")
	}
	repo, _, userID, ctx := newEndpointFixture(t)
	created, err := repo.Create(ctx, sampleEndpoint(userID))
	require.NoError(t, err)
	require.NoError(t, repo.MarkVerified(ctx, created.ID, sampleURL, sampleToken, time.Now().UTC()))

	_, err = repo.Update(ctx, userID, created.ID, sampleChange(movedURL, movedToken))
	require.NoError(t, err)

	_, err = repo.Update(ctx, userID, created.ID, sampleChange(sampleURL, spareToken))
	require.NoError(t, err)

	got, err := repo.Get(ctx, userID, created.ID)
	require.NoError(t, err)
	assert.Equal(t, sampleURL, got.URL)
	assert.Equal(t, endpoint.StatePending, got.State)
	assert.Nil(t, got.VerifiedAt)
	assert.Equal(t, spareToken, got.VerifyToken)
}

func TestEndpointRepository_UpdateRefusesAVersionThatIsNoLongerCurrent(t *testing.T) {
	if testing.Short() {
		t.Skip("requires docker")
	}
	repo, _, userID, ctx := newEndpointFixture(t)
	created, err := repo.Create(ctx, sampleEndpoint(userID))
	require.NoError(t, err)
	require.Equal(t, int64(1), created.Version)

	// Two edits were prepared from version 1. The first lands.
	first := sampleChange(sampleURL, spareToken)
	first.Format, first.IfVersion = endpoint.FormatRaw, 1
	updated, err := repo.Update(ctx, userID, created.ID, first)
	require.NoError(t, err)
	assert.Equal(t, int64(2), updated.Version)

	// The second would have put the format back to json along with its own
	// change. It is refused, and nothing of it is written.
	second := sampleChange(movedURL, movedToken)
	second.IfVersion = 1
	_, err = repo.Update(ctx, userID, created.ID, second)
	assert.ErrorIs(t, err, endpoint.ErrVersionMismatch)

	got, err := repo.Get(ctx, userID, created.ID)
	require.NoError(t, err)
	assert.Equal(t, sampleURL, got.URL)
	assert.Equal(t, endpoint.FormatRaw, got.Format)
	assert.Equal(t, sampleToken, got.VerifyToken)
	assert.Equal(t, int64(2), got.Version)

	// Read again, and the same edit goes through.
	second.Format, second.IfVersion = endpoint.FormatRaw, 2
	updated, err = repo.Update(ctx, userID, created.ID, second)
	require.NoError(t, err)
	assert.Equal(t, movedURL, updated.URL)
	assert.Equal(t, endpoint.FormatRaw, updated.Format)
	assert.Equal(t, int64(3), updated.Version)
}

// TestEndpointRepository_UpdateWithAVersionStillReportsNotFound keeps the two
// reasons an update matches nothing apart: a version that moved on is a
// conflict, an endpoint that is missing or someone else's is not found.
func TestEndpointRepository_UpdateWithAVersionStillReportsNotFound(t *testing.T) {
	if testing.Short() {
		t.Skip("requires docker")
	}
	repo, _, userID, ctx := newEndpointFixture(t)
	created, err := repo.Create(ctx, sampleEndpoint(userID))
	require.NoError(t, err)

	edit := sampleChange(movedURL, movedToken)
	edit.IfVersion = 1

	const otherUser = "00000000-0000-0000-0000-000000000000"
	_, err = repo.Update(ctx, otherUser, created.ID, edit)
	assert.ErrorIs(t, err, endpoint.ErrNotFound)

	_, err = repo.Update(ctx, userID, "not-a-uuid", edit)
	assert.ErrorIs(t, err, endpoint.ErrNotFound)

	require.NoError(t, repo.Delete(ctx, userID, created.ID))
	_, err = repo.Update(ctx, userID, created.ID, edit)
	assert.ErrorIs(t, err, endpoint.ErrNotFound)
}

// TestEndpointRepository_UpdateWithoutAVersionIsUnconditional keeps the door
// open for a caller that never read a version: it replaces the configuration
// as it always did. It still advances the version, so a caller that did read
// one finds out.
func TestEndpointRepository_UpdateWithoutAVersionIsUnconditional(t *testing.T) {
	if testing.Short() {
		t.Skip("requires docker")
	}
	repo, _, userID, ctx := newEndpointFixture(t)
	created, err := repo.Create(ctx, sampleEndpoint(userID))
	require.NoError(t, err)

	_, err = repo.Update(ctx, userID, created.ID, sampleChange(movedURL, movedToken))
	require.NoError(t, err)
	edit := sampleChange(movedURL, spareToken)
	edit.Format = endpoint.FormatRaw
	updated, err := repo.Update(ctx, userID, created.ID, edit)
	require.NoError(t, err)
	assert.Equal(t, endpoint.FormatRaw, updated.Format)
	assert.Equal(t, int64(3), updated.Version)
}

// TestEndpointRepository_HealthAndVerificationDoNotMoveTheVersion: the
// version counts edits to the configuration. Delivery outcomes arrive from
// the SMTP path all day, and a handshake completes on its own schedule; if
// either advanced the version, an owner editing a busy endpoint would be
// told it had changed under them when nothing they can set had.
func TestEndpointRepository_HealthAndVerificationDoNotMoveTheVersion(t *testing.T) {
	if testing.Short() {
		t.Skip("requires docker")
	}
	repo, _, userID, ctx := newEndpointFixture(t)
	created, err := repo.Create(ctx, sampleEndpoint(userID))
	require.NoError(t, err)

	now := time.Now().UTC()
	require.NoError(t, repo.RecordOutcome(ctx, created.ID, created.Version, false, "status 500", now))
	require.NoError(t, repo.RecordOutcome(ctx, created.ID, created.Version, true, "", now))
	require.NoError(t, repo.MarkVerified(ctx, created.ID, sampleURL, sampleToken, now))

	got, err := repo.Get(ctx, userID, created.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(1), got.Version)

	edit := sampleChange(sampleURL, spareToken)
	edit.Format, edit.IfVersion = endpoint.FormatRaw, 1
	updated, err := repo.Update(ctx, userID, created.ID, edit)
	require.NoError(t, err)
	assert.Equal(t, endpoint.StateVerified, updated.State, "the edit must not undo the handshake either")
	assert.Equal(t, 0, updated.ConsecutiveFailures)
}

// TestEndpointRepository_ConcurrentUpdatesFromTheSameReadLetOneThrough runs
// two edits prepared from the same version on separate connections. Exactly
// one may land, and the row must then be that edit in full: not the other
// one, and not a blend of the two.
func TestEndpointRepository_ConcurrentUpdatesFromTheSameReadLetOneThrough(t *testing.T) {
	if testing.Short() {
		t.Skip("requires docker")
	}
	repo, _, userID, ctx := newEndpointFixture(t)

	const rounds = 100
	for i := 0; i < rounds; i++ {
		e := sampleEndpoint(userID)
		e.Name = fmt.Sprintf("race-%d", i)
		created, err := repo.Create(ctx, e)
		require.NoError(t, err)

		move := sampleChange(movedURL, movedToken)
		move.IfVersion = 1
		reformat := sampleChange(sampleURL, spareToken)
		reformat.Format, reformat.IfVersion = endpoint.FormatRaw, 1

		var (
			wg              sync.WaitGroup
			start           = make(chan struct{})
			moveErr, fmtErr error
		)
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			_, moveErr = repo.Update(ctx, userID, created.ID, move)
		}()
		go func() {
			defer wg.Done()
			<-start
			_, fmtErr = repo.Update(ctx, userID, created.ID, reformat)
		}()
		close(start)
		wg.Wait()

		got, err := repo.Get(ctx, userID, created.ID)
		require.NoError(t, err)
		require.Equal(t, int64(2), got.Version, "round %d", i)

		switch {
		case moveErr == nil && fmtErr != nil:
			require.ErrorIs(t, fmtErr, endpoint.ErrVersionMismatch)
			require.Equal(t, movedURL, got.URL, "round %d", i)
			require.Equal(t, endpoint.FormatJSON, got.Format, "round %d", i)
			require.Equal(t, movedToken, got.VerifyToken, "round %d", i)
		case fmtErr == nil && moveErr != nil:
			require.ErrorIs(t, moveErr, endpoint.ErrVersionMismatch)
			require.Equal(t, sampleURL, got.URL, "round %d", i)
			require.Equal(t, endpoint.FormatRaw, got.Format, "round %d", i)
			require.Equal(t, sampleToken, got.VerifyToken, "round %d", i)
		default:
			t.Fatalf("round %d: exactly one edit must land (move: %v, reformat: %v)", i, moveErr, fmtErr)
		}
	}
}

// TestEndpointRepository_DeleteRemovesTheOwnersEndpoint pins the positive
// path of Delete: without it, a Delete that always reported ErrNotFound
// regardless of ownership would still pass the suite, since the only other
// Delete assertion covers the cross-user rejection.
func TestEndpointRepository_DeleteRemovesTheOwnersEndpoint(t *testing.T) {
	if testing.Short() {
		t.Skip("requires docker")
	}
	repo, _, userID, ctx := newEndpointFixture(t)
	created, err := repo.Create(ctx, sampleEndpoint(userID))
	require.NoError(t, err)

	require.NoError(t, repo.Delete(ctx, userID, created.ID))

	_, err = repo.Get(ctx, userID, created.ID)
	assert.ErrorIs(t, err, endpoint.ErrNotFound)
}

func TestEndpointHealthFollowsTheResolvedConfiguration(t *testing.T) {
	if testing.Short() {
		t.Skip("requires docker")
	}
	repo, _, owner, ctx := newEndpointFixture(t)
	a, err := repo.Create(ctx, sampleEndpoint(owner))
	require.NoError(t, err)
	now := time.Now().UTC()
	require.NoError(t, repo.MarkVerified(ctx, a.ID, sampleURL, sampleToken, now))
	require.NoError(t, repo.RecordOutcome(ctx, a.ID, a.Version, false, "old", now))
	b, err := repo.Update(ctx, owner, a.ID, sampleChange(movedURL, movedToken))
	require.NoError(t, err)
	assert.Zero(t, b.ConsecutiveFailures)
	assert.Empty(t, b.LastError)
	assert.Nil(t, b.LastFailureAt)
	require.NoError(t, repo.MarkVerified(ctx, b.ID, movedURL, movedToken, now))
	require.NoError(t, repo.RecordOutcome(ctx, b.ID, b.Version, false, "current", now))
	for _, v := range []int64{a.Version, 0} {
		require.NoError(t, repo.RecordOutcome(ctx, a.ID, v, true, "", now))
	}
	got, err := repo.Get(ctx, owner, a.ID)
	require.NoError(t, err)
	assert.Equal(t, 1, got.ConsecutiveFailures)
	assert.Equal(t, "current", got.LastError)
	assert.Nil(t, got.LastSuccessAt)
	back, err := repo.Update(ctx, owner, b.ID, sampleChange(sampleURL, sampleToken))
	require.NoError(t, err)
	require.NoError(t, repo.RecordOutcome(ctx, back.ID, back.Version, true, "", now))
	require.NoError(t, repo.RecordOutcome(ctx, a.ID, a.Version, false, "old", now))
	got, err = repo.Get(ctx, owner, a.ID)
	require.NoError(t, err)
	assert.Zero(t, got.ConsecutiveFailures)
	assert.NotNil(t, got.LastSuccessAt)
	assert.Equal(t, back.Version, got.Version)
}

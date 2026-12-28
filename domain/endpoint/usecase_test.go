package endpoint_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/mailvault/mailvault/domain/endpoint"
	"github.com/mailvault/mailvault/internal/agecrypt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testRecipient = "age1ql3z7hjy54pw3hyww5ayyfg7zqgvc7w3j2elw8zmrj2kg5sfn9aqmcac8p"

// parseAgeRecipient is the validator the daemon wires: the real age parser.
func parseAgeRecipient(s string) error {
	_, err := agecrypt.ParseRecipient(s)
	return err
}

func discardLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// Two use cases built with different validators each judge a recipient by
// their own, at the same time: the validator belongs to the instance, and
// nothing one of them is given can change what the other accepts.
func TestNew_EachUseCaseValidatesWithTheValidatorItWasBuiltWith(t *testing.T) {
	only := func(accepted string) func(string) error {
		return func(s string) error {
			if s != accepted {
				return errors.New("not the recipient this instance accepts")
			}
			return nil
		}
	}

	for _, tc := range []struct{ name, accepts, refuses string }{
		{"first", "age1first", "age1second"},
		{"second", "age1second", "age1first"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			uc := endpoint.New(newFakeRepo(), &fakeChallenger{}, fakeURLChecker{}, only(tc.accepts), discardLog())

			for i := range 100 {
				in := validInput()
				in.Name = fmt.Sprintf("hook-%d", i)

				in.AgeRecipient = tc.accepts
				_, err := uc.Add(context.Background(), "user-1", in)
				require.NoError(t, err, "its own recipient")

				in.Name += "-other"
				in.AgeRecipient = tc.refuses
				_, err = uc.Add(context.Background(), "user-1", in)
				require.ErrorIs(t, err, endpoint.ErrInvalidRecipient, "the other instance's recipient")
			}
		})
	}
}

// A use case built without a validator cannot tell a usable key from an
// unusable one, so it refuses every endpoint that needs one checked. An
// endpoint that posts plaintext has no key to check and is unaffected.
func TestAdd_WithoutAValidatorAnEndpointThatNeedsItsKeyCheckedIsRefused(t *testing.T) {
	repo := newFakeRepo()
	uc := endpoint.New(repo, &fakeChallenger{}, fakeURLChecker{}, nil, discardLog())

	encrypted := validInput()
	_, err := uc.Add(context.Background(), "user-1", encrypted)

	require.ErrorIs(t, err, endpoint.ErrInvalidRecipient)
	assert.Empty(t, repo.items, "nothing is stored with a key nobody checked")

	plaintext := validInput()
	plaintext.Encrypt, plaintext.AgeRecipient = false, ""
	_, err = uc.Add(context.Background(), "user-1", plaintext)
	require.NoError(t, err)
}

// --- fakes -----------------------------------------------------------------

type fakeRepo struct {
	mu     sync.Mutex
	items  map[string]endpoint.Endpoint
	nextID int
}

func newFakeRepo() *fakeRepo { return &fakeRepo{items: map[string]endpoint.Endpoint{}} }

func (f *fakeRepo) Create(_ context.Context, e endpoint.Endpoint) (endpoint.Endpoint, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, x := range f.items {
		if x.UserID == e.UserID && x.Name == e.Name {
			return endpoint.Endpoint{}, endpoint.ErrNameTaken
		}
	}
	f.nextID++
	e.ID = fmt.Sprintf("ep-%d", f.nextID)
	e.Version = 1
	e.CreatedAt, e.UpdatedAt = time.Unix(0, 0), time.Unix(0, 0)
	f.items[e.ID] = e
	return e, nil
}

func (f *fakeRepo) List(_ context.Context, userID string, _ endpoint.Query) ([]endpoint.Endpoint, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := []endpoint.Endpoint{}
	for _, e := range f.items {
		if e.UserID == userID {
			out = append(out, e)
		}
	}
	return out, nil
}

func (f *fakeRepo) Get(_ context.Context, userID, id string) (endpoint.Endpoint, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	e, ok := f.items[id]
	if !ok || e.UserID != userID {
		return endpoint.Endpoint{}, endpoint.ErrNotFound
	}
	return e, nil
}

func (f *fakeRepo) GetByName(_ context.Context, userID, name string) (endpoint.Endpoint, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, e := range f.items {
		if e.UserID == userID && e.Name == name {
			return e, nil
		}
	}
	return endpoint.Endpoint{}, endpoint.ErrNotFound
}

func (f *fakeRepo) Update(_ context.Context, userID, id string, in endpoint.Change) (endpoint.Endpoint, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	e, ok := f.items[id]
	if !ok || e.UserID != userID {
		return endpoint.Endpoint{}, endpoint.ErrNotFound
	}
	if in.IfVersion != 0 && in.IfVersion != e.Version {
		return endpoint.Endpoint{}, endpoint.ErrVersionMismatch
	}
	if e.URL != in.URL {
		e.ConsecutiveFailures, e.LastError, e.LastSuccessAt, e.LastFailureAt = 0, "", nil, nil
		e.State, e.VerifyToken, e.VerifiedAt = endpoint.StatePending, in.Token, nil
	}
	e.URL, e.AgeRecipient, e.Encrypt, e.Format = in.URL, in.AgeRecipient, in.Encrypt, in.Format
	e.Version++
	f.items[id] = e
	return e, nil
}

func (f *fakeRepo) Delete(_ context.Context, userID, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	e, ok := f.items[id]
	if !ok || e.UserID != userID {
		return endpoint.ErrNotFound
	}
	delete(f.items, id)
	return nil
}

func (f *fakeRepo) MarkVerified(_ context.Context, id, url, token string, at time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	e, ok := f.items[id]
	if !ok {
		return endpoint.ErrNotFound
	}
	if e.URL != url || e.VerifyToken != token {
		return endpoint.ErrVerificationStale
	}
	e.State, e.VerifiedAt = endpoint.StateVerified, &at
	f.items[id] = e
	return nil
}

func (f *fakeRepo) RecordOutcome(_ context.Context, id string, version int64, ok bool, reason string, at time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	e, found := f.items[id]
	if !found {
		return endpoint.ErrNotFound
	}
	if version == 0 {
		version = 1
	}
	if version != e.Version {
		return nil
	}
	if ok {
		e.ConsecutiveFailures, e.LastError, e.LastSuccessAt = 0, "", &at
	} else {
		e.ConsecutiveFailures++
		e.LastError, e.LastFailureAt = reason, &at
	}
	f.items[id] = e
	return nil
}

type fakeChallenger struct {
	mu                 sync.Mutex
	err                error
	calls              int
	lastURL, lastToken string

	// refuse fails the handshake for specific URLs only, so one endpoint
	// can answer while another stays silent within the same test.
	refuse map[string]error
	// during runs once, in the middle of the first handshake against its
	// URL: after the challenge was issued and before the use case learns
	// the answer. It is where a test interleaves a concurrent request.
	during map[string]func()
}

func (f *fakeChallenger) Challenge(_ context.Context, url, token, _ string) error {
	f.mu.Lock()
	f.calls++
	f.lastURL, f.lastToken = url, token
	err := f.err
	if e, ok := f.refuse[url]; ok {
		err = e
	}
	hook := f.during[url]
	delete(f.during, url)
	f.mu.Unlock()

	// Outside the lock: the hook calls back into the use case, which may
	// challenge again.
	if hook != nil {
		hook()
	}
	return err
}

type fakeURLChecker struct{ err error }

func (f fakeURLChecker) CheckURL(context.Context, string) error { return f.err }

func newUseCase(t *testing.T) (*endpoint.UseCase, *fakeRepo, *fakeChallenger) {
	t.Helper()
	repo, ch := newFakeRepo(), &fakeChallenger{}
	uc := endpoint.New(repo, ch, fakeURLChecker{}, parseAgeRecipient, discardLog())
	return uc, repo, ch
}

func validInput() endpoint.Input {
	return endpoint.Input{
		Name:         "prod",
		URL:          "https://hooks.example.test/mail",
		AgeRecipient: testRecipient,
		Encrypt:      true,
		Format:       endpoint.FormatJSON,
	}
}

// --- tests -----------------------------------------------------------------

func TestAdd_VerifiesImmediatelyWhenTheEndpointAnswers(t *testing.T) {
	uc, _, ch := newUseCase(t)

	got, err := uc.Add(context.Background(), "user-1", validInput())
	require.NoError(t, err)

	assert.Equal(t, endpoint.StateVerified, got.State)
	require.NotNil(t, got.VerifiedAt)
	assert.Equal(t, 1, ch.calls)
	assert.Equal(t, "https://hooks.example.test/mail", ch.lastURL)
	assert.Len(t, ch.lastToken, 64, "token is hex of 32 random bytes")
}

func TestAdd_LeavesTheEndpointPendingWhenTheChallengeFails(t *testing.T) {
	uc, _, ch := newUseCase(t)
	ch.err = errors.New("connection refused")

	// A failed challenge is not a failed Add: the endpoint exists, it simply
	// has not proved itself yet, and `endpoint verify` can retry it. Refusing
	// to create it would make a transient outage look like a typo.
	got, err := uc.Add(context.Background(), "user-1", validInput())
	require.NoError(t, err)
	assert.Equal(t, endpoint.StatePending, got.State)
	assert.Nil(t, got.VerifiedAt)
}

func TestAdd_MintsADistinctTokenEachTime(t *testing.T) {
	uc, _, ch := newUseCase(t)
	_, err := uc.Add(context.Background(), "user-1", validInput())
	require.NoError(t, err)
	first := ch.lastToken

	in := validInput()
	in.Name = "staging"
	_, err = uc.Add(context.Background(), "user-1", in)
	require.NoError(t, err)

	assert.NotEqual(t, first, ch.lastToken)
}

func TestAdd_RejectsBadInput(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*endpoint.Input)
		want   error
	}{
		{"empty name", func(i *endpoint.Input) { i.Name = "" }, endpoint.ErrInvalidName},
		{"name with a space", func(i *endpoint.Input) { i.Name = "my endpoint" }, endpoint.ErrInvalidName},
		{"name too long", func(i *endpoint.Input) { i.Name = string(make([]byte, 65)) }, endpoint.ErrInvalidName},
		{"bad format", func(i *endpoint.Input) { i.Format = "xml" }, endpoint.ErrInvalidFormat},
		{"bad age recipient", func(i *endpoint.Input) { i.AgeRecipient = "not-a-key" }, endpoint.ErrInvalidRecipient},
		{"encrypt with no key", func(i *endpoint.Input) { i.AgeRecipient = "" }, endpoint.ErrKeyRequired},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			uc, _, _ := newUseCase(t)
			in := validInput()
			tc.mutate(&in)
			_, err := uc.Add(context.Background(), "user-1", in)
			assert.ErrorIs(t, err, tc.want)
		})
	}
}

func TestAdd_RejectsAURLTheEgressGuardRefuses(t *testing.T) {
	repo, ch := newFakeRepo(), &fakeChallenger{}
	uc := endpoint.New(repo, ch, fakeURLChecker{err: errors.New("blocked")}, parseAgeRecipient, discardLog())

	_, err := uc.Add(context.Background(), "user-1", validInput())
	assert.ErrorIs(t, err, endpoint.ErrInvalidURL)

	// Nothing was created and nothing was contacted: a blocked URL must not
	// leave a row behind, or an SSRF target becomes a stored, retryable one.
	items, _ := repo.List(context.Background(), "user-1", endpoint.Query{Limit: 100})
	assert.Empty(t, items)
	assert.Zero(t, ch.calls)
}

func TestAdd_AllowsNoEncryptWithoutAKey(t *testing.T) {
	uc, _, _ := newUseCase(t)
	in := validInput()
	in.Encrypt, in.AgeRecipient = false, ""

	got, err := uc.Add(context.Background(), "user-1", in)
	require.NoError(t, err)
	assert.False(t, got.Encrypt)
	assert.Equal(t, "", got.AgeRecipient)
}

func TestAdd_RefusesAKeyItWasToldNotToUse(t *testing.T) {
	// The two say opposite things. Dropping the key would post in the clear
	// to someone who sent a key; nothing is stored instead.
	uc, repo, ch := newUseCase(t)
	in := validInput()
	in.Encrypt = false

	_, err := uc.Add(context.Background(), "user-1", in)
	require.ErrorIs(t, err, endpoint.ErrKeyUnused)

	items, _ := repo.List(context.Background(), "user-1", endpoint.Query{Limit: 100})
	assert.Empty(t, items)
	assert.Zero(t, ch.calls)
}

func TestUpdate_RefusesAKeyItWasToldNotToUse(t *testing.T) {
	uc, _, _ := newUseCase(t)
	created, err := uc.Add(context.Background(), "user-1", validInput())
	require.NoError(t, err)

	in := validInput()
	in.Encrypt = false
	_, err = uc.Update(context.Background(), "user-1", created.ID, in, 0)
	require.ErrorIs(t, err, endpoint.ErrKeyUnused)

	after, err := uc.Get(context.Background(), "user-1", created.ID)
	require.NoError(t, err)
	assert.True(t, after.Encrypt, "the refused edit must not have turned encryption off")
	assert.Equal(t, created.AgeRecipient, after.AgeRecipient)
}

func TestUpdate_ChangingTheURLResetsVerification(t *testing.T) {
	uc, _, ch := newUseCase(t)
	created, err := uc.Add(context.Background(), "user-1", validInput())
	require.NoError(t, err)
	require.Equal(t, endpoint.StateVerified, created.State)

	firstToken := ch.lastToken
	ch.err = errors.New("refused") // so the re-challenge leaves it pending

	in := validInput()
	in.URL = "https://other.example.test/mail"
	got, err := uc.Update(context.Background(), "user-1", created.ID, in, 0)
	require.NoError(t, err)

	assert.Equal(t, endpoint.StatePending, got.State)
	assert.Nil(t, got.VerifiedAt)
	assert.NotEqual(t, firstToken, ch.lastToken, "a new URL gets a new token")
}

func TestUpdate_ChangingOnlyTheKeyKeepsVerification(t *testing.T) {
	uc, _, ch := newUseCase(t)
	created, err := uc.Add(context.Background(), "user-1", validInput())
	require.NoError(t, err)
	callsAfterAdd := ch.calls

	in := validInput()
	in.Format = endpoint.FormatRaw

	got, err := uc.Update(context.Background(), "user-1", created.ID, in, 0)
	require.NoError(t, err)
	assert.Equal(t, endpoint.StateVerified, got.State)
	assert.Equal(t, callsAfterAdd, ch.calls, "no re-challenge for a same-URL change")
}

func TestVerify_RetriesTheHandshake(t *testing.T) {
	uc, _, ch := newUseCase(t)
	ch.err = errors.New("refused")
	created, err := uc.Add(context.Background(), "user-1", validInput())
	require.NoError(t, err)
	require.Equal(t, endpoint.StatePending, created.State)

	ch.err = nil
	got, err := uc.Verify(context.Background(), "user-1", created.ID)
	require.NoError(t, err)
	assert.Equal(t, endpoint.StateVerified, got.State)
}

func TestVerify_ReportsTheFailureRatherThanSwallowingIt(t *testing.T) {
	uc, _, ch := newUseCase(t)
	ch.err = errors.New("refused")
	created, err := uc.Add(context.Background(), "user-1", validInput())
	require.NoError(t, err)

	// Add tolerates a failed challenge; an explicit Verify must not, or the
	// CLI has no way to tell the user what went wrong.
	_, err = uc.Verify(context.Background(), "user-1", created.ID)
	assert.ErrorIs(t, err, endpoint.ErrNotVerified)
}

func TestGetAndDelete_EnforceOwnership(t *testing.T) {
	uc, _, _ := newUseCase(t)
	created, err := uc.Add(context.Background(), "user-1", validInput())
	require.NoError(t, err)

	_, err = uc.Get(context.Background(), "user-2", created.ID)
	assert.ErrorIs(t, err, endpoint.ErrNotFound)
	assert.ErrorIs(t, uc.Delete(context.Background(), "user-2", created.ID), endpoint.ErrNotFound)
}

// --- a handshake proves one URL, not whatever is stored when it returns -----

const (
	urlA = "https://hooks.example.test/mail"
	urlB = "https://other.example.test/mail"
	urlC = "https://third.example.test/mail"
)

func inputFor(url string) endpoint.Input {
	in := validInput()
	in.URL = url
	return in
}

// stored reads the endpoint back from the repository: the assertions below
// are about what was persisted, not about what a use case method returned.
func stored(t *testing.T, repo *fakeRepo, id string) endpoint.Endpoint {
	t.Helper()
	e, err := repo.Get(context.Background(), "user-1", id)
	require.NoError(t, err)
	return e
}

func TestVerify_DoesNotApproveAURLChangedDuringTheHandshake(t *testing.T) {
	uc, repo, ch := newUseCase(t)
	ctx := context.Background()

	// B never answers a challenge. A does, but only once the test lets it.
	ch.refuse = map[string]error{urlA: errors.New("refused"), urlB: errors.New("refused")}
	created, err := uc.Add(ctx, "user-1", inputFor(urlA))
	require.NoError(t, err)
	require.Equal(t, endpoint.StatePending, created.State)
	delete(ch.refuse, urlA)

	// While A's handshake is in flight, the owner repoints the endpoint at
	// B. A then echoes its token: a correct answer, about a URL that is no
	// longer the one stored.
	ch.during = map[string]func(){urlA: func() {
		_, err := uc.Update(ctx, "user-1", created.ID, inputFor(urlB), 0)
		require.NoError(t, err)
	}}
	_, err = uc.Verify(ctx, "user-1", created.ID)
	assert.ErrorIs(t, err, endpoint.ErrVerificationStale)

	got := stored(t, repo, created.ID)
	assert.Equal(t, urlB, got.URL)
	assert.Equal(t, endpoint.StatePending, got.State, "B never completed a handshake")
	assert.Nil(t, got.VerifiedAt)
}

func TestAdd_DoesNotApproveAURLChangedDuringTheHandshake(t *testing.T) {
	uc, repo, ch := newUseCase(t)
	ctx := context.Background()
	ch.refuse = map[string]error{urlB: errors.New("refused")}

	// Add's own handshake against A is still in flight when a second
	// request, which found the new endpoint by name, repoints it at B.
	ch.during = map[string]func(){urlA: func() {
		e, err := uc.GetByName(ctx, "user-1", "prod")
		require.NoError(t, err)
		_, err = uc.Update(ctx, "user-1", e.ID, inputFor(urlB), 0)
		require.NoError(t, err)
	}}
	got, err := uc.Add(ctx, "user-1", inputFor(urlA))

	// Like a refused handshake, a superseded one is not a failed Add: the
	// endpoint exists, and what Add reports about it is that it is pending.
	require.NoError(t, err)
	assert.Equal(t, endpoint.StatePending, got.State)
	assert.Nil(t, got.VerifiedAt)

	persisted := stored(t, repo, got.ID)
	assert.Equal(t, urlB, persisted.URL)
	assert.Equal(t, endpoint.StatePending, persisted.State, "B never completed a handshake")
	assert.Nil(t, persisted.VerifiedAt)
}

func TestUpdate_DoesNotApproveAURLChangedDuringTheHandshake(t *testing.T) {
	uc, repo, ch := newUseCase(t)
	ctx := context.Background()
	created, err := uc.Add(ctx, "user-1", inputFor(urlA))
	require.NoError(t, err)
	require.Equal(t, endpoint.StateVerified, created.State)

	// The move to B is being verified when a second edit moves it to C.
	ch.refuse = map[string]error{urlC: errors.New("refused")}
	ch.during = map[string]func(){urlB: func() {
		_, err := uc.Update(ctx, "user-1", created.ID, inputFor(urlC), 0)
		require.NoError(t, err)
	}}
	got, err := uc.Update(ctx, "user-1", created.ID, inputFor(urlB), 0)

	require.NoError(t, err)
	assert.Equal(t, endpoint.StatePending, got.State)
	assert.Nil(t, got.VerifiedAt)

	persisted := stored(t, repo, created.ID)
	assert.Equal(t, urlC, persisted.URL)
	assert.Equal(t, endpoint.StatePending, persisted.State, "C never completed a handshake")
	assert.Nil(t, persisted.VerifiedAt)
}

// --- an edit writes what it was asked to, not what it happened to read ------

// hookURLChecker passes every URL, and runs a step the first time one given
// URL is screened. Update screens the URL after reading the endpoint and
// before writing it, so this is where a test slips another request between
// the two.
type hookURLChecker struct {
	mu     sync.Mutex
	during map[string]func()
}

func (h *hookURLChecker) CheckURL(_ context.Context, url string) error {
	h.mu.Lock()
	hook := h.during[url]
	delete(h.during, url)
	h.mu.Unlock()
	if hook != nil {
		hook()
	}
	return nil
}

func TestUpdate_AnEditBasedOnAStaleReadDoesNotRestoreTheOldVerification(t *testing.T) {
	repo, ch, urls := newFakeRepo(), &fakeChallenger{}, &hookURLChecker{}
	uc := endpoint.New(repo, ch, urls, parseAgeRecipient, discardLog())
	ctx := context.Background()

	created, err := uc.Add(ctx, "user-1", inputFor(urlA))
	require.NoError(t, err)
	require.Equal(t, endpoint.StateVerified, created.State)

	// From here on neither URL answers a challenge.
	ch.refuse = map[string]error{urlA: errors.New("refused"), urlB: errors.New("refused")}

	// A format-only edit has read the endpoint, verified at A, when another
	// request moves it to B. That move discarded A's proof.
	urls.during = map[string]func(){urlA: func() {
		_, err := uc.Update(ctx, "user-1", created.ID, inputFor(urlB), 0)
		require.NoError(t, err)
	}}
	formatOnly := inputFor(urlA)
	formatOnly.Format = endpoint.FormatRaw
	_, err = uc.Update(ctx, "user-1", created.ID, formatOnly, 0)
	require.NoError(t, err)

	// The first edit's body names A, so A is what is stored. But it is A
	// after having been B: verified again only if A proves itself again,
	// which it did not.
	got := stored(t, repo, created.ID)
	assert.Equal(t, urlA, got.URL)
	assert.Equal(t, endpoint.FormatRaw, got.Format)
	assert.Equal(t, endpoint.StatePending, got.State, "the proof read before the move must not be written back")
	assert.Nil(t, got.VerifiedAt)
}

func TestUpdate_RefusesAnEditBasedOnAVersionThatIsNoLongerCurrent(t *testing.T) {
	uc, repo, ch := newUseCase(t)
	ctx := context.Background()
	created, err := uc.Add(ctx, "user-1", inputFor(urlA))
	require.NoError(t, err)
	require.Equal(t, int64(1), created.Version)

	// Two edits are prepared from the same read. The first lands.
	reformat := inputFor(urlA)
	reformat.Format = endpoint.FormatRaw
	updated, err := uc.Update(ctx, "user-1", created.ID, reformat, 1)
	require.NoError(t, err)
	assert.Equal(t, int64(2), updated.Version)
	callsBefore := ch.calls

	// The second still carries format json, as read. Applying it would put
	// the format back; it is refused instead, and B is never contacted.
	_, err = uc.Update(ctx, "user-1", created.ID, inputFor(urlB), 1)
	assert.ErrorIs(t, err, endpoint.ErrVersionMismatch)

	got := stored(t, repo, created.ID)
	assert.Equal(t, urlA, got.URL)
	assert.Equal(t, endpoint.FormatRaw, got.Format)
	assert.Equal(t, endpoint.StateVerified, got.State)
	assert.Equal(t, callsBefore, ch.calls, "a refused edit must not challenge anything")
}

package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/mailvault/mailvault/domain/inbox"
	"github.com/mailvault/mailvault/internal/agecrypt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeInboxes is an InboxService that records what the handlers asked for and
// answers with whatever the test set. err, when set, is every method's answer.
type fakeInboxes struct {
	mu sync.Mutex

	err     error
	box     inbox.Inbox
	boxes   []inbox.Inbox
	msgs    []inbox.Message
	message inbox.Message
	stored  bool

	// block, when non-nil, makes Messages hold until its ctx is done and then
	// send ctx.Err() on it. started is closed once the wait has begun.
	block   chan error
	started chan struct{}

	calls     []string
	userID    string
	inboxID   string
	name      string
	recipient string
	query     inbox.Query
	wait      time.Duration
	seq       int64
	deposit   inbox.Deposit
}

func (f *fakeInboxes) record(call, userID, inboxID string) {
	f.calls = append(f.calls, call)
	f.userID, f.inboxID = userID, inboxID
}

func (f *fakeInboxes) Add(_ context.Context, userID, name, ageRecipient string) (inbox.Inbox, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("add", userID, "")
	f.name, f.recipient = name, ageRecipient
	return f.box, f.err
}

func (f *fakeInboxes) List(_ context.Context, userID string) ([]inbox.Inbox, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("list", userID, "")
	return f.boxes, f.err
}

func (f *fakeInboxes) Get(_ context.Context, userID, id string) (inbox.Inbox, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("get", userID, id)
	return f.box, f.err
}

func (f *fakeInboxes) Delete(_ context.Context, userID, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("delete", userID, id)
	return f.err
}

func (f *fakeInboxes) Messages(ctx context.Context, userID, inboxID string, q inbox.Query, wait time.Duration) ([]inbox.Message, int64, error) {
	f.mu.Lock()
	f.record("messages", userID, inboxID)
	f.query, f.wait = q, wait
	block, started := f.block, f.started
	msgs, err := f.msgs, f.err
	f.mu.Unlock()

	if block != nil {
		close(started)
		<-ctx.Done()
		block <- ctx.Err()
		return nil, 0, ctx.Err()
	}
	if err != nil {
		return nil, 0, err
	}
	cursor := q.Since
	if len(msgs) > 0 {
		cursor = msgs[len(msgs)-1].Seq
	}
	return msgs, cursor, nil
}

func (f *fakeInboxes) Message(_ context.Context, userID, inboxID string, seq int64) (inbox.Message, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("message", userID, inboxID)
	f.seq = seq
	return f.message, f.err
}

func (f *fakeInboxes) DropMessage(_ context.Context, userID, inboxID string, seq int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("drop", userID, inboxID)
	f.seq = seq
	return f.err
}

func (f *fakeInboxes) Deposit(_ context.Context, d inbox.Deposit) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("deposit", "", d.InboxID)
	f.deposit = d
	return f.stored, f.err
}

func (f *fakeInboxes) called() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

// newInboxServer builds a server with inboxes wired to svc and returns it with
// a registered user's key. A nil svc leaves the surface unwired.
func newInboxServer(t *testing.T, svc InboxService, log *slog.Logger) (*testServer, string) {
	t.Helper()
	accounts := newFakeAccounts()
	routes := newFakeRouting()
	srv := httptest.NewServer(NewRouter(Config{}, Services{Accounts: accounts, Routing: routes, Endpoints: newEndpoints(), Inboxes: svc}, log))
	t.Cleanup(srv.Close)
	ts := &testServer{Server: srv, accounts: accounts, routing: routes}
	return ts, ts.registerUser(t, "inbox@example.test")
}

func TestInboxes_CreateListGetDelete(t *testing.T) {
	box := inbox.Inbox{
		ID: "inbox-1", UserID: "user-secret", Name: "main", AgeRecipient: testEndpointRecipient,
		LastSeq: 9, Messages: 2, Bytes: 512, CreatedAt: testTime, UpdatedAt: testTime,
	}
	svc := &fakeInboxes{box: box, boxes: []inbox.Inbox{box}}
	ts, key := newInboxServer(t, svc, testLogger())
	const wire = `{"id":"inbox-1","name":"main","age_recipient":"` + testEndpointRecipient + `",` +
		`"last_seq":9,"messages":2,"bytes":512,` +
		`"created_at":"2026-01-02T03:04:05Z","updated_at":"2026-01-02T03:04:05Z"}`

	status, raw := ts.raw(t, http.MethodPost, "/v1/inboxes", key,
		map[string]any{"name": "main", "age_recipient": testEndpointRecipient})
	require.Equal(t, http.StatusCreated, status, "body: %s", raw)
	assert.Equal(t, wire+"\n", string(raw))
	assert.Equal(t, "main", svc.name)
	assert.Equal(t, testEndpointRecipient, svc.recipient)
	assert.NotEmpty(t, svc.userID)

	status, raw = ts.raw(t, http.MethodGet, "/v1/inboxes", key, nil)
	require.Equal(t, http.StatusOK, status)
	assert.Equal(t, "["+wire+"]\n", string(raw))

	status, raw = ts.raw(t, http.MethodGet, "/v1/inboxes/inbox-1", key, nil)
	require.Equal(t, http.StatusOK, status)
	assert.Equal(t, wire+"\n", string(raw))
	assert.Equal(t, "inbox-1", svc.inboxID)

	status, raw = ts.raw(t, http.MethodDelete, "/v1/inboxes/inbox-1", key, nil)
	assert.Equal(t, http.StatusNoContent, status)
	assert.Empty(t, raw)
	assert.Equal(t, []string{"add", "list", "get", "delete"}, svc.called())

	svc.boxes = nil
	status, raw = ts.raw(t, http.MethodGet, "/v1/inboxes", key, nil)
	require.Equal(t, http.StatusOK, status)
	assert.Equal(t, "[]\n", string(raw))
}

func TestInboxes_CreateRejectsBadInput(t *testing.T) {
	for _, tc := range []struct {
		err    error
		status int
		code   string
	}{
		{inbox.ErrInvalidName, http.StatusBadRequest, "validation"},
		{inbox.ErrInvalidRecipient, http.StatusBadRequest, "validation"},
		{inbox.ErrTooManyInboxes, http.StatusBadRequest, "validation"},
		{inbox.ErrNameTaken, http.StatusConflict, "conflict"},
	} {
		t.Run(tc.err.Error(), func(t *testing.T) {
			ts, key := newInboxServer(t, &fakeInboxes{err: tc.err}, testLogger())
			status, body := ts.do(t, http.MethodPost, "/v1/inboxes", key, `{"name":"main","age_recipient":"x"}`)
			assert.Equal(t, tc.status, status, "body: %v", body)
			assert.Equal(t, tc.code, body["error"])
		})
	}
}

// TestInboxes_ASecretKeyAsRecipientIsNeverEchoedOrLogged runs the real use
// case, whose validation error quotes what the caller submitted.
func TestInboxes_ASecretKeyAsRecipientIsNeverEchoedOrLogged(t *testing.T) {
	const secret = "AGE-SECRET-KEY-1QQPQQPQQPQQPQQPQQPQQPQQPQQPQQPQQPQQPQQPQQPQQPQQPQQPSMARKER"
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	real := inbox.New(nil, inbox.Config{ValidateRecipient: func(s string) error {
		_, err := agecrypt.ParseRecipient(s)
		return err
	}}, log)
	ts, key := newInboxServer(t, real, log)

	status, raw := ts.raw(t, http.MethodPost, "/v1/inboxes", key,
		map[string]any{"name": "main", "age_recipient": secret})

	require.Equal(t, http.StatusBadRequest, status, "body: %s", raw)
	assert.NotContains(t, string(raw), "AGE-SECRET-KEY")
	assert.NotContains(t, string(raw), "MARKER")
	assert.NotContains(t, buf.String(), "AGE-SECRET-KEY")
	assert.NotContains(t, buf.String(), "MARKER")
}

func TestInboxes_AnotherUsersInboxIs404OnEveryRoute(t *testing.T) {
	ts, key := newInboxServer(t, &fakeInboxes{err: inbox.ErrNotFound}, testLogger())
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/v1/inboxes/theirs"},
		{http.MethodDelete, "/v1/inboxes/theirs"},
		{http.MethodGet, "/v1/inboxes/theirs/messages"},
		{http.MethodGet, "/v1/inboxes/theirs/messages/1"},
		{http.MethodDelete, "/v1/inboxes/theirs/messages/1"},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			status, body := ts.do(t, tc.method, tc.path, key, nil)
			assert.Equal(t, http.StatusNotFound, status)
			assert.Equal(t, "not_found", body["error"])
		})
	}
}

func TestInboxMessages_QueryDefaults(t *testing.T) {
	svc := &fakeInboxes{}
	ts, key := newInboxServer(t, svc, testLogger())

	status, body := ts.do(t, http.MethodGet, "/v1/inboxes/inbox-1/messages", key, nil)

	require.Equal(t, http.StatusOK, status, "body: %v", body)
	assert.Equal(t, inbox.Query{Since: 0, To: "", Limit: 20}, svc.query)
	assert.Zero(t, svc.wait)
	assert.Equal(t, "inbox-1", svc.inboxID)
}

func TestInboxMessages_ParsesTheQuery(t *testing.T) {
	svc := &fakeInboxes{}
	ts, key := newInboxServer(t, svc, testLogger())
	get := func(query string) {
		t.Helper()
		status, body := ts.do(t, http.MethodGet, "/v1/inboxes/inbox-1/messages"+query, key, nil)
		require.Equal(t, http.StatusOK, status, "body: %v", body)
	}

	get("?since=41&to=a%40x.test&limit=5&wait=12")
	assert.Equal(t, inbox.Query{Since: 41, To: "a@x.test", Limit: 5}, svc.query)
	assert.Equal(t, 12*time.Second, svc.wait)

	get("?limit=100")
	assert.Equal(t, 100, svc.query.Limit)

	get("?limit=500")
	assert.Equal(t, 100, svc.query.Limit)

	get("?wait=3600")
	assert.Equal(t, 3600*time.Second, svc.wait, "the use case clamps, not the handler")

	// More seconds than a Duration holds must stay a long wait, not wrap.
	get("?wait=9223372036854775807")
	assert.Greater(t, svc.wait, 24*time.Hour)
}

func TestInboxMessages_RejectsMalformedQueryValues(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	svc := &fakeInboxes{}
	ts, key := newInboxServer(t, svc, log)
	for _, tc := range []struct {
		query string
		raw   string // must not come back or be logged; "" for none
	}{
		{query: "since=abc"},
		{query: "since=-1"},
		{query: "limit=0"},
		{query: "limit=-3"},
		{query: "limit=x"},
		{query: "wait=-1"},
		{query: "wait=1.5"},
		// Pairs that cannot be decoded must not be dropped as if absent.
		{query: "to=%zz", raw: "%zz"},
		{query: "since=%zz", raw: "%zz"},
		{query: "limit=5%", raw: "5%"},
		{query: "since=5;to=a@x.test", raw: "a@x.test"},
		// Postgres refuses a NUL, and no address holds a control character.
		{query: "to=marker%00b@x.test", raw: "marker"},
		{query: "to=marker%0Ab@x.test", raw: "marker"},
		{query: "to=marker%7Fb@x.test", raw: "marker"},
		{query: "to=marker%C2%85b@x.test", raw: "marker"},
		{query: "to=%00", raw: "%00"},
	} {
		t.Run(tc.query, func(t *testing.T) {
			status, body := ts.raw(t, http.MethodGet, "/v1/inboxes/inbox-1/messages?"+tc.query, key, nil)
			assert.Equal(t, http.StatusBadRequest, status)
			assert.Contains(t, string(body), `"error":"validation"`)
			assert.Empty(t, svc.called())
			if tc.raw != "" {
				assert.NotContains(t, string(body), tc.raw)
				assert.NotContains(t, buf.String(), tc.raw)
			}
		})
	}
}

func TestInboxMessages_ResponseShape(t *testing.T) {
	svc := &fakeInboxes{msgs: []inbox.Message{}}
	ts, key := newInboxServer(t, svc, testLogger())

	status, raw := ts.raw(t, http.MethodGet, "/v1/inboxes/inbox-1/messages?since=7", key, nil)
	require.Equal(t, http.StatusOK, status)
	assert.Equal(t, `{"messages":[],"cursor":7}`+"\n", string(raw))

	svc.msgs = []inbox.Message{{Seq: 8, Recipient: "a@x.test", ReceivedAt: testTime, Size: 42, Ciphertext: []byte("never listed")}}
	status, raw = ts.raw(t, http.MethodGet, "/v1/inboxes/inbox-1/messages?since=7", key, nil)
	require.Equal(t, http.StatusOK, status)
	assert.Equal(t,
		`{"messages":[{"seq":8,"recipient":"a@x.test","received_at":"2026-01-02T03:04:05Z","size":42}],"cursor":8}`+"\n",
		string(raw))
}

func TestInboxMessage_CarriesBase64Ciphertext(t *testing.T) {
	// Bytes whose encoding differs between the standard and URL alphabets.
	ciphertext := []byte{0xfb, 0xff, 0xfe, 0x00}
	svc := &fakeInboxes{message: inbox.Message{
		Seq: 3, Recipient: "a@x.test", ReceivedAt: testTime, Size: len(ciphertext), Ciphertext: ciphertext,
	}}
	ts, key := newInboxServer(t, svc, testLogger())

	status, raw := ts.raw(t, http.MethodGet, "/v1/inboxes/inbox-1/messages/3", key, nil)

	require.Equal(t, http.StatusOK, status)
	assert.Equal(t, `{"seq":3,"recipient":"a@x.test","received_at":"2026-01-02T03:04:05Z","size":4,"ciphertext":"`+
		base64.StdEncoding.EncodeToString(ciphertext)+`"}`+"\n", string(raw))
	assert.Equal(t, int64(3), svc.seq)

	status, raw = ts.raw(t, http.MethodDelete, "/v1/inboxes/inbox-1/messages/4", key, nil)
	assert.Equal(t, http.StatusNoContent, status)
	assert.Empty(t, raw)
	assert.Equal(t, int64(4), svc.seq)
}

func TestInboxMessage_RejectsANonNumericSeq(t *testing.T) {
	svc := &fakeInboxes{}
	ts, key := newInboxServer(t, svc, testLogger())
	for _, method := range []string{http.MethodGet, http.MethodDelete} {
		status, body := ts.do(t, method, "/v1/inboxes/inbox-1/messages/abc", key, nil)
		assert.Equal(t, http.StatusNotFound, status, method)
		assert.Equal(t, "not_found", body["error"], method)
	}
	assert.Empty(t, svc.called())
}

func TestInboxMessages_TooManyWaitsIs429(t *testing.T) {
	ts, key := newInboxServer(t, &fakeInboxes{err: inbox.ErrTooManyWaits}, testLogger())

	status, body := ts.do(t, http.MethodGet, "/v1/inboxes/inbox-1/messages?wait=5", key, nil)

	assert.Equal(t, http.StatusTooManyRequests, status)
	assert.Equal(t, "too_many_requests", body["error"])
}

func TestInboxMessages_AClientThatLeavesEndsItsWait(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	svc := &fakeInboxes{block: make(chan error, 1), started: make(chan struct{})}
	ts, key := newInboxServer(t, svc, log)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/v1/inboxes/inbox-1/messages?wait=60", nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+key)
	done := make(chan error, 1)
	go func() {
		resp, err := ts.Client().Do(req)
		if err == nil {
			_ = resp.Body.Close()
		}
		done <- err
	}()

	select {
	case <-svc.started:
	case <-time.After(5 * time.Second):
		t.Fatal("the wait never began")
	}
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)

	select {
	case seen := <-svc.block:
		assert.Error(t, seen)
	case <-time.After(5 * time.Second):
		t.Fatal("the service's context was never cancelled")
	}
	ts.Close() // waits for the handler to finish logging
	assert.NotContains(t, buf.String(), "level=ERROR", "a client leaving is not a server failure")
}

func TestInboxMessages_AnInvalidToIs400(t *testing.T) {
	ts, key := newInboxServer(t, &fakeInboxes{err: inbox.ErrInvalidAddress}, testLogger())

	status, body := ts.do(t, http.MethodGet, "/v1/inboxes/inbox-1/messages?to=nope", key, nil)

	assert.Equal(t, http.StatusBadRequest, status)
	assert.Equal(t, "validation", body["error"])
}

func TestInboxes_AreUnmountedWithoutAService(t *testing.T) {
	ts, key := newInboxServer(t, nil, testLogger())
	for _, path := range []string{"/v1/inboxes", "/v1/inboxes/inbox-1", "/v1/inboxes/inbox-1/messages"} {
		status, body := ts.do(t, http.MethodGet, path, key, nil)
		assert.Equal(t, http.StatusNotFound, status, path)
		assert.Equal(t, "not_found", body["error"], path)
	}
}

func TestInboxes_AFailureDoesNotLogTheToFilter(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	ts, key := newInboxServer(t, &fakeInboxes{err: errors.New("connection reset")}, log)

	status, raw := ts.raw(t, http.MethodGet, "/v1/inboxes/inbox-1/messages?to=marker-lp-4471%40x.test", key, nil)
	ts.Close()

	require.Equal(t, http.StatusInternalServerError, status)
	assert.NotContains(t, string(raw), "marker-lp-4471")
	require.Contains(t, buf.String(), "connection reset", "the failure itself must be logged")
	assert.NotContains(t, buf.String(), "marker-lp-4471")
}

func TestAddresses_CarryTheInboxID(t *testing.T) {
	ts := newTestServer(t, Config{})
	key := ts.registerUser(t, "carry@example.test")
	domainID := ts.addDomain(t, key, "example.com")
	inboxSeen := func() *string {
		ts.routing.mu.Lock()
		defer ts.routing.mu.Unlock()
		return ts.routing.inboxID
	}
	field := func(raw []byte) string {
		var m map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(raw, &m), "body: %s", raw)
		return string(m["inbox_id"])
	}

	status, raw := ts.raw(t, http.MethodPost, "/v1/addresses", key,
		map[string]any{"domain_id": domainID, "local_part": "a", "inbox_id": "inbox-1"})
	require.Equal(t, http.StatusCreated, status, "body: %s", raw)
	require.NotNil(t, inboxSeen())
	assert.Equal(t, "inbox-1", *inboxSeen())
	assert.Equal(t, `"inbox-1"`, field(raw))

	var created struct{ ID string }
	require.NoError(t, json.Unmarshal(raw, &created))

	status, raw = ts.raw(t, http.MethodPut, "/v1/addresses/"+created.ID, key,
		map[string]any{"inbox_id": "inbox-2", "enabled": true})
	require.Equal(t, http.StatusOK, status, "body: %s", raw)
	assert.Equal(t, `"inbox-2"`, field(raw))

	status, raw = ts.raw(t, http.MethodPut, "/v1/addresses/"+created.ID, key,
		map[string]any{"destinations": []string{"d@elsewhere.test"}, "enabled": true})
	require.Equal(t, http.StatusOK, status, "body: %s", raw)
	assert.Nil(t, inboxSeen(), "PUT replaces the whole address")
	assert.Equal(t, `null`, field(raw))

	status, raw = ts.raw(t, http.MethodPost, "/v1/addresses", key,
		map[string]any{"domain_id": domainID, "local_part": "b", "destinations": []string{"d@elsewhere.test"}})
	require.Equal(t, http.StatusCreated, status, "body: %s", raw)
	assert.Nil(t, inboxSeen())
	assert.Equal(t, `null`, field(raw))
}

package mailvault

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"
	"time"

	"filippo.io/age"
	"github.com/mailvault/mailvault/internal/apitest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// apiClient registers an account on an in-memory server running the real API
// and returns a client holding its key.
func apiClient(t *testing.T) (*Client, *apitest.Store) {
	t.Helper()
	srv, store := apitest.New(apitest.Config{})
	t.Cleanup(srv.Close)

	anon, err := New(srv.URL, WithHTTPClient(srv.Client()))
	require.NoError(t, err)
	_, key, err := anon.Register(context.Background(), "owner@example.com", "")
	require.NoError(t, err)

	c, err := New(srv.URL, WithAPIKey(key), WithHTTPClient(srv.Client()))
	require.NoError(t, err)
	return c, store
}

// newRecipient returns a fresh age public key.
func newRecipient(t *testing.T) string {
	t.Helper()
	id, err := age.GenerateX25519Identity()
	require.NoError(t, err)
	return id.Recipient().String()
}

// ageFile returns a binary age file, which is all an inbox accepts.
func ageFile(t *testing.T, plaintext []byte) []byte {
	t.Helper()
	id, err := age.GenerateX25519Identity()
	require.NoError(t, err)
	var buf bytes.Buffer
	w, err := age.Encrypt(&buf, id.Recipient())
	require.NoError(t, err)
	_, err = w.Write(plaintext)
	require.NoError(t, err)
	require.NoError(t, w.Close())
	return buf.Bytes()
}

func requireNotFound(t *testing.T, err error) {
	t.Helper()
	var apiErr *Error
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, CodeNotFound, apiErr.Code)
}

func TestInboxes_RoundTrip(t *testing.T) {
	c, _ := apiClient(t)
	ctx := context.Background()
	recipient := newRecipient(t)

	added, err := c.AddInbox(ctx, "main", recipient)
	require.NoError(t, err)
	assert.NotEmpty(t, added.ID)
	assert.Equal(t, "main", added.Name)
	assert.Equal(t, recipient, added.AgeRecipient)
	assert.False(t, added.CreatedAt.IsZero())
	assert.False(t, added.UpdatedAt.IsZero())

	list, err := c.ListInboxes(ctx)
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.Equal(t, added.ID, list[0].ID)

	got, err := c.GetInbox(ctx, added.ID)
	require.NoError(t, err)
	assert.Equal(t, "main", got.Name)
	assert.Zero(t, got.LastSeq)

	require.NoError(t, c.DeleteInbox(ctx, added.ID))
	_, err = c.GetInbox(ctx, added.ID)
	requireNotFound(t, err)
}

func TestInboxMessages_RoundTrip(t *testing.T) {
	c, store := apiClient(t)
	ctx := context.Background()

	box, err := c.AddInbox(ctx, "main", newRecipient(t))
	require.NoError(t, err)
	ciphertext := ageFile(t, []byte("hello"))
	seq := store.DepositInbox(t, box.ID, "hi@example.com", ciphertext)

	held, err := c.GetInbox(ctx, box.ID)
	require.NoError(t, err)
	assert.Equal(t, seq, held.LastSeq)
	assert.Equal(t, 1, held.Messages)
	assert.Equal(t, int64(len(ciphertext)), held.Bytes)

	page, err := c.ListInboxMessages(ctx, box.ID, ListInboxMessagesOptions{})
	require.NoError(t, err)
	assert.Equal(t, seq, page.Cursor)
	require.Len(t, page.Messages, 1)
	m := page.Messages[0]
	assert.Equal(t, seq, m.Seq)
	assert.Equal(t, "hi@example.com", m.Recipient)
	assert.False(t, m.ReceivedAt.IsZero())
	assert.Equal(t, len(ciphertext), m.Size)
	assert.Empty(t, m.Ciphertext, "a listing carries metadata only")

	full, err := c.GetInboxMessage(ctx, box.ID, seq)
	require.NoError(t, err)
	assert.Equal(t, ciphertext, full.Ciphertext)
	assert.Equal(t, seq, full.Seq)
	assert.Equal(t, "hi@example.com", full.Recipient)

	require.NoError(t, c.DeleteInboxMessage(ctx, box.ID, seq))
	_, err = c.GetInboxMessage(ctx, box.ID, seq)
	requireNotFound(t, err)
}

func TestListInboxMessages_SendsOnlyTheSetOptions(t *testing.T) {
	c, got := routingClient(t, http.StatusOK, `{"messages":[],"cursor":4}`)

	_, err := c.ListInboxMessages(context.Background(), "i1", ListInboxMessagesOptions{})
	require.NoError(t, err)
	assert.Equal(t, http.MethodGet, got.method)
	assert.Equal(t, "/v1/inboxes/i1/messages", got.path)
	assert.Empty(t, got.query)

	page, err := c.ListInboxMessages(context.Background(), "i1", ListInboxMessagesOptions{
		Since: 4, To: "a@x.test", Limit: 1, Wait: 1500 * time.Millisecond,
	})
	require.NoError(t, err)
	assert.Equal(t, int64(4), page.Cursor)
	assert.ElementsMatch(t,
		[]string{"since=4", "to=a%40x.test", "limit=1", "wait=2"},
		strings.Split(got.query, "&"))
}

// slowPage answers an empty page after hold.
func slowPage(t *testing.T, hold time.Duration) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(hold)
		_, _ = w.Write([]byte(`{"messages":[],"cursor":0}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestListInboxMessages_AWaitOutlivesTheClientTimeout(t *testing.T) {
	ctx := context.Background()
	srv := slowPage(t, 500*time.Millisecond)

	t.Run("the wait is added to the timeout", func(t *testing.T) {
		c, err := New(srv.URL, WithAPIKey("k"), WithHTTPClient(&http.Client{Timeout: 200 * time.Millisecond}))
		require.NoError(t, err)

		_, err = c.ListInboxMessages(ctx, "i1", ListInboxMessagesOptions{Wait: time.Second})
		require.NoError(t, err)

		// Only that one request got longer.
		_, err = c.ListInboxMessages(ctx, "i1", ListInboxMessagesOptions{})
		require.Error(t, err)
	})

	t.Run("a fraction asks the server for a whole second", func(t *testing.T) {
		c, err := New(srv.URL, WithAPIKey("k"), WithHTTPClient(&http.Client{Timeout: 200 * time.Millisecond}))
		require.NoError(t, err)
		_, err = c.ListInboxMessages(ctx, "i1", ListInboxMessagesOptions{Wait: time.Millisecond})
		require.NoError(t, err)
	})

	t.Run("no timeout stays no timeout", func(t *testing.T) {
		c, err := New(srv.URL, WithAPIKey("k"), WithHTTPClient(&http.Client{}))
		require.NoError(t, err)

		_, err = c.ListInboxMessages(ctx, "i1", ListInboxMessagesOptions{Wait: 10 * time.Millisecond})
		require.NoError(t, err)
	})
}

func TestGetInboxMessage_AcceptsABodyAboveTheDefaultCap(t *testing.T) {
	ctx := context.Background()
	c, store := apiClient(t)
	box, err := c.AddInbox(ctx, "main", newRecipient(t))
	require.NoError(t, err)
	ciphertext := ageFile(t, bytes.Repeat([]byte("x"), 2<<20))
	seq := store.DepositInbox(t, box.ID, "hi@example.com", ciphertext)

	m, err := c.GetInboxMessage(ctx, box.ID, seq)
	require.NoError(t, err)
	assert.True(t, bytes.Equal(ciphertext, m.Ciphertext), "the ciphertext must arrive intact")

	big, _ := routingClient(t, http.StatusOK, "["+strings.Repeat(" ", 2<<20)+"]")
	_, err = big.ListDomains(ctx)
	var apiErr *Error
	require.ErrorAs(t, err, &apiErr)
	assert.Contains(t, apiErr.Message, "exceeds")
}

func TestTooManyRequestsCarriesItsCode(t *testing.T) {
	c, _ := routingClient(t, http.StatusTooManyRequests,
		`{"error":"too_many_requests","message":"too many concurrent waits"}`)

	_, err := c.ListInboxMessages(context.Background(), "i1", ListInboxMessagesOptions{Wait: time.Second})

	var apiErr *Error
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusTooManyRequests, apiErr.StatusCode)
	assert.Equal(t, CodeTooManyRequests, apiErr.Code)
}

func TestAddress_CarriesTheInboxID(t *testing.T) {
	c, _ := apiClient(t)
	ctx := context.Background()

	d, err := c.AddDomain(ctx, "example.com")
	require.NoError(t, err)
	box, err := c.AddInbox(ctx, "main", newRecipient(t))
	require.NoError(t, err)

	local := "hi"
	a, err := c.AddAddress(ctx, d.ID, &local, nil, nil, box.ID)
	require.NoError(t, err)
	require.NotNil(t, a.InboxID)
	assert.Equal(t, box.ID, *a.InboxID)

	other := "other"
	plain, err := c.AddAddress(ctx, d.ID, &other, []string{"you@example.net"}, nil, "")
	require.NoError(t, err)
	assert.Nil(t, plain.InboxID)

	attached, err := c.UpdateAddress(ctx, plain.ID, plain.Destinations, nil, box.ID, true)
	require.NoError(t, err)
	require.NotNil(t, attached.InboxID)
	assert.Equal(t, box.ID, *attached.InboxID)

	// PUT replaces the address, so an update naming no inbox detaches it.
	detached, err := c.UpdateAddress(ctx, plain.ID, plain.Destinations, nil, "", true)
	require.NoError(t, err)
	assert.Nil(t, detached.InboxID)
}

func TestPackageImportsOnlyTheStandardLibrary(t *testing.T) {
	out, err := exec.Command("go", "list", "-deps", "-f", "{{if not .Standard}}{{.ImportPath}}{{end}}", ".").Output()
	require.NoError(t, err)
	assert.Equal(t, []string{"github.com/mailvault/mailvault/pkg/mailvault"}, strings.Fields(string(out)))
}

func TestInboxWaitCannotOverflowTheHTTPTimeout(t *testing.T) {
	hc := &http.Client{Timeout: time.Second, Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		_, ok := r.Context().Deadline()
		assert.True(t, ok, "a large wait must not disable the HTTP timeout")
		return nil, context.Canceled
	})}
	c, err := New("https://example.test", WithAPIKey("k"), WithHTTPClient(hc))
	require.NoError(t, err)
	_, err = c.ListInboxMessages(t.Context(), "i1", ListInboxMessagesOptions{Wait: 1<<63 - 1})
	require.ErrorIs(t, err, context.Canceled)
}

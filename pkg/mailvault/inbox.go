package mailvault

import (
	"context"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// maxMessageResponseBytes is the response cap for one stored message, which
// carries the whole mail base64 encoded and so does not fit the default.
const maxMessageResponseBytes = 32 << 20

// Inbox is a mailbox that stores mail encrypted to a key only its owner
// holds.
type Inbox struct {
	ID           string    `json:"id"`
	Name         string    `json:"name"`
	AgeRecipient string    `json:"age_recipient"`
	LastSeq      int64     `json:"last_seq"`
	Messages     int       `json:"messages"`
	Bytes        int64     `json:"bytes"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}

// InboxMessage is one stored message.
type InboxMessage struct {
	Seq        int64     `json:"seq"`
	Recipient  string    `json:"recipient"`
	ReceivedAt time.Time `json:"received_at"`
	Size       int       `json:"size"`
	// Ciphertext is a binary age file, set only by GetInboxMessage. The
	// subpackage inboxcrypt opens it.
	Ciphertext []byte `json:"ciphertext,omitempty"`
}

// InboxMessagePage is one listing. Cursor is the Since of the next one.
type InboxMessagePage struct {
	Messages []InboxMessage `json:"messages"`
	Cursor   int64          `json:"cursor"`
}

// ListInboxMessagesOptions narrows a listing. A zero field is not sent.
type ListInboxMessagesOptions struct {
	Since int64
	To    string
	Limit int // 0 = server default
	// Wait is how long the server may hold the request when there is nothing
	// to return; 0 = do not wait. It is sent as whole seconds, rounded up,
	// and is added to the client's timeout for this request.
	Wait time.Duration
}

type addInboxRequest struct {
	Name         string `json:"name"`
	AgeRecipient string `json:"age_recipient"`
}

func inboxPath(id string) string { return "/v1/inboxes/" + url.PathEscape(id) }

func messagePath(inboxID string, seq int64) string {
	return inboxPath(inboxID) + "/messages/" + strconv.FormatInt(seq, 10)
}

// ListInboxes returns every inbox the caller owns.
func (c *Client) ListInboxes(ctx context.Context) ([]Inbox, error) {
	var out []Inbox
	if err := c.do(ctx, request{method: http.MethodGet, path: "/v1/inboxes"}, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// AddInbox creates an inbox whose mail is encrypted to ageRecipient, an
// "age1..." public key. The matching secret key is never sent.
func (c *Client) AddInbox(ctx context.Context, name, ageRecipient string) (Inbox, error) {
	var out Inbox
	err := c.do(ctx, request{
		method: http.MethodPost,
		path:   "/v1/inboxes",
		body:   addInboxRequest{Name: name, AgeRecipient: ageRecipient},
	}, &out)
	if err != nil {
		return Inbox{}, err
	}
	return out, nil
}

// GetInbox returns one inbox by id.
func (c *Client) GetInbox(ctx context.Context, id string) (Inbox, error) {
	var out Inbox
	if err := c.do(ctx, request{method: http.MethodGet, path: inboxPath(id)}, &out); err != nil {
		return Inbox{}, err
	}
	return out, nil
}

// DeleteInbox removes an inbox and its mail, and detaches it from every
// address.
func (c *Client) DeleteInbox(ctx context.Context, id string) error {
	return c.do(ctx, request{method: http.MethodDelete, path: inboxPath(id)}, nil)
}

// ListInboxMessages returns the metadata of the messages after o.Since.
func (c *Client) ListInboxMessages(ctx context.Context, inboxID string, o ListInboxMessagesOptions) (InboxMessagePage, error) {
	q := url.Values{}
	if o.Since != 0 {
		q.Set("since", strconv.FormatInt(o.Since, 10))
	}
	if o.To != "" {
		q.Set("to", o.To)
	}
	if o.Limit != 0 {
		q.Set("limit", strconv.Itoa(o.Limit))
	}
	var extra time.Duration
	if o.Wait > 0 {
		seconds := o.Wait / time.Second
		if o.Wait%time.Second != 0 {
			seconds++
		}
		// The server counts whole seconds. Give it the same budget here,
		// including the last partial second, without overflowing a Duration.
		extra = time.Duration(math.MaxInt64)
		if seconds <= math.MaxInt64/time.Second {
			extra = seconds * time.Second
		}
		q.Set("wait", strconv.FormatInt(int64(seconds), 10))
	}

	var out InboxMessagePage
	err := c.do(ctx, request{
		method:       http.MethodGet,
		path:         inboxPath(inboxID) + "/messages",
		query:        q,
		extraTimeout: extra,
	}, &out)
	if err != nil {
		return InboxMessagePage{}, err
	}
	return out, nil
}

// GetInboxMessage returns one message with its ciphertext.
func (c *Client) GetInboxMessage(ctx context.Context, inboxID string, seq int64) (InboxMessage, error) {
	var out InboxMessage
	err := c.do(ctx, request{
		method:   http.MethodGet,
		path:     messagePath(inboxID, seq),
		maxBytes: maxMessageResponseBytes,
	}, &out)
	if err != nil {
		return InboxMessage{}, err
	}
	return out, nil
}

// DeleteInboxMessage removes one message from an inbox.
func (c *Client) DeleteInboxMessage(ctx context.Context, inboxID string, seq int64) error {
	return c.do(ctx, request{method: http.MethodDelete, path: messagePath(inboxID, seq)}, nil)
}

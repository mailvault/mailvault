package api

import (
	"context"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/go-chi/chi/v5"
	"github.com/mailvault/mailvault/domain/inbox"
)

// InboxService is the slice of the inbox use case this API needs, declared
// here for the same reason Accounts and Routing are.
type InboxService interface {
	Add(ctx context.Context, userID, name, ageRecipient string) (inbox.Inbox, error)
	List(ctx context.Context, userID string) ([]inbox.Inbox, error)
	Get(ctx context.Context, userID, id string) (inbox.Inbox, error)
	Delete(ctx context.Context, userID, id string) error
	Messages(ctx context.Context, userID, inboxID string, q inbox.Query, wait time.Duration) ([]inbox.Message, int64, error)
	Message(ctx context.Context, userID, inboxID string, seq int64) (inbox.Message, error)
	DropMessage(ctx context.Context, userID, inboxID string, seq int64) error
	Deposit(ctx context.Context, d inbox.Deposit) (bool, error)
}

// inboxJSON is the wire shape of an inbox.
type inboxJSON struct {
	ID           string    `json:"id"`
	Name         string    `json:"name"`
	AgeRecipient string    `json:"age_recipient"`
	LastSeq      int64     `json:"last_seq"`
	Messages     int       `json:"messages"`
	Bytes        int64     `json:"bytes"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}

func toInboxJSON(i inbox.Inbox) inboxJSON {
	return inboxJSON{
		ID:           i.ID,
		Name:         i.Name,
		AgeRecipient: i.AgeRecipient,
		LastSeq:      i.LastSeq,
		Messages:     i.Messages,
		Bytes:        i.Bytes,
		CreatedAt:    i.CreatedAt,
		UpdatedAt:    i.UpdatedAt,
	}
}

// messageJSON is a message's metadata, which is all a listing carries.
type messageJSON struct {
	Seq        int64     `json:"seq"`
	Recipient  string    `json:"recipient"`
	ReceivedAt time.Time `json:"received_at"`
	Size       int       `json:"size"`
}

func toMessageJSON(m inbox.Message) messageJSON {
	return messageJSON{Seq: m.Seq, Recipient: m.Recipient, ReceivedAt: m.ReceivedAt, Size: m.Size}
}

type createInboxRequest struct {
	Name         string `json:"name"`
	AgeRecipient string `json:"age_recipient"`
}

func (h *handler) createInbox(w http.ResponseWriter, r *http.Request) {
	user, ok := h.user(w, r)
	if !ok {
		return
	}
	var req createInboxRequest
	if !h.decode(w, r, &req) {
		return
	}
	i, err := h.inboxes.Add(r.Context(), user.ID, req.Name, req.AgeRecipient)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, toInboxJSON(i))
}

func (h *handler) listInboxes(w http.ResponseWriter, r *http.Request) {
	user, ok := h.user(w, r)
	if !ok {
		return
	}
	items, err := h.inboxes.List(r.Context(), user.ID)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	out := make([]inboxJSON, 0, len(items))
	for _, i := range items {
		out = append(out, toInboxJSON(i))
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *handler) getInbox(w http.ResponseWriter, r *http.Request) {
	user, ok := h.user(w, r)
	if !ok {
		return
	}
	i, err := h.inboxes.Get(r.Context(), user.ID, chi.URLParam(r, "id"))
	if err != nil {
		h.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, toInboxJSON(i))
}

func (h *handler) deleteInbox(w http.ResponseWriter, r *http.Request) {
	user, ok := h.user(w, r)
	if !ok {
		return
	}
	if err := h.inboxes.Delete(r.Context(), user.ID, chi.URLParam(r, "id")); err != nil {
		h.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// queryInt reads an optional base-10 query parameter. An absent one is def;
// ok is false for one that is not an integer of at least min.
func queryInt(query url.Values, name string, def, min int64) (n int64, ok bool) {
	v := query.Get(name)
	if v == "" {
		return def, true
	}
	n, err := strconv.ParseInt(v, 10, 64)
	return n, err == nil && n >= min
}

// listMessages lists an inbox's messages after ?since=, holding the request
// for up to ?wait= seconds when there are none. The request's context goes to
// the use case, so a client that disconnects ends its wait.
func (h *handler) listMessages(w http.ResponseWriter, r *http.Request) {
	user, ok := h.user(w, r)
	if !ok {
		return
	}

	// Not r.URL.Query(), which drops the pairs it cannot decode: a lost to or
	// since would answer with the wrong messages. The error quotes the input,
	// so it goes no further.
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		writeError(w, http.StatusBadRequest, codeValidation, "the query string is malformed")
		return
	}
	// No address holds a control character, and Postgres refuses a NUL.
	to := query.Get("to")
	if strings.ContainsFunc(to, unicode.IsControl) {
		writeError(w, http.StatusBadRequest, codeValidation, "the query string is malformed")
		return
	}
	since, sinceOK := queryInt(query, "since", 0, 0)
	limit, limitOK := queryInt(query, "limit", inbox.DefaultMessageLimit, 1)
	seconds, waitOK := queryInt(query, "wait", 0, 0)
	if !sinceOK || !limitOK || !waitOK {
		writeError(w, http.StatusBadRequest, codeValidation,
			"since and wait must be whole numbers of 0 or more, and limit of 1 or more")
		return
	}
	q := inbox.Query{Since: since, To: to, Limit: int(min(limit, inbox.MaxMessageLimit))}
	// Saturate rather than overflow: the use case clamps a long wait.
	wait := time.Duration(min(seconds, int64(math.MaxInt64/time.Second))) * time.Second

	msgs, cursor, err := h.inboxes.Messages(r.Context(), user.ID, chi.URLParam(r, "id"), q, wait)
	if err != nil {
		// A client that left is not a failure, and there is nobody to answer.
		if r.Context().Err() == nil {
			h.fail(w, r, err)
		}
		return
	}

	out := make([]messageJSON, 0, len(msgs))
	for _, m := range msgs {
		out = append(out, toMessageJSON(m))
	}
	writeJSON(w, http.StatusOK, struct {
		Messages []messageJSON `json:"messages"`
		Cursor   int64         `json:"cursor"`
	}{Messages: out, Cursor: cursor})
}

// messageSeq reads the {seq} path parameter. One that is not a number names no
// message, so it is a 404.
func (h *handler) messageSeq(w http.ResponseWriter, r *http.Request) (int64, bool) {
	seq, err := strconv.ParseInt(chi.URLParam(r, "seq"), 10, 64)
	if err != nil {
		h.fail(w, r, inbox.ErrNotFound)
		return 0, false
	}
	return seq, true
}

func (h *handler) getMessage(w http.ResponseWriter, r *http.Request) {
	user, ok := h.user(w, r)
	if !ok {
		return
	}
	seq, ok := h.messageSeq(w, r)
	if !ok {
		return
	}
	m, err := h.inboxes.Message(r.Context(), user.ID, chi.URLParam(r, "id"), seq)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		messageJSON
		Ciphertext []byte `json:"ciphertext"` // encoding/json renders standard base64
	}{messageJSON: toMessageJSON(m), Ciphertext: m.Ciphertext})
}

func (h *handler) deleteMessage(w http.ResponseWriter, r *http.Request) {
	user, ok := h.user(w, r)
	if !ok {
		return
	}
	seq, ok := h.messageSeq(w, r)
	if !ok {
		return
	}
	if err := h.inboxes.DropMessage(r.Context(), user.ID, chi.URLParam(r, "id"), seq); err != nil {
		h.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

package inbox

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/mailvault/mailvault/internal/mailaddr"
)

// How many messages one listing returns.
const (
	DefaultMessageLimit = 20
	MaxMessageLimit     = 100
)

// Config bounds what inboxes may hold and how they are read. The durations
// must be positive; the wiring layer validates them.
type Config struct {
	MaxMessageBytes int64         // largest ciphertext one message may be
	MaxMessages     int           // messages one inbox may hold
	MaxBytes        int64         // ciphertext bytes one inbox may hold
	Retention       time.Duration // age at which a message is deleted
	MaxWait         time.Duration // clamp on how long Messages holds
	PollInterval    time.Duration // how often a held wait re-checks
	MaxWaitsPerUser int           // held waits one user may have at once
	MaxPerUser      int           // inboxes one user may own
	// ValidateRecipient accepts an "age1…" X25519 recipient. Nil rejects
	// everything, so a build that forgets to wire it fails closed.
	ValidateRecipient func(string) error
}

// UseCase implements inbox management, deposits, reading and expiry.
type UseCase struct {
	repo Repository
	cfg  Config
	log  *slog.Logger
	now  func() time.Time // injectable for tests

	mu    sync.Mutex
	waits map[string]int // held waits by user id

	shutdown     chan struct{} // closed by Shutdown
	shutdownOnce sync.Once
}

// New builds the use case.
func New(repo Repository, cfg Config, log *slog.Logger) *UseCase {
	return &UseCase{
		repo:     repo,
		cfg:      cfg,
		log:      log,
		now:      time.Now,
		waits:    map[string]int{},
		shutdown: make(chan struct{}),
	}
}

// validName accepts what a person types as an identifier and a shell passes
// without quoting: letters, digits, hyphen, underscore. The CLI also names a
// key file after the inbox, so nothing that could be a path is allowed.
func validName(name string) bool {
	if name == "" || len(name) > 64 {
		return false
	}
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
		default:
			return false
		}
	}
	return true
}

// validIdempotencyKey accepts a SHA-256 in lowercase hex.
func validIdempotencyKey(key string) bool {
	if len(key) != 64 {
		return false
	}
	for _, r := range key {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

// Add creates an inbox whose mail is encrypted to ageRecipient.
func (uc *UseCase) Add(ctx context.Context, userID, name, ageRecipient string) (Inbox, error) {
	name = strings.TrimSpace(name)
	ageRecipient = strings.TrimSpace(ageRecipient)

	if !validName(name) {
		return Inbox{}, fmt.Errorf("%w: %q (letters, digits, - and _, up to 64 characters)", ErrInvalidName, name)
	}
	if uc.cfg.ValidateRecipient == nil {
		return Inbox{}, fmt.Errorf("%w: age recipient validation is not wired", ErrInvalidRecipient)
	}
	if err := uc.cfg.ValidateRecipient(ageRecipient); err != nil {
		return Inbox{}, fmt.Errorf("%w: %v", ErrInvalidRecipient, err)
	}
	return uc.repo.Create(ctx, userID, name, ageRecipient, uc.cfg.MaxPerUser)
}

// List returns every inbox the caller owns.
func (uc *UseCase) List(ctx context.Context, userID string) ([]Inbox, error) {
	return uc.repo.List(ctx, userID)
}

// Get returns one inbox by id.
func (uc *UseCase) Get(ctx context.Context, userID, id string) (Inbox, error) {
	return uc.repo.Get(ctx, userID, id)
}

// Delete removes an inbox and all of its mail.
func (uc *UseCase) Delete(ctx context.Context, userID, id string) error {
	return uc.repo.Delete(ctx, userID, id)
}

// Deposit stores one encrypted message. stored is false, with no error, when
// the same message is already there.
//
// Errors never quote the recipient: callers log them, and a local part is
// never logged.
func (uc *UseCase) Deposit(ctx context.Context, d Deposit) (stored bool, err error) {
	if d.InboxID == "" {
		return false, fmt.Errorf("%w: no inbox id", ErrInvalidDeposit)
	}
	if !validIdempotencyKey(d.IdempotencyKey) {
		return false, fmt.Errorf("%w: idempotency key is not 64 lowercase hex characters", ErrInvalidDeposit)
	}
	recipient, err := mailaddr.Normalize(strings.TrimSpace(d.Recipient))
	if err != nil {
		return false, fmt.Errorf("%w: recipient is not an email address", ErrInvalidDeposit)
	}
	d.Recipient = recipient

	if !bytes.HasPrefix(d.Ciphertext, []byte(CiphertextMagic)) {
		return false, ErrNotCiphertext
	}
	if int64(len(d.Ciphertext)) > uc.cfg.MaxMessageBytes {
		return false, fmt.Errorf("%w: %d bytes, limit %d", ErrTooLarge, len(d.Ciphertext), uc.cfg.MaxMessageBytes)
	}
	// Retention is computed from ReceivedAt, so a future one would outlive it.
	if now := uc.now().UTC(); d.ReceivedAt.IsZero() || d.ReceivedAt.After(now) {
		d.ReceivedAt = now
	}

	stored, err = uc.repo.Deposit(ctx, d, Limits{MaxMessages: uc.cfg.MaxMessages, MaxBytes: uc.cfg.MaxBytes})
	if err != nil {
		return false, err
	}
	uc.log.InfoContext(ctx, "inbox deposit",
		slog.String("inbox_id", d.InboxID),
		slog.Int("size", len(d.Ciphertext)),
		slog.Bool("stored", stored))
	return stored, nil
}

// Message returns one message with its ciphertext.
func (uc *UseCase) Message(ctx context.Context, userID, inboxID string, seq int64) (Message, error) {
	return uc.repo.GetMessage(ctx, userID, inboxID, seq)
}

// DropMessage deletes one message.
func (uc *UseCase) DropMessage(ctx context.Context, userID, inboxID string, seq int64) error {
	return uc.repo.DeleteMessage(ctx, userID, inboxID, seq)
}

// Expire deletes every message older than the retention.
func (uc *UseCase) Expire(ctx context.Context) (deleted int64, err error) {
	return uc.repo.DeleteExpired(ctx, uc.now().UTC().Add(-uc.cfg.Retention))
}

// RunExpiry calls Expire at once and then every every, until ctx is done. A
// failed run is logged and the next one tries again.
func (uc *UseCase) RunExpiry(ctx context.Context, every time.Duration) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		// An error caused by ctx ending is the shutdown, not a failure.
		if _, err := uc.Expire(ctx); err != nil && ctx.Err() == nil {
			uc.log.ErrorContext(ctx, "inbox expiry failed", slog.Any("error", err))
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Package endpoint owns the lifecycle of an HTTP delivery endpoint: what one
// is, how it proves it wants mail, and what is remembered about its health.
//
// It deliberately does not own delivery. Posting a message is
// forward.Poster's job, and the two are kept apart so that the SMTP hot path
// depends on nothing in here.
package endpoint

import (
	"context"
	"errors"
	"time"

	"github.com/mailvault/mailvault/internal/listing"
)

// The two states an endpoint can be in. There is no "disabled": an endpoint
// the customer does not want is deleted, and a failing one is never disabled
// automatically (see the migration comment on the health columns).
const (
	StatePending  = "pending"
	StateVerified = "verified"
)

// The two payload formats.
const (
	FormatRaw  = "raw"
	FormatJSON = "json"
)

// MaxPerAddress bounds how many endpoints one address may post to, the same
// way routing.MaxDestinations bounds its forwarding fan-out.
const MaxPerAddress = 3

var (
	ErrNotFound  = errors.New("endpoint: not found")
	ErrNameTaken = errors.New("endpoint: name already used")
)

// Endpoint is one HTTP destination belonging to a user.
type Endpoint struct {
	ID     string
	UserID string
	Name   string
	URL    string
	// AgeRecipient is "" exactly when Encrypt is false.
	AgeRecipient string
	Encrypt      bool
	Format       string

	State       string
	VerifyToken string
	VerifiedAt  *time.Time

	ConsecutiveFailures int
	LastSuccessAt       *time.Time
	LastFailureAt       *time.Time
	LastError           string

	// Version counts edits to the configuration: it starts at 1 and every
	// Update advances it. Health and verification do not, so it changes
	// only when something the owner can set did.
	Version int64

	CreatedAt time.Time
	UpdatedAt time.Time
}

// Position is where e sits in a listing: what a later query passes as After
// to continue from it.
func (e Endpoint) Position() listing.Position {
	return listing.Position{CreatedAt: e.CreatedAt, ID: e.ID}
}

// Query says which of a user's endpoints to list. They are listed oldest
// first, by creation time and then id.
type Query struct {
	// After is the place of the last endpoint already read; nil starts at
	// the beginning. The endpoint it was taken from need not still exist.
	After *listing.Position
	// Limit is the most endpoints to return. It must be positive.
	Limit int
}

// Change is one edit to an endpoint's configuration, as Repository.Update
// applies it. It replaces the whole configuration.
type Change struct {
	URL          string
	AgeRecipient string
	Encrypt      bool
	Format       string

	// Token is the verification token to challenge the endpoint with if
	// this edit moves it. The repository stores it, and returns the
	// endpoint to pending, only when URL differs from the URL in the row it
	// writes; otherwise the stored token and state are left alone. The
	// caller cannot decide that itself: what it read may be out of date by
	// the time it writes.
	Token string

	// IfVersion, unless zero, is the Version this edit was based on, and
	// the edit is refused with ErrVersionMismatch if the endpoint has been
	// edited since. Zero applies the edit unconditionally.
	IfVersion int64
}

// Repository is the persistence this package needs. Every method taking a
// userID enforces ownership itself and returns ErrNotFound on a mismatch,
// matching routing.Repository's contract.
type Repository interface {
	Create(ctx context.Context, e Endpoint) (Endpoint, error) // ErrNameTaken
	// List returns the endpoints of userID that q selects, in listing order
	// (see Query). A position that names nothing selects nothing.
	List(ctx context.Context, userID string, q Query) ([]Endpoint, error)
	Get(ctx context.Context, userID, id string) (Endpoint, error)         // ErrNotFound
	GetByName(ctx context.Context, userID, name string) (Endpoint, error) // ErrNotFound
	// Update replaces the mutable configuration in one write, which is also
	// where it is decided whether the URL changed and verification resets:
	// see Change. ErrNotFound, ErrVersionMismatch.
	Update(ctx context.Context, userID, id string, c Change) (Endpoint, error)
	Delete(ctx context.Context, userID, id string) error // ErrNotFound

	// MarkVerified records that url echoed token back, and must do so only
	// if id still stores exactly that pair, checked in the same write. A
	// handshake is a network round trip: by the time it returns, the
	// endpoint may have been repointed at a URL that proved nothing.
	//
	// It reports ErrVerificationStale when the stored URL or token differ,
	// leaving the row untouched, and ErrNotFound when id is gone. Marking
	// the same pair twice succeeds: two handshakes proved the same thing.
	// It takes no userID: the caller resolved the endpoint through an
	// ownership-checked read, and the pair it passes came from that read.
	MarkVerified(ctx context.Context, id, url, token string, at time.Time) error

	// Ignore outcomes from earlier configuration versions. An unversioned
	// report from an older smtp role applies only to the initial version.
	// RecordOutcome updates the health columns. It takes no userID: it is
	// called from the delivery path, which has an endpoint id and no user
	// context, and it can only ever touch the health columns.
	RecordOutcome(ctx context.Context, id string, version int64, ok bool, reason string, at time.Time) error
}

// Attaching endpoints to an address is deliberately NOT part of this
// interface. An address's endpoint set is written by domain/routing, inside
// the same transaction as the address row, because "an address must have at
// least one sink" spans both tables and cannot be upheld by two independent
// writes. A second entry point here would be a second implementation of that
// ownership check with no caller to keep it honest.

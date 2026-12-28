package inbox

import (
	"context"
	"strings"
	"time"

	"github.com/mailvault/mailvault/internal/mailaddr"
)

// Messages lists messages after q.Since, metadata only, in ascending seq.
// When none match it holds for up to wait, clamped to Config.MaxWait, until
// one does. Nothing arriving is not an error: msgs is then empty.
//
// cursor is the highest seq returned, or q.Since when there is none. Passing
// it back as q.Since resumes without loss or repetition.
func (uc *UseCase) Messages(ctx context.Context, userID, inboxID string, q Query, wait time.Duration) (msgs []Message, cursor int64, err error) {
	if q.To != "" {
		to, err := mailaddr.Normalize(strings.TrimSpace(q.To))
		if err != nil {
			// The cause quotes the address, which must not reach a log.
			return nil, 0, ErrInvalidAddress
		}
		q.To = to
	}
	if q.Limit <= 0 {
		q.Limit = DefaultMessageLimit
	}
	q.Limit = min(q.Limit, MaxMessageLimit)

	msgs, err = uc.repo.ListMessages(ctx, userID, inboxID, q)
	if wait = min(wait, uc.cfg.MaxWait); err == nil && len(msgs) == 0 && wait > 0 {
		msgs, err = uc.hold(ctx, userID, inboxID, q, wait)
	}
	if err != nil {
		return nil, 0, err
	}
	if len(msgs) == 0 {
		return []Message{}, q.Since, nil
	}
	return msgs, msgs[len(msgs)-1].Seq, nil
}

// hold re-runs the query every PollInterval, and once more when wait elapses,
// until it matches, wait elapses, ctx ends or the use case shuts down.
//
// Re-checking the database is what makes a wait correct when the deposit was
// made by another process. An in-process wake-up could only ever be added to
// it, not replace it.
func (uc *UseCase) hold(ctx context.Context, userID, inboxID string, q Query, wait time.Duration) ([]Message, error) {
	if !uc.acquireWait(userID) {
		return nil, ErrTooManyWaits
	}
	defer uc.releaseWait(userID)

	elapsed := time.NewTimer(wait)
	defer elapsed.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-uc.shutdown:
			return nil, nil
		case <-elapsed.C:
			// One last look, for mail stored since the last one.
			return uc.repo.ListMessages(ctx, userID, inboxID, q)
		// Measured from the end of the last query, so a slow database is
		// not queried back to back.
		case <-time.After(uc.cfg.PollInterval):
		}
		msgs, err := uc.repo.ListMessages(ctx, userID, inboxID, q)
		if err != nil || len(msgs) > 0 {
			return msgs, err
		}
	}
}

// acquireWait takes one of userID's wait slots, or reports that all are held.
func (uc *UseCase) acquireWait(userID string) bool {
	uc.mu.Lock()
	defer uc.mu.Unlock()
	if uc.waits[userID] >= uc.cfg.MaxWaitsPerUser {
		return false
	}
	uc.waits[userID]++
	return true
}

func (uc *UseCase) releaseWait(userID string) {
	uc.mu.Lock()
	defer uc.mu.Unlock()
	uc.waits[userID]--
	if uc.waits[userID] == 0 {
		delete(uc.waits, userID) // or the map grows with every user ever seen
	}
}

// Shutdown releases every held wait, and makes later ones return at once, so
// that long-polls do not hold up a stopping server. It is idempotent.
func (uc *UseCase) Shutdown() {
	uc.shutdownOnce.Do(func() { close(uc.shutdown) })
}

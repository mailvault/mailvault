package routing

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/mailvault/mailvault/internal/periodic"
)

// recheckBatch bounds how many claims one RecheckDomains run looks at, and
// so how many DNS questions it asks: half of it for contests that have
// ended, half for ordinary rechecks. Whatever is left is due on the next.
//
// The questions are asked one at a time. A run therefore takes as long as
// its slowest answers add up to, at worst recheckBatch times
// recheckLookupTimeout, which is longer than the job's interval: when that
// happens the next run starts as soon as this one ends. What that costs is
// time, not correctness, and reportOverdue is where the time shows.
const recheckBatch = 100

// recheckLookupTimeout bounds one DNS question asked by RecheckDomains.
const recheckLookupTimeout = 10 * time.Second

// RecheckDomains looks again at the record of each verified claim that is
// due: one nothing has looked at for the recheck interval, or one whose
// contest has run its window.
//
// For a claim that is not contested it only records the answer. A missing
// record is noted for the holder to see, and takes nothing away.
//
// For a contest whose window has ended it settles it, so that the mail held
// while it was open is not held for want of a request: the holder keeps the
// domain if its record is back, and otherwise settle decides, as it does
// for a request to verify.
//
// A claim whose lookup fails is left as it was and comes up again on the
// next run. So is one the repository fails on: a run goes through the
// domains of many accounts, and what goes wrong with one of them must not
// decide whether the others are looked at. Those failures are counted and
// returned as one error when the run is over.
func (uc *UseCase) RecheckDomains(ctx context.Context) error {
	now := uc.now()
	due, err := uc.repo.DomainsToRecheck(ctx, now.Add(-uc.recheckInterval), now, recheckBatch)
	if err != nil {
		return err
	}

	var (
		failed  int
		first   error
		firstID string
	)
	for _, holder := range due {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := uc.recheck(ctx, holder); err != nil {
			if failed == 0 {
				first, firstID = err, holder.ID
			}
			failed++
		}
	}
	overdueErr := uc.reportOverdue(ctx, now)
	if failed > 0 {
		return fmt.Errorf("rechecking %d of %d domains failed, the first of them %s: %w", failed, len(due), firstID, first)
	}
	return overdueErr
}

// reportOverdue says, once a run is over, whether it left any contest open
// that had already run its window when the run began, and for how long the
// oldest has been waiting.
//
// A run normally leaves none: it settles the contests that have ended. It
// leaves some when more ended together than one run takes, or when DNS did
// not answer for them. Mail for those domains is deferred all the while, and
// sending servers give up after a few days, so this is the one delay of the
// job an operator has to be able to see. The log line is how: there is no
// other place this server reports it.
func (uc *UseCase) reportOverdue(ctx context.Context, began time.Time) error {
	n, oldest, err := uc.repo.OverdueContests(ctx, began)
	if err != nil {
		return fmt.Errorf("counting the contests left unsettled: %w", err)
	}
	if n > 0 {
		uc.log.WarnContext(ctx, "domain contests are past their window and not settled: mail for those domains is still deferred",
			slog.Int("contests", n),
			slog.Duration("oldest_overdue_for", uc.now().Sub(oldest)))
	}
	return nil
}

// recheck looks at one claim and acts on the answer.
//
// holder is what the run read before it asked DNS anything, and the answer
// can be a long time coming: a request may have looked at the same claim,
// ended its contest or opened another in between. So every write here names
// what it is based on (when the question was asked, which contest is being
// ended) and the repository refuses it if that is no longer how things
// stand. A refusal is not a failure. It means somebody with a later answer
// has already decided, and this one has nothing to add.
func (uc *UseCase) recheck(ctx context.Context, holder Domain) error {
	asked := uc.now()
	lookupCtx, cancel := context.WithTimeout(ctx, recheckLookupTimeout)
	recs, err := uc.lookupRecords(lookupCtx, holder.Name, holder.ID)
	cancel()
	if err != nil {
		// No answer: nothing to record, and nothing to decide on.
		return nil //nolint:nilerr // lookupRecords logged it; the claim comes up again next run
	}

	present := published(recs, holder.VerificationToken)
	err = uc.repo.RecordTXTCheck(ctx, holder.ID, present, asked)
	switch {
	case errors.Is(err, ErrOutdated):
		return nil
	case err != nil:
		return err
	}
	if present || holder.ContestedUntil == nil || asked.Before(*holder.ContestedUntil) {
		return nil
	}

	_, err = uc.settle(ctx, holder, recs, asked)
	return err
}

// RunRecheck calls RecheckDomains at once and then at the configured interval, until ctx is
// done. A failed run is logged and the next one tries again. So is a run
// that took longer than every.
func (uc *UseCase) RunRecheck(ctx context.Context, every time.Duration) {
	periodic.Run(ctx, uc.log, "domain recheck", every, uc.RecheckDomains)
}

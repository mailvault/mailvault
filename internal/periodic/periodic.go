// Package periodic runs maintenance jobs immediately and then on a fixed cadence.
package periodic

import (
	"context"
	"log/slog"
	"time"

	"github.com/guilhermebr/gox/pkg/lifecycle"
)

// Run waits for the in-flight job to finish when ctx is canceled.
func Run(ctx context.Context, log *slog.Logger, name string, every time.Duration, fn func(context.Context) error) {
	job := lifecycle.Periodic(name, every, fn, lifecycle.WithInitialDelay(0), lifecycle.WithPeriodicLogger(log),
		lifecycle.WithRunHook(func(run lifecycle.PeriodicRun) {
			if ctx.Err() != nil {
				return
			}
			if run.Err != nil {
				log.ErrorContext(ctx, name+" failed", slog.Any("error", run.Err))
			}
			if run.Overran {
				log.WarnContext(ctx, name+" took longer than the time between runs", slog.Duration("took", run.Duration), slog.Duration("every", every))
			}
		}))
	if err := job.Start(ctx); err != nil {
		log.ErrorContext(ctx, "starting "+name, slog.Any("error", err))
		return
	}
	<-ctx.Done()
	if err := job.Stop(context.WithoutCancel(ctx)); err != nil {
		log.ErrorContext(ctx, "stopping "+name, slog.Any("error", err))
	}
}

package app

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/aurimasniekis/go-orbit/internal/obs"
	"github.com/aurimasniekis/go-orbit/internal/platform/ids"
	"github.com/aurimasniekis/go-x/jobs"
)

// Job is a periodic background task.
type Job struct {
	Name     string
	Interval time.Duration
	// RunAtStart runs the job once immediately.
	RunAtStart bool
	Run        func(ctx context.Context) error
}

// RegisterJob adds a background job; call before Run.
func (a *App) RegisterJob(j Job) { a.jobs = append(a.jobs, j) }

// startJobs launches every registered job and returns a channel closed when
// all have stopped. Job failures and panics are logged and counted, never
// fatal.
func (a *App) startJobs(ctx context.Context) <-chan struct{} {
	done := make(chan struct{})
	var wg sync.WaitGroup
	for _, j := range a.jobs {
		if j.Interval <= 0 {
			continue
		}
		opts := []jobs.PeriodicOption{jobs.PeriodicClock(a.Clock), jobs.OnPanic(func(name string, v any, stack []byte) {
			a.Log.ErrorContext(ctx, "job.panicked", "job", name, "panic", v, "stack", string(stack))
			a.Metrics.Jobs.WithLabelValues(name, "error").Inc()
		})}
		if j.RunAtStart {
			opts = append(opts, jobs.RunImmediately())
		}
		wg.Go(func() {
			// runJob logs and counts a failure itself; the only error left is
			// an interval of zero, skipped above.
			_ = jobs.Periodic(ctx, j.Name, j.Interval, func(ctx context.Context) error {
				a.runJob(ctx, j)
				return nil
			}, opts...)
		})
	}
	go func() { wg.Wait(); close(done) }()
	return done
}

// RunJob runs the registered job with this name synchronously and returns
// its error (tests and operator triggers).
func (a *App) RunJob(ctx context.Context, name string) error {
	for _, j := range a.jobs {
		if j.Name == name {
			return j.Run(obs.WithJob(ctx, j.Name, ids.New(ids.Job)))
		}
	}
	return fmt.Errorf("no job named %q", name)
}

// runJob runs a job, logging and counting the outcome.
func (a *App) runJob(ctx context.Context, j Job) {
	ctx = obs.WithJob(ctx, j.Name, ids.New(ids.Job))
	start := time.Now()
	err := j.Run(ctx)
	outcome := "ok"
	if err != nil {
		outcome = "error"
		if ctx.Err() != nil {
			outcome = "cancelled"
		}
		a.Log.WarnContext(ctx, "job.failed", "err", err)
	}
	a.Metrics.Jobs.WithLabelValues(j.Name, outcome).Inc()
	a.Metrics.JobDuration.WithLabelValues(j.Name).Observe(time.Since(start).Seconds())
}

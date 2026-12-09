// Package jobs runs periodic background jobs: one goroutine per job, never two
// runs of the same job at once, every run bounded by a timeout, panics turned
// into failures, and every outcome recorded in metrics.
//
// ponytail: in-process timers, one worker deployment. If several workers run,
// every job here must be (and the payout ones are) idempotent and fenced, so
// they may overlap safely; add a leader lock only to save duplicate work.
package jobs

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/kwegofx/kwegofx/internal/platform/clock"
	"github.com/kwegofx/kwegofx/internal/platform/metrics"
)

// Job is one periodic task.
type Job struct {
	Name    string
	Every   time.Duration // the pause between the END of one run and the start of the next
	Timeout time.Duration // bound on one run; zero means Every
	Run     func(ctx context.Context) error
}

// Runner wires jobs to a logger, metrics and a clock.
type Runner struct {
	Log     *slog.Logger
	Metrics *metrics.Registry
	Clock   clock.Clock
}

// Run starts every job and blocks until ctx is cancelled and all runs have ended.
// Each job runs once immediately, then repeats.
func (r Runner) Run(ctx context.Context, jobs ...Job) {
	var wg sync.WaitGroup
	for _, j := range jobs {
		if j.Name == "" || j.Run == nil || j.Every <= 0 {
			r.Log.Error("job misconfigured; not started", "job", j.Name)
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			r.loop(ctx, j)
		}()
	}
	wg.Wait()
}

func (r Runner) loop(ctx context.Context, j Job) {
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		r.once(ctx, j)
		timer.Reset(j.Every)
	}
}

// once runs a job a single time, bounded and panic-safe, and records the outcome.
func (r Runner) once(ctx context.Context, j Job) {
	timeout := j.Timeout
	if timeout <= 0 {
		timeout = j.Every
	}
	rctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	start := r.Clock.Now()
	err := safely(rctx, j.Run)
	r.Metrics.Add("job_runs_total", 1, "job", j.Name)
	r.Metrics.Set("job_last_run_duration_seconds", r.Clock.Now().Sub(start).Seconds(), "job", j.Name)
	if err != nil {
		if ctx.Err() != nil {
			return // shutting down: an interrupted run is not a failure
		}
		r.Metrics.Add("job_failures_total", 1, "job", j.Name)
		r.Log.Error("job failed", "job", j.Name, "err", err)
		return
	}
	// A stale success timestamp is the alert for "this job has stopped working".
	r.Metrics.Set("job_last_success_timestamp_seconds", float64(r.Clock.Now().Unix()), "job", j.Name)
}

func safely(ctx context.Context, f func(context.Context) error) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("panic: %v", p)
		}
	}()
	return f(ctx)
}

package jobs

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kwegofx/kwegofx/internal/platform/clock"
	"github.com/kwegofx/kwegofx/internal/platform/metrics"
)

func runner() (Runner, *metrics.Registry) {
	m := metrics.New()
	return Runner{Log: slog.New(slog.DiscardHandler), Metrics: m, Clock: clock.System{}}, m
}

func TestRunsImmediatelyThenRepeatsAndStopsOnCancel(t *testing.T) {
	r, m := runner()
	var n atomic.Int32
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		r.Run(ctx, Job{Name: "tick", Every: 5 * time.Millisecond, Run: func(context.Context) error {
			if n.Add(1) == 3 {
				cancel()
			}
			return nil
		}})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
	if n.Load() < 3 {
		t.Fatalf("ran %d times", n.Load())
	}
	if txt := m.Text(); !strings.Contains(txt, `job_runs_total{job="tick"}`) || !strings.Contains(txt, `job_last_success_timestamp_seconds{job="tick"}`) {
		t.Fatal(txt)
	}
}

func TestFailuresAndPanicsAreCountedAndDoNotStopTheJob(t *testing.T) {
	r, m := runner()
	var n atomic.Int32
	ctx, cancel := context.WithCancel(context.Background())
	r.Run(ctx, Job{Name: "flaky", Every: time.Millisecond, Run: func(context.Context) error {
		switch n.Add(1) {
		case 1:
			return errors.New("boom")
		case 2:
			panic("kaboom")
		default:
			cancel()
			return nil
		}
	}})
	txt := m.Text()
	if !strings.Contains(txt, `job_failures_total{job="flaky"} 2`) {
		t.Fatalf("failures not counted:\n%s", txt)
	}
	if !strings.Contains(txt, `job_last_success_timestamp_seconds{job="flaky"}`) {
		t.Fatal("the recovery was not recorded")
	}
}

func TestARunThatExceedsItsTimeoutIsCancelledAndCounted(t *testing.T) {
	r, m := runner()
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond) // ends the loop after the one run
	defer cancel()
	r.Run(ctx, Job{Name: "slow", Every: time.Hour, Timeout: 20 * time.Millisecond, Run: func(c context.Context) error {
		<-c.Done()
		return c.Err()
	}})
	if !strings.Contains(m.Text(), `job_failures_total{job="slow"} 1`) {
		t.Fatalf("a timeout is a failure:\n%s", m.Text())
	}
}

func TestRunsOfOneJobNeverOverlap(t *testing.T) {
	r, _ := runner()
	var in, max atomic.Int32
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	r.Run(ctx, Job{Name: "serial", Every: time.Millisecond, Run: func(context.Context) error {
		if v := in.Add(1); v > max.Load() {
			max.Store(v)
		}
		time.Sleep(5 * time.Millisecond)
		in.Add(-1)
		return nil
	}})
	if max.Load() != 1 {
		t.Fatalf("overlapping runs: %d", max.Load())
	}
}

func TestMisconfiguredJobsAreSkippedNotFatal(t *testing.T) {
	r, _ := runner()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r.Run(ctx, Job{Name: "", Every: time.Second}, Job{Name: "x", Every: 0, Run: func(context.Context) error { return nil }}, Job{Name: "y", Every: time.Second})
}

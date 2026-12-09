package ratelimit_test

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/kwegofx/kwegofx/internal/platform/clock"
	"github.com/kwegofx/kwegofx/internal/platform/ratelimit"
)

func TestFixedWindow(t *testing.T) {
	clk := clock.NewFixed(time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC))
	l := ratelimit.New(clk)
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		if !l.Allow(ctx, "a", 3, time.Minute) {
			t.Fatalf("use %d refused", i)
		}
	}
	if l.Allow(ctx, "a", 3, time.Minute) {
		t.Fatal("fourth use must be refused")
	}
	if !l.Allow(ctx, "b", 3, time.Minute) {
		t.Fatal("keys are independent")
	}
	clk.Advance(time.Minute)
	if !l.Allow(ctx, "a", 3, time.Minute) {
		t.Fatal("a new window starts")
	}
}

func TestSource(t *testing.T) {
	if ratelimit.Source(context.Background()) != "unknown" {
		t.Fatal()
	}
	if ratelimit.Source(ratelimit.WithSource(context.Background(), "203.0.113.9")) != "203.0.113.9" {
		t.Fatal()
	}
}

// A sweep triggered by a short-period caller must not erase windows other callers set for longer.
func TestSweepKeepsLongerWindowsOfOtherCallers(t *testing.T) {
	clk := clock.NewFixed(time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC))
	l := ratelimit.New(clk)
	ctx := context.Background()
	for i := 0; i < 5; i++ {
		if !l.Allow(ctx, "sms:party", 5, 24*time.Hour) {
			t.Fatal("within limit")
		}
	}
	clk.Advance(30 * time.Minute)
	l.Allow(ctx, "login:x", 30, 10*time.Minute) // triggers a sweep
	if l.Allow(ctx, "sms:party", 5, 24*time.Hour) {
		t.Fatal("a daily cap was reset by an unrelated short-window call")
	}
}

// A flood of distinct keys cannot grow the map without bound or slow known callers.
func TestKeyCountIsBoundedAndKnownKeysStillWork(t *testing.T) {
	clk := clock.NewFixed(time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC))
	l := ratelimit.New(clk)
	ctx := context.Background()
	allowed := 0
	for i := 0; i < 100_050; i++ {
		if l.Allow(ctx, "k"+strconv.Itoa(i), 5, time.Hour) {
			allowed++
		}
	}
	if allowed != 100_000 {
		t.Fatalf("%d keys admitted", allowed)
	}
	if !l.Allow(ctx, "k1", 5, time.Hour) {
		t.Fatal("a known key must still work while the map is full")
	}
	clk.Advance(2 * time.Hour)
	if !l.Allow(ctx, "fresh", 5, time.Hour) {
		t.Fatal("expired windows must free room")
	}
}

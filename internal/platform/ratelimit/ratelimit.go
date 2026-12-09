// Package ratelimit is a fixed-window limiter keyed by an arbitrary string (IP, address,
// account, action). Handlers put the caller's source address into the context with WithSource so
// use cases can key on it without knowing about HTTP.
//
// ponytail: in-process counters. With several API instances each has its own count, so the
// effective limit is limit x instances; move the counters to a shared store (PostgreSQL or Redis)
// when that matters. Restarting resets them.
package ratelimit

import (
	"context"
	"sync"
	"time"

	"github.com/kwegofx/kwegofx/internal/platform/clock"
)

type ctxKey struct{}

// WithSource records who is calling (an IP address, or a device id).
func WithSource(ctx context.Context, source string) context.Context {
	return context.WithValue(ctx, ctxKey{}, source)
}

// Source returns the caller recorded by WithSource, or "unknown": an unknown caller shares one
// bucket, which fails safe (everyone without a source is limited together).
func Source(ctx context.Context) string {
	if s, ok := ctx.Value(ctxKey{}).(string); ok && s != "" {
		return s
	}
	return "unknown"
}

// maxKeys bounds memory: past it, unknown keys are refused until windows expire.
const maxKeys = 100_000

type window struct {
	start  time.Time
	period time.Duration // each window expires on ITS OWN period, never on another caller's
	n      int
}

type Limiter struct {
	mu   sync.Mutex
	clk  clock.Clock
	win  map[string]window
	last time.Time
}

func New(clk clock.Clock) *Limiter { return &Limiter{clk: clk, win: map[string]window{}} }

// Allow counts one use of key and reports whether it is within limit per period.
func (l *Limiter) Allow(_ context.Context, key string, limit int, period time.Duration) bool {
	now := l.clk.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	if now.Sub(l.last) > time.Minute { // sweep expired windows (at most once a minute) so the map stays bounded
		for k, w := range l.win {
			if now.Sub(w.start) >= w.period {
				delete(l.win, k)
			}
		}
		l.last = now
	}
	w, known := l.win[key]
	if !known && len(l.win) >= maxKeys {
		return false // fail closed: a flood of distinct keys cannot grow the map or slow everyone down
	}
	if now.Sub(w.start) >= period {
		w = window{start: now, period: period}
	}
	if w.n >= limit {
		l.win[key] = w
		return false
	}
	w.n++
	l.win[key] = w
	return true
}

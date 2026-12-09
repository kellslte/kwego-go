// Package clock is the only place time comes from. Domain and app code take a
// Clock; they never call time.Now (the linter and arch test enforce this).
package clock

import (
	"sync"
	"time"
)

type Clock interface{ Now() time.Time }

// System is the production clock, always UTC.
type System struct{}

func (System) Now() time.Time { return time.Now().UTC() } //nolint:forbidigo // the one sanctioned call

// Fixed is a settable clock for tests.
type Fixed struct {
	mu sync.Mutex
	t  time.Time
}

func NewFixed(t time.Time) *Fixed { return &Fixed{t: t} }

func (f *Fixed) Now() time.Time { f.mu.Lock(); defer f.mu.Unlock(); return f.t }

func (f *Fixed) Advance(d time.Duration) { f.mu.Lock(); f.t = f.t.Add(d); f.mu.Unlock() }

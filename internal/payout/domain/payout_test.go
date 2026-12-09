package domain

import (
	"errors"
	"math"
	"testing"
	"time"

	"github.com/kwegofx/kwegofx/internal/platform/id"
	"github.com/kwegofx/kwegofx/internal/platform/money"
)

var (
	gbp, _ = money.NewCurrency("GBP", 2)
	gen    = id.V7{}
	t0     = time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
)

func newPayout(t *testing.T) Payout {
	t.Helper()
	p, err := New(gen.New(), gen.New(), gen.New(), gen.New(), money.New(5000, gbp), money.New(75, gbp), "fake", t0)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// at returns a payout driven into the given state through legal transitions.
func at(t *testing.T, s State) Payout {
	t.Helper()
	p := newPayout(t)
	steps := map[State][]func(Payout) (Payout, error){
		Requested:  {},
		Reserving:  {func(p Payout) (Payout, error) { return p.BeginReserve(t0) }},
		Rejected:   {func(p Payout) (Payout, error) { return p.BeginReserve(t0) }, func(p Payout) (Payout, error) { return p.Reject("x", t0) }},
		Reserved:   {func(p Payout) (Payout, error) { return p.BeginReserve(t0) }, func(p Payout) (Payout, error) { return p.Reserve(t0) }},
		Released:   {func(p Payout) (Payout, error) { return p.BeginReserve(t0) }, func(p Payout) (Payout, error) { return p.Reserve(t0) }, func(p Payout) (Payout, error) { return p.Release(t0) }},
		Submitting: {func(p Payout) (Payout, error) { return p.BeginReserve(t0) }, func(p Payout) (Payout, error) { return p.Reserve(t0) }, func(p Payout) (Payout, error) { return p.Claim(t0) }},
		Submitted: {func(p Payout) (Payout, error) { return p.BeginReserve(t0) }, func(p Payout) (Payout, error) { return p.Reserve(t0) }, func(p Payout) (Payout, error) { return p.Claim(t0) },
			func(p Payout) (Payout, error) { return p.Accept("ref", t0) }},
		Uncertain: {func(p Payout) (Payout, error) { return p.BeginReserve(t0) }, func(p Payout) (Payout, error) { return p.Reserve(t0) }, func(p Payout) (Payout, error) { return p.Claim(t0) },
			func(p Payout) (Payout, error) { return p.MarkUncertain(t0) }},
		Settled: {func(p Payout) (Payout, error) { return p.BeginReserve(t0) }, func(p Payout) (Payout, error) { return p.Reserve(t0) }, func(p Payout) (Payout, error) { return p.Claim(t0) },
			func(p Payout) (Payout, error) { return p.Settle("ref", t0) }},
		Failed: {func(p Payout) (Payout, error) { return p.BeginReserve(t0) }, func(p Payout) (Payout, error) { return p.Reserve(t0) }, func(p Payout) (Payout, error) { return p.Claim(t0) },
			func(p Payout) (Payout, error) { return p.Fail("declined", t0) }},
		Reversed: {func(p Payout) (Payout, error) { return p.BeginReserve(t0) }, func(p Payout) (Payout, error) { return p.Reserve(t0) }, func(p Payout) (Payout, error) { return p.Claim(t0) },
			func(p Payout) (Payout, error) { return p.Fail("declined", t0) }, func(p Payout) (Payout, error) { return p.Reverse(t0) }},
	}
	for _, f := range steps[s] {
		var err error
		if p, err = f(p); err != nil {
			t.Fatalf("driving to %s: %v", s, err)
		}
	}
	if p.State != s {
		t.Fatalf("got %s want %s", p.State, s)
	}
	return p
}

// The whole transition table, exhaustively: every method from every state.
func TestTransitionMatrix(t *testing.T) {
	all := []State{Requested, Reserving, Rejected, Reserved, Submitting, Submitted, Settled, Failed, Uncertain, Released, Reversed}
	methods := map[string]struct {
		do    func(Payout) (Payout, error)
		legal []State
		to    State
	}{
		"BeginReserve":  {func(p Payout) (Payout, error) { return p.BeginReserve(t0) }, []State{Requested}, Reserving},
		"Reclaim":       {func(p Payout) (Payout, error) { return p.Reclaim(t0) }, []State{Reserving}, Reserving},
		"Reserve":       {func(p Payout) (Payout, error) { return p.Reserve(t0) }, []State{Reserving}, Reserved},
		"Reject":        {func(p Payout) (Payout, error) { return p.Reject("c", t0) }, []State{Reserving}, Rejected},
		"Claim":         {func(p Payout) (Payout, error) { return p.Claim(t0) }, []State{Reserved}, Submitting},
		"Release":       {func(p Payout) (Payout, error) { return p.Release(t0) }, []State{Reserved}, Released},
		"Accept":        {func(p Payout) (Payout, error) { return p.Accept("r", t0) }, []State{Submitting, Uncertain}, Submitted},
		"Fail":          {func(p Payout) (Payout, error) { return p.Fail("c", t0) }, []State{Submitting, Submitted, Uncertain}, Failed},
		"MarkUncertain": {func(p Payout) (Payout, error) { return p.MarkUncertain(t0) }, []State{Submitting}, Uncertain},
		"Settle":        {func(p Payout) (Payout, error) { return p.Settle("r", t0) }, []State{Submitting, Submitted, Uncertain}, Settled},
		"Reverse":       {func(p Payout) (Payout, error) { return p.Reverse(t0) }, []State{Failed}, Reversed},
	}
	for name, m := range methods {
		for _, from := range all {
			p := at(t, from)
			q, err := m.do(p)
			legal := false
			for _, l := range m.legal {
				legal = legal || l == from
			}
			switch {
			case legal && (err != nil || q.State != m.to):
				t.Errorf("%s from %s: want %s, got %s / %v", name, from, m.to, q.State, err)
			case !legal && !errors.Is(err, ErrInvalidTransition):
				t.Errorf("%s from %s must be refused, got %s / %v", name, from, q.State, err)
			}
			if p.State != from {
				t.Errorf("%s mutated its receiver", name)
			}
		}
	}
}

func TestTerminalStatesAreFinal(t *testing.T) {
	for _, s := range []State{Settled, Released, Reversed, Rejected} {
		if !s.Terminal() {
			t.Errorf("%s should be terminal", s)
		}
	}
	for _, s := range []State{Requested, Reserving, Reserved, Submitting, Submitted, Failed, Uncertain} {
		if s.Terminal() {
			t.Errorf("%s should not be terminal", s)
		}
	}
}

// A late "settled" after a definitive failure, or a late "failed" after
// settlement, must not move the payout.
func TestLateOrConflictingOutcomesCannotResurrectTerminalState(t *testing.T) {
	if _, err := at(t, Failed).Settle("r", t0); !errors.Is(err, ErrInvalidTransition) {
		t.Errorf("failed -> settled allowed: %v", err)
	}
	if _, err := at(t, Reversed).Settle("r", t0); !errors.Is(err, ErrInvalidTransition) {
		t.Errorf("reversed -> settled allowed: %v", err)
	}
	if _, err := at(t, Settled).Fail("c", t0); !errors.Is(err, ErrInvalidTransition) {
		t.Errorf("settled -> failed allowed: %v", err)
	}
	if _, err := at(t, Released).Claim(t0); !errors.Is(err, ErrInvalidTransition) {
		t.Errorf("released -> submitting allowed: %v", err)
	}
}

// Once a claim has been taken, no path returns funds without the provider's say-so.
func TestNeverReleasedAfterSubmission(t *testing.T) {
	for _, s := range []State{Submitting, Submitted, Uncertain} {
		if _, err := at(t, s).Release(t0); !errors.Is(err, ErrInvalidTransition) {
			t.Errorf("Release allowed from %s", s)
		}
	}
	// Even a value forged back to `reserved` keeps the submission marker and is refused.
	p := at(t, Submitting)
	p.State = Reserved
	if _, err := p.Release(t0); !errors.Is(err, ErrInvalidTransition) {
		t.Errorf("release allowed with a submission marker")
	}
	if at(t, Submitting).SubmissionStartedAt == nil {
		t.Error("claim did not stamp submission_started_at")
	}
}

func TestLedgerDoneTracksPendingJournals(t *testing.T) {
	for _, s := range []State{Settled, Released, Reversed, Rejected} {
		p := at(t, s)
		if p.LedgerDone {
			t.Errorf("%s: journal should be pending", s)
		}
		q, err := p.LedgerApplied(t0)
		if err != nil || !q.LedgerDone {
			t.Errorf("%s: LedgerApplied: %v", s, err)
		}
	}
	if _, err := at(t, Submitted).LedgerApplied(t0); err == nil {
		t.Error("LedgerApplied allowed in submitted")
	}
	if !at(t, Reserved).LedgerDone {
		t.Error("reserved has no pending journal")
	}
}

func TestNewValidatesAndDerivesClaimKey(t *testing.T) {
	pid := gen.New()
	p, err := New(pid, gen.New(), gen.New(), gen.New(), money.New(1, gbp), money.New(0, gbp), "fake", t0)
	if err != nil || p.ClaimKey != "kwego-po-"+pid.String() || p.State != Requested {
		t.Fatalf("%v %+v", err, p)
	}
	bad := []func() (Payout, error){
		func() (Payout, error) {
			return New(pid, gen.New(), gen.New(), gen.New(), money.New(0, gbp), money.New(0, gbp), "fake", t0)
		},
		func() (Payout, error) {
			return New(pid, gen.New(), gen.New(), gen.New(), money.New(-5, gbp), money.New(0, gbp), "fake", t0)
		},
		func() (Payout, error) {
			return New(pid, gen.New(), gen.New(), gen.New(), money.New(5, gbp), money.New(0, gbp), "", t0)
		},
		func() (Payout, error) {
			return New(id.ID{}, gen.New(), gen.New(), gen.New(), money.New(5, gbp), money.New(0, gbp), "fake", t0)
		},
		func() (Payout, error) { // a negative fee
			return New(pid, gen.New(), gen.New(), gen.New(), money.New(5, gbp), money.New(-1, gbp), "fake", t0)
		},
		func() (Payout, error) { // a fee in another currency
			eur, _ := money.NewCurrency("EUR", 2)
			return New(pid, gen.New(), gen.New(), gen.New(), money.New(5, gbp), money.New(1, eur), "fake", t0)
		},
		func() (Payout, error) { // amount + fee overflows
			return New(pid, gen.New(), gen.New(), gen.New(), money.New(math.MaxInt64, gbp), money.New(1, gbp), "fake", t0)
		},
	}
	for i, f := range bad {
		if _, err := f(); !errors.Is(err, ErrBadPayout) {
			t.Errorf("case %d: %v", i, err)
		}
	}
}

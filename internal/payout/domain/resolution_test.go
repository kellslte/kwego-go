package domain

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func newRes(t *testing.T) Resolution {
	t.Helper()
	r, err := NewResolution(gen.New(), gen.New(), ResolveSettled, " bank shows the debit ", " stmt-1 ", gen.New(), t0)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestNewResolutionValidatesAndTrims(t *testing.T) {
	r := newRes(t)
	if r.Status != ResolutionOpen || r.Reason != "bank shows the debit" || r.Evidence != "stmt-1" {
		t.Fatalf("%+v", r)
	}
	long := strings.Repeat("x", maxText+1)
	bad := map[string]func() (Resolution, error){
		"no id": func() (Resolution, error) {
			return NewResolution(gen.New(), gen.New(), ResolveSettled, "r", "e", [16]byte{}, t0)
		},
		"unknown action": func() (Resolution, error) {
			return NewResolution(gen.New(), gen.New(), "pay_anyway", "r", "e", gen.New(), t0)
		},
		"no reason": func() (Resolution, error) {
			return NewResolution(gen.New(), gen.New(), ResolveFailed, " ", "e", gen.New(), t0)
		},
		"no evidence": func() (Resolution, error) {
			return NewResolution(gen.New(), gen.New(), ResolveFailed, "r", "", gen.New(), t0)
		},
		"reason too long": func() (Resolution, error) {
			return NewResolution(gen.New(), gen.New(), ResolveFailed, long, "e", gen.New(), t0)
		},
	}
	for name, f := range bad {
		if _, err := f(); !errors.Is(err, ErrBadResolution) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestOnlyADifferentPersonCanDecideAnOpenResolutionOnce(t *testing.T) {
	r := newRes(t)
	if _, err := r.Decide(r.RequestedBy, true, t0); !errors.Is(err, ErrSameActor) {
		t.Fatalf("self approval: %v", err)
	}
	if _, err := r.Decide([16]byte{}, true, t0); !errors.Is(err, ErrBadResolution) {
		t.Fatalf("anonymous approval: %v", err)
	}
	approved, err := r.Decide(gen.New(), true, t0.Add(time.Minute))
	if err != nil || approved.Status != ResolutionApproved || approved.DecidedBy == nil || approved.DecidedAt == nil {
		t.Fatalf("%+v %v", approved, err)
	}
	if r.Status != ResolutionOpen {
		t.Fatal("Decide mutated its receiver")
	}
	if _, err := approved.Decide(gen.New(), false, t0); !errors.Is(err, ErrResolutionStatus) {
		t.Fatalf("deciding twice: %v", err)
	}
	rejected, _ := r.Decide(gen.New(), false, t0)
	if rejected.Status != ResolutionRejected {
		t.Fatal("rejection not recorded")
	}
	if _, err := rejected.MarkApplied(t0); !errors.Is(err, ErrResolutionStatus) {
		t.Fatalf("applying a rejected resolution: %v", err)
	}
	if _, err := r.MarkApplied(t0); !errors.Is(err, ErrResolutionStatus) {
		t.Fatalf("applying an undecided resolution: %v", err)
	}
	applied, err := approved.MarkApplied(t0.Add(time.Hour))
	if err != nil || applied.Status != ResolutionApplied || applied.AppliedAt == nil {
		t.Fatalf("%+v %v", applied, err)
	}
}

func TestParkingAFinishedReturnMovesForwardOnly(t *testing.T) {
	p := newPayout(t)
	p, _ = p.BeginReserve(t0)
	p, _ = p.Reserve(t0)
	if _, err := p.ParkReturn(t0); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("parking a payout that was never returned: %v", err)
	}
	p, _ = p.Release(t0)
	parked, err := p.ParkReturn(t0.Add(time.Second))
	if err != nil || parked.ReturnRoute != Parked || !parked.LedgerDone {
		t.Fatalf("%+v %v", parked, err)
	}
	if _, err := parked.ParkReturn(t0); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("parking twice: %v", err)
	}
	if _, err := p.UnparkReturn(t0); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("unparking what was never parked: %v", err)
	}
	freed, err := parked.UnparkReturn(t0.Add(time.Minute))
	if err != nil || freed.ReturnRoute != ReleasedFromHold {
		t.Fatalf("%+v %v", freed, err)
	}
	if _, err := freed.UnparkReturn(t0); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("unparking twice: %v", err)
	}
	if _, err := freed.ParkReturn(t0); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("re-parking released funds: %v", err)
	}
}

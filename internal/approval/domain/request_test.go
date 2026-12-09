package domain_test

import (
	"errors"
	"testing"
	"time"

	"github.com/kwegofx/kwegofx/internal/approval/domain"
	"github.com/kwegofx/kwegofx/internal/platform/id"
)

var t0 = time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)

func req(t *testing.T) (domain.Request, id.ID) {
	by := id.V7{}.New()
	r, err := domain.New(id.V7{}.New(), "controls.set", "payout.enabled", []byte(`{"v":true}`), "go live", by, t0, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	return r, by
}

func TestRequesterCannotDecideAndOthersCan(t *testing.T) {
	r, by := req(t)
	if _, err := r.Decide(by, true, "", t0); !errors.Is(err, domain.ErrSamePerson) {
		t.Fatalf("self approval: %v", err)
	}
	if _, err := r.Decide(by, false, "", t0); !errors.Is(err, domain.ErrSamePerson) {
		t.Fatalf("self rejection: %v", err)
	}
	a, err := r.Decide(id.V7{}.New(), true, " ok ", t0.Add(time.Minute))
	if err != nil || a.Status != domain.Approved || a.Note != "ok" || a.DecidedBy == nil {
		t.Fatalf("%+v %v", a, err)
	}
	if _, err := a.Decide(id.V7{}.New(), false, "", t0); !errors.Is(err, domain.ErrNotPending) {
		t.Fatalf("decided twice: %v", err)
	}
}

func TestExpiryAndApplyOrdering(t *testing.T) {
	r, _ := req(t)
	if _, err := r.Decide(id.V7{}.New(), true, "", t0.Add(time.Hour)); !errors.Is(err, domain.ErrExpired) {
		t.Fatalf("approved at the expiry instant: %v", err)
	}
	if _, ok := r.Expire(t0.Add(time.Minute)); ok {
		t.Fatal("expired early")
	}
	e, ok := r.Expire(t0.Add(time.Hour))
	if !ok || e.Status != domain.Expired {
		t.Fatal("should expire")
	}
	if _, err := e.MarkApplied(t0); !errors.Is(err, domain.ErrNotApproved) {
		t.Fatalf("applied an expired request: %v", err)
	}
	if _, err := r.MarkApplied(t0); !errors.Is(err, domain.ErrNotApproved) {
		t.Fatalf("applied before approval: %v", err)
	}
	rej, _ := r.Decide(id.V7{}.New(), false, "no", t0)
	if _, err := rej.MarkApplied(t0); !errors.Is(err, domain.ErrNotApproved) {
		t.Fatalf("applied a rejected request: %v", err)
	}
	ap, _ := r.Decide(id.V7{}.New(), true, "", t0)
	done, err := ap.MarkApplied(t0)
	if err != nil || done.Status != domain.Applied {
		t.Fatal(err)
	}
	if _, ok := done.Expire(t0.Add(48 * time.Hour)); ok {
		t.Fatal("a finished request must not expire")
	}
}

func TestNewValidates(t *testing.T) {
	by := id.V7{}.New()
	for _, c := range []struct {
		kind, subj, reason string
		payload            []byte
		ttl                time.Duration
	}{{"", "s", "r", []byte("{}"), time.Hour}, {"k", "", "r", []byte("{}"), time.Hour}, {"k", "s", " ", []byte("{}"), time.Hour}, {"k", "s", "r", nil, time.Hour}, {"k", "s", "r", []byte("{}"), 0}} {
		if _, err := domain.New(id.V7{}.New(), c.kind, c.subj, c.payload, c.reason, by, t0, c.ttl); !errors.Is(err, domain.ErrInvalid) {
			t.Errorf("%+v", c)
		}
	}
}

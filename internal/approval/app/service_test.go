package app_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kwegofx/kwegofx/internal/approval/adapters/postgres"
	"github.com/kwegofx/kwegofx/internal/approval/app"
	"github.com/kwegofx/kwegofx/internal/approval/domain"
	"github.com/kwegofx/kwegofx/internal/platform/clock"
	"github.com/kwegofx/kwegofx/internal/platform/id"
	"github.com/kwegofx/kwegofx/internal/platform/pgtest"
)

type perms map[id.ID][]string

func (p perms) Can(_ context.Context, a id.ID, perm string) error {
	for _, x := range p[a] {
		if x == perm {
			return nil
		}
	}
	return errors.New("no")
}

type applier struct {
	calls atomic.Int64
	fail  atomic.Bool
	seen  sync.Map // request id -> applied once
	dups  atomic.Int64
}

func (a *applier) Apply(_ context.Context, r domain.Request) error {
	a.calls.Add(1)
	if a.fail.Load() {
		return errors.New("owner down")
	}
	if _, loaded := a.seen.LoadOrStore(r.ID, true); loaded {
		a.dups.Add(1) // an idempotent owner would no-op here; we count it
	}
	return nil
}

type env struct {
	svc                    *app.Service
	clk                    *clock.Fixed
	ap                     *applier
	asker, approver, other id.ID
	st                     app.Store
}

func setup(t *testing.T) env {
	t.Helper()
	e := env{clk: clock.NewFixed(time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)), ap: &applier{},
		asker: id.V7{}.New(), approver: id.V7{}.New(), other: id.V7{}.New()}
	p := perms{e.asker: {"x.request"}, e.approver: {"x.decide"}, e.other: {"x.decide"}}
	e.st = postgres.NewStore(pgtest.New(t))
	svc, err := app.New(e.st, p, e.clk, id.V7{}, app.Kind{Name: "x.set", RequestPerm: "x.request", DecidePerm: "x.decide", TTL: time.Hour, Applier: e.ap,
		Validate: func(subject string, payload []byte) error {
			if subject == "bad" {
				return errors.New("bad subject")
			}
			return nil
		}})
	if err != nil {
		t.Fatal(err)
	}
	e.svc = svc
	return e
}

func (e env) ask(t *testing.T, subject string) domain.Request {
	t.Helper()
	r, err := e.svc.Request(context.Background(), e.asker, "x.set", subject, []byte(`{"v":1}`), "because")
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestFullFlowAppliesOnceAndLogsEveryStep(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	r := e.ask(t, "s1")
	d, err := e.svc.Decide(ctx, e.approver, r.ID, true, "ok")
	if err != nil || d.Status != domain.Applied || e.ap.calls.Load() != 1 {
		t.Fatalf("%+v %v calls=%d", d, err, e.ap.calls.Load())
	}
	if again, err := e.svc.Apply(ctx, r.ID); err != nil || again.Status != domain.Applied || e.ap.calls.Load() != 1 {
		t.Fatalf("re-apply ran the owner again: %v calls=%d", err, e.ap.calls.Load())
	}
	evs, _ := e.svc.Events(ctx, r.ID)
	var got []string
	for _, ev := range evs {
		got = append(got, ev.Action)
	}
	if len(got) != 3 || got[0] != "requested" || got[1] != "approved" || got[2] != "applied" {
		t.Fatalf("events %v", got)
	}
}

func TestAuthorizationAndFourEyes(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	if _, err := e.svc.Request(ctx, e.approver, "x.set", "s", []byte(`{}`), "r"); !errors.Is(err, app.ErrForbidden) {
		t.Fatalf("decider asked: %v", err)
	}
	if _, err := e.svc.Request(ctx, e.asker, "nope", "s", []byte(`{}`), "r"); !errors.Is(err, app.ErrUnknownKind) {
		t.Fatalf("unknown kind: %v", err)
	}
	if _, err := e.svc.Request(ctx, e.asker, "x.set", "bad", []byte(`{}`), "r"); err == nil {
		t.Fatal("validation skipped")
	}
	r := e.ask(t, "s1")
	if _, err := e.svc.Decide(ctx, e.asker, r.ID, true, ""); !errors.Is(err, app.ErrForbidden) {
		t.Fatalf("asker without decide permission: %v", err)
	}
	// Even someone holding BOTH permissions cannot decide their own request.
	both := perms{e.asker: {"x.request", "x.decide"}}
	svc, _ := app.New(e.st, both, e.clk, id.V7{}, app.Kind{Name: "x.set", RequestPerm: "x.request", DecidePerm: "x.decide", TTL: time.Hour, Applier: e.ap})
	if _, err := svc.Decide(ctx, e.asker, r.ID, true, ""); !errors.Is(err, domain.ErrSamePerson) {
		t.Fatalf("self approval: %v", err)
	}
	if e.ap.calls.Load() != 0 {
		t.Fatal("applied without a valid decision")
	}
}

func TestOneOpenRequestPerSubject(t *testing.T) {
	e := setup(t)
	e.ask(t, "s1")
	if _, err := e.svc.Request(context.Background(), e.asker, "x.set", "s1", []byte(`{}`), "again"); !errors.Is(err, app.ErrAlreadyOpen) {
		t.Fatalf("duplicate open: %v", err)
	}
	e.ask(t, "s2")
}

func TestExpiryBlocksApprovalAndFreesTheSubject(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	r := e.ask(t, "s1")
	e.clk.Advance(time.Hour)
	if _, err := e.svc.Decide(ctx, e.approver, r.ID, true, ""); !errors.Is(err, domain.ErrExpired) {
		t.Fatalf("approved after expiry: %v", err)
	}
	got, _ := e.svc.Get(ctx, r.ID)
	if got.Status != domain.Expired || e.ap.calls.Load() != 0 {
		t.Fatalf("%+v", got)
	}
	e.ask(t, "s1") // subject is free again
}

func TestFailedApplyStaysApprovedAndSweepRetries(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	r := e.ask(t, "s1")
	e.ap.fail.Store(true)
	if _, err := e.svc.Decide(ctx, e.approver, r.ID, true, ""); err == nil {
		t.Fatal("owner failure must surface")
	}
	got, _ := e.svc.Get(ctx, r.ID)
	if got.Status != domain.Approved {
		t.Fatalf("decision lost: %s", got.Status)
	}
	if _, err := e.svc.Decide(ctx, e.other, r.ID, false, "change of mind"); !errors.Is(err, domain.ErrNotPending) {
		t.Fatalf("an approved request was reopened: %v", err)
	}
	e.ap.fail.Store(false)
	if err := e.svc.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	got, _ = e.svc.Get(ctx, r.ID)
	if got.Status != domain.Applied {
		t.Fatalf("sweep did not apply: %s", got.Status)
	}
}

func TestRejectionNeverApplies(t *testing.T) {
	e := setup(t)
	r := e.ask(t, "s1")
	d, err := e.svc.Decide(context.Background(), e.approver, r.ID, false, "no")
	if err != nil || d.Status != domain.Rejected || e.ap.calls.Load() != 0 {
		t.Fatalf("%+v %v", d, err)
	}
	if _, err := e.svc.Apply(context.Background(), r.ID); !errors.Is(err, domain.ErrNotApproved) {
		t.Fatalf("applied a rejected request: %v", err)
	}
}

// Two approvers answer at the same instant: exactly one decision is recorded and the change is
// applied once.
func TestConcurrentDecisionsRecordOneAndApplyOnce(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	r := e.ask(t, "s1")
	var wg sync.WaitGroup
	var ok atomic.Int64
	for _, who := range []id.ID{e.approver, e.other, e.approver, e.other} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if d, err := e.svc.Decide(ctx, who, r.ID, true, ""); err == nil && d.Status == domain.Applied {
				ok.Add(1)
			}
		}()
	}
	wg.Wait()
	if ok.Load() < 1 || e.ap.dups.Load() != 0 {
		t.Fatalf("ok=%d duplicate applies=%d", ok.Load(), e.ap.dups.Load())
	}
	evs, _ := e.svc.Events(ctx, r.ID)
	approved := 0
	for _, ev := range evs {
		if ev.Action == "approved" {
			approved++
		}
	}
	if approved != 1 {
		t.Fatalf("%d approvals recorded", approved)
	}
}

func TestRegistrationRefusesIncompleteKinds(t *testing.T) {
	e := setup(t)
	for _, k := range []app.Kind{
		{Name: "a", RequestPerm: "p", DecidePerm: "p", TTL: time.Hour, Applier: e.ap}, // same permission both sides
		{Name: "a", RequestPerm: "p", DecidePerm: "q", Applier: e.ap},                 // no TTL
		{Name: "a", RequestPerm: "p", DecidePerm: "q", TTL: time.Hour},                // no applier
	} {
		if _, err := app.New(e.st, perms{}, e.clk, id.V7{}, k); err == nil {
			t.Errorf("%+v accepted", k)
		}
	}
}

type permErr struct{}

func (permErr) Error() string   { return "value changed since approval" }
func (permErr) Permanent() bool { return true }

type failWith struct{ err error }

func (f failWith) Apply(context.Context, domain.Request) error { return f.err }

func withApplier(e env, a app.Applier) *app.Service {
	svc, _ := app.New(e.st, perms{e.asker: {"x.request"}, e.approver: {"x.decide"}}, e.clk, id.V7{},
		app.Kind{Name: "x.set", RequestPerm: "x.request", DecidePerm: "x.decide", TTL: time.Hour, Applier: a})
	return svc
}

// An owner error that no retry can fix ends the request at once and frees the subject, so a stale
// approval can never be applied later.
func TestPermanentOwnerErrorAbandonsImmediately(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	svc := withApplier(e, failWith{permErr{}})
	r, _ := svc.Request(ctx, e.asker, "x.set", "s1", []byte(`{"v":1}`), "r")
	if _, err := svc.Decide(ctx, e.approver, r.ID, true, ""); !errors.Is(err, app.ErrApplyAbandoned) {
		t.Fatalf("%v", err)
	}
	if got, _ := svc.Get(ctx, r.ID); got.Status != domain.ApplyFailed {
		t.Fatalf("status %s", got.Status)
	}
	if _, err := svc.Request(ctx, e.asker, "x.set", "s1", []byte(`{"v":1}`), "again"); err != nil {
		t.Fatalf("the subject must be free after abandonment: %v", err)
	}
	if _, err := svc.Apply(ctx, r.ID); !errors.Is(err, domain.ErrNotApproved) {
		t.Fatalf("an abandoned request was applied: %v", err)
	}
}

func TestRepeatedFailuresAndOverdueApprovalsAreAbandonedNotRetriedForever(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	svc := withApplier(e, failWith{errors.New("owner down")})
	r, _ := svc.Request(ctx, e.asker, "x.set", "s1", []byte(`{"v":1}`), "r")
	_, _ = svc.Decide(ctx, e.approver, r.ID, true, "")
	for i := 0; i < domain.MaxApplyAttempts; i++ {
		_ = svc.Sweep(ctx)
	}
	if got, _ := svc.Get(ctx, r.ID); got.Status != domain.ApplyFailed {
		t.Fatalf("still retrying after %d failures: %s", domain.MaxApplyAttempts, got.Status)
	}

	// An approval that waited past the window is abandoned without calling the owner at all.
	e2 := setup(t)
	r2 := e2.ask(t, "s2")
	e2.ap.fail.Store(true)
	_, _ = e2.svc.Decide(ctx, e2.approver, r2.ID, true, "")
	calls := e2.ap.calls.Load()
	e2.clk.Advance(domain.ApplyWindow + time.Minute)
	e2.ap.fail.Store(false)
	_ = e2.svc.Sweep(ctx)
	if got, _ := e2.svc.Get(ctx, r2.ID); got.Status != domain.ApplyFailed || e2.ap.calls.Load() != calls {
		t.Fatalf("a stale approval was applied: %s calls %d->%d", got.Status, calls, e2.ap.calls.Load())
	}
}

type doneApplier struct{ failWith }

func (doneApplier) AlreadyApplied(context.Context, domain.Request) (bool, error) { return true, nil }

// The owner made the change but the write marking it applied was lost; an hour later the sweep
// must record it as applied, not call it a failure.
func TestOverdueRequestTheOwnerAlreadyAppliedIsMarkedApplied(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	svc := withApplier(e, doneApplier{failWith{errors.New("transient")}})
	r, _ := svc.Request(ctx, e.asker, "x.set", "s1", []byte(`{"v":1}`), "r")
	_, _ = svc.Decide(ctx, e.approver, r.ID, true, "") // apply fails once: stays approved
	e.clk.Advance(domain.ApplyWindow + time.Minute)
	if err := svc.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if got, _ := svc.Get(ctx, r.ID); got.Status != domain.Applied {
		t.Fatalf("an already-applied change was abandoned: %s", got.Status)
	}
}

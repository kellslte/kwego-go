package app_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kwegofx/kwegofx/internal/controls/adapters/postgres"
	"github.com/kwegofx/kwegofx/internal/controls/app"
	"github.com/kwegofx/kwegofx/internal/controls/domain"
	"github.com/kwegofx/kwegofx/internal/platform/clock"
	"github.com/kwegofx/kwegofx/internal/platform/id"
	"github.com/kwegofx/kwegofx/internal/platform/pgtest"
)

type allow map[id.ID]bool

func (a allow) Can(_ context.Context, who id.ID, _ string) error {
	if a[who] {
		return nil
	}
	return errors.New("no")
}

type approvals struct {
	mu   sync.Mutex
	reqs []string
}

func (a *approvals) Request(_ context.Context, _ id.ID, kind, subject string, _ []byte, _ string) (id.ID, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.reqs = append(a.reqs, kind+":"+subject)
	return id.V7{}.New(), nil
}

func testRegistry(t *testing.T) domain.Registry {
	r, err := domain.NewRegistry(
		domain.Definition{Key: "cap.open", Type: domain.Bool, Default: "false", MoneyAffecting: true, ClosedBool: false, Description: "d"},
		domain.Definition{Key: "cap.must", Type: domain.Bool, Default: "true", MoneyAffecting: true, ClosedBool: true, Description: "d"},
		domain.Definition{Key: "ui.banner", Type: domain.Bool, Default: "false", Description: "d"},
		domain.Definition{Key: "cap.limit", Type: domain.Int, Default: "100", MoneyAffecting: true, Min: 0, Max: 1000, Description: "d"},
	)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

type env struct {
	svc   *app.Service
	appr  *approvals
	actor id.ID
	st    app.Store
	exec  func(sql string, args ...any) error
}

func setup(t *testing.T) env {
	actor := id.V7{}.New()
	ap := &approvals{}
	pool := pgtest.New(t)
	st := postgres.NewStore(pool)
	return env{app.New(testRegistry(t), st, allow{actor: true}, ap, clock.NewFixed(time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC))), ap, actor, st, pgtest.ExecFunc(pool)}
}

func TestDefaultsAndFailClosedReads(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	if e.svc.Enabled(ctx, "cap.open") {
		t.Fatal("capabilities start closed")
	}
	if e.svc.Enabled(ctx, "no.such.key") {
		t.Fatal("an unknown key must read as closed")
	}
	if e.svc.Enabled(ctx, "cap.limit") { // wrong type
		t.Fatal("wrong-type read must be closed")
	}
	if n, ok := e.svc.Int(ctx, "cap.limit"); !ok || n != 100 {
		t.Fatalf("%d %v", n, ok)
	}
	if _, ok := e.svc.Int(ctx, "cap.open"); ok {
		t.Fatal("wrong-type int read")
	}
	// Platform registry: the capabilities that move money are off by default, signup is on.
	p := domain.Platform()
	for _, k := range []string{domain.PayoutEnabled, domain.FundingEnabled} {
		d, _ := p.Get(k)
		if d.Default != "false" || !d.MoneyAffecting {
			t.Errorf("%s must default closed and be money-affecting", k)
		}
	}
}

func TestStoreErrorReadsAsClosedState(t *testing.T) {
	e := setup(t)
	svc := app.New(testRegistry(t), failing{}, allow{}, e.appr, clock.NewFixed(time.Now()))
	if svc.Enabled(context.Background(), "cap.open") {
		t.Fatal("capability opened on a storage error")
	}
	if !svc.Enabled(context.Background(), "cap.must") {
		t.Fatal("a must-have control must read as its closed (true) state on a storage error")
	}
}

type failing struct{ app.Store }

func (failing) Value(context.Context, string) (string, bool, error) {
	return "", false, errors.New("db down")
}

func TestLooseningMoneyControlNeedsApprovalTighteningDoesNot(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	r, err := e.svc.Set(ctx, e.actor, "cap.open", "true", "launch")
	if err != nil || r.Applied || r.RequestID == nil || len(e.appr.reqs) != 1 || e.svc.Enabled(ctx, "cap.open") {
		t.Fatalf("loosening must wait for a second person: %+v %v", r, err)
	}
	// Once approved, the owner applies it, exactly once.
	approver := id.V7{}.New()
	payload := []byte(`{"key":"cap.open","value":"true","from":"false"}`)
	req := e.approved(t, "cap.open", e.actor, approver, string(payload))
	for i := 0; i < 3; i++ {
		if err := e.svc.ApplyApproved(ctx, req, e.actor, approver, payload, "launch"); err != nil {
			t.Fatal(err)
		}
	}
	if !e.svc.Enabled(ctx, "cap.open") {
		t.Fatal("approved change not applied")
	}
	h, _ := e.svc.History(ctx, "cap.open", 10)
	if len(h) != 1 || h[0].ApprovedBy == nil || h[0].Old != "false" || h[0].New != "true" {
		t.Fatalf("history %+v", h)
	}
	// Closing is immediate (the kill switch).
	if r, err := e.svc.Set(ctx, e.actor, "cap.open", "false", "incident"); err != nil || !r.Applied || e.svc.Enabled(ctx, "cap.open") {
		t.Fatalf("closing must be immediate: %+v %v", r, err)
	}
	// Lowering a limit is immediate; raising it waits.
	if r, _ := e.svc.Set(ctx, e.actor, "cap.limit", "50", "tighten"); !r.Applied {
		t.Fatal("lowering a limit must be immediate")
	}
	if r, _ := e.svc.Set(ctx, e.actor, "cap.limit", "500", "raise"); r.Applied || r.RequestID == nil {
		t.Fatal("raising a limit must wait for approval")
	}
	// Non-money controls apply at once either way.
	if r, _ := e.svc.Set(ctx, e.actor, "ui.banner", "true", "x"); !r.Applied {
		t.Fatal("non-money change should apply")
	}
}

func TestSetValidatesAuthorizesAndIsIdempotent(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	if _, err := e.svc.Set(ctx, id.V7{}.New(), "ui.banner", "true", "r"); !errors.Is(err, app.ErrForbidden) {
		t.Fatalf("unauthorized: %v", err)
	}
	for _, c := range [][2]string{{"ui.banner", "TRUE"}, {"ui.banner", "1"}, {"cap.limit", "-1"}, {"cap.limit", "5000"}, {"cap.limit", "07"}, {"cap.limit", "x"}} {
		if _, err := e.svc.Set(ctx, e.actor, c[0], c[1], "r"); !errors.Is(err, domain.ErrBadValue) {
			t.Errorf("%v accepted: %v", c, err)
		}
	}
	if _, err := e.svc.Set(ctx, e.actor, "nope", "true", "r"); !errors.Is(err, domain.ErrUnknownControl) {
		t.Fatal("unknown control")
	}
	if r, err := e.svc.Set(ctx, e.actor, "ui.banner", "false", "same"); err != nil || !r.Applied {
		t.Fatal("setting the current value is a no-op success")
	}
	if h, _ := e.svc.History(ctx, "ui.banner", 5); len(h) != 0 {
		t.Fatal("a no-op must not write history")
	}
}

func TestRollbackReturnsToPreviousValueThroughTheSameRules(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	if _, err := e.svc.Rollback(ctx, e.actor, "ui.banner", "r"); !errors.Is(err, app.ErrNoHistory) {
		t.Fatalf("nothing to roll back: %v", err)
	}
	_, _ = e.svc.Set(ctx, e.actor, "ui.banner", "true", "on")
	if r, err := e.svc.Rollback(ctx, e.actor, "ui.banner", "undo"); err != nil || !r.Applied || e.svc.Enabled(context.Background(), "ui.banner") {
		t.Fatalf("%+v %v", r, err)
	}
	// Rolling back a tightening is a loosening and so needs approval.
	_, _ = e.svc.Set(ctx, e.actor, "cap.limit", "50", "tighten")
	if r, err := e.svc.Rollback(ctx, e.actor, "cap.limit", "undo"); err != nil || r.Applied || r.RequestID == nil {
		t.Fatalf("rollback to a looser value must wait: %+v %v", r, err)
	}
}

func TestStaleTighteningIsRefusedRatherThanLoosening(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	// A writer judged 100 -> 50 on a stale read while the value was already moved to 10.
	_, _ = e.svc.Set(ctx, e.actor, "cap.limit", "10", "tighter")
	_, err := e.st.Apply(ctx, app.Change{Key: "cap.limit", Old: "100", New: "50", Reason: "stale", Actor: e.actor, At: time.Now()}, "100")
	if !errors.Is(err, app.ErrChanged) {
		t.Fatalf("stale write allowed: %v", err)
	}
	if n, _ := e.svc.Int(ctx, "cap.limit"); n != 10 {
		t.Fatalf("value moved to %d", n)
	}
}

func TestValidateChecksRequestPayload(t *testing.T) {
	e := setup(t)
	for _, c := range []struct{ subj, body string }{{"cap.open", `{"key":"cap.open","value":"maybe","from":"false"}`}, {"cap.open", `{"key":"cap.open","value":"true"}`}, {"cap.open", `{"key":"other","value":"true"}`}, {"cap.open", `nonsense`}, {"zzz", `{"key":"zzz","value":"true"}`}} {
		if e.svc.Validate(c.subj, []byte(c.body)) == nil {
			t.Errorf("%+v accepted", c)
		}
	}
	if err := e.svc.Validate("cap.open", []byte(`{"key":"cap.open","value":"true","from":"false"}`)); err != nil {
		t.Fatal(err)
	}
}

func TestConcurrentAppliesOfOneRequestChangeOnce(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	approver := id.V7{}.New()
	body := `{"key":"cap.open","value":"true","from":"false"}`
	req := e.approved(t, "cap.open", e.actor, approver, body)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = e.svc.ApplyApproved(ctx, req, e.actor, approver, []byte(body), "go")
		}()
	}
	wg.Wait()
	if h, _ := e.svc.History(ctx, "cap.open", 10); len(h) != 1 {
		t.Fatalf("%d history rows", len(h))
	}
}

// approved inserts a real approved request, as the approval context would have left it.
func (e env) approved(t *testing.T, key string, requestedBy, approvedBy id.ID, payload string) id.ID {
	t.Helper()
	rid := id.V7{}.New()
	err := e.exec(`INSERT INTO approval.requests
	  (id,kind,subject,payload,reason,requested_by,requested_at,expires_at,status,decided_by,decided_at)
	  VALUES ($1,'controls.set',$2,$3::jsonb,'r',$4,now(),now()+interval '1 hour','approved',$5,now())`, rid, key, payload, requestedBy, approvedBy)
	if err != nil {
		t.Fatal(err)
	}
	return rid
}

type permanent interface{ Permanent() bool }

// An approval is only good against the value the approver saw: if the control moved since (an
// incident tightening, say) the stale approval must not loosen it again.
func TestStaleApprovalCannotOverwriteALaterChange(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	approver := id.V7{}.New()
	rid := e.approved(t, "cap.limit", e.actor, approver, `{"key":"cap.limit","value":"900","from":"100"}`)
	// An operator tightens the limit in an incident before the apply runs.
	if r, err := e.svc.Set(ctx, e.actor, "cap.limit", "10", "incident"); err != nil || !r.Applied {
		t.Fatal(err)
	}
	err := e.svc.ApplyApproved(ctx, rid, e.actor, approver, []byte(`{"key":"cap.limit","value":"900","from":"100"}`), "raise")
	var p permanent
	if !errors.As(err, &p) || !p.Permanent() {
		t.Fatalf("a stale approval must fail permanently, got %v", err)
	}
	if n, _ := e.svc.Int(ctx, "cap.limit"); n != 10 {
		t.Fatalf("the incident tightening was overwritten: %d", n)
	}
}

func TestApplyApprovedRefusesForgedOrSelfApprovedRequests(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	body := []byte(`{"key":"cap.open","value":"true","from":"false"}`)
	other := id.V7{}.New()
	// No such request: the database refuses, whoever calls the method.
	if err := e.svc.ApplyApproved(ctx, id.V7{}.New(), e.actor, other, body, "forged"); err == nil {
		t.Fatal("a made-up request id loosened a control")
	}
	// The approver is the requester.
	if err := e.svc.ApplyApproved(ctx, id.V7{}.New(), e.actor, e.actor, body, "self"); err == nil {
		t.Fatal("self approval accepted")
	}
	// A real approved request, but for a different control.
	rid := e.approved(t, "cap.must", e.actor, other, `{"key":"cap.must","value":"false","from":"true"}`)
	if err := e.svc.ApplyApproved(ctx, rid, e.actor, other, body, "mismatch"); err == nil {
		t.Fatal("a request for another control was accepted")
	}
	if e.svc.Enabled(ctx, "cap.open") {
		t.Fatal("control opened")
	}
}

func TestSetRequiresAReasonEvenWhenTightening(t *testing.T) {
	e := setup(t)
	for _, r := range []string{"", "   ", strings.Repeat("x", 1001)} {
		if _, err := e.svc.Set(context.Background(), e.actor, "ui.banner", "true", r); !errors.Is(err, app.ErrReason) {
			t.Errorf("%q: %v", r, err)
		}
	}
}

package app_test

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/kwegofx/kwegofx/internal/payout/adapters/provider/fake"
	"github.com/kwegofx/kwegofx/internal/payout/app"
	"github.com/kwegofx/kwegofx/internal/payout/domain"
	"github.com/kwegofx/kwegofx/internal/platform/id"
)

func (e *env) staff(roles ...string) app.Actor { return app.Actor{ID: e.ids.New(), Roles: roles} }

// uncertain makes a payout whose outcome is unknown: the provider never answered.
func (e *env) uncertain(amount int64) domain.Payout {
	e.t.Helper()
	e.prov.SetMode(fake.TimeoutLost)
	p := e.reserved(amount)
	_ = e.svc.SubmitPayout(ctx, p.ID)
	e.wantState(p.ID, domain.Uncertain)
	return p
}

func TestStaffCanSettleAnUncertainPayoutWithTwoPeople(t *testing.T) {
	e := newEnv(t)
	p := e.uncertain(1000)
	ops, approver := e.staff(app.RolePayoutOps), e.staff(app.RolePayoutApprover)

	r, err := e.svc.RequestResolution(ctx, ops, p.ID, domain.ResolveSettled, "bank statement shows the debit", "stmt-991")
	if err != nil {
		t.Fatal(err)
	}
	e.wantState(p.ID, domain.Uncertain) // asking changes nothing
	e.wantMoney(funded-1000, 1000, 0)

	got, err := e.svc.DecideResolution(ctx, approver, r.ID, true)
	if err != nil || got.Status != domain.ResolutionApplied {
		t.Fatalf("%+v %v", got, err)
	}
	e.wantState(p.ID, domain.Settled)
	e.wantMoney(funded-1000, 0, 1000)
	if pay, _ := e.repo.Get(ctx, p.ID); pay.ProviderRef != "" || !pay.LedgerDone {
		t.Fatalf("staff must not invent a provider reference: %+v", pay)
	}
	// Doing it again changes nothing.
	if err := e.svc.ApplyResolution(ctx, r.ID); err != nil {
		t.Fatal(err)
	}
	e.wantMoney(funded-1000, 0, 1000)
}

func TestStaffCanFailAnUncertainPayoutAndTheFundsReturn(t *testing.T) {
	e := newEnv(t)
	p := e.uncertain(1000)
	r, _ := e.svc.RequestResolution(ctx, e.staff(app.RolePayoutOps), p.ID, domain.ResolveFailed, "provider confirms not paid", "ticket-7")
	if _, err := e.svc.DecideResolution(ctx, e.staff(app.RolePayoutApprover), r.ID, true); err != nil {
		t.Fatal(err)
	}
	e.wantState(p.ID, domain.Reversed)
	e.wantMoney(funded, 0, 0)
}

func TestFourEyesAndRolesAreEnforced(t *testing.T) {
	e := newEnv(t)
	p := e.uncertain(500)
	both := e.staff(app.RolePayoutOps, app.RolePayoutApprover)
	nobody := app.Actor{Roles: []string{app.RolePayoutOps}} // a role without an identity is nothing

	if _, err := e.svc.RequestResolution(ctx, e.staff(app.RolePayoutApprover), p.ID, domain.ResolveSettled, "r", "e"); !errors.Is(err, app.ErrForbidden) {
		t.Fatalf("an approver may not request: %v", err)
	}
	if _, err := e.svc.RequestResolution(ctx, nobody, p.ID, domain.ResolveSettled, "r", "e"); !errors.Is(err, app.ErrForbidden) {
		t.Fatalf("an anonymous actor: %v", err)
	}
	if _, err := e.svc.RequestResolution(ctx, e.staff(), p.ID, domain.ResolveSettled, "r", "e"); !errors.Is(err, app.ErrForbidden) {
		t.Fatalf("no roles: %v", err)
	}
	r, err := e.svc.RequestResolution(ctx, both, p.ID, domain.ResolveSettled, "r", "e")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.DecideResolution(ctx, both, r.ID, true); !errors.Is(err, domain.ErrSameActor) {
		t.Fatalf("approving one's own request: %v", err)
	}
	if _, err := e.svc.DecideResolution(ctx, e.staff(app.RolePayoutOps), r.ID, true); !errors.Is(err, app.ErrForbidden) {
		t.Fatalf("an ops person may not approve: %v", err)
	}
	e.wantState(p.ID, domain.Uncertain)
	e.wantMoney(funded-500, 500, 0)
}

func TestResolutionsOnlyApplyWhereTheyMakeSense(t *testing.T) {
	e := newEnv(t)
	ops := e.staff(app.RolePayoutOps)
	healthy := e.reserved(300)
	for _, a := range []domain.ResolutionAction{domain.ResolveSettled, domain.ResolveFailed, domain.ResolveReleaseHeld} {
		if _, err := e.svc.RequestResolution(ctx, ops, healthy.ID, a, "r", "e"); !errors.Is(err, app.ErrNotResolvable) {
			t.Errorf("%s on a reserved payout: %v", a, err)
		}
	}
	u := e.uncertain(400)
	if _, err := e.svc.RequestResolution(ctx, ops, u.ID, domain.ResolveReleaseHeld, "r", "e"); !errors.Is(err, app.ErrNotResolvable) {
		t.Errorf("release_suspense on a payout with nothing parked: %v", err)
	}
	for _, bad := range [][2]string{{"", "e"}, {"r", ""}, {"  ", "e"}} {
		if _, err := e.svc.RequestResolution(ctx, ops, u.ID, domain.ResolveSettled, bad[0], bad[1]); !errors.Is(err, domain.ErrBadResolution) {
			t.Errorf("reason=%q evidence=%q: %v", bad[0], bad[1], err)
		}
	}
	if _, err := e.svc.RequestResolution(ctx, ops, id.ID{}, domain.ResolveSettled, "r", "e"); err == nil {
		t.Error("a resolution for no payout")
	}
	if _, err := e.svc.RequestResolution(ctx, ops, u.ID, "paid_anyway", "r", "e"); !errors.Is(err, app.ErrNotResolvable) && !errors.Is(err, domain.ErrBadResolution) {
		t.Errorf("an unknown action: %v", err)
	}
}

func TestOnlyOneLiveResolutionPerPayoutAndARejectionChangesNothing(t *testing.T) {
	e := newEnv(t)
	p := e.uncertain(600)
	ops, approver := e.staff(app.RolePayoutOps), e.staff(app.RolePayoutApprover)
	r, _ := e.svc.RequestResolution(ctx, ops, p.ID, domain.ResolveFailed, "r", "e")
	if _, err := e.svc.RequestResolution(ctx, ops, p.ID, domain.ResolveSettled, "r2", "e2"); !errors.Is(err, app.ErrResolutionOpen) {
		t.Fatalf("%v", err)
	}
	got, err := e.svc.DecideResolution(ctx, approver, r.ID, false)
	if err != nil || got.Status != domain.ResolutionRejected {
		t.Fatalf("%+v %v", got, err)
	}
	e.wantState(p.ID, domain.Uncertain)
	e.wantMoney(funded-600, 600, 0)
	if _, err := e.svc.DecideResolution(ctx, approver, r.ID, true); !errors.Is(err, domain.ErrResolutionStatus) {
		t.Fatalf("a decided resolution cannot be decided again: %v", err)
	}
	if _, err := e.svc.RequestResolution(ctx, ops, p.ID, domain.ResolveSettled, "second look", "e3"); err != nil {
		t.Fatalf("a new request after a rejection: %v", err)
	}
}

func TestAnApprovedResolutionIsFinishedByTheSweeperAfterACrash(t *testing.T) {
	e := newEnv(t)
	p := e.uncertain(700)
	r, _ := e.svc.RequestResolution(ctx, e.staff(app.RolePayoutOps), p.ID, domain.ResolveSettled, "r", "e")
	e.led.failOnce["settle"] = errBoom // the journal fails after the state change
	got, err := e.svc.DecideResolution(ctx, e.staff(app.RolePayoutApprover), r.ID, true)
	if !errors.Is(err, errBoom) || got.Status != domain.ResolutionApproved {
		t.Fatalf("%+v %v", got, err)
	}
	e.wantState(p.ID, domain.Settled)
	if res := e.svc.Sweep(ctx); res.ResolutionsApplied != 1 {
		t.Fatalf("%+v", res)
	}
	e.wantMoney(funded-700, 0, 700)
	if cur, _ := e.res.Get(ctx, r.ID); cur.Status != domain.ResolutionApplied {
		t.Fatalf("%s", cur.Status)
	}
	if res := e.svc.Sweep(ctx); res.ResolutionsApplied != 0 || res.Errors != 0 {
		t.Fatalf("nothing is left to do: %+v", res)
	}
}

// Staff said "not paid" but the provider settled it meanwhile: never force either.
func TestAResolutionThatContradictsTheProviderIsReportedNotForced(t *testing.T) {
	e := newEnv(t)
	p := e.uncertain(800)
	r, _ := e.svc.RequestResolution(ctx, e.staff(app.RolePayoutOps), p.ID, domain.ResolveFailed, "r", "e")
	if err := e.svc.ApplyProviderEvent(ctx, app.ProviderEvent{Provider: "fake", ClaimKey: p.ClaimKey, Settled: true, Reference: "x"}); err != nil {
		t.Fatal(err)
	}
	_, err := e.svc.DecideResolution(ctx, e.staff(app.RolePayoutApprover), r.ID, true)
	if !errors.Is(err, app.ErrNotResolvable) {
		t.Fatalf("%v", err)
	}
	e.wantState(p.ID, domain.Settled)
	e.wantMoney(funded-800, 0, 800)
	if cur, _ := e.res.Get(ctx, r.ID); cur.Status != domain.ResolutionVoid {
		t.Fatalf("a resolution that no longer applies is closed, not left to retry: %s", cur.Status)
	}
	if res := e.svc.Sweep(ctx); res.Errors != 0 {
		t.Fatalf("%+v", res)
	}
}

// Staff said "failed" while the payout was uncertain, but the provider then accepted it.
// Approving must not refund a payout the provider is paying.
func TestApprovalAfterTheProviderAcceptedNeverRefunds(t *testing.T) {
	e := newEnv(t)
	e.prov.SetMode(fake.TimeoutProcessed) // the provider took it; only the reply was lost
	p := e.reserved(900)
	_ = e.svc.SubmitPayout(ctx, p.ID)
	e.wantState(p.ID, domain.Uncertain)
	r, _ := e.svc.RequestResolution(ctx, e.staff(app.RolePayoutOps), p.ID, domain.ResolveFailed, "r", "e")
	if _, err := e.svc.Reconcile(ctx, p.ID); err != nil { // the lookup finds it pending: accepted
		t.Fatal(err)
	}
	e.wantState(p.ID, domain.Submitted)
	_, err := e.svc.DecideResolution(ctx, e.staff(app.RolePayoutApprover), r.ID, true)
	if !errors.Is(err, app.ErrNotResolvable) {
		t.Fatalf("%v", err)
	}
	e.wantState(p.ID, domain.Submitted)
	e.wantMoney(funded-900, 900, 0)
	if cur, _ := e.res.Get(ctx, r.ID); cur.Status != domain.ResolutionVoid {
		t.Fatalf("%s", cur.Status)
	}
	// The payout is free for a fresh request once it is uncertain again or needs one.
	if res := e.svc.Sweep(ctx); res.Errors != 0 {
		t.Fatalf("%+v", res)
	}
}

func TestStaffFlowIsOffWithoutARepository(t *testing.T) {
	e := newEnv(t)
	svc := app.NewService(app.Deps{Repo: e.repo, Ledger: e.led, Providers: fake.Registry{"fake": e.prov}, Quotes: e.qs,
		Beneficiary: e.bens, Eligibility: e.elig, Clock: e.clk, IDs: e.ids})
	if _, err := svc.RequestResolution(ctx, e.staff(app.RolePayoutOps), e.ids.New(), domain.ResolveSettled, "r", "e"); !errors.Is(err, app.ErrStaffFlowDisabled) {
		t.Fatalf("%v", err)
	}
	if _, err := svc.DecideResolution(ctx, e.staff(app.RolePayoutApprover), e.ids.New(), true); !errors.Is(err, app.ErrStaffFlowDisabled) {
		t.Fatalf("%v", err)
	}
}

// The whole suspense story: a frozen wallet cannot take its money back, so the money
// is parked, counted, and returned by staff once the wallet works again.
func TestFundsParkInSuspenseWhenTheWalletIsFrozenAndStaffReleaseThem(t *testing.T) {
	e := newEnv(t)
	e.prov.SetMode(fake.Reject)
	p := e.reserved(1000)
	e.led.freeze(e.party, true) // compliance hold lands after the reservation
	_ = e.svc.SubmitPayout(ctx, p.ID)
	e.wantState(p.ID, domain.Reversed)
	cur, _ := e.repo.Get(ctx, p.ID)
	if cur.ReturnRoute != domain.Parked || !cur.LedgerDone {
		t.Fatalf("%+v", cur)
	}
	e.wantMoney(funded-1000, 0, 0)
	if e.led.suspense != 1000 {
		t.Fatalf("suspense = %d", e.led.suspense)
	}
	if res := e.svc.Sweep(ctx); res.Parked != 1 {
		t.Fatalf("staff must be told: %+v", res)
	}

	ops, approver := e.staff(app.RolePayoutOps), e.staff(app.RolePayoutApprover)
	r, err := e.svc.RequestResolution(ctx, ops, p.ID, domain.ResolveReleaseHeld, "compliance cleared the customer", "case-12")
	if err != nil {
		t.Fatal(err)
	}
	// Approved while the wallet is still frozen: stays approved, not applied, nothing lost.
	got, err := e.svc.DecideResolution(ctx, approver, r.ID, true)
	if !errors.Is(err, app.ErrWalletUnavailable) || got.Status != domain.ResolutionApproved {
		t.Fatalf("%+v %v", got, err)
	}
	e.wantMoney(funded-1000, 0, 0)

	e.led.freeze(e.party, false)
	if res := e.svc.Sweep(ctx); res.ResolutionsApplied != 1 || res.Parked != 0 {
		t.Fatalf("%+v", res)
	}
	e.wantMoney(funded, 0, 0)
	cur, _ = e.repo.Get(ctx, p.ID)
	if cur.ReturnRoute != domain.ReleasedFromHold || e.led.suspense != 0 {
		t.Fatalf("%+v suspense=%d", cur, e.led.suspense)
	}
	e.clk.Advance(time.Hour)
	if v := e.svc.VerifyLedger(ctx, time.Time{}); v.Discrepancies != 0 || v.Errors != 0 || v.Checked != 1 {
		t.Fatalf("%+v", v)
	}
}

func TestACancelledPayoutWithAFrozenWalletAlsoParks(t *testing.T) {
	e := newEnv(t)
	p := e.reserved(500)
	e.led.freeze(e.party, true)
	e.elig.set(app.ErrNotEligible) // a definitive refusal at submission releases the reservation
	_ = e.svc.SubmitPayout(ctx, p.ID)
	cur, _ := e.repo.Get(ctx, p.ID)
	if cur.State != domain.Released || cur.ReturnRoute != domain.Parked || e.led.suspense != 500 {
		t.Fatalf("%+v suspense=%d", cur, e.led.suspense)
	}
}

// Approver and sweeper race on the same approved resolution: one settlement, one journal, status applied.
func TestConcurrentApplyOfOneResolutionSettlesOnce(t *testing.T) {
	e := newEnv(t)
	p := e.uncertain(500)
	r, _ := e.svc.RequestResolution(ctx, e.staff(app.RolePayoutOps), p.ID, domain.ResolveSettled, "r", "e")
	e.led.failOnce["settle"] = errBoom // leave it approved but state-changed, so several callers pile on
	_, _ = e.svc.DecideResolution(ctx, e.staff(app.RolePayoutApprover), r.ID, true)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := e.svc.ApplyResolution(ctx, r.ID); err != nil && !errors.Is(err, app.ErrNotResolvable) {
				t.Errorf("%v", err)
			}
		}()
	}
	wg.Wait()
	cur, _ := e.res.Get(ctx, r.ID)
	if cur.Status != domain.ResolutionApplied {
		t.Fatalf("a resolution that took effect must end applied, not %s", cur.Status)
	}
	e.wantState(p.ID, domain.Settled)
	e.wantMoney(funded-500, 0, 500)
}

// Two approvers deciding the same request: exactly one decision is recorded.
func TestOnlyOneApproverDecidesARequest(t *testing.T) {
	e := newEnv(t)
	p := e.uncertain(450)
	r, _ := e.svc.RequestResolution(ctx, e.staff(app.RolePayoutOps), p.ID, domain.ResolveSettled, "r", "e")
	var wg sync.WaitGroup
	var mu sync.Mutex
	won := 0
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(by app.Actor) {
			defer wg.Done()
			if _, err := e.svc.DecideResolution(ctx, by, r.ID, true); err == nil {
				mu.Lock()
				won++
				mu.Unlock()
			}
		}(e.staff(app.RolePayoutApprover))
	}
	wg.Wait()
	if won != 1 {
		t.Fatalf("%d approvers succeeded", won)
	}
	e.wantMoney(funded-450, 0, 450)
}

// The loser of a race reads the payout just before the winner changes it. Its conditional update is
// refused, but the resolution did take effect: it must finish the journal and end applied, not void.
func TestLoserOfARaceFinishesTheJournalAndEndsApplied(t *testing.T) {
	e := newEnv(t)
	p := e.uncertain(520)
	r, _ := e.svc.RequestResolution(ctx, e.staff(app.RolePayoutOps), p.ID, domain.ResolveSettled, "r", "e")
	before, _ := e.repo.Get(ctx, p.ID) // the stale view: still uncertain
	e.led.failOnce["settle"] = errBoom // the winner changed the state, then died before the journal
	_, _ = e.svc.DecideResolution(ctx, e.staff(app.RolePayoutApprover), r.ID, true)
	e.wantState(p.ID, domain.Settled)
	e.repo.staleGet = &before
	if err := e.svc.ApplyResolution(ctx, r.ID); err != nil {
		t.Fatalf("%v", err)
	}
	if cur, _ := e.res.Get(ctx, r.ID); cur.Status != domain.ResolutionApplied {
		t.Fatalf("%s", cur.Status)
	}
	e.wantMoney(funded-520, 0, 520)
}

// A provider whose ids are stable (StrictRef) must not settle a payout under a different id.
func TestStrictReferenceMismatchIsAConflictButLaxIsNot(t *testing.T) {
	e := newEnv(t)
	p := e.reserved(600)
	_ = e.svc.SubmitPayout(ctx, p.ID)
	e.wantState(p.ID, domain.Submitted)
	err := e.svc.ApplyProviderEvent(ctx, app.ProviderEvent{Provider: "fake", ClaimKey: p.ClaimKey, Settled: true, Reference: "other-id", StrictRef: true})
	if !errors.Is(err, app.ErrConflictingOutcome) {
		t.Fatalf("%v", err)
	}
	e.wantState(p.ID, domain.Submitted)
	// Without the flag (a provider that uses different ids in different places) it settles.
	if err := e.svc.ApplyProviderEvent(ctx, app.ProviderEvent{Provider: "fake", ClaimKey: p.ClaimKey, Settled: true, Reference: "other-id"}); err != nil {
		t.Fatal(err)
	}
	e.wantState(p.ID, domain.Settled)
}

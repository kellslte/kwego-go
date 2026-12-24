package app_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kwegofx/kwegofx/internal/payout/adapters/provider/fake"
	"github.com/kwegofx/kwegofx/internal/payout/app"
	"github.com/kwegofx/kwegofx/internal/payout/domain"
	"github.com/kwegofx/kwegofx/internal/platform/clock"
	"github.com/kwegofx/kwegofx/internal/platform/id"
	"github.com/kwegofx/kwegofx/internal/platform/money"
)

var (
	gbp, _ = money.NewCurrency("GBP", 2)
	ctx    = context.Background()
	t0     = time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
)

type env struct {
	t     *testing.T
	svc   *app.Service
	repo  *memRepo
	led   *memLedger
	prov  *fake.Provider
	clk   *clock.Fixed
	elig  *eligibility
	bens  *beneficiaries
	qs    quotes
	party id.ID
	ben   id.ID
	ids   id.V7
	res   *memResolutions
}

const funded = 10_000 // wallet starts with GBP 100.00

func newEnv(t *testing.T) *env {
	e := &env{t: t, repo: newMemRepo(), led: newMemLedger(), prov: fake.New(), clk: clock.NewFixed(t0),
		res: newMemResolutions(), elig: &eligibility{}, bens: &beneficiaries{m: map[id.ID]app.Beneficiary{}}, qs: quotes{}}
	e.party, e.ben = e.ids.New(), e.ids.New()
	e.led.wallet[e.party] = funded
	e.bens.m[e.ben] = app.Beneficiary{ID: e.ben, Party: e.party, Verified: true,
		Destination: app.Destination{BankCode: "000000", AccountNumber: "12345678", AccountName: "A Person", Country: "GB"}}
	e.svc = app.NewService(app.Deps{
		Repo: e.repo, Ledger: e.led, Providers: fake.Registry{"fake": e.prov}, Quotes: e.qs, Beneficiary: e.bens,
		Eligibility: e.elig, Clock: e.clk, IDs: e.ids, Resolutions: e.res,
		Config: app.Config{SubmitTimeout: 2 * time.Second, StaleSubmitting: 2 * time.Minute},
	})
	return e
}

func (e *env) withConfig(c app.Config) {
	e.svc = app.NewService(app.Deps{
		Repo: e.repo, Ledger: e.led, Providers: fake.Registry{"fake": e.prov}, Quotes: e.qs, Beneficiary: e.bens,
		Eligibility: e.elig, Clock: e.clk, IDs: e.ids, Resolutions: e.res, Config: c,
	})
}

func (e *env) quote(amount int64) id.ID {
	q := app.Quote{ID: e.ids.New(), Party: e.party, Beneficiary: e.ben, Amount: money.New(amount, gbp),
		Provider: "fake", ExpiresAt: t0.Add(10 * time.Minute)}
	q.Fee = money.New(0, gbp)
	e.qs[q.ID] = q
	return q.ID
}

func (e *env) reserved(amount int64) domain.Payout {
	e.t.Helper()
	p, err := e.svc.RequestPayout(ctx, e.party, e.quote(amount))
	if err != nil || p.State != domain.Reserved {
		e.t.Fatalf("request: %v %+v", err, p.State)
	}
	return p
}

func (e *env) money() (wallet, inflight, clearing int64) { return e.led.snapshot(e.party) }

func (e *env) wantMoney(wallet, inflight, clearing int64) {
	e.t.Helper()
	w, i, c := e.money()
	if w != wallet || i != inflight || c != clearing {
		e.t.Fatalf("wallet/in-flight/clearing = %d/%d/%d, want %d/%d/%d", w, i, c, wallet, inflight, clearing)
	}
}

func (e *env) wantState(p id.ID, s domain.State) {
	e.t.Helper()
	if got := e.repo.state(p); got != s {
		e.t.Fatalf("state = %s, want %s", got, s)
	}
}

func TestHappyPathReservesSubmitsAndSettles(t *testing.T) {
	e := newEnv(t)
	p := e.reserved(2500)
	e.wantMoney(funded-2500, 2500, 0)

	if err := e.svc.SubmitPayout(ctx, p.ID); err != nil {
		t.Fatal(err)
	}
	e.wantState(p.ID, domain.Submitted)
	if e.prov.Calls(p.ClaimKey) != 1 {
		t.Fatalf("provider called %d times", e.prov.Calls(p.ClaimKey))
	}

	if err := e.svc.ApplyProviderEvent(ctx, app.ProviderEvent{Provider: "fake", ClaimKey: p.ClaimKey, Settled: true}); err != nil {
		t.Fatal(err)
	}
	e.wantState(p.ID, domain.Settled)
	e.wantMoney(funded-2500, 0, 2500)
	if got, _ := e.repo.Get(ctx, p.ID); !got.LedgerDone {
		t.Error("settle journal not marked done")
	}
}

func TestRequestIsIdempotentPerQuote(t *testing.T) {
	e := newEnv(t)
	q := e.quote(1000)
	first, err := e.svc.RequestPayout(ctx, e.party, q)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		again, err := e.svc.RequestPayout(ctx, e.party, q)
		if err != nil || again.ID != first.ID {
			t.Fatalf("repeat created a different payout: %v %v", err, again.ID)
		}
	}
	e.wantMoney(funded-1000, 1000, 0) // reserved once, not four times
	if n := len(e.repo.rows); n != 1 {
		t.Fatalf("%d payouts for one quote", n)
	}
}

func TestRequestRefusals(t *testing.T) {
	e := newEnv(t)
	other := e.ids.New()

	// expired quote
	q := e.quote(100)
	e.clk.Advance(11 * time.Minute)
	if _, err := e.svc.RequestPayout(ctx, e.party, q); !errors.Is(err, app.ErrQuoteExpired) {
		t.Errorf("expired: %v", err)
	}
	e.clk.Advance(-11 * time.Minute)

	// someone else's quote looks exactly like a missing one
	q2 := e.quote(100)
	if _, err := e.svc.RequestPayout(ctx, other, q2); !errors.Is(err, app.ErrQuoteNotFound) {
		t.Errorf("wrong owner: %v", err)
	}

	// beneficiary that is not the caller's, then one that is unverified
	e.bens.set(func(b *app.Beneficiary) { b.Party = other }, e.ben)
	if _, err := e.svc.RequestPayout(ctx, e.party, e.quote(100)); !errors.Is(err, app.ErrBeneficiaryNotUsable) {
		t.Errorf("foreign beneficiary: %v", err)
	}
	e.bens.set(func(b *app.Beneficiary) { b.Party, b.Verified = e.party, false }, e.ben)
	if _, err := e.svc.RequestPayout(ctx, e.party, e.quote(100)); !errors.Is(err, app.ErrBeneficiaryNotUsable) {
		t.Errorf("unverified beneficiary: %v", err)
	}
	e.bens.set(func(b *app.Beneficiary) { b.Verified = true }, e.ben)

	// policy refusal, and a policy that cannot decide: both fail closed
	e.elig.set(app.ErrNotEligible)
	if _, err := e.svc.RequestPayout(ctx, e.party, e.quote(100)); !errors.Is(err, app.ErrNotEligible) {
		t.Errorf("ineligible: %v", err)
	}
	e.elig.set(errBoom)
	_, err := e.svc.RequestPayout(ctx, e.party, e.quote(100))
	if !errors.Is(err, app.ErrPolicyUnavailable) || errors.Is(err, app.ErrNotEligible) {
		t.Errorf("an undecidable policy fails closed but is retryable, not 'not eligible': %v", err)
	}
	if strings.Contains(err.Error(), "boom") {
		t.Error("the policy's internal error text leaked into the returned error")
	}

	if len(e.repo.rows) != 0 {
		t.Errorf("a refused request left %d payout rows", len(e.repo.rows))
	}
	e.wantMoney(funded, 0, 0)
}

func TestInsufficientFundsEndsRejectedAndNeverCallsProvider(t *testing.T) {
	e := newEnv(t)
	q := e.quote(funded + 1)
	p, err := e.svc.RequestPayout(ctx, e.party, q)
	if !errors.Is(err, app.ErrInsufficientFunds) || p.State != domain.Rejected {
		t.Fatalf("%v %s", err, p.State)
	}
	e.wantMoney(funded, 0, 0)
	// retrying the same quote gives the SAME answer: no new attempt, nothing reserved, still an error
	again, err := e.svc.RequestPayout(ctx, e.party, q)
	if !errors.Is(err, app.ErrInsufficientFunds) || again.ID != p.ID || again.State != domain.Rejected {
		t.Fatalf("retry: %v %+v", err, again.State)
	}
	if e.prov.TotalCalls() != 0 {
		t.Error("provider called for a rejected payout")
	}
}

// Many workers racing to submit one payout: exactly one provider call.
func TestConcurrentSubmitCallsProviderOnce(t *testing.T) {
	e := newEnv(t)
	p := e.reserved(1000)
	e.prov.Hook = func() { time.Sleep(20 * time.Millisecond) } // widen the race window
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := e.svc.SubmitPayout(ctx, p.ID); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if n := e.prov.Calls(p.ClaimKey); n != 1 {
		t.Fatalf("provider called %d times for one payout", n)
	}
	e.wantState(p.ID, domain.Submitted)
	e.wantMoney(funded-1000, 1000, 0)
}

func TestProviderRejectionFailsThenReturnsFundsOnce(t *testing.T) {
	e := newEnv(t)
	e.prov.SetMode(fake.Reject)
	p := e.reserved(3000)
	if err := e.svc.SubmitPayout(ctx, p.ID); err != nil {
		t.Fatal(err)
	}
	e.wantState(p.ID, domain.Reversed)
	e.wantMoney(funded, 0, 0)
	// a second reverse or sweep changes nothing
	_ = e.svc.Reverse(ctx, p.ID)
	e.svc.Sweep(ctx)
	e.wantMoney(funded, 0, 0)
}

// The core rule: when the outcome is unknown the money stays reserved. Nothing
// is refunded on a guess, whether or not the provider really got the payout.
func TestUncertainOutcomeNeverReleasesFunds(t *testing.T) {
	// The provider that has the payout answers "pending" to a lookup, which proves
	// it was accepted (submitted). One that never saw it stays uncertain. Either
	// way the money stays reserved.
	cases := map[string]struct {
		mode fake.Mode
		want domain.State
	}{
		"reply lost after processing": {fake.TimeoutProcessed, domain.Submitted},
		"request lost":                {fake.TimeoutLost, domain.Uncertain},
	}
	for name, c := range cases {
		mode, want := c.mode, c.want
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.prov.SetMode(mode)
			p := e.reserved(4000)
			if err := e.svc.SubmitPayout(ctx, p.ID); err != nil {
				t.Fatal(err)
			}
			e.wantState(p.ID, domain.Uncertain)
			e.wantMoney(funded-4000, 4000, 0)

			// Reconciliation that learns nothing definitive changes nothing, however often it runs.
			for i := 0; i < 3; i++ {
				e.clk.Advance(hour)
				e.svc.Sweep(ctx)
			}
			e.wantState(p.ID, want)
			e.wantMoney(funded-4000, 4000, 0)
			if e.prov.Calls(p.ClaimKey) > 1 {
				t.Error("reconciliation resubmitted the payout")
			}
		})
	}
}

func TestReconciliationResolvesUncertainOnlyOnDefinitiveAnswers(t *testing.T) {
	e := newEnv(t)
	e.prov.SetMode(fake.TimeoutProcessed)
	paid, failed := e.reserved(1000), e.reserved(2000)
	for _, p := range []domain.Payout{paid, failed} {
		if err := e.svc.SubmitPayout(ctx, p.ID); err != nil {
			t.Fatal(err)
		}
	}
	e.prov.Settle(paid.ClaimKey)
	e.prov.Fail(failed.ClaimKey, "bank_rejected")
	e.svc.Sweep(ctx)
	e.wantState(paid.ID, domain.Settled)
	e.wantState(failed.ID, domain.Reversed)
	e.wantMoney(funded-1000, 0, 1000) // the failed one's 2000 came back
}

func TestLateOrDuplicateProviderEventsCannotResurrectOrDoubleApply(t *testing.T) {
	e := newEnv(t)
	e.prov.SetMode(fake.Reject)
	failed := e.reserved(1000)
	_ = e.svc.SubmitPayout(ctx, failed.ID)
	e.wantState(failed.ID, domain.Reversed)

	// A late "settled" for a payout we already failed and refunded: refused, state untouched.
	err := e.svc.ApplyProviderEvent(ctx, app.ProviderEvent{Provider: "fake", ClaimKey: failed.ClaimKey, Settled: true})
	if !errors.Is(err, app.ErrConflictingOutcome) {
		t.Fatalf("late settle after failure: %v", err)
	}
	e.wantState(failed.ID, domain.Reversed)
	e.wantMoney(funded, 0, 0)

	// Duplicate deliveries of the same outcome are no-ops.
	e.prov.SetMode(fake.Accept)
	ok := e.reserved(500)
	_ = e.svc.SubmitPayout(ctx, ok.ID)
	ev := app.ProviderEvent{Provider: "fake", ClaimKey: ok.ClaimKey, Settled: true}
	for i := 0; i < 3; i++ {
		if err := e.svc.ApplyProviderEvent(ctx, ev); err != nil {
			t.Fatalf("duplicate %d: %v", i, err)
		}
	}
	e.wantMoney(funded-500, 0, 500)
	// And a "failed" after settlement is a conflict, not a refund.
	if err := e.svc.ApplyProviderEvent(ctx, app.ProviderEvent{Provider: "fake", ClaimKey: ok.ClaimKey}); !errors.Is(err, app.ErrConflictingOutcome) {
		t.Fatalf("failure after settlement: %v", err)
	}
	e.wantMoney(funded-500, 0, 500)
	// An unknown claim key is reported, not guessed at.
	if err := e.svc.ApplyProviderEvent(ctx, app.ProviderEvent{Provider: "fake", ClaimKey: "nope", Settled: true}); !errors.Is(err, app.ErrNotFound) {
		t.Fatalf("unknown claim: %v", err)
	}
}

func TestEligibilityLostBeforeSubmissionReleasesButTransientErrorsDoNot(t *testing.T) {
	e := newEnv(t)
	p := e.reserved(1500)

	// Cannot decide (outage): leave it reserved, do not cancel, do not call the provider.
	e.elig.set(errBoom)
	if err := e.svc.SubmitPayout(ctx, p.ID); !errors.Is(err, app.ErrPolicyUnavailable) {
		t.Fatalf("got %v", err)
	}
	e.wantState(p.ID, domain.Reserved)
	e.wantMoney(funded-1500, 1500, 0)

	// Definitive refusal before any claim: cancelled, funds back, provider never called.
	e.elig.set(app.ErrNotEligible)
	if err := e.svc.SubmitPayout(ctx, p.ID); err != nil {
		t.Fatal(err)
	}
	e.wantState(p.ID, domain.Released)
	e.wantMoney(funded, 0, 0)
	if e.prov.TotalCalls() != 0 {
		t.Error("provider was called for a cancelled payout")
	}
}

func TestBeneficiaryRevokedBeforeSubmissionReleases(t *testing.T) {
	e := newEnv(t)
	p := e.reserved(700)
	e.bens.set(func(b *app.Beneficiary) { b.Verified = false }, e.ben)
	if err := e.svc.SubmitPayout(ctx, p.ID); err != nil {
		t.Fatal(err)
	}
	e.wantState(p.ID, domain.Released)
	e.wantMoney(funded, 0, 0)
	// A lookup failure is not a revocation.
	e2 := newEnv(t)
	p2 := e2.reserved(700)
	e2.bens.mu.Lock()
	e2.bens.err = errBoom
	e2.bens.mu.Unlock()
	if err := e2.svc.SubmitPayout(ctx, p2.ID); !errors.Is(err, errBoom) {
		t.Fatalf("got %v", err)
	}
	e2.wantState(p2.ID, domain.Reserved)
}

func TestUnavailableProviderLeavesPayoutReserved(t *testing.T) {
	e := newEnv(t)
	p := e.reserved(900)
	e.svc = app.NewService(app.Deps{Repo: e.repo, Ledger: e.led, Providers: fake.Registry{}, Quotes: e.qs,
		Beneficiary: e.bens, Eligibility: e.elig, Clock: e.clk, IDs: e.ids})
	if err := e.svc.SubmitPayout(ctx, p.ID); !errors.Is(err, app.ErrProviderUnavailable) {
		t.Fatalf("got %v", err)
	}
	e.wantState(p.ID, domain.Reserved)
	e.wantMoney(funded-900, 900, 0)
}

// A crash between the state change and the journal leaves work the sweeper
// finishes, exactly once.
func TestLedgerEffectSurvivesCrashAndIsPostedOnce(t *testing.T) {
	e := newEnv(t)
	p := e.reserved(1200)
	_ = e.svc.SubmitPayout(ctx, p.ID)

	e.led.failOnce["settle"] = errBoom
	if err := e.svc.ApplyProviderEvent(ctx, app.ProviderEvent{Provider: "fake", ClaimKey: p.ClaimKey, Settled: true}); !errors.Is(err, errBoom) {
		t.Fatalf("got %v", err)
	}
	got, _ := e.repo.Get(ctx, p.ID)
	if got.State != domain.Settled || got.LedgerDone {
		t.Fatalf("want settled with a pending journal, got %s done=%v", got.State, got.LedgerDone)
	}
	e.wantMoney(funded-1200, 1200, 0) // journal not yet posted

	if r := e.svc.Sweep(ctx); r.LedgerFinished != 1 {
		t.Fatalf("sweep: %+v", r)
	}
	e.wantMoney(funded-1200, 0, 1200)
	e.svc.Sweep(ctx)
	e.wantMoney(funded-1200, 0, 1200)
	if n := e.led.posted[p.ID.String()+":settle"]; n != 1 {
		t.Fatalf("settle posted %d times", n)
	}
}

// A crash after the provider call but before the outcome is recorded leaves the
// payout in `submitting`; reconciliation recovers it without a second call.
func TestStuckSubmittingIsReconciled(t *testing.T) {
	e := newEnv(t)
	p := e.reserved(800)
	e.repo.failSave = func(n int, after domain.Payout) error {
		if after.State == domain.Submitted {
			return errBoom // the process "died" before recording the provider's answer
		}
		return nil
	}
	if err := e.svc.SubmitPayout(ctx, p.ID); !errors.Is(err, errBoom) {
		t.Fatalf("got %v", err)
	}
	e.repo.failSave = nil
	e.wantState(p.ID, domain.Submitting)

	e.svc.Sweep(ctx) // not stale yet: untouched
	e.wantState(p.ID, domain.Submitting)
	e.clk.Advance(3 * time.Minute)
	e.svc.Sweep(ctx)
	e.wantState(p.ID, domain.Submitted)
	if e.prov.Calls(p.ClaimKey) != 1 {
		t.Fatalf("provider called %d times", e.prov.Calls(p.ClaimKey))
	}
	e.wantMoney(funded-800, 800, 0)
}

// A quote expiring after submission must not matter: only pre-claim checks look at it.
func TestExpiryAfterSubmissionDoesNotAffectSettlement(t *testing.T) {
	e := newEnv(t)
	p := e.reserved(600)
	_ = e.svc.SubmitPayout(ctx, p.ID)
	e.clk.Advance(48 * time.Hour)
	if err := e.svc.ApplyProviderEvent(ctx, app.ProviderEvent{Provider: "fake", ClaimKey: p.ClaimKey, Settled: true}); err != nil {
		t.Fatal(err)
	}
	e.wantState(p.ID, domain.Settled)
}

func TestDestinationNeverPrintsPersonalData(t *testing.T) {
	d := app.Destination{AccountNumber: "12345678", AccountName: "A Person"}
	for _, s := range []string{d.String(), d.GoString()} {
		if s != "[redacted destination]" {
			t.Errorf("leaks: %q", s)
		}
	}
}

// Review finding: a payout must not end `rejected` while its funds are reserved.
// Reserving is an exclusive claim, so concurrent callers all get the same
// definitive answer and exactly one payout row exists.
func TestConcurrentRequestsForAnUnderfundedQuoteAllGetInsufficientFunds(t *testing.T) {
	e := newEnv(t)
	q := e.quote(funded + 500)
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// The holder of the claim gets the refusal; a caller that lost the claim
			// is told the payout is still being reserved. Nobody gets anything else.
			p, err := e.svc.RequestPayout(ctx, e.party, q)
			inProgress := err == nil && p.State == domain.Reserving
			if !errors.Is(err, app.ErrInsufficientFunds) && !inProgress {
				t.Errorf("got %v / %s", err, p.State)
			}
		}()
	}
	wg.Wait()
	if len(e.repo.rows) != 1 {
		t.Fatalf("%d payouts", len(e.repo.rows))
	}
	// Once settled, every later call gets the same definitive answer.
	if p, err := e.svc.RequestPayout(ctx, e.party, q); !errors.Is(err, app.ErrInsufficientFunds) || p.State != domain.Rejected {
		t.Fatalf("final: %v %s", err, p.State)
	}
	e.wantMoney(funded, 0, 0)
}

// A holder that dies mid-reservation is reclaimed after the stale window, and
// the idempotent journal means nothing is reserved twice.
func TestCrashDuringReservationIsReclaimedOnce(t *testing.T) {
	e := newEnv(t)
	q := e.quote(1000)
	e.led.failOnce["reserve"] = errBoom
	p, err := e.svc.RequestPayout(ctx, e.party, q)
	if !errors.Is(err, errBoom) || p.State != domain.Reserving {
		t.Fatalf("%v %s", err, p.State)
	}
	// An immediate retry sees someone else is on it and does not double-act.
	if again, err := e.svc.RequestPayout(ctx, e.party, q); err != nil || again.State != domain.Reserving {
		t.Fatalf("%v %s", err, again.State)
	}
	e.wantMoney(funded, 0, 0)
	e.clk.Advance(2 * time.Minute)
	if r := e.svc.Sweep(ctx); r.Resumed != 1 {
		t.Fatalf("sweep %+v", r)
	}
	e.wantState(p.ID, domain.Reserved)
	e.wantMoney(funded-1000, 1000, 0)
	e.clk.Advance(time.Minute)
	e.svc.Sweep(ctx) // now stale enough to be submitted
	e.wantState(p.ID, domain.Submitted)
	e.svc.Sweep(ctx)
	e.wantMoney(funded-1000, 1000, 0)
}

// Review finding: a reserved payout nobody submitted, and a submitted one whose
// webhook was lost, must both be recovered by the sweeper.
func TestSweepSubmitsStaleReservedAndPollsLostWebhooks(t *testing.T) {
	e := newEnv(t)
	stuck := e.reserved(1000)
	e.clk.Advance(time.Minute)
	if r := e.svc.Sweep(ctx); r.Submitted != 1 {
		t.Fatalf("sweep %+v", r)
	}
	e.wantState(stuck.ID, domain.Submitted)
	if e.prov.Calls(stuck.ClaimKey) != 1 {
		t.Fatal("not submitted exactly once")
	}

	e.prov.Settle(stuck.ClaimKey) // the provider paid; our webhook never arrived
	e.clk.Advance(11 * time.Minute)
	if r := e.svc.Sweep(ctx); r.Reconciled != 1 {
		t.Fatalf("sweep %+v", r)
	}
	e.wantState(stuck.ID, domain.Settled)
	e.wantMoney(funded-1000, 0, 1000)
}

// Review finding: payouts that cannot make progress must not hide the ones behind them.
func TestSweepIsNotStarvedByStuckPayouts(t *testing.T) {
	e := newEnv(t)
	e.withConfig(app.Config{SweepPageSize: 2, SubmitTimeout: 2 * time.Second})
	e.prov.SetMode(fake.TimeoutLost) // five payouts the provider will keep answering "unknown" about
	for i := 0; i < 5; i++ {
		p := e.reserved(100)
		if err := e.svc.SubmitPayout(ctx, p.ID); err != nil {
			t.Fatal(err)
		}
		e.clk.Advance(time.Second)
	}
	e.prov.SetMode(fake.TimeoutProcessed)
	paid := e.reserved(100)
	_ = e.svc.SubmitPayout(ctx, paid.ID)
	e.prov.Settle(paid.ClaimKey)

	r := e.svc.Sweep(ctx)
	e.wantState(paid.ID, domain.Settled)
	if r.Reconciled != 1 {
		t.Fatalf("only the resolved payout counts as reconciled, got %+v", r)
	}
}

// Review finding: a stale threshold shorter than the provider timeout must be
// clamped, or the sweeper would reconcile a call that is still in flight.
func TestStaleThresholdIsClampedAboveCallTimeouts(t *testing.T) {
	e := newEnv(t)
	e.withConfig(app.Config{SubmitTimeout: 30 * time.Second, StaleSubmitting: 10 * time.Second})
	p := e.reserved(800)
	e.repo.failSave = func(_ int, after domain.Payout) error {
		if after.State == domain.Submitted {
			return errBoom
		}
		return nil
	}
	_ = e.svc.SubmitPayout(ctx, p.ID)
	e.repo.failSave = nil
	e.wantState(p.ID, domain.Submitting)
	e.clk.Advance(15 * time.Second) // beyond the configured 10s, inside the 30s call timeout
	e.svc.Sweep(ctx)
	e.wantState(p.ID, domain.Submitting)
}

// Review finding: a reservation holder that went quiet, was reclaimed, and then
// wakes up must not reject the payout over the reclaimer, or the funds the
// reclaimer reserved would be stranded in a terminal `rejected` payout.
func TestStaleReservationHolderCannotRejectOverAReclaimer(t *testing.T) {
	e := newEnv(t)
	e.led.wallet[e.party] = 50 // too little: the first holder will be told "insufficient"
	q := e.quote(1000)
	// The reclaimer posts the reservation journal but dies before recording
	// `reserved`: the payout is still `reserving`, with the funds already in flight.
	reclaimerDied := false
	e.repo.failSave = func(_ int, after domain.Payout) error {
		if after.State == domain.Reserved && !reclaimerDied {
			reclaimerDied = true
			return errBoom
		}
		return nil
	}
	e.led.afterDecision = func() { // inside the first holder's ledger call, after it decided "insufficient"
		e.clk.Advance(2 * time.Minute) // the holder looks dead
		e.led.mu.Lock()
		e.led.wallet[e.party] = funded // and the wallet is topped up
		e.led.mu.Unlock()
		e.svc.Sweep(ctx) // a reclaimer takes over, reserves, and dies before the state write
	}
	p, err := e.svc.RequestPayout(ctx, e.party, q)
	if err != nil {
		t.Fatalf("the woken holder must stand down quietly: %v", err)
	}
	if p.State == domain.Rejected || e.repo.state(p.ID) == domain.Rejected {
		t.Fatal("rejected a payout whose funds are reserved: they would be stranded")
	}
	e.wantState(p.ID, domain.Reserving)
	e.wantMoney(funded-1000, 1000, 0)

	// The next sweep completes it, with no second reservation.
	e.repo.failSave = nil
	e.clk.Advance(2 * time.Minute)
	e.svc.Sweep(ctx)
	e.wantState(p.ID, domain.Reserved)
	e.wantMoney(funded-1000, 1000, 0)
}

// Review finding: a redelivered event, or a second Reverse, must finish a journal
// that a crash left owed, not report "done" and leave funds in flight.
func TestRetriesHealJournalsOwedAfterACrash(t *testing.T) {
	e := newEnv(t)
	p := e.reserved(1200)
	_ = e.svc.SubmitPayout(ctx, p.ID)
	e.led.failOnce["settle"] = errBoom
	ev := app.ProviderEvent{Provider: "fake", ClaimKey: p.ClaimKey, Settled: true}
	if err := e.svc.ApplyProviderEvent(ctx, ev); !errors.Is(err, errBoom) {
		t.Fatalf("got %v", err)
	}
	e.wantMoney(funded-1200, 1200, 0)
	if err := e.svc.ApplyProviderEvent(ctx, ev); err != nil { // the provider redelivers; no sweeper involved
		t.Fatal(err)
	}
	e.wantMoney(funded-1200, 0, 1200)

	// Same for a failure whose reversal journal crashed.
	e.prov.SetMode(fake.Reject)
	f := e.reserved(300)
	e.led.failOnce["release"] = errBoom
	if err := e.svc.SubmitPayout(ctx, f.ID); !errors.Is(err, errBoom) {
		t.Fatalf("got %v", err)
	}
	e.wantState(f.ID, domain.Reversed)
	e.wantMoney(funded-1200-300, 300, 1200) // reversal journal still owed
	if err := e.svc.Reverse(ctx, f.ID); err != nil {
		t.Fatal(err)
	}
	e.wantMoney(funded-1200, 0, 1200)
}

func TestUnavailableWalletRejectsDefinitivelyAndIdentically(t *testing.T) {
	e := newEnv(t)
	q := e.quote(100)
	e.led.failOnce["reserve"] = app.ErrWalletUnavailable
	p, err := e.svc.RequestPayout(ctx, e.party, q)
	if !errors.Is(err, app.ErrWalletUnavailable) || p.State != domain.Rejected {
		t.Fatalf("%v %s", err, p.State)
	}
	if _, err := e.svc.RequestPayout(ctx, e.party, q); !errors.Is(err, app.ErrWalletUnavailable) {
		t.Fatalf("a retry must give the same answer: %v", err)
	}
	e.wantMoney(funded, 0, 0)
}

func TestDeletedBeneficiaryReleases(t *testing.T) {
	e := newEnv(t)
	p := e.reserved(700)
	e.bens.mu.Lock()
	delete(e.bens.m, e.ben)
	e.bens.mu.Unlock()
	if err := e.svc.SubmitPayout(ctx, p.ID); err != nil {
		t.Fatal(err)
	}
	e.wantState(p.ID, domain.Released)
	e.wantMoney(funded, 0, 0)
}

func TestSweepPageSizeIsClampedToWhatARepositoryHonours(t *testing.T) {
	e := newEnv(t)
	e.withConfig(app.Config{SweepPageSize: 5000})
	e.reserved(100)
	e.svc.Sweep(ctx)
	if e.repo.lastLimit > app.MaxPageSize || e.repo.lastLimit == 0 {
		t.Fatalf("List asked for %d rows; a repository caps at %d", e.repo.lastLimit, app.MaxPageSize)
	}
}

// Review finding: a request that crashed after Insert and is resumed after the
// quote expired must not reserve at a price the customer was never offered.
func TestResumedRequestAfterQuoteExpiryIsRejectedNotReserved(t *testing.T) {
	e := newEnv(t)
	q := e.quote(1000)
	e.repo.failSave = func(_ int, after domain.Payout) error {
		if after.State == domain.Reserving {
			return errBoom // the caller dies right after Insert
		}
		return nil
	}
	if _, err := e.svc.RequestPayout(ctx, e.party, q); !errors.Is(err, errBoom) {
		t.Fatalf("got %v", err)
	}
	e.repo.failSave = nil
	e.clk.Advance(11 * time.Minute) // past the quote's 10 minutes
	r := e.svc.Sweep(ctx)
	if r.Resumed != 1 || r.Errors != 0 {
		t.Fatalf("a definitive rejection is a normal sweep outcome: %+v", r)
	}
	e.wantMoney(funded, 0, 0)
	if _, err := e.svc.RequestPayout(ctx, e.party, q); !errors.Is(err, app.ErrQuoteExpired) {
		t.Fatalf("same answer on retry: %v", err)
	}
}

func TestSweepCountsWalletRejectionAsOutcomeNotError(t *testing.T) {
	e := newEnv(t)
	q := e.quote(100)
	e.repo.failSave = func(_ int, after domain.Payout) error {
		if after.State == domain.Reserving {
			return errBoom
		}
		return nil
	}
	_, _ = e.svc.RequestPayout(ctx, e.party, q)
	e.repo.failSave = nil
	e.led.failOnce["reserve"] = app.ErrWalletUnavailable
	if r := e.svc.Sweep(ctx); r.Resumed != 1 || r.Errors != 0 {
		t.Fatalf("%+v", r)
	}
}

// Review finding: a payout stuck `uncertain` must raise a flag, not sit silently.
func TestStuckUncertainPayoutsAreCounted(t *testing.T) {
	e := newEnv(t)
	e.prov.SetMode(fake.TimeoutLost)
	p := e.reserved(500)
	_ = e.svc.SubmitPayout(ctx, p.ID)
	if r := e.svc.Sweep(ctx); r.StuckUncertain != 0 {
		t.Fatalf("too early to alert: %+v", r)
	}
	e.clk.Advance(2 * time.Hour)
	if r := e.svc.Sweep(ctx); r.StuckUncertain != 1 || r.Reconciled != 0 {
		t.Fatalf("%+v", r)
	}
	e.wantState(p.ID, domain.Uncertain) // flagged, never guessed at
	e.wantMoney(funded-500, 500, 0)
}

func TestNonPositiveTimeoutsFallBackToDefaults(t *testing.T) {
	e := newEnv(t)
	e.withConfig(app.Config{SubmitTimeout: -1, RecordTimeout: -5, StaleSubmitting: -1})
	p := e.reserved(300)
	if err := e.svc.SubmitPayout(ctx, p.ID); err != nil {
		t.Fatal(err)
	}
	e.wantState(p.ID, domain.Submitted) // a negative timeout must not expire every call at once
	if e.prov.Calls(p.ClaimKey) != 1 {
		t.Fatal("provider not called")
	}
}

// Review finding: the fence covered the state writes but not the journal post.
// A stalled holder that posts the reservation AFTER the reclaimer rejected the
// payout must give the funds back itself, or they are stranded in flight.
func TestStalledHolderPostingAfterRejectionUnwindsItsOwnJournal(t *testing.T) {
	e := newEnv(t)
	e.led.wallet[e.party] = 50 // short: the reclaimer will refuse
	q := e.quote(1000)
	e.led.beforeDecision = func() { // the first holder stalls right before it would post
		e.clk.Advance(2 * time.Minute)
		e.svc.Sweep(ctx) // a reclaimer takes over, is told "insufficient", rejects
		e.led.mu.Lock()
		e.led.wallet[e.party] = funded // the customer tops up; the stalled holder now wakes and posts
		e.led.mu.Unlock()
	}
	p, err := e.svc.RequestPayout(ctx, e.party, q)
	if !errors.Is(err, app.ErrInsufficientFunds) || p.State != domain.Rejected {
		t.Fatalf("%v %s", err, p.State)
	}
	e.wantState(p.ID, domain.Rejected)
	e.wantMoney(funded, 0, 0) // the late journal was given back
}

// The other order: the late post lands after the refusal was decided but before
// it was written. The rejecting side finds the journal and unwinds it.
func TestRejectionFindsAndUnwindsALateReservation(t *testing.T) {
	e := newEnv(t)
	e.led.wallet[e.party] = 50
	q := e.quote(1000)
	e.led.afterDecision = func() { // after "insufficient" was decided, a stale holder's post lands
		e.led.mu.Lock()
		e.led.wallet[e.party] = funded
		e.led.mu.Unlock()
		for _, p := range e.repo.rows {
			_ = e.led.Reserve(ctx, app.LedgerRef{Payout: p.ID, Party: p.Party, Provider: p.Provider, Amount: p.Amount})
		}
	}
	p, err := e.svc.RequestPayout(ctx, e.party, q)
	if !errors.Is(err, app.ErrInsufficientFunds) || p.State != domain.Rejected {
		t.Fatalf("%v %s", err, p.State)
	}
	e.wantMoney(funded, 0, 0)
	if got, _ := e.repo.Get(ctx, p.ID); !got.LedgerDone {
		t.Error("the rejection's journal check is not marked done")
	}
}

// Review finding: expiry must be re-checked on a reclaim when no journal exists,
// but not once a journal does.
func TestReclaimChecksExpiryOnlyWhileNothingIsReserved(t *testing.T) {
	// Holder dies before posting: after expiry the reclaimer rejects.
	e := newEnv(t)
	q := e.quote(1000)
	e.led.failOnce["reserve"] = errBoom
	p, err := e.svc.RequestPayout(ctx, e.party, q)
	if !errors.Is(err, errBoom) || p.State != domain.Reserving {
		t.Fatalf("%v %s", err, p.State)
	}
	e.clk.Advance(11 * time.Minute)
	e.svc.Sweep(ctx)
	e.wantState(p.ID, domain.Rejected)
	e.wantMoney(funded, 0, 0)

	// Holder dies AFTER posting: the reservation is a fact; expiry must not undo it.
	e2 := newEnv(t)
	q2 := e2.quote(1000)
	e2.repo.failSave = func(_ int, after domain.Payout) error {
		if after.State == domain.Reserved {
			return errBoom
		}
		return nil
	}
	_, _ = e2.svc.RequestPayout(ctx, e2.party, q2)
	e2.repo.failSave = nil
	var p2 domain.Payout
	for _, r := range e2.repo.rows {
		p2 = r
	}
	e2.clk.Advance(11 * time.Minute)
	e2.svc.Sweep(ctx)
	e2.wantState(p2.ID, domain.Reserved)
	e2.wantMoney(funded-1000, 1000, 0)
}

func TestCancelledContextDoesNotStartASubmission(t *testing.T) {
	e := newEnv(t)
	p := e.reserved(400)
	c, cancel := context.WithCancel(ctx)
	cancel()
	if err := e.svc.SubmitPayout(c, p.ID); err == nil {
		t.Fatal("a cancelled request must not begin an irreversible step")
	}
	e.wantState(p.ID, domain.Reserved)
	if e.prov.TotalCalls() != 0 {
		t.Fatal("provider called after cancellation")
	}
}

func TestSweepDoesNotCountWorkItDidNotDo(t *testing.T) {
	e := newEnv(t)
	p := e.reserved(1200)
	_ = e.svc.SubmitPayout(ctx, p.ID)
	e.led.failOnce["settle"] = errBoom
	_ = e.svc.ApplyProviderEvent(ctx, app.ProviderEvent{Provider: "fake", ClaimKey: p.ClaimKey, Settled: true})
	if r := e.svc.Sweep(ctx); r.LedgerFinished != 1 || r.Errors != 0 {
		t.Fatalf("%+v", r)
	}
	if r := e.svc.Sweep(ctx); r.LedgerFinished != 0 {
		t.Fatalf("nothing was owed on the second pass: %+v", r)
	}
}

// Review finding: a rejected payout must stay on the sweep until a stale holder
// can no longer post, so a holder that posts and then dies cannot strand funds.
func TestRejectedPayoutStaysWatchedUntilNoStaleHolderCanPost(t *testing.T) {
	e := newEnv(t)
	e.led.wallet[e.party] = 50
	p, err := e.svc.RequestPayout(ctx, e.party, e.quote(1000))
	if !errors.Is(err, app.ErrInsufficientFunds) {
		t.Fatal(err)
	}
	if got, _ := e.repo.Get(ctx, p.ID); got.LedgerDone {
		t.Fatal("marked done while a stale holder could still post")
	}
	// A stale holder posts late and never comes back to clean up.
	e.led.mu.Lock()
	e.led.wallet[e.party] = funded
	e.led.mu.Unlock()
	if err := e.led.Reserve(ctx, app.LedgerRef{Payout: p.ID, Party: p.Party, Provider: p.Provider, Amount: p.Amount}); err != nil {
		t.Fatal(err)
	}
	e.svc.Sweep(ctx)
	e.wantMoney(funded, 0, 0)

	// Nothing posted: it is released from watch only after the window closes.
	e2 := newEnv(t)
	e2.led.wallet[e2.party] = 50
	p2, _ := e2.svc.RequestPayout(ctx, e2.party, e2.quote(1000))
	e2.clk.Advance(hour)
	e2.svc.Sweep(ctx)
	if got, _ := e2.repo.Get(ctx, p2.ID); !got.LedgerDone {
		t.Fatal("still watched after the stale-holder window closed")
	}
}

// Review finding: a lookup outage must be visible, and must change nothing.
func TestReconcileReportsLookupFailure(t *testing.T) {
	e := newEnv(t)
	p := e.reserved(700)
	e.prov.SetMode(fake.TimeoutLost)
	_ = e.svc.SubmitPayout(ctx, p.ID)
	e.wantState(p.ID, domain.Uncertain)
	e.prov.SetLookupError(errBoom)
	if r := e.svc.Sweep(ctx); r.Errors == 0 {
		t.Fatalf("outage invisible: %+v", r)
	}
	e.wantState(p.ID, domain.Uncertain)
	e.wantMoney(funded-700, 700, 0)
}

// Review finding: readiness must fail closed before any money moves.
func TestUnavailableProviderReservesNothing(t *testing.T) {
	e := newEnv(t)
	id := e.ids.New()
	e.qs[id] = app.Quote{ID: id, Party: e.party, Beneficiary: e.ben, Amount: money.New(500, gbp),
		Provider: "not-configured", ExpiresAt: t0.Add(10 * time.Minute)}
	if _, err := e.svc.RequestPayout(ctx, e.party, id); !errors.Is(err, app.ErrProviderUnavailable) {
		t.Fatalf("err = %v", err)
	}
	e.wantMoney(funded, 0, 0)
}

// A reply that says "accepted" but names nothing is not proof of acceptance.
func TestAcceptanceWithoutReferenceFailsClosed(t *testing.T) {
	e := newEnv(t)
	e.prov.SetMode(fake.AcceptNoReference)
	p := e.reserved(900)
	_ = e.svc.SubmitPayout(ctx, p.ID)
	e.wantState(p.ID, domain.Uncertain)
	e.wantMoney(funded-900, 900, 0)
	// The provider does have it: a lookup supplies the reference and moves it on.
	e.svc.Sweep(ctx)
	e.wantState(p.ID, domain.Submitted)
	if got, _ := e.repo.Get(ctx, p.ID); got.ProviderRef == "" {
		t.Fatal("reference not recorded from the lookup")
	}
}

func TestVanishedQuoteRejectsAnUnpostedReservation(t *testing.T) {
	e := newEnv(t)
	q := e.quote(300)
	e.led.failOnce["reserve"] = errBoom
	p, _ := e.svc.RequestPayout(ctx, e.party, q)
	if p.State != domain.Reserving {
		t.Fatalf("%s", p.State)
	}
	delete(e.qs, q)
	e.clk.Advance(2 * time.Minute)
	e.svc.Sweep(ctx)
	e.wantState(p.ID, domain.Rejected)
	e.wantMoney(funded, 0, 0)
}

// Security review: a verified event from one provider must not move another provider's payout.
func TestEventFromAnotherProviderIsRefused(t *testing.T) {
	e := newEnv(t)
	p := e.reserved(800)
	_ = e.svc.SubmitPayout(ctx, p.ID)
	for _, prov := range []string{"", "other"} {
		err := e.svc.ApplyProviderEvent(ctx, app.ProviderEvent{Provider: prov, ClaimKey: p.ClaimKey, Settled: true, Reference: "x"})
		if !errors.Is(err, app.ErrProviderMismatch) {
			t.Fatalf("provider %q: %v", prov, err)
		}
	}
	e.wantState(p.ID, domain.Submitted)
	e.wantMoney(funded-800, 800, 0)
}

// Security review: a lookup that names nothing is not proof of anything.
func TestNamelessLookupAnswerChangesNothing(t *testing.T) {
	e := newEnv(t)
	e.prov.SetMode(fake.AcceptNoReference)
	p := e.reserved(900)
	_ = e.svc.SubmitPayout(ctx, p.ID)
	e.wantState(p.ID, domain.Uncertain)
	e.prov.BlankReferences(true)
	e.svc.Sweep(ctx)
	e.wantState(p.ID, domain.Uncertain)
	e.prov.Settle(p.ClaimKey)
	e.clk.Advance(hour)
	e.svc.Sweep(ctx)
	e.wantState(p.ID, domain.Uncertain) // "settled" with no reference: still not recorded
	e.wantMoney(funded-900, 900, 0)
}

func TestSynchronousAnswerContradictingAWebhookIsReported(t *testing.T) {
	e := newEnv(t)
	e.prov.SetMode(fake.Reject)
	p := e.reserved(600)
	e.prov.Hook = func() { // a webhook settles the payout while Submit is still in flight
		e.prov.Hook = nil
		if err := e.svc.ApplyProviderEvent(ctx, app.ProviderEvent{Provider: "fake", ClaimKey: p.ClaimKey, Settled: true, Reference: "w"}); err != nil {
			t.Error(err)
		}
	}
	if err := e.svc.SubmitPayout(ctx, p.ID); !errors.Is(err, app.ErrConflictingOutcome) {
		t.Fatalf("err = %v", err)
	}
	e.wantState(p.ID, domain.Settled) // the webhook's answer stands; nothing is refunded
}

func TestSweepAsksAboutAPendingPayoutOncePerBackoff(t *testing.T) {
	e := newEnv(t)
	p := e.reserved(700)
	_ = e.svc.SubmitPayout(ctx, p.ID)
	e.clk.Advance(hour)
	e.svc.Sweep(ctx)
	first := e.prov.Lookups()
	if first != 1 {
		t.Fatalf("lookups = %d", first)
	}
	e.clk.Advance(time.Minute)
	e.svc.Sweep(ctx)
	if e.prov.Lookups() != first {
		t.Fatal("asked again inside the backoff")
	}
	e.clk.Advance(10 * time.Minute)
	e.svc.Sweep(ctx)
	if e.prov.Lookups() != first+1 {
		t.Fatal("never asked again after the backoff")
	}
}

func TestStuckUncertainIsCountedEvenWhileBackedOff(t *testing.T) {
	e := newEnv(t)
	e.prov.SetMode(fake.TimeoutLost)
	p := e.reserved(500)
	_ = e.svc.SubmitPayout(ctx, p.ID)
	e.clk.Advance(2 * hour)
	if r := e.svc.Sweep(ctx); r.StuckUncertain != 1 {
		t.Fatalf("%+v", r)
	}
	e.clk.Advance(time.Minute) // inside the backoff: no lookup, still counted
	if r := e.svc.Sweep(ctx); r.StuckUncertain != 1 {
		t.Fatalf("%+v", r)
	}
}

func (e *env) quoteWithFee(amount, fee int64) id.ID {
	q := e.quote(amount)
	v := e.qs[q]
	v.Fee = money.New(fee, gbp)
	e.qs[q] = v
	return q
}

func TestFeeIsDebitedWithTheAmountAndEarnedOnSettlement(t *testing.T) {
	e := newEnv(t)
	p, err := e.svc.RequestPayout(ctx, e.party, e.quoteWithFee(1000, 50))
	if err != nil || p.State != domain.Reserved {
		t.Fatalf("%v %s", err, p.State)
	}
	e.wantMoney(funded-1050, 1050, 0)
	_ = e.svc.SubmitPayout(ctx, p.ID)
	if err := e.svc.ApplyProviderEvent(ctx, app.ProviderEvent{Provider: "fake", ClaimKey: p.ClaimKey, Settled: true, Reference: "r"}); err != nil {
		t.Fatal(err)
	}
	e.wantMoney(funded-1050, 0, 1000) // the provider's share
	e.led.mu.Lock()
	fees := e.led.fees
	e.led.mu.Unlock()
	if fees != 50 {
		t.Fatalf("fee revenue = %d", fees)
	}
}

func TestFeeCountsTowardSufficientFunds(t *testing.T) {
	e := newEnv(t)
	e.led.wallet[e.party] = 1040 // covers the amount, not amount + fee
	p, err := e.svc.RequestPayout(ctx, e.party, e.quoteWithFee(1000, 50))
	if !errors.Is(err, app.ErrInsufficientFunds) || p.State != domain.Rejected {
		t.Fatalf("%v %s", err, p.State)
	}
	e.wantMoney(1040, 0, 0)
}

func TestAFailedPayoutReturnsAmountAndFee(t *testing.T) {
	e := newEnv(t)
	e.prov.SetMode(fake.Reject)
	p, _ := e.svc.RequestPayout(ctx, e.party, e.quoteWithFee(1000, 50))
	_ = e.svc.SubmitPayout(ctx, p.ID)
	e.wantState(p.ID, domain.Reversed)
	e.wantMoney(funded, 0, 0)
	if e.led.fees != 0 {
		t.Fatal("a failed payout earned a fee")
	}
}

func TestVerifyLedgerFindsDriftAndOnlyDrift(t *testing.T) {
	e := newEnv(t)
	ok := e.reserved(300)
	_ = e.svc.SubmitPayout(ctx, ok.ID)
	_ = e.svc.ApplyProviderEvent(ctx, app.ProviderEvent{Provider: "fake", ClaimKey: ok.ClaimKey, Settled: true, Reference: "r"})
	e.prov.SetMode(fake.Reject)
	failed := e.reserved(200)
	_ = e.svc.SubmitPayout(ctx, failed.ID)
	e.wantState(failed.ID, domain.Reversed)
	rejected, _ := e.svc.RequestPayout(ctx, e.party, e.quote(funded*10))
	_ = rejected
	e.clk.Advance(hour) // past the stale-holder window, so the rejection's journal check is done
	e.svc.Sweep(ctx)

	if r := e.svc.VerifyLedger(ctx, time.Time{}); r.Discrepancies != 0 || r.Errors != 0 || r.Checked != 3 {
		t.Fatalf("clean books reported drift: %+v", r)
	}
	// A settled payout whose settle journal has the wrong legs.
	e.led.mu.Lock()
	e.led.corrupt[ok.ID.String()+":settle"] = true
	e.led.mu.Unlock()
	if r := e.svc.VerifyLedger(ctx, time.Time{}); r.Discrepancies != 1 {
		t.Fatalf("wrong legs not found: %+v", r)
	}
	// A payout row that says "settled" while the ledger holds a release instead.
	e.led.mu.Lock()
	e.led.corrupt = map[string]bool{}
	delete(e.led.posted, ok.ID.String()+":settle")
	e.led.mu.Unlock()
	if r := e.svc.VerifyLedger(ctx, time.Time{}); r.Discrepancies != 1 {
		t.Fatalf("missing journal not found: %+v", r)
	}
	// The window works: nothing changed since the future.
	if r := e.svc.VerifyLedger(ctx, t0.Add(48*time.Hour)); r.Checked != 0 {
		t.Fatalf("%+v", r)
	}
}

func TestDetachedStepBoundCoversClaimCallAndRecord(t *testing.T) {
	if got := app.NewService(app.Deps{}).DetachedStepBound(); got != 60*time.Second {
		t.Fatalf("defaults: %v", got)
	}
	svc := app.NewService(app.Deps{Config: app.Config{SubmitTimeout: 7 * time.Second, RecordTimeout: 2 * time.Second}})
	if got := svc.DetachedStepBound(); got != 13*time.Second {
		t.Fatalf("custom: %v", got)
	}
}

// Review finding: a shutdown ends a sweep quietly; it does not fail every remaining payout,
// and the tail counts (which would fail on a cancelled context) are skipped, not counted as errors.
func TestCancelledSweepStopsQuietlyAndSubmitsNothing(t *testing.T) {
	e := newEnv(t)
	a, b := e.reserved(1000), e.reserved(500)
	e.clk.Advance(time.Minute)
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := e.repo.List(cctx, app.ListFilter{}); err == nil {
		t.Fatal("the fake repository must refuse a cancelled context, as PostgreSQL does")
	}
	if r := e.svc.Sweep(cctx); r.Errors != 0 || r.Submitted != 0 || !r.Interrupted {
		t.Fatalf("sweep %+v", r)
	}
	e.wantState(a.ID, domain.Reserved)
	e.wantState(b.ID, domain.Reserved)
}

// Review finding: cancellation in the middle of a step stops the pass without counting errors,
// and the result says it was cut short.
func TestSweepCancelledMidStepIsInterruptedNotFailed(t *testing.T) {
	e := newEnv(t)
	first, second := e.reserved(1000), e.reserved(500)
	e.clk.Advance(time.Minute)
	e.withConfig(app.Config{SubmitTimeout: 2 * time.Second, SweepPageSize: 1}) // one payout per page
	cctx, cancel := context.WithCancel(ctx)
	e.repo.onList = func() {
		if e.repo.state(first.ID) == domain.Submitted || e.repo.state(second.ID) == domain.Submitted {
			cancel() // one payout went out; the shutdown lands before the next page
		}
	}
	r := e.svc.Sweep(cctx)
	if r.Errors != 0 || !r.Interrupted || r.Submitted != 1 {
		t.Fatalf("sweep %+v", r)
	}
	if e.repo.state(first.ID) == domain.Submitted && e.repo.state(second.ID) == domain.Submitted {
		t.Fatal("both payouts were submitted after the shutdown")
	}
}

// Review finding: a lookup cut by shutdown does not back the payout off (nothing was asked),
// but one cut by the job's deadline does, so a hanging payout cannot use up every pass.
func TestReconcileBacksOffOnDeadlineButNotOnShutdown(t *testing.T) {
	e := newEnv(t)
	p := e.reserved(1000)
	if err := e.svc.SubmitPayout(ctx, p.ID); err != nil {
		t.Fatal(err)
	}
	checked := func() bool { e.repo.mu.Lock(); defer e.repo.mu.Unlock(); _, ok := e.repo.checked[p.ID]; return ok }

	cancelled, cancel := context.WithCancel(ctx)
	e.prov.LookupHook = cancel // the shutdown lands while the lookup is in flight
	_, _ = e.svc.Reconcile(cancelled, p.ID)
	if checked() {
		t.Fatal("a lookup cut by shutdown backed the payout off")
	}

	e.prov.SetLookupError(errors.New("down")) // so the lookup fails however fast its context learns of the expiry
	expiring := newDeadlineCtx(ctx)
	e.prov.LookupHook = expiring.expire // the job deadline lands mid-lookup, deterministically
	_, _ = e.svc.Reconcile(expiring, p.ID)
	if !checked() {
		t.Fatal("a lookup cut by the job deadline did not back the payout off")
	}
}

// Review finding: a submit that completes after the shutdown is still counted, through the
// detached re-read, and the pass reports itself cut short.
func TestSweepCountsASubmitThatFinishesAfterShutdown(t *testing.T) {
	e := newEnv(t)
	p := e.reserved(1000)
	e.clk.Advance(time.Minute)
	cctx, cancel := context.WithCancel(ctx)
	e.prov.Hook = cancel // the shutdown lands during the provider call
	r := e.svc.Sweep(cctx)
	if r.Submitted != 1 || r.Errors != 0 || !r.Interrupted {
		t.Fatalf("sweep %+v", r)
	}
	e.wantState(p.ID, domain.Submitted)
}

// deadlineCtx is a context whose deadline passes exactly when the test says so.
type deadlineCtx struct {
	context.Context
	done chan struct{}
	once sync.Once
}

func newDeadlineCtx(parent context.Context) *deadlineCtx {
	return &deadlineCtx{Context: parent, done: make(chan struct{})}
}

func (c *deadlineCtx) expire()               { c.once.Do(func() { close(c.done) }) }
func (c *deadlineCtx) Done() <-chan struct{} { return c.done }
func (c *deadlineCtx) Err() error {
	select {
	case <-c.done:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

// Review finding: a contradiction found by a submit that finishes after the shutdown is still
// counted as an error, not filed as "cut short": it needs a person.
func TestSweepCountsAContradictionFoundAfterShutdown(t *testing.T) {
	e := newEnv(t)
	e.prov.SetMode(fake.Reject)
	p := e.reserved(600)
	e.clk.Advance(time.Minute)
	cctx, cancel := context.WithCancel(ctx)
	e.prov.Hook = func() { // shutdown, and a webhook settles it, while Submit is in flight
		e.prov.Hook = nil
		cancel()
		if err := e.svc.ApplyProviderEvent(ctx, app.ProviderEvent{Provider: "fake", ClaimKey: p.ClaimKey, Settled: true, Reference: "w"}); err != nil {
			t.Error(err)
		}
	}
	if r := e.svc.Sweep(cctx); r.Errors != 1 {
		t.Fatalf("sweep %+v", r)
	}
	e.wantState(p.ID, domain.Settled)
}

// Review finding: an error that a shutdown causes but does not itself look like a cancellation
// (here a policy check that answers "unavailable") is not counted as a sweep failure.
func TestSweepDoesNotCountAnEligibilityCheckCutByShutdown(t *testing.T) {
	e := newEnv(t)
	p := e.reserved(1000)
	e.clk.Advance(time.Minute)
	cctx, cancel := context.WithCancel(ctx)
	e.svc = app.NewService(app.Deps{Repo: e.repo, Ledger: e.led, Providers: fake.Registry{"fake": e.prov}, Quotes: e.qs,
		Beneficiary: e.bens, Eligibility: cancellingPolicy(cancel), Clock: e.clk, IDs: e.ids})
	if r := e.svc.Sweep(cctx); r.Errors != 0 || !r.Interrupted {
		t.Fatalf("sweep %+v", r)
	}
	e.wantState(p.ID, domain.Reserved)
}

// cancellingPolicy is a policy check that is cut by a shutdown while it runs.
type cancellingPolicy context.CancelFunc

func (c cancellingPolicy) Check(context.Context, id.ID, string, money.Money) error {
	c()
	return context.Canceled
}

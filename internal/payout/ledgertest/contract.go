// Package ledgertest is the shared contract for the payout Ledger port. The
// in-memory fake and the adapter over the real ledger must both pass it.
package ledgertest

import (
	"context"
	"errors"
	"testing"

	"github.com/kwegofx/kwegofx/internal/payout/app"
	"github.com/kwegofx/kwegofx/internal/payout/domain"
	"github.com/kwegofx/kwegofx/internal/platform/id"
	"github.com/kwegofx/kwegofx/internal/platform/money"
)

var (
	gbp, _ = money.NewCurrency("GBP", 2)
	ids    = id.V7{}
)

// Harness gives the suite what it needs besides the port itself.
type Harness struct {
	Ledger app.Ledger
	// Fund makes sure the party has a GBP wallet holding exactly minor.
	Fund func(party id.ID, minor int64)
	// Balances reports the party's wallet and the shared in-flight and clearing accounts.
	Balances func(party id.ID) (wallet, inflight, clearing int64)
	// Fees reports the platform fee revenue account.
	Fees func() int64
	// Suspense reports the account that holds returns the wallet could not take.
	Suspense func() int64
	// Freeze makes the party's wallet refuse (true) or accept (false) postings.
	Freeze func(party id.ID, frozen bool)
}

func Run(t *testing.T, newHarness func(t *testing.T) Harness) {
	ctx := context.Background()
	ref := func(party id.ID, amount int64) app.LedgerRef {
		return app.LedgerRef{Payout: ids.New(), Party: party, Provider: "fake", Amount: money.New(amount, gbp)}
	}
	want := func(t *testing.T, h Harness, party id.ID, w, f, c int64) {
		t.Helper()
		gw, gf, gc := h.Balances(party)
		if gw != w || gf != f || gc != c {
			t.Fatalf("wallet/in-flight/clearing = %d/%d/%d, want %d/%d/%d", gw, gf, gc, w, f, c)
		}
	}

	t.Run("reserve moves wallet to in-flight, once", func(t *testing.T) {
		h, party := newHarness(t), ids.New()
		h.Fund(party, 1000)
		r := ref(party, 400)
		for i := 0; i < 3; i++ { // replays after a crash must not move money again
			if err := h.Ledger.Reserve(ctx, r); err != nil {
				t.Fatal(err)
			}
		}
		want(t, h, party, 600, 400, 0)
	})

	t.Run("reserved reports whether the reservation was ever posted", func(t *testing.T) {
		h, party := newHarness(t), ids.New()
		h.Fund(party, 1000)
		r := ref(party, 100)
		if ok, err := h.Ledger.Reserved(ctx, r); err != nil || ok {
			t.Fatalf("before reserving: %v %v", ok, err)
		}
		if err := h.Ledger.Reserve(ctx, r); err != nil {
			t.Fatal(err)
		}
		if ok, err := h.Ledger.Reserved(ctx, r); err != nil || !ok {
			t.Fatalf("after reserving: %v %v", ok, err)
		}
		// a refused reservation leaves nothing behind
		big := ref(party, 999_999)
		_ = h.Ledger.Reserve(ctx, big)
		if ok, _ := h.Ledger.Reserved(ctx, big); ok {
			t.Fatal("a refused reservation must not count as posted")
		}
	})

	t.Run("reserving the whole balance is allowed, one unit more is refused", func(t *testing.T) {
		h, party := newHarness(t), ids.New()
		h.Fund(party, 500)
		if err := h.Ledger.Reserve(ctx, ref(party, 501)); !errors.Is(err, app.ErrInsufficientFunds) {
			t.Fatalf("got %v", err)
		}
		want(t, h, party, 500, 0, 0)
		if err := h.Ledger.Reserve(ctx, ref(party, 500)); err != nil {
			t.Fatal(err)
		}
		want(t, h, party, 0, 500, 0)
	})

	t.Run("settle moves in-flight to clearing, once", func(t *testing.T) {
		h, party := newHarness(t), ids.New()
		h.Fund(party, 1000)
		r := ref(party, 300)
		if err := h.Ledger.Reserve(ctx, r); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 3; i++ {
			if err := h.Ledger.Settle(ctx, r); err != nil {
				t.Fatal(err)
			}
		}
		want(t, h, party, 700, 0, 300)
	})

	t.Run("release returns in-flight to the wallet, once", func(t *testing.T) {
		h, party := newHarness(t), ids.New()
		h.Fund(party, 1000)
		r := ref(party, 300)
		if err := h.Ledger.Reserve(ctx, r); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 3; i++ {
			if _, err := h.Ledger.Release(ctx, r); err != nil {
				t.Fatal(err)
			}
		}
		want(t, h, party, 1000, 0, 0)
	})

	t.Run("payouts do not interfere with each other", func(t *testing.T) {
		h, party := newHarness(t), ids.New()
		h.Fund(party, 1000)
		a, b := ref(party, 200), ref(party, 300)
		_ = h.Ledger.Reserve(ctx, a)
		_ = h.Ledger.Reserve(ctx, b)
		_, _ = h.Ledger.Release(ctx, a)
		want(t, h, party, 700, 300, 0)
	})

	refFee := func(party id.ID, amount, fee int64) app.LedgerRef {
		r := ref(party, amount)
		r.Fee = money.New(fee, gbp)
		return r
	}

	t.Run("the wallet is debited amount plus fee, and settlement splits them", func(t *testing.T) {
		h, party := newHarness(t), ids.New()
		h.Fund(party, 1000)
		r := refFee(party, 300, 20)
		if err := h.Ledger.Reserve(ctx, r); err != nil {
			t.Fatal(err)
		}
		want(t, h, party, 680, 320, 0)
		for i := 0; i < 2; i++ {
			if err := h.Ledger.Settle(ctx, r); err != nil {
				t.Fatal(err)
			}
		}
		want(t, h, party, 680, 0, 300) // the provider's share
		if got := h.Fees(); got != 20 {
			t.Fatalf("fee revenue = %d, want 20", got)
		}
	})

	t.Run("a release returns amount and fee", func(t *testing.T) {
		h, party := newHarness(t), ids.New()
		h.Fund(party, 1000)
		r := refFee(party, 300, 20)
		_ = h.Ledger.Reserve(ctx, r)
		if _, err := h.Ledger.Release(ctx, r); err != nil {
			t.Fatal(err)
		}
		want(t, h, party, 1000, 0, 0)
		if h.Fees() != 0 {
			t.Fatal("a released payout earned a fee")
		}
	})

	t.Run("the fee counts toward sufficient funds", func(t *testing.T) {
		h, party := newHarness(t), ids.New()
		h.Fund(party, 310)
		if err := h.Ledger.Reserve(ctx, refFee(party, 300, 20)); !errors.Is(err, app.ErrInsufficientFunds) {
			t.Fatalf("got %v", err)
		}
		want(t, h, party, 310, 0, 0)
	})

	t.Run("verify tells what was posted and whether it is right", func(t *testing.T) {
		h, party := newHarness(t), ids.New()
		h.Fund(party, 1000)
		r := refFee(party, 300, 20)
		if p, err := h.Ledger.Verify(ctx, r, app.StepReserve); err != nil || p.Posted {
			t.Fatalf("before posting: %+v %v", p, err)
		}
		_ = h.Ledger.Reserve(ctx, r)
		_ = h.Ledger.Settle(ctx, r)
		for _, step := range []app.Step{app.StepReserve, app.StepSettle} {
			if p, err := h.Ledger.Verify(ctx, r, step); err != nil || !p.Posted || !p.Consistent {
				t.Fatalf("%s: %+v %v", step, p, err)
			}
		}
		if p, _ := h.Ledger.Verify(ctx, r, app.StepRelease); p.Posted {
			t.Fatal("release was never posted")
		}
		// The same payout asked about with a different fee does not match what was posted.
		wrong := r
		wrong.Fee = money.New(5, gbp)
		for _, step := range []app.Step{app.StepReserve, app.StepSettle} {
			if p, err := h.Ledger.Verify(ctx, wrong, step); err != nil || !p.Posted || p.Consistent {
				t.Fatalf("%s with a wrong fee must be inconsistent: %+v %v", step, p, err)
			}
		}
	})

	t.Run("a wallet that cannot take the money back gets it in suspense, then from staff", func(t *testing.T) {
		h, party := newHarness(t), ids.New()
		h.Fund(party, 1000)
		r := refFee(party, 300, 20)
		if err := h.Ledger.Reserve(ctx, r); err != nil {
			t.Fatal(err)
		}
		h.Freeze(party, true)
		for i := 0; i < 2; i++ { // a retry returns the same route and posts nothing more
			route, err := h.Ledger.Release(ctx, r)
			if err != nil || route != domain.Parked {
				t.Fatalf("route=%q err=%v", route, err)
			}
		}
		want(t, h, party, 680, 0, 0)
		if got := h.Suspense(); got != 320 {
			t.Fatalf("suspense = %d, want 320", got)
		}
		r.Return = domain.Parked
		if p, err := h.Ledger.Verify(ctx, r, app.StepRelease); err != nil || !p.Posted || !p.Consistent {
			t.Fatalf("verify release: %+v %v", p, err)
		}
		if err := h.Ledger.ReleaseSuspense(ctx, r); !errors.Is(err, app.ErrWalletUnavailable) {
			t.Fatalf("a frozen wallet must still refuse: %v", err)
		}
		h.Freeze(party, false)
		// The wallet works again, but the first Release already decided the route.
		if route, err := h.Ledger.Release(ctx, r); err != nil || route != domain.Parked {
			t.Fatalf("route changed on retry: %q %v", route, err)
		}
		for i := 0; i < 2; i++ {
			if err := h.Ledger.ReleaseSuspense(ctx, r); err != nil {
				t.Fatal(err)
			}
		}
		want(t, h, party, 1000, 0, 0)
		if h.Suspense() != 0 || h.Fees() != 0 {
			t.Fatal("suspense not emptied, or a fee was taken")
		}
		if p, err := h.Ledger.Verify(ctx, r, app.StepSuspenseRelease); err != nil || !p.Posted || !p.Consistent {
			t.Fatalf("verify suspense release: %+v %v", p, err)
		}
	})
}

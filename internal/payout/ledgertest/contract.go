// Package ledgertest is the shared contract for the payout Ledger port. The
// in-memory fake and the adapter over the real ledger must both pass it.
package ledgertest

import (
	"context"
	"errors"
	"testing"

	"github.com/kwegofx/kwegogo/internal/payout/app"
	"github.com/kwegofx/kwegogo/internal/platform/id"
	"github.com/kwegofx/kwegogo/internal/platform/money"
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
			if err := h.Ledger.Release(ctx, r); err != nil {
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
		_ = h.Ledger.Release(ctx, a)
		want(t, h, party, 700, 300, 0)
	})
}

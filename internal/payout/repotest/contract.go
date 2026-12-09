// Package repotest is the shared contract for the payout Repository port. The
// in-memory fake used in unit tests and the PostgreSQL adapter must both pass
// it, so the fake cannot drift from the real thing.
package repotest

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/kwegofx/kwegofx/internal/payout/app"
	"github.com/kwegofx/kwegofx/internal/payout/domain"
	"github.com/kwegofx/kwegofx/internal/platform/id"
	"github.com/kwegofx/kwegofx/internal/platform/money"
)

var (
	gbp, _ = money.NewCurrency("GBP", 2)
	ids    = id.V7{}
	base   = time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
)

func newPayout(t *testing.T, at time.Time) domain.Payout {
	t.Helper()
	p, err := domain.New(ids.New(), ids.New(), ids.New(), ids.New(), money.New(1234, gbp), money.New(56, gbp), "fake", at)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func insert(t *testing.T, r app.Repository, p domain.Payout) domain.Payout {
	t.Helper()
	got, inserted, err := r.Insert(context.Background(), p)
	if err != nil || !inserted {
		t.Fatalf("insert: %v inserted=%v", err, inserted)
	}
	return got
}

// Run executes the contract against a fresh, empty repository per subtest.
func Run(t *testing.T, newRepo func(t *testing.T) app.Repository) {
	ctx := context.Background()

	t.Run("insert is one payout per quote", func(t *testing.T) {
		r := newRepo(t)
		first := insert(t, r, newPayout(t, base))
		dup := newPayout(t, base)
		dup.Quote = first.Quote
		got, inserted, err := r.Insert(ctx, dup)
		if err != nil || inserted || got.ID != first.ID {
			t.Fatalf("a second payout for one quote must return the first: %v %v %v", err, inserted, got.ID)
		}
	})

	t.Run("lookups round trip and misses are ErrNotFound", func(t *testing.T) {
		r := newRepo(t)
		p := insert(t, r, newPayout(t, base))
		for name, get := range map[string]func() (domain.Payout, error){
			"id":    func() (domain.Payout, error) { return r.Get(ctx, p.ID) },
			"quote": func() (domain.Payout, error) { return r.GetByQuote(ctx, p.Quote) },
			"claim": func() (domain.Payout, error) { return r.GetByClaimKey(ctx, p.ClaimKey) },
		} {
			got, err := get()
			if err != nil || got.ID != p.ID || got.Party != p.Party || got.Beneficiary != p.Beneficiary ||
				got.Amount != p.Amount || got.Provider != "fake" || got.State != domain.Requested || !got.LedgerDone {
				t.Fatalf("%s: %v %+v", name, err, got)
			}
		}
		if _, err := r.Get(ctx, ids.New()); !errors.Is(err, app.ErrNotFound) {
			t.Errorf("miss: %v", err)
		}
		if _, err := r.GetByClaimKey(ctx, "nope"); !errors.Is(err, app.ErrNotFound) {
			t.Errorf("claim miss: %v", err)
		}
	})

	t.Run("fee and return route persist, and the parked filter finds parked funds", func(t *testing.T) {
		r := newRepo(t)
		p := insert(t, r, newPayout(t, base))
		other := insert(t, r, newPayout(t, base.Add(time.Second)))
		if got, _ := r.Get(ctx, p.ID); got.Fee.Minor() != 56 || got.Amount.Minor() != 1234 {
			t.Fatalf("fee/amount lost: %+v", got)
		}
		at := base.Add(time.Minute)
		for _, f := range []func(domain.Payout) (domain.Payout, error){
			func(c domain.Payout) (domain.Payout, error) { return c.BeginReserve(at) },
			func(c domain.Payout) (domain.Payout, error) { return c.Reserve(at) },
			func(c domain.Payout) (domain.Payout, error) { return c.Release(at) },
			func(c domain.Payout) (domain.Payout, error) { return c.ParkReturn(at) },
		} {
			cur, _ := r.Get(ctx, p.ID)
			next, err := f(cur)
			if err != nil {
				t.Fatal(err)
			}
			if err := r.Save(ctx, cur, next); err != nil {
				t.Fatal(err)
			}
		}
		got, _ := r.Get(ctx, p.ID)
		if got.ReturnRoute != domain.Parked || !got.LedgerDone {
			t.Fatalf("%+v", got)
		}
		ps, err := r.List(ctx, app.ListFilter{Parked: true})
		if err != nil || len(ps) != 1 || ps[0].ID != p.ID {
			t.Fatalf("parked filter: %d %v (other %v)", len(ps), err, other.ID)
		}
		next, _ := got.UnparkReturn(at)
		if err := r.Save(ctx, got, next); err != nil {
			t.Fatal(err)
		}
		if ps, _ := r.List(ctx, app.ListFilter{Parked: true}); len(ps) != 0 {
			t.Fatal("released funds still listed as parked")
		}
		if got, _ = r.Get(ctx, p.ID); got.ReturnRoute != domain.ReleasedFromHold {
			t.Fatalf("%+v", got)
		}
	})

	t.Run("save is optimistic and persists every field", func(t *testing.T) {
		r := newRepo(t)
		p := insert(t, r, newPayout(t, base))
		a, _ := p.BeginReserve(base.Add(time.Second))
		if err := r.Save(ctx, p, a); err != nil {
			t.Fatal(err)
		}
		if err := r.Save(ctx, p, a); !errors.Is(err, app.ErrConcurrentUpdate) {
			t.Fatalf("saving from a stale version must lose: %v", err)
		}
		got, _ := r.Get(ctx, p.ID)
		if got.Version != p.Version+1 || got.State != domain.Reserving {
			t.Fatalf("version/state: %+v", got)
		}
		// Walk to settled and check every mutable field survives the round trip.
		step := func(f func(domain.Payout) (domain.Payout, error)) {
			t.Helper()
			cur, _ := r.Get(ctx, p.ID)
			next, err := f(cur)
			if err != nil {
				t.Fatal(err)
			}
			if err := r.Save(ctx, cur, next); err != nil {
				t.Fatal(err)
			}
		}
		at := base.Add(time.Minute)
		step(func(c domain.Payout) (domain.Payout, error) { return c.Reserve(at) })
		step(func(c domain.Payout) (domain.Payout, error) { return c.Claim(at) })
		step(func(c domain.Payout) (domain.Payout, error) { return c.Settle("ref-1", at) })
		got, _ = r.Get(ctx, p.ID)
		if got.State != domain.Settled || got.ProviderRef != "ref-1" || got.LedgerDone || got.SubmissionStartedAt == nil ||
			!got.SubmissionStartedAt.Equal(at) {
			t.Fatalf("round trip lost data: %+v", got)
		}
		step(func(c domain.Payout) (domain.Payout, error) { return c.LedgerApplied(at) })
		if got, _ = r.Get(ctx, p.ID); !got.LedgerDone {
			t.Fatal("LedgerDone not persisted")
		}
		if err := r.Save(ctx, domain.Payout{ID: ids.New()}, a); !errors.Is(err, app.ErrConcurrentUpdate) && !errors.Is(err, app.ErrNotFound) {
			t.Fatalf("saving a missing payout: %v", err)
		}
	})

	t.Run("list filters, orders, limits and pages", func(t *testing.T) {
		r := newRepo(t)
		var all []domain.Payout
		for i := 0; i < 7; i++ {
			all = append(all, insert(t, r, newPayout(t, base.Add(time.Duration(i)*time.Second))))
		}
		// Move two payouts on so state and ledger filters have something to find.
		advance := func(i int, f func(domain.Payout) (domain.Payout, error)) {
			cur, _ := r.Get(ctx, all[i].ID)
			next, err := f(cur)
			if err != nil {
				t.Fatal(err)
			}
			if err := r.Save(ctx, cur, next); err != nil {
				t.Fatal(err)
			}
		}
		late := base.Add(time.Hour)
		advance(0, func(c domain.Payout) (domain.Payout, error) { return c.BeginReserve(late) })
		advance(1, func(c domain.Payout) (domain.Payout, error) { return c.BeginReserve(late) })
		advance(1, func(c domain.Payout) (domain.Payout, error) { return c.Reserve(late) })
		advance(1, func(c domain.Payout) (domain.Payout, error) { return c.Release(late) })

		count := func(f app.ListFilter) int {
			t.Helper()
			ps, err := r.List(ctx, f)
			if err != nil {
				t.Fatal(err)
			}
			return len(ps)
		}
		if n := count(app.ListFilter{States: []domain.State{domain.Requested}}); n != 5 {
			t.Errorf("requested: %d", n)
		}
		if n := count(app.ListFilter{States: []domain.State{domain.Reserving, domain.Released}}); n != 2 {
			t.Errorf("reserving+released: %d", n)
		}
		if n := count(app.ListFilter{LedgerPending: true}); n != 1 {
			t.Errorf("ledger pending: %d", n)
		}
		// Rows 0 and 1 moved on to `late`; of the five still requested (at +2s..+6s),
		// only the one at +2s is strictly older than +3s.
		if n := count(app.ListFilter{UpdatedBefore: base.Add(3 * time.Second), States: []domain.State{domain.Requested}}); n != 1 {
			t.Errorf("updated before: %d", n)
		}
		if n := count(app.ListFilter{Limit: 3}); n != 3 {
			t.Errorf("limit: %d", n)
		}
		// Count ignores Limit and agrees with List, so alert gauges see the whole backlog.
		if n, err := r.Count(ctx, app.ListFilter{Limit: 3}); err != nil || n != count(app.ListFilter{}) {
			t.Errorf("count: %d %v", n, err)
		}
		if n, err := r.Count(ctx, app.ListFilter{UpdatedBefore: base.Add(3 * time.Second), States: []domain.State{domain.Requested}}); err != nil || n != 1 {
			t.Errorf("count with filter: %d %v", n, err)
		}

		if n := count(app.ListFilter{UpdatedAfter: base.Add(3 * time.Second), States: []domain.State{domain.Requested}}); n != 3 {
			t.Errorf("updated after: %d", n)
		}

		// Lookup backoff: a checked row leaves the candidate set until the backoff passes.
		all, err := r.List(ctx, app.ListFilter{})
		if err != nil || len(all) == 0 {
			t.Fatal(err)
		}
		cut := base.Add(time.Hour)
		if err := r.MarkChecked(ctx, all[0].ID, cut.Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
		if n := count(app.ListFilter{CheckedBefore: cut}); n != len(all)-1 {
			t.Errorf("checked row still a candidate: %d of %d", n, len(all))
		}
		if n := count(app.ListFilter{CheckedBefore: cut.Add(2 * time.Minute)}); n != len(all) {
			t.Errorf("backoff never expires: %d of %d", n, len(all))
		}

		// Keyset paging visits every row exactly once, in (updated_at, id) order.
		seen := map[id.ID]bool{}
		var prev domain.Payout
		f := app.ListFilter{Limit: 3}
		for pages := 0; pages < 10; pages++ {
			ps, err := r.List(ctx, f)
			if err != nil {
				t.Fatal(err)
			}
			for _, p := range ps {
				if seen[p.ID] {
					t.Fatalf("row %v returned twice", p.ID)
				}
				seen[p.ID] = true
				if prev.ID != (id.ID{}) && (p.UpdatedAt.Before(prev.UpdatedAt) ||
					(p.UpdatedAt.Equal(prev.UpdatedAt) && bytes.Compare(p.ID[:], prev.ID[:]) < 0)) {
					t.Fatal("rows out of order")
				}
				prev = p
			}
			if len(ps) < 3 {
				break
			}
			last := ps[len(ps)-1]
			f.After = &app.Cursor{UpdatedAt: last.UpdatedAt, ID: last.ID}
		}
		if len(seen) != 7 {
			t.Fatalf("paging saw %d of 7 rows", len(seen))
		}
	})
}

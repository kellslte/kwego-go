// Package storetest is the behaviour every funding store must have: PostgreSQL and the
// in-memory fake the use-case tests rely on.
package storetest

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/kwegofx/kwegofx/internal/funding/app"
	"github.com/kwegofx/kwegofx/internal/funding/domain"
	"github.com/kwegofx/kwegofx/internal/platform/id"
	"github.com/kwegofx/kwegofx/internal/platform/money"
)

// Run checks one empty store.
func Run(t *testing.T, s app.Store) {
	t.Helper()
	ctx := context.Background()
	ids := id.V7{}
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	want := func(err, target error) {
		t.Helper()
		if !errors.Is(err, target) {
			t.Fatalf("got %v, want %v", err, target)
		}
	}
	account := func(party id.ID) domain.Account {
		return domain.Account{ID: ids.New(), Party: party, Provider: "p", Status: domain.AccountPending, SubmittedAt: now, CreatedAt: now}
	}

	party := ids.New()
	a := account(party)
	must(s.InsertAccount(ctx, a, now))
	want(s.InsertAccount(ctx, account(party), now), domain.ErrExists)
	_, err := s.LiveAccount(ctx, ids.New(), "p")
	want(err, domain.ErrNotFound)

	due, err := s.DueAccounts(ctx, now, 10)
	must(err)
	if len(due) != 1 || due[0].ID != a.ID {
		t.Fatalf("due: %+v", due)
	}
	if again, err := s.DueAccounts(ctx, now, 10); err != nil || len(again) != 0 {
		t.Fatalf("a claimed row is due again at once: %v %v", again, err)
	}

	active := a
	active.Status, active.SealedIBAN, active.IBANHash = domain.AccountActive, "sealed", make([]byte, 32)
	active.LocalHash = bytes.Repeat([]byte{1}, 32)
	must(s.UpdateAccount(ctx, a, active, nil))
	want(s.UpdateAccount(ctx, a, active, nil), domain.ErrConcurrent)
	if _, err := s.AccountByIBAN(ctx, "p", active.LocalHash); err != nil {
		t.Fatalf("by sort code and account number: %v", err)
	}
	got, err := s.AccountByIBAN(ctx, "p", make([]byte, 32))
	must(err)
	if got.ID != a.ID || got.Party != party || got.Status != domain.AccountActive {
		t.Fatalf("%+v", got)
	}
	if mine, err := s.Accounts(ctx, ids.New()); err != nil || len(mine) != 0 {
		t.Fatalf("another party sees accounts: %v %v", mine, err)
	}

	// Payins: one row per order, and a stale writer loses.
	rec := domain.Payin{ID: ids.New(), Provider: "p", OrderReference: "o-1", State: domain.Received, CreatedAt: now}
	must(s.RecordPayin(ctx, rec, now))
	dup := rec
	dup.ID = ids.New()
	must(s.RecordPayin(ctx, dup, now))
	must(s.WakePayin(ctx, "p", "never-seen", now))
	claimed, err := s.DuePayins(ctx, now, 10)
	must(err)
	if len(claimed) != 1 || claimed[0].ID != rec.ID {
		t.Fatalf("one order, one row: %+v", claimed)
	}
	p := claimed[0]
	must(s.WakePayin(ctx, "p", "o-1", now)) // moves the version
	next := p
	next.Reason = domain.ReasonNotFinal
	want(s.UpdatePayin(ctx, p, next, nil, now), domain.ErrConcurrent)

	must(s.RecordRefund(ctx, "p", "never-seen", "r-0", now))
	claimed, err = s.DuePayins(ctx, now, 10)
	must(err)
	p = claimed[0]
	gbp, _ := domain.Currency("GBP")
	conf := p
	conf.State, conf.Party, conf.AccountID, conf.Amount = domain.Confirmed, party, a.ID, money.New(500, gbp)
	must(s.UpdatePayin(ctx, p, conf, &now, now))
	conf.Version++
	if n, err := s.StuckPayins(ctx, now.Add(time.Second)); err != nil || n != 1 {
		t.Fatalf("stuck: %d %v", n, err)
	}
	done := conf
	done.State = domain.Credited
	must(s.UpdatePayin(ctx, conf, done, nil, now))
	list, err := s.CreditedSince(ctx, now.Add(-time.Hour))
	must(err)
	if len(list) != 1 || list[0].Amount.Minor() != 500 || list[0].Party != party {
		t.Fatalf("credited: %+v", list)
	}
	must(s.RecordRefund(ctx, "p", "o-1", "r-1", now))
	must(s.RecordRefund(ctx, "p", "o-1", "r-1", now))
	woken, err := s.DuePayins(ctx, now, 10)
	must(err)
	if len(woken) != 1 || len(woken[0].Refunds) != 1 || woken[0].Refunds[0] != "r-1" || woken[0].State != domain.Credited {
		t.Fatalf("refunds: %+v", woken)
	}
	must(s.UpdatePayin(ctx, woken[0], woken[0], nil, now))
	// A refund recorded before its payin is there when the payin arrives.
	early := domain.Payin{ID: ids.New(), Provider: "p", OrderReference: "never-seen", State: domain.Received, CreatedAt: now}
	must(s.RecordPayin(ctx, early, now))
	arrived, err := s.DuePayins(ctx, now, 10)
	must(err)
	if len(arrived) != 1 || len(arrived[0].Refunds) != 1 {
		t.Fatalf("early refund lost: %+v", arrived)
	}
	must(s.UpdatePayin(ctx, arrived[0], arrived[0], nil, now))
	if left, err := s.DuePayins(ctx, now.Add(24*time.Hour), 10); err != nil || len(left) != 0 {
		t.Fatalf("a credited payin is still polled: %v %v", left, err)
	}
	reconciliation(t, s, now)
}

// reconciliation: runs are remembered, differences stay open, and only a missing credit closes
// itself, when the order is credited with the amount the provider reported. "o-1" is credited
// with 500 GBP minor units by now.
func reconciliation(t *testing.T, s app.Store, now time.Time) {
	t.Helper()
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	if p, err := s.PayinByOrder(ctx, "p", "o-1"); err != nil || p.State != domain.Credited {
		t.Fatalf("by order: %+v %v", p, err)
	}
	if _, err := s.PayinByOrder(ctx, "p", "nobody"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("unknown order: %v", err)
	}
	if until, err := s.ReconciledUntil(ctx, "p"); err != nil || !until.IsZero() {
		t.Fatalf("before any run: %v %v", until, err)
	}
	p, err := s.PayinByOrder(ctx, "p", "o-1")
	must(err)
	paid := p.Amount
	other := money.New(paid.Minor()+1, paid.Currency())
	run := app.Reconciliation{From: now.Add(-time.Hour), To: now, At: now, Differences: []domain.Difference{
		{OrderReference: "o-1", Kind: domain.DiffNotCredited, Amount: other},
		{OrderReference: "o-1", Kind: domain.DiffReversed, Amount: paid},
		{OrderReference: "unreadable", Kind: domain.DiffNotCredited},
	}}
	must(s.SaveReconciliation(ctx, "p", run))
	open, err := s.OpenDifferences(ctx, "p")
	must(err)
	if len(open) != 3 {
		t.Fatalf("a different amount must not close a difference: %+v", open)
	}
	// The same order reported with the credited amount closes the missing credit only.
	later := run
	later.From, later.To, later.At = now, now.Add(time.Hour), now.Add(time.Hour)
	later.Differences = []domain.Difference{{OrderReference: "o-1", Kind: domain.DiffNotCredited, Amount: paid}}
	must(s.SaveReconciliation(ctx, "p", later))
	open, err = s.OpenDifferences(ctx, "p")
	must(err)
	if len(open) != 2 || open[0].OrderReference != "o-1" || open[0].Kind != domain.DiffReversed || open[0].Amount != paid ||
		!open[0].FirstSeen.Equal(now) || open[1].OrderReference != "unreadable" || open[1].Amount.Minor() != 0 {
		t.Fatalf("open: %+v", open)
	}
	if until, err := s.ReconciledUntil(ctx, "p"); err != nil || !until.Equal(later.To) {
		t.Fatalf("covered: %v %v", until, err)
	}
	if made, err := s.CreditedBetween(ctx, now.Add(-time.Hour), now.Add(time.Second)); err != nil || len(made) != 1 {
		t.Fatalf("credited between: %+v %v", made, err)
	}
	if made, err := s.CreditedBetween(ctx, now.Add(-time.Hour), now); err != nil || len(made) != 0 {
		t.Fatalf("the end of a period is not part of it: %+v %v", made, err)
	}
	// A failed lookup opens and closes; nothing a person must look at can be closed.
	lookup := domain.Difference{OrderReference: "r-9", Kind: domain.DiffRefundUnchecked}
	third := later
	third.At, third.Differences = now.Add(2*time.Hour), []domain.Difference{lookup}
	must(s.SaveReconciliation(ctx, "p", third))
	third.Differences, third.Resolved = nil, []domain.Difference{lookup}
	must(s.SaveReconciliation(ctx, "p", third))
	third.Resolved = []domain.Difference{{OrderReference: "o-1", Kind: domain.DiffReversed}}
	if err := s.SaveReconciliation(ctx, "p", third); err == nil {
		t.Fatal("a reversal was closed without a person")
	}
	if left, err := s.OpenDifferences(ctx, "p"); err != nil || len(left) != 2 {
		t.Fatalf("after closing the lookup: %+v %v", left, err)
	}
	if elsewhere, err := s.OpenDifferences(ctx, "q"); err != nil || len(elsewhere) != 0 {
		t.Fatalf("another provider: %+v %v", elsewhere, err)
	}
}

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
}

package app_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/kwegofx/kwegofx/internal/funding/app"
	"github.com/kwegofx/kwegofx/internal/funding/domain"
)

func row(ref, status, amount string) domain.ReportEntry {
	return domain.ReportEntry{OrderReference: ref, Type: "Payin", Status: status, Amount: amount, Currency: "GBP"}
}

// reconcile moves past the report's lag and compares; it returns what is still open.
func (w *world) reconcile(rows ...domain.ReportEntry) error {
	w.t.Helper()
	w.prov.report = rows
	w.clk.Advance(2 * time.Hour)
	return w.svc.Reconcile(context.Background())
}

func (w *world) open(want ...string) {
	w.t.Helper()
	got, _ := w.st.OpenDifferences(context.Background(), "p")
	var kinds []string
	for _, d := range got {
		kinds = append(kinds, d.OrderReference+":"+d.Kind)
	}
	if strings.Join(kinds, " ") != strings.Join(want, " ") {
		w.t.Fatalf("open differences %v, want %v", kinds, want)
	}
}

// A deposit whose notification never arrived is found in the report, recorded, and credited by
// the ordinary status check. The report itself never credits.
func TestAMissedDepositIsFoundProvedAndClosed(t *testing.T) {
	w := newWorld(t)
	w.arrive("known", nil)
	w.sweep()
	w.prov.evidence["missed"] = w.prov.evidence["known"]
	e := w.prov.evidence["missed"]
	e.OrderReference = "missed"
	w.prov.evidence["missed"] = e
	rows := []domain.ReportEntry{row("known", "captured", "10.00"), row("MISSED", "created", "10.00"), row("MISSED", "captured", "10.00")}

	if err := w.reconcile(rows...); err != nil {
		t.Fatalf("a first sighting gets its grace: %v", err)
	}
	w.open("missed:" + domain.DiffNotCredited)
	if len(w.led.posted) != 1 {
		t.Fatalf("the report must not credit: %d journals", len(w.led.posted))
	}
	w.sweep()
	w.expect("missed", domain.Credited, "", 2)
	if err := w.reconcile(rows...); err != nil {
		t.Fatal(err)
	}
	w.open()
}

func TestAnOrderNobodyCreditsFailsTheRunAfterItsGrace(t *testing.T) {
	w := newWorld(t)
	if err := w.reconcile(row("ghost", "captured", "10.00")); err != nil {
		t.Fatal(err)
	}
	if err := w.reconcile(); err == nil {
		t.Fatal("an order the provider completed and we never credited went quiet")
	}
	w.open("ghost:" + domain.DiffNotCredited)
}

func TestDifferencesThatNeedAPerson(t *testing.T) {
	w := newWorld(t)
	w.arrive("a", nil)
	w.arrive("b", nil)
	w.sweep()
	err := w.reconcile(row("a", "captured", "9.00"), row("b", "captured", "10.00"), row("b", "returned", "10.00"),
		domain.ReportEntry{OrderReference: "x", Type: "PayinReturn", Status: "settled", Amount: "5.00", Currency: "GBP"})
	if err == nil {
		t.Fatal("no failure")
	}
	want := []string{"x:" + domain.DiffProviderReturn, "a:" + domain.DiffAmount, "b:" + domain.DiffReversed}
	w.open(want...)
	// A later report that agrees closes none of them.
	if err := w.reconcile(row("a", "captured", "10.00")); err == nil {
		t.Fatal("closed without a person")
	}
	w.open(want...)
}

// A credit the report does not show is only a difference if the provider will not stand by it.
func TestACreditAbsentFromTheReportIsAskedAbout(t *testing.T) {
	w := newWorld(t)
	w.arrive("a", nil)
	w.sweep()
	if err := w.reconcile(); err != nil {
		t.Fatal(err)
	}
	w.open()
	delete(w.prov.evidence, "a")
	if err := w.reconcile(); err == nil {
		t.Fatal("an unconfirmed credit passed")
	}
	w.open("a:" + domain.DiffNotConfirmed)
}

func TestARefundNobodyAnnouncedIsLearnedFromTheReport(t *testing.T) {
	w := newWorld(t)
	w.arrive("a", nil)
	w.sweep()
	w.prov.refunded = map[string]string{"r-1": "a"}
	if err := w.reconcile(row("a", "captured", "10.00"), domain.ReportEntry{OrderReference: "r-1", Type: "Refund", Status: "captured"}); err != nil {
		t.Fatal(err)
	}
	w.sweep()
	w.expect("a", domain.Credited, domain.ReasonReversal, 1)
}

// Periods are contiguous with an overlap, never longer than the provider allows, and a failed
// run covers nothing.
func TestPeriodsAreCoveredWithoutGaps(t *testing.T) {
	w := newWorld(t)
	w.prov.reportErr = errors.New("down")
	if err := w.reconcile(); err == nil {
		t.Fatal("a failed report passed")
	}
	if !w.st.covered.IsZero() {
		t.Fatal("a failed run was recorded as covered")
	}
	w.prov.reportErr = nil
	if err := w.reconcile(); err != nil {
		t.Fatal(err)
	}
	w.clk.Advance(30 * 24 * time.Hour) // the worker was off for a month
	for range 12 {
		if err := w.reconcile(); err != nil {
			t.Fatal(err)
		}
	}
	periods := w.prov.periods[1:]
	for i, p := range periods {
		if p[1].Sub(p[0]) > 7*24*time.Hour || !p[1].After(p[0]) {
			t.Fatalf("period %d is %s", i, p[1].Sub(p[0]))
		}
		if i > 0 && p[0].After(periods[i-1][1]) {
			t.Fatalf("a gap before period %d", i)
		}
	}
	if behind := w.clk.Now().Sub(w.st.covered); behind > time.Hour {
		t.Fatalf("still %s behind", behind)
	}
}

// A lookup that keeps failing must not stop the periods after it, and is asked again.
func TestAFailedLookupIsKeptAndRetriedWithoutHoldingUpThePeriod(t *testing.T) {
	w := newWorld(t)
	w.arrive("a", nil)
	w.sweep()
	w.prov.payinErr = map[string]error{"a": errors.New("503")}
	refund := domain.ReportEntry{OrderReference: "r-1", Type: "Refund", Status: "pending"}
	if err := w.reconcile(refund, refund); err != nil {
		t.Fatalf("first sighting: %v", err)
	}
	w.open("r-1:"+domain.DiffRefundUnchecked, "a:"+domain.DiffCreditUnchecked)
	if w.prov.refundAsked != 1 || w.st.covered.IsZero() {
		t.Fatalf("asked %d times, covered %v", w.prov.refundAsked, w.st.covered)
	}
	if err := w.reconcile(); err == nil {
		t.Fatal("an hour on, an unchecked lookup is quiet")
	}
	w.prov.payinErr, w.prov.refunded = nil, map[string]string{"r-1": "a"}
	if err := w.reconcile(); err != nil {
		t.Fatal(err)
	}
	w.open()
}

// A deposit held as refused, which has no next check, is woken when the report says it completed.
func TestACompletedOrderHeldAsRefusedIsLookedAtAgain(t *testing.T) {
	w := newWorld(t)
	w.arrive("a", func(e *domain.Evidence) { e.ComplianceStatus = "blocked" })
	w.sweep()
	w.expect("a", domain.Received, domain.ReasonRefused, 0)
	e := w.prov.evidence["a"]
	e.ComplianceStatus = "approved"
	w.prov.evidence["a"] = e
	if err := w.reconcile(row("a", "captured", "10.00")); err != nil {
		t.Fatal(err)
	}
	w.sweep()
	w.expect("a", domain.Credited, "", 1)
}

func TestReversalsAndReturnsInTheReport(t *testing.T) {
	w := newWorld(t)
	// Completed, then returned before we credited it: nothing is left to chase.
	if err := w.reconcile(row("gone", "captured", "10.00")); err != nil {
		t.Fatal(err)
	}
	if err := w.reconcile(row("gone", "captured", "10.00"), row("gone", "returned", "10.00")); err != nil {
		t.Fatal(err)
	}
	w.open()
	// A return that never happened is nothing; a real one is recorded once, negative or not.
	ret := func(ref, status, amount string) domain.ReportEntry {
		return domain.ReportEntry{OrderReference: ref, Type: "PayinReturn", Status: status, Amount: amount, Currency: "GBP"}
	}
	if err := w.reconcile(ret("no", "created", "-5.00"), ret("no", "declined", "-5.00")); err != nil {
		t.Fatal(err)
	}
	if err := w.reconcile(ret("yes", "settled", "-5.00"), ret("yes", "captured", "-5.00")); err == nil {
		t.Fatal("a return passed")
	}
	open, _ := w.st.OpenDifferences(context.Background(), "p")
	if len(open) != 1 || open[0].Amount.Minor() != 500 {
		t.Fatalf("%+v", open)
	}
}

// A reversal already flagged belongs to the audit; a credit shown only as pending is asked about.
func TestWhatTheCreditCheckSkipsAndWhatItDoesNot(t *testing.T) {
	w := newWorld(t)
	w.arrive("a", nil)
	w.sweep()
	w.arrive("a", func(e *domain.Evidence) { e.Status = "returned" })
	w.sweep()
	w.expect("a", domain.Credited, domain.ReasonReversal, 1)
	if err := w.reconcile(); err != nil {
		t.Fatal(err)
	}
	w.open()
	w.arrive("b", nil)
	w.sweep()
	delete(w.prov.evidence, "b")
	if err := w.reconcile(row("b", "pending", "10.00")); err == nil {
		t.Fatal("a credit shown only as pending passed unchecked")
	}
	w.open("b:" + domain.DiffNotConfirmed)
}

// A refund never closes a missing credit by itself, whatever its amount says.
func TestARefundBeforeTheCreditLeavesTheMissingCreditForAPerson(t *testing.T) {
	w := newWorld(t)
	w.prov.refunded = map[string]string{"r": "a"}
	rows := []domain.ReportEntry{row("a", "captured", "10.00"), {OrderReference: "r", Type: "Refund", Status: "captured", Amount: "-13.00", Currency: "GBP"}}
	if err := w.reconcile(rows...); err != nil {
		t.Fatal(err)
	}
	if err := w.reconcile(rows...); err == nil {
		t.Fatal("the missing credit was closed on a refund amount")
	}
	w.open("a:" + domain.DiffNotCredited)
}

func TestAReopenedDifferenceGetsItsGraceAgain(t *testing.T) {
	w := newWorld(t)
	w.arrive("a", nil)
	w.sweep()
	down := map[string]error{"a": errors.New("503")}
	for range 3 {
		w.prov.payinErr = down
		if err := w.reconcile(); err != nil {
			t.Fatalf("a single failure must not fail the job: %v", err)
		}
		w.prov.payinErr = nil
		if err := w.reconcile(); err != nil {
			t.Fatal(err)
		}
	}
}

// Lookups that hang use up their budget, not the run: the period is still recorded.
func TestHangingLookupsDoNotStopTheRun(t *testing.T) {
	defer app.SetLookupBudget(app.SetLookupBudget(20 * time.Millisecond))
	w := newWorld(t)
	w.prov.hang = true
	if err := w.reconcile(domain.ReportEntry{OrderReference: "r-1", Type: "Refund", Status: "captured"},
		domain.ReportEntry{OrderReference: "r-2", Type: "Refund", Status: "captured"}); err != nil {
		t.Fatal(err)
	}
	w.open("r-1:"+domain.DiffRefundUnchecked, "r-2:"+domain.DiffRefundUnchecked)
	if w.st.covered.IsZero() {
		t.Fatal("nothing was recorded")
	}
}

// A status nobody recognises never passes for a match: the provider is asked.
func TestAnUnknownStatusIsAskedAbout(t *testing.T) {
	w := newWorld(t)
	w.arrive("a", nil)
	w.sweep()
	delete(w.prov.evidence, "a")
	if err := w.reconcile(row("a", "captured", "10.00"), row("a", "on_hold", "10.00")); err == nil {
		t.Fatal("an unknown status passed for a match")
	}
	w.open("a:" + domain.DiffNotConfirmed)
}

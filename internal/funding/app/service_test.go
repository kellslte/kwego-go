package app_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/kwegofx/kwegofx/internal/funding/app"
	"github.com/kwegofx/kwegofx/internal/funding/domain"
	"github.com/kwegofx/kwegofx/internal/funding/storetest"
	"github.com/kwegofx/kwegofx/internal/platform/clock"
	"github.com/kwegofx/kwegofx/internal/platform/id"
)

func TestTheFakeStoreKeepsTheContract(t *testing.T) { storetest.Run(t, &memStore{}) }

const iban = "GB33CLJU04130712345678"

type world struct {
	t     *testing.T
	svc   *app.Service
	st    *memStore
	prov  *provider
	led   *ledger
	elig  *eligibility
	clk   *clock.Fixed
	party id.ID
}

func newWorld(t *testing.T) *world {
	t.Helper()
	w := &world{t: t, st: &memStore{}, prov: &provider{evidence: map[string]domain.Evidence{}, iban: iban}, elig: &eligibility{},
		clk: clock.NewFixed(time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)), party: id.V7{}.New()}
	w.led = &ledger{posted: newPosted()}
	w.svc = app.NewService(app.Deps{Store: w.st, Provider: w.prov, Customers: customers{}, Eligibility: w.elig, Ledger: w.led,
		Sealer: sealer{}, Clock: w.clk, IDs: id.V7{}, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		IBANKey: bytes.Repeat([]byte{1}, 32), Pilot: []id.ID{w.party}})
	a, err := w.svc.RequestAccount(context.Background(), w.party, domain.Details{BirthPlace: "London", Street: "12 Analytical Row",
		City: "London", PostCode: "N1 7AA", Country: "GB", DocumentCountry: "GB", DocumentExpiry: "2031-01-01"})
	if err != nil || a.Status != domain.AccountActive {
		t.Fatalf("%+v %v", a, err)
	}
	return w
}

func (w *world) arrive(ref string, change func(*domain.Evidence)) {
	w.t.Helper()
	e := domain.Evidence{OrderReference: ref, TransactionType: "Payin", Status: "captured", OperStatus: "captured", ComplianceStatus: "clean",
		Currency: "GBP", OperationCurrency: "GBP", Amount: "10.00", OperationAmount: "10.00", CustomerID: w.party.String(), IBAN: iban}
	if change != nil {
		change(&e)
	}
	w.prov.evidence[ref] = e
	if err := w.svc.NotePayin(context.Background(), ref); err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) sweep() {
	w.t.Helper()
	w.clk.Advance(2 * time.Hour)
	if err := w.svc.Sweep(context.Background()); err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) expect(ref string, state domain.PayinState, reason string, journals int) {
	w.t.Helper()
	p := w.st.order("p", ref).p
	if p.State != state || p.Reason != reason || len(w.led.posted) != journals {
		w.t.Fatalf("%s/%q with %d journals, want %s/%q %d", p.State, p.Reason, len(w.led.posted), state, reason, journals)
	}
}

func TestSomeoneElsesCustomerIDOrAccountCreditsNothing(t *testing.T) {
	w := newWorld(t)
	w.arrive("a", func(e *domain.Evidence) { e.CustomerID = id.V7{}.New().String() })
	w.arrive("b", func(e *domain.Evidence) { e.IBAN = "GB33CLJU04130700000000" })
	w.arrive("c", func(e *domain.Evidence) { e.OrderReference = "another" })
	w.sweep()
	w.expect("a", domain.Received, domain.ReasonBindingMismatch, 0)
	w.expect("b", domain.Received, domain.ReasonUnknownAccount, 0)
	w.expect("c", domain.Received, domain.ReasonBadEvidence, 0)
}

// The journal posts, and a notification lands before that is recorded. The record is finished on
// the next run AND the order is asked about once more, so a reversal announced then is seen.
func TestANotificationDuringCreditingIsNotLost(t *testing.T) {
	w := newWorld(t)
	w.arrive("a", nil)
	w.led.onPost = func() {
		w.prov.evidence["a"] = domain.Evidence{OrderReference: "a", TransactionType: "Payin", Status: "returned"}
		_ = w.svc.NotePayin(context.Background(), "a")
	}
	w.sweep()
	w.expect("a", domain.Confirmed, "", 1) // the save lost to the notification
	w.sweep()
	w.expect("a", domain.Credited, "", 1)
	w.sweep()
	w.expect("a", domain.Credited, domain.ReasonReversal, 1)
	if err := w.svc.Audit(context.Background(), time.Hour); err == nil {
		t.Fatal("the audit must report it")
	}
}

func TestAConfirmedPayinIsProvedAgainBeforeItIsPosted(t *testing.T) {
	for name, tc := range map[string]struct {
		meanwhile func(*world)
		reason    string
	}{
		"returned": {func(w *world) {
			e := w.prov.evidence["a"]
			e.Status = "returned"
			w.prov.evidence["a"] = e
		}, domain.ReasonRefused},
		"amount changed": {func(w *world) {
			e := w.prov.evidence["a"]
			e.Amount = "9.00"
			w.prov.evidence["a"] = e
		}, domain.ReasonBadEvidence},
		"blocked": {func(w *world) { w.elig.refuse = true }, domain.ReasonNotEligible},
	} {
		w := newWorld(t)
		w.arrive("a", nil)
		w.led.err = errors.New("database down")
		w.clk.Advance(time.Second)
		if w.svc.Sweep(context.Background()) == nil {
			t.Fatal("the failed post was swallowed")
		}
		w.led.err = nil
		tc.meanwhile(w)
		w.sweep()
		t.Log(name)
		w.expect("a", domain.Confirmed, tc.reason, 0)
	}
}

func TestACreditedOrderTheProviderForgotIsFlagged(t *testing.T) {
	w := newWorld(t)
	w.arrive("a", nil)
	w.sweep()
	delete(w.prov.evidence, "a")
	if err := w.svc.NoteOther(context.Background(), "a", "", "unheard-of"); err != nil {
		t.Fatal(err)
	}
	w.sweep()
	w.expect("a", domain.Credited, domain.ReasonReversal, 1)
	if len(w.st.payins) != 1 {
		t.Fatal("a notice of another kind created a payin")
	}
}

func TestNobodyOutsideThePilotGetsAnAccount(t *testing.T) {
	w := newWorld(t)
	_, err := w.svc.RequestAccount(context.Background(), id.V7{}.New(), domain.Details{})
	if !errors.Is(err, domain.ErrNotEligible) || len(w.prov.created) != 1 {
		t.Fatalf("%v %v", err, w.prov.created)
	}
}

// The refunded order may still read as captured: the announced refund is enough to hold it back
// until the provider says that refund was declined.
func TestARefundHoldsBackACreditUntilDeclined(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	refund := func(order, ref string) {
		t.Helper()
		if err := w.svc.NoteRefund(ctx, order, ref); err != nil {
			t.Fatal(err)
		}
	}
	refund("early", "r-early") // before the payin itself has been heard of
	w.arrive("early", nil)
	w.arrive("late", nil)
	w.sweep()
	w.expect("early", domain.Received, domain.ReasonRefunded, 1)
	w.expect("late", domain.Credited, "", 1)

	refund("late", "r-late")
	w.sweep()
	w.expect("late", domain.Credited, domain.ReasonReversal, 1)

	w.prov.declined = map[string]bool{"r-early": true, "r-late": true}
	w.sweep()
	w.expect("early", domain.Credited, "", 2)
	w.expect("late", domain.Credited, "", 2)
}

func TestSettledIsNotAReversal(t *testing.T) {
	w := newWorld(t)
	w.arrive("a", nil)
	w.sweep()
	w.arrive("a", func(e *domain.Evidence) { e.Status, e.OperStatus = "settled", "settled" })
	w.sweep()
	w.expect("a", domain.Credited, "", 1)
	w.arrive("a", func(e *domain.Evidence) { e.Status, e.Amount = "settled", "9.00" })
	w.sweep()
	w.expect("a", domain.Credited, domain.ReasonReversal, 1)
}

// A refund lands while the journal is being posted: the row must still end up recording the
// money that did move, and say that a person is needed.
func TestARefundDuringCreditingIsRecordedAndFlagged(t *testing.T) {
	w := newWorld(t)
	w.arrive("a", nil)
	w.led.onPost = func() { _ = w.svc.NoteRefund(context.Background(), "a", "r") }
	w.sweep()
	w.sweep()
	w.sweep()
	w.expect("a", domain.Credited, domain.ReasonReversal, 1)
}

// A second worker finds the payment refused while the first is posting it: the money moved, so
// the payin must still end up credited and flagged.
func TestARefusalDuringCreditingIsStillRecorded(t *testing.T) {
	w := newWorld(t)
	w.arrive("a", nil)
	w.led.onPost = func() {
		w.led.onPost = nil
		w.arrive("a", func(e *domain.Evidence) { e.Status = "returned" })
		w.sweep()
	}
	w.sweep()
	w.sweep()
	w.sweep()
	w.expect("a", domain.Credited, domain.ReasonReversal, 1)
}

// The signature does not see case, so a replayed notice can change it.
func TestAReCasedReplayIsTheSamePayin(t *testing.T) {
	w := newWorld(t)
	w.arrive("abc", nil)
	if err := w.svc.NotePayin(context.Background(), "ABC"); err != nil {
		t.Fatal(err)
	}
	w.sweep()
	w.expect("abc", domain.Credited, "", 1)
	if n := len(w.st.payins); n != 1 {
		t.Fatalf("%d payins", n)
	}
}

// A UK payment need not name the IBAN: the sort code and account number find the same account.
func TestAUKPayinWithoutAnIBANIsCredited(t *testing.T) {
	w := newWorld(t)
	local, ok := domain.LocalAccount(w.prov.iban)
	if !ok {
		t.Fatalf("test account %q is not a GB IBAN", w.prov.iban)
	}
	w.arrive("a", func(e *domain.Evidence) { e.IBAN, e.LocalAccount = "", local })
	w.arrive("b", func(e *domain.Evidence) { e.IBAN, e.LocalAccount = "", "00000000000000" })
	w.sweep()
	w.expect("a", domain.Credited, "", 1)
	w.expect("b", domain.Received, domain.ReasonUnknownAccount, 1)
}

// A refund recorded after the batch was claimed must stop a credit still owed from earlier.
func TestARefundAfterTheClaimStopsARetriedCredit(t *testing.T) {
	w := newWorld(t)
	w.arrive("a", nil)
	w.led.err = errors.New("ledger down")
	_ = w.svc.Sweep(context.Background()) // confirmed, not posted
	w.led.err = nil
	w.prov.onPayin = func() {
		if err := w.svc.NoteRefund(context.Background(), "a", "r"); err != nil {
			t.Fatal(err)
		}
	}
	w.sweep()
	w.sweep()
	w.expect("a", domain.Confirmed, domain.ReasonRefunded, 0)
}

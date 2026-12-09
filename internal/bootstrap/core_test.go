package bootstrap_test

import (
	"bytes"
	"context"
	"encoding/base32"
	"errors"
	"io"
	"log/slog"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/kwegofx/kwegofx/internal/bootstrap"
	complianceapp "github.com/kwegofx/kwegofx/internal/compliance/app"
	compliancedomain "github.com/kwegofx/kwegofx/internal/compliance/domain"
	controlsapp "github.com/kwegofx/kwegofx/internal/controls/app"
	"github.com/kwegofx/kwegofx/internal/identity/adapters/notify"
	payoutapp "github.com/kwegofx/kwegofx/internal/payout/app"
	"github.com/kwegofx/kwegofx/internal/platform/clock"
	"github.com/kwegofx/kwegofx/internal/platform/money"
	"github.com/kwegofx/kwegofx/internal/platform/pgtest"
	staffdomain "github.com/kwegofx/kwegofx/internal/staff/domain"
)

type mailbox struct {
	mu   sync.Mutex
	last map[string]string
}

func (m *mailbox) Send(_ context.Context, msg notify.Message) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.last == nil {
		m.last = map[string]string{}
	}
	m.last[msg.To] = msg.Code
	return nil
}

type okKYC struct{}

func (okKYC) Verify(context.Context, string, compliancedomain.Tier, compliancedomain.Submission) (complianceapp.Result, error) {
	return complianceapp.Result{Outcome: compliancedomain.Verified}, nil
}

type clearScreen struct{}

func (clearScreen) Screen(context.Context, string, compliancedomain.Submission) (bool, error) {
	return true, nil
}

// Everything that must exist before money moves, wired by the real composition root on a real
// database: staff with a second factor, four-eyes control changes, a customer with verified
// email and phone, KYC, and the eligibility chain that payout asks.
func TestCoreGatesPayoutUntilEveryPieceIsInPlace(t *testing.T) {
	ctx := context.Background()
	// The outbox stamps rows with the database clock, so this test's clock must be the real time.
	clk := clock.NewFixed(time.Now().UTC())
	ngn, _ := money.NewCurrency("NGN", 2)
	cfg := bootstrap.Config{Currencies: []money.Currency{ngn}, RelayEvery: time.Second,
		EncryptionKeys: map[string][]byte{"k1": bytes.Repeat([]byte{9}, 32)}, CurrentKey: "k1"}
	box := &mailbox{}
	pool := pgtest.New(t)
	core, err := bootstrap.BuildCore(ctx, pool, cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), clk,
		bootstrap.CoreProviders{KYC: okKYC{}, Screener: clearScreen{}, Sender: box})
	if err != nil {
		t.Fatal(err)
	}
	deliver := func() {
		clk.Advance(time.Minute) // rows are stamped by the database clock, which runs ahead of this fixed one
		if err := core.Jobs(cfg)[0].Run(ctx); err != nil {
			t.Fatal(err)
		}
	}

	// Staff: one who asks for control changes, one who decides them.
	enrol := func(email string, role staffdomain.Role) (staffdomain.Staff, []byte) {
		en, err := core.Staff.Enrol(ctx, "test-operator", email, "Staff", []staffdomain.Role{role}, "a long staff password")
		if err != nil {
			t.Fatal(err)
		}
		u, _ := url.Parse(en.TOTPSetup)
		secret, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(u.Query().Get("secret"))
		if err != nil {
			t.Fatal(err)
		}
		return en.Staff, secret
	}
	asker, askerSecret := enrol("asker@example.com", staffdomain.RoleControlsAdmin)
	decider, _ := enrol("decider@example.com", staffdomain.RoleControlsApprover)
	code := staffdomain.TOTPCode(askerSecret, staffdomain.TOTPStepAt(clk.Now()))
	if _, err := core.Staff.Login(ctx, "10.0.0.1", "asker@example.com", "a long staff password", code); err != nil {
		t.Fatalf("staff sign-in with a second factor: %v", err)
	}

	// A customer who verifies email and phone.
	const email, pw = "ada@example.com", "a long customer password"
	if err := core.Identity.Register(ctx, email); err != nil {
		t.Fatal(err)
	}
	deliver()
	if err := core.Identity.VerifyEmail(ctx, email, box.last[email], pw); err != nil {
		t.Fatal(err)
	}
	tok, err := core.Identity.Login(ctx, email, pw, "test")
	if err != nil {
		t.Fatal(err)
	}
	party := tok.Party
	if err := core.Identity.StartPhoneVerification(ctx, party, "+2348012345678"); err != nil {
		t.Fatal(err)
	}
	deliver()
	if err := core.Identity.VerifyPhone(ctx, party, box.last["+2348012345678"]); err != nil {
		t.Fatal(err)
	}

	elig := core.PayoutEligibility()
	pay := func(minor int64) error { return elig.Check(ctx, party, payoutapp.ActionPayout, money.New(minor, ngn)) }
	if err := pay(1000); !errors.Is(err, payoutapp.ErrNotEligible) {
		t.Fatalf("a customer with no KYC must be refused: %v", err)
	}
	if _, err := core.Compliance.Submit(ctx, party, compliancedomain.Tier1, compliancedomain.Submission{FullName: "Ada Lovelace", DateOfBirth: "1990-05-17", Country: "NG"}); err != nil {
		t.Fatal(err)
	}
	if err := pay(1000); err == nil || errors.Is(err, payoutapp.ErrNotEligible) {
		t.Fatalf("payouts are off until someone opens them: must be a hold (an error that does not cancel reserved payouts), got %v", err)
	}

	// Opening the switch and the limit needs the second person.
	open := func(key, value string) {
		t.Helper()
		r, err := core.Controls.Set(ctx, asker.ID, key, value, "launch")
		if err != nil || r.Applied || r.RequestID == nil {
			t.Fatalf("%s must wait for approval: %+v %v", key, r, err)
		}
		if _, err := core.Approval.Decide(ctx, asker.ID, *r.RequestID, true, "self"); err == nil {
			t.Fatal("the asker approved their own change")
		}
		if _, err := core.Approval.Decide(ctx, decider.ID, *r.RequestID, true, "ok"); err != nil {
			t.Fatal(err)
		}
	}
	open("payout.enabled", "true")
	if err := pay(1000); err == nil || errors.Is(err, payoutapp.ErrNotEligible) {
		t.Fatalf("a limit that was never set allows nothing: must be a hold (an error that does not cancel reserved payouts), got %v", err)
	}
	open(controlsapp.LimitKey("payout", 1, "NGN"), "50000")

	if err := pay(50_000); err != nil {
		t.Fatalf("fully eligible customer refused: %v", err)
	}
	if err := pay(50_001); !errors.Is(err, payoutapp.ErrNotEligible) {
		t.Fatalf("over the limit: %v", err)
	}
	// The kill switch needs no second person, and takes effect at once.
	if r, err := core.Controls.Set(ctx, asker.ID, "payout.enabled", "false", "incident"); err != nil || !r.Applied {
		t.Fatalf("closing must be immediate: %+v %v", r, err)
	}
	if err := pay(1000); err == nil || errors.Is(err, payoutapp.ErrNotEligible) {
		t.Fatalf("closed switch: must be a hold (an error that does not cancel reserved payouts), got %v", err)
	}
	// A blocked party is refused even with every switch open.
	open("payout.enabled", "true")
	if err := pay(1000); err != nil {
		t.Fatalf("reopened: %v", err)
	}
	officer, _ := enrol("officer@example.com", staffdomain.RoleCompliance)
	if err := core.Compliance.BlockAccess(ctx, officer.ID, party, "fraud_signal"); err != nil {
		t.Fatal(err)
	}
	if err := pay(1000); !errors.Is(err, payoutapp.ErrNotEligible) {
		t.Fatalf("a blocked party was allowed: %v", err)
	}
}

func TestCoreRefusesToStartWithoutKeys(t *testing.T) {
	_, err := bootstrap.BuildCore(context.Background(), pgtest.New(t), bootstrap.Config{}, slog.New(slog.NewTextHandler(io.Discard, nil)), clock.NewFixed(time.Now()), bootstrap.CoreProviders{})
	if !errors.Is(err, bootstrap.ErrNoKeys) {
		t.Fatalf("personal data must never be stored unsealed: %v", err)
	}
}

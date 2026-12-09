package domain

import (
	"bytes"
	"errors"
	"testing"

	"github.com/kwegofx/kwegofx/internal/platform/id"
	"github.com/kwegofx/kwegofx/internal/platform/money"
)

var (
	gbp, _ = money.NewCurrency("GBP", 2)
	eur, _ = money.NewCurrency("EUR", 2)
	gen    = id.V7{}
)

func leg(a id.ID, minor int64, c money.Currency) Leg {
	return Leg{Account: a, Amount: money.New(minor, c)}
}

func TestNewJournal(t *testing.T) {
	a, b, ref := gen.New(), gen.New(), gen.New()
	cases := []struct {
		name string
		key  string
		legs []Leg
		want error
	}{
		{"balanced", "k", []Leg{leg(a, -100, gbp), leg(b, 100, gbp)}, nil},
		{"three legs balanced", "k", []Leg{leg(a, -100, gbp), leg(b, 98, gbp), leg(gen.New(), 2, gbp)}, nil},
		{"unbalanced", "k", []Leg{leg(a, -100, gbp), leg(b, 99, gbp)}, ErrUnbalanced},
		{"balanced only in total across currencies", "k", []Leg{leg(a, -100, gbp), leg(b, 100, eur)}, ErrUnbalanced},
		{"one leg", "k", []Leg{leg(a, 0, gbp)}, ErrTooFewLegs},
		{"zero leg", "k", []Leg{leg(a, 0, gbp), leg(b, 0, gbp)}, ErrZeroLeg},
		{"same account in two currencies", "k", []Leg{leg(a, -100, gbp), leg(a, 100, eur), leg(b, 100, gbp), leg(b, -100, eur)}, ErrAccountCurrency},
		{"no key", "", []Leg{leg(a, -1, gbp), leg(b, 1, gbp)}, ErrNoKey},
		{"overflow", "k", []Leg{leg(a, 1<<62, gbp), leg(b, 1<<62, gbp), leg(gen.New(), 1<<62, gbp)}, money.ErrOverflow},
	}
	for _, tc := range cases {
		_, err := NewJournal(gen.New(), tc.key, "funding", "funding_intent", ref, tc.legs)
		if !errors.Is(err, tc.want) {
			t.Errorf("%s: want %v, got %v", tc.name, tc.want, err)
		}
	}
}

func TestFingerprintIgnoresLegOrderAndID(t *testing.T) {
	a, b, ref := gen.New(), gen.New(), gen.New()
	j1, _ := NewJournal(gen.New(), "k", "x", "y", ref, []Leg{leg(a, -5, gbp), leg(b, 5, gbp)})
	j2, _ := NewJournal(gen.New(), "k", "x", "y", ref, []Leg{leg(b, 5, gbp), leg(a, -5, gbp)})
	j3, _ := NewJournal(gen.New(), "k", "x", "y", ref, []Leg{leg(a, -6, gbp), leg(b, 6, gbp)})
	if !bytes.Equal(j1.Fingerprint(), j2.Fingerprint()) {
		t.Error("order/id changed the fingerprint")
	}
	if bytes.Equal(j1.Fingerprint(), j3.Fingerprint()) {
		t.Error("different amounts share a fingerprint")
	}
}

func TestNewAccountRules(t *testing.T) {
	p := gen.New()
	if _, err := NewAccount(gen.New(), &p, CustomerWallet, gbp, "", -1); !errors.Is(err, ErrWalletOverdraft) {
		t.Errorf("wallet overdraft allowed: %v", err)
	}
	if _, err := NewAccount(gen.New(), nil, CustomerWallet, gbp, "", 0); !errors.Is(err, ErrWalletNeedsParty) {
		t.Errorf("ownerless wallet allowed: %v", err)
	}
	if _, err := NewAccount(gen.New(), nil, ProviderClearing, gbp, "cj", 5); !errors.Is(err, ErrPositiveMinimum) {
		t.Errorf("positive floor allowed: %v", err)
	}
	if _, err := NewAccount(gen.New(), nil, "bogus", gbp, "", 0); !errors.Is(err, ErrUnknownKind) {
		t.Errorf("unknown kind allowed: %v", err)
	}
	if _, err := NewAccount(gen.New(), nil, ProviderClearing, gbp, "cj", -1_000_000); err != nil {
		t.Errorf("clearing with negative floor refused: %v", err)
	}
}

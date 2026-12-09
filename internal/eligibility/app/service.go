// Package app runs the eligibility chain. It decides; it never changes anything but its own audit
// log. Anything it cannot establish is a refusal: unknown action, a dependency error, a limit that
// was never set.
package app

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/kwegofx/kwegofx/internal/eligibility/domain"
	"github.com/kwegofx/kwegofx/internal/platform/clock"
	"github.com/kwegofx/kwegofx/internal/platform/id"
	"github.com/kwegofx/kwegofx/internal/platform/money"
)

// ErrRefused is a definitive "no" with a reason code.
type ErrRefused struct{ Reason string }

// Held is true for refusals that come from a platform-wide pause (a closed switch, a limit nobody
// has opened) rather than from anything about the party. A payout already reserved must wait out
// such a pause, not be cancelled by it.
func (e ErrRefused) Held() bool {
	return e.Reason == domain.ReasonCapabilityOff || e.Reason == domain.ReasonLimitNotSet
}

func (e ErrRefused) Error() string { return "eligibility: refused (" + e.Reason + ")" }

// ErrUndecided means the chain could not reach a verdict (a dependency failed). The caller must
// refuse the action but must not treat it as a verdict about the party.
var ErrUndecided = errors.New("eligibility: could not decide")

// Standing is the account state (identity).
type Standing struct{ Active, EmailVerified, PhoneVerified bool }

type Accounts interface {
	Standing(ctx context.Context, party id.ID) (Standing, error)
}

// Compliance is KYC tier and the access flag.
type Compliance interface {
	Tier(ctx context.Context, party id.ID) (tier int, blocked bool, err error)
}

// Controls reads runtime switches and limits. Enabled reads closed on any problem; Int reports ok=false.
type Controls interface {
	Enabled(ctx context.Context, key string) bool
	Int(ctx context.Context, key string) (int64, bool)
}

type Decision struct {
	Party    id.ID
	Action   string
	Allowed  bool
	Reason   string
	Currency string
	Minor    int64
}

// Audit records decisions. If it cannot, the check fails: an unrecorded "yes" is not allowed.
type Audit interface {
	Record(ctx context.Context, d Decision, at time.Time) error
}

type Service struct {
	acc      Accounts
	comp     Compliance
	ctl      Controls
	audit    Audit
	clk      clock.Clock
	limitKey func(action string, tier int, currency string) string
	smsKey   string
}

// Deps wires the chain. LimitKey and SMSRequiredKey name the controls this chain reads.
type Deps struct {
	Accounts       Accounts
	Compliance     Compliance
	Controls       Controls
	Audit          Audit
	Clock          clock.Clock
	LimitKey       func(action string, tier int, currency string) string
	SMSRequiredKey string
}

func New(d Deps) *Service {
	return &Service{acc: d.Accounts, comp: d.Compliance, ctl: d.Controls, audit: d.Audit, clk: d.Clock, limitKey: d.LimitKey, smsKey: d.SMSRequiredKey}
}

// Check runs the chain for action. nil = allowed. ErrRefused = definitive no. ErrUndecided =
// could not tell (refuse, retry later). Both outcomes are audited.
func (s *Service) Check(ctx context.Context, party id.ID, action string, amount money.Money) error {
	d := Decision{Party: party, Action: action, Currency: amount.Currency().Code(), Minor: amount.Minor()}
	reason, err := s.run(ctx, party, domain.Action(action), amount)
	if err != nil {
		d.Reason = domain.ReasonUndecidable
		_ = s.audit.Record(ctx, d, s.clk.Now()) // best effort: the refusal stands either way
		return fmt.Errorf("%w: %v", ErrUndecided, err)
	}
	d.Reason, d.Allowed = reason, reason == domain.ReasonOK
	if err := s.audit.Record(ctx, d, s.clk.Now()); err != nil {
		return fmt.Errorf("%w: audit: %v", ErrUndecided, err) // an unrecorded yes is not a yes
	}
	if !d.Allowed {
		return ErrRefused{Reason: reason}
	}
	return nil
}

// run returns a reason code (ok or a refusal), or an error when a dependency failed.
func (s *Service) run(ctx context.Context, party id.ID, a domain.Action, amount money.Money) (string, error) {
	rule, ok := domain.RuleFor(a)
	if !ok {
		return domain.ReasonUnknownAction, nil
	}
	var st Standing
	var haveStanding bool
	var tier int
	var blocked, haveTier bool
	standing := func() (Standing, error) {
		if !haveStanding {
			x, err := s.acc.Standing(ctx, party)
			if err != nil {
				return Standing{}, err
			}
			st, haveStanding = x, true
		}
		return st, nil
	}
	tiers := func() (int, bool, error) {
		if !haveTier {
			t, b, err := s.comp.Tier(ctx, party)
			if err != nil {
				return 0, false, err
			}
			tier, blocked, haveTier = t, b, true
		}
		return tier, blocked, nil
	}
	for _, c := range rule.Checks {
		switch c {
		case domain.AccountActive, domain.EmailVerified, domain.PhoneVerified:
			x, err := standing()
			if err != nil {
				return "", err
			}
			switch {
			case c == domain.AccountActive && !x.Active:
				return domain.ReasonAccountInactive, nil
			case c == domain.EmailVerified && !x.EmailVerified:
				return domain.ReasonEmailUnverified, nil
			case c == domain.PhoneVerified && !x.PhoneVerified && s.ctl.Enabled(ctx, s.smsKey):
				return domain.ReasonPhoneUnverified, nil
			}
		case domain.AccessAllowed:
			_, b, err := tiers()
			if err != nil {
				return "", err
			}
			if b {
				return domain.ReasonAccessBlocked, nil
			}
		case domain.KYCTier:
			t, _, err := tiers()
			if err != nil {
				return "", err
			}
			if t < rule.MinTier {
				return domain.ReasonTierTooLow, nil
			}
		case domain.CapabilityOpen:
			if !s.ctl.Enabled(ctx, rule.CapabilityKey) {
				return domain.ReasonCapabilityOff, nil
			}
		case domain.WithinLimit:
			t, _, err := tiers()
			if err != nil {
				return "", err
			}
			limit, ok := s.ctl.Int(ctx, s.limitKey(string(a), t, amount.Currency().Code()))
			switch {
			case !ok:
				return "", errors.New("limit unreadable")
			case limit <= 0:
				return domain.ReasonLimitNotSet, nil
			case amount.Minor() > limit:
				return domain.ReasonLimitExceeded, nil
			}
		default:
			return "", fmt.Errorf("check %q has no implementation", c) // a table error must refuse, not pass
		}
	}
	return domain.ReasonOK, nil
}

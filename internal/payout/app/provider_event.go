package app

import (
	"context"
	"errors"

	"github.com/kwegofx/kwegofx/internal/payout/domain"
	"github.com/kwegofx/kwegofx/internal/platform/id"
)

// ProviderEvent is a verified, provider-neutral outcome from a webhook or poll.
type ProviderEvent struct {
	Provider  string // the VERIFIED provider the event came from; must equal the payout's provider
	ClaimKey  string
	Settled   bool // true: settled; false: definitively failed
	Reference string
	Code      string
	// StrictRef: this provider's webhook id is the same id it returned when it accepted the payout,
	// so a settlement naming a different id is a contradiction. A dialect sets it only after confirming
	// that against the provider's documentation: some providers use different ids in different places.
	StrictRef bool
}

// ApplyProviderEvent applies a settlement or failure. Duplicates are no-ops;
// an event that contradicts a final state changes nothing and returns
// ErrConflictingOutcome so a human can look. It cannot resurrect anything.
func (s *Service) ApplyProviderEvent(ctx context.Context, ev ProviderEvent) error {
	p, err := s.d.Repo.GetByClaimKey(ctx, ev.ClaimKey)
	if err != nil {
		return err
	}
	if ev.Provider == "" || ev.Provider != p.Provider {
		s.d.Log.Error("provider event refused: provider mismatch", "payout", p.ID, "payout_provider", p.Provider, "event_provider", ev.Provider)
		return ErrProviderMismatch
	}
	now := s.d.Clock.Now()
	if ev.Settled {
		if ev.StrictRef && p.ProviderRef != "" && ev.Reference != p.ProviderRef {
			s.d.Log.Error("provider event refused: settlement names a different provider reference", "payout", p.ID)
			return ErrConflictingOutcome
		}
		_, err = s.apply(ctx, p.ID, func(c domain.Payout) (domain.Payout, error) { return c.Settle(ev.Reference, now) })
		if err != nil {
			return s.duplicateOrConflict(ctx, err, p.ID, domain.Settled)
		}
		return s.finishLedger(ctx, p.ID)
	}
	_, err = s.apply(ctx, p.ID, func(c domain.Payout) (domain.Payout, error) {
		return c.Fail(codeOr(ev.Code, "provider_failed"), now)
	})
	if err != nil {
		return s.duplicateOrConflict(ctx, err, p.ID, domain.Failed, domain.Reversed)
	}
	return s.Reverse(ctx, p.ID)
}

// duplicateOrConflict: a refused transition is fine if the payout is already in
// the state the event asks for (a duplicate); otherwise it is a conflict.
func (s *Service) duplicateOrConflict(ctx context.Context, err error, payout id.ID, same ...domain.State) error {
	if !errors.Is(err, domain.ErrInvalidTransition) {
		return err
	}
	cur, gerr := s.d.Repo.Get(ctx, payout)
	if gerr != nil {
		return gerr
	}
	for _, st := range same {
		if cur.State == st {
			if st == domain.Failed {
				return s.Reverse(ctx, payout) // a failure whose reversal never ran
			}
			return s.finishLedger(ctx, payout) // settled or reversed: post any journal still owed
		}
	}
	s.d.Log.Error("provider outcome conflicts with recorded state", "payout", payout, "state", cur.State)
	return ErrConflictingOutcome
}

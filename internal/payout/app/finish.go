package app

import (
	"context"
	"errors"

	"github.com/kwegofx/kwegofx/internal/payout/domain"
	"github.com/kwegofx/kwegofx/internal/platform/id"
)

// Release cancels a payout that was never submitted and returns the funds.
func (s *Service) release(ctx context.Context, payout id.ID) error {
	now := s.d.Clock.Now()
	if _, err := s.apply(ctx, payout, func(c domain.Payout) (domain.Payout, error) { return c.Release(now) }); err != nil {
		if errors.Is(err, domain.ErrInvalidTransition) {
			return s.finishIfState(ctx, payout, domain.Released) // already cancelled: make sure its journal is done
		}
		return err
	}
	return s.finishLedger(ctx, payout)
}

// Reverse returns the funds of a payout the provider definitively failed.
func (s *Service) Reverse(ctx context.Context, payout id.ID) error {
	now := s.d.Clock.Now()
	if _, err := s.apply(ctx, payout, func(c domain.Payout) (domain.Payout, error) { return c.Reverse(now) }); err != nil {
		if errors.Is(err, domain.ErrInvalidTransition) {
			return s.finishIfState(ctx, payout, domain.Reversed) // already reversed: make sure its journal is done
		}
		return err
	}
	return s.finishLedger(ctx, payout)
}

// finishIfState completes the journal a payout still owes when it is already
// in one of the wanted final states. This is what makes a retry (a redelivered
// webhook, a second Reverse call) heal a crash between the state change and
// the journal, instead of reporting "done" and leaving the funds in flight.
func (s *Service) finishIfState(ctx context.Context, payout id.ID, want ...domain.State) error {
	cur, err := s.d.Repo.Get(ctx, payout)
	if err != nil {
		return err
	}
	for _, w := range want {
		if cur.State == w {
			return s.finishLedger(ctx, payout)
		}
	}
	return nil
}

// finishLedger posts the journal that a settled, released or reversed payout
// still owes, then marks it done. Safe to call any number of times.
func (s *Service) finishLedger(ctx context.Context, payout id.ID) (ferr error) {
	p, err := s.d.Repo.Get(ctx, payout)
	if err != nil {
		return err
	}
	if p.LedgerDone {
		return nil
	}
	ctx, cancel := s.detached(ctx) // the state change already happened: finish the journal even if the caller is gone
	defer cancel()
	defer func() { ferr = detachedFailure(ferr) }()
	switch p.State {
	case domain.Settled:
		err = s.d.Ledger.Settle(ctx, s.ref(p))
	case domain.Released, domain.Reversed:
		var parked bool
		if parked, err = s.returnFunds(ctx, p); parked || err != nil {
			return err
		}
	case domain.Rejected:
		// A refusal means no reservation exists, unless a stale holder posted one
		// over it. Unwind exactly that case.
		var posted bool
		if posted, err = s.d.Ledger.Reserved(ctx, s.ref(p)); err == nil && posted {
			var parked bool
			if parked, err = s.returnFunds(ctx, p); parked || err != nil {
				return err
			}
		} else if err == nil && s.d.Clock.Now().Sub(p.UpdatedAt) < s.d.Config.StaleReserving {
			// A stale holder can still post until its own call times out, which
			// StaleReserving outlasts. Keep the payout on the sweep until then, so
			// a holder that posts and dies cannot strand the funds.
			return nil
		}
	default:
		return nil
	}
	if err != nil {
		return err
	}
	now := s.d.Clock.Now()
	_, err = s.apply(ctx, payout, func(c domain.Payout) (domain.Payout, error) { return c.LedgerApplied(now) })
	if errors.Is(err, domain.ErrInvalidTransition) {
		return nil
	}
	return err
}

// returnFunds gives a payout's reserved funds back. If the customer's wallet
// cannot take them they go to suspense instead, which is recorded on the payout
// (parked=true, and the journal is then done): the money is safe, the customer is
// not yet whole, and staff are alerted.
func (s *Service) returnFunds(ctx context.Context, p domain.Payout) (parked bool, err error) {
	route, err := s.d.Ledger.Release(ctx, s.ref(p))
	if err != nil || route != domain.Parked {
		return false, err
	}
	s.d.Log.Error("returned funds parked in suspense: customer wallet cannot take them", "payout", p.ID)
	now := s.d.Clock.Now()
	_, err = s.apply(ctx, p.ID, func(c domain.Payout) (domain.Payout, error) { return c.ParkReturn(now) })
	if errors.Is(err, domain.ErrInvalidTransition) {
		return true, nil // someone else already recorded it
	}
	return true, err
}

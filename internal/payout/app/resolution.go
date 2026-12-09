package app

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/kwegofx/kwegofx/internal/payout/domain"
	"github.com/kwegofx/kwegofx/internal/platform/id"
)

// Roles a staff Actor may hold. The driving adapter derives them from the
// authenticated session; nothing a client sends is ever copied into an Actor.
const (
	RolePayoutOps      = "payout_ops"      // may ask for a resolution
	RolePayoutApprover = "payout_approver" // may approve or reject one
)

// Actor is a verified staff identity.
type Actor struct {
	ID    id.ID
	Roles []string
}

func (a Actor) can(role string) bool { return a.ID != (id.ID{}) && slices.Contains(a.Roles, role) }

// resolvable says whether a resolution action applies to the payout right now.
func resolvable(p domain.Payout, a domain.ResolutionAction) bool {
	switch a {
	case domain.ResolveSettled, domain.ResolveFailed:
		return p.State == domain.Uncertain
	case domain.ResolveReleaseHeld:
		return p.ReturnRoute == domain.Parked
	}
	return false
}

// RequestResolution asks for a decision on a payout the system cannot resolve alone.
// It changes nothing about the payout: a second person must approve.
func (s *Service) RequestResolution(ctx context.Context, by Actor, payout id.ID, action domain.ResolutionAction, reason, evidence string) (domain.Resolution, error) {
	if s.d.Resolutions == nil {
		return domain.Resolution{}, ErrStaffFlowDisabled
	}
	if !by.can(RolePayoutOps) {
		return domain.Resolution{}, ErrForbidden
	}
	p, err := s.d.Repo.Get(ctx, payout)
	if err != nil {
		return domain.Resolution{}, err
	}
	if !resolvable(p, action) {
		return domain.Resolution{}, ErrNotResolvable
	}
	r, err := domain.NewResolution(s.d.IDs.New(), payout, action, reason, evidence, by.ID, s.d.Clock.Now())
	if err != nil {
		return domain.Resolution{}, err
	}
	if err := s.d.Resolutions.Insert(ctx, r); err != nil {
		return domain.Resolution{}, err
	}
	s.d.Log.Info("payout resolution requested", "resolution", r.ID, "payout", payout, "action", action, "by", by.ID)
	return r, nil
}

// DecideResolution records the approver's decision and, if approved, carries it out.
// The approver must hold the approver role and differ from the requester.
func (s *Service) DecideResolution(ctx context.Context, by Actor, resolution id.ID, approve bool) (domain.Resolution, error) {
	if s.d.Resolutions == nil {
		return domain.Resolution{}, ErrStaffFlowDisabled
	}
	if !by.can(RolePayoutApprover) {
		return domain.Resolution{}, ErrForbidden
	}
	cur, err := s.d.Resolutions.Get(ctx, resolution)
	if err != nil {
		return domain.Resolution{}, err
	}
	decided, err := cur.Decide(by.ID, approve, s.d.Clock.Now())
	if err != nil {
		return domain.Resolution{}, err
	}
	if err := s.d.Resolutions.Save(ctx, cur, decided); err != nil {
		return domain.Resolution{}, err // including ErrConcurrentUpdate: someone else decided first
	}
	s.d.Log.Info("payout resolution decided", "resolution", resolution, "approved", approve, "by", by.ID)
	if !approve {
		return decided, nil
	}
	err = s.ApplyResolution(ctx, resolution)
	cur, gerr := s.d.Resolutions.Get(ctx, resolution) // report what is recorded, not the stale local copy
	if gerr != nil {
		cur = decided
	}
	return cur, err // an error here leaves it approved (the sweeper retries) or void (it no longer applies)
}

// ApplyResolution carries out an approved resolution. Every step is idempotent, so
// it is safe to call again after a crash or from the sweeper. It re-checks the
// payout's state: a resolution that no longer applies is reported, never forced.
func (s *Service) ApplyResolution(ctx context.Context, resolution id.ID) error {
	r, err := s.d.Resolutions.Get(ctx, resolution)
	if err != nil {
		return err
	}
	switch r.Status {
	case domain.ResolutionApplied:
		return nil
	case domain.ResolutionApproved:
	default:
		return domain.ErrResolutionStatus
	}
	now := s.d.Clock.Now()
	run := func() error {
		switch r.Action {
		case domain.ResolveSettled:
			return s.resolveSettled(ctx, r.Payout, now)
		case domain.ResolveFailed:
			return s.resolveFailed(ctx, r.Payout, now)
		case domain.ResolveReleaseHeld:
			return s.resolveReleaseHeld(ctx, r.Payout, now)
		}
		return nil
	}
	err = run()
	if errors.Is(err, domain.ErrInvalidTransition) && s.reached(ctx, r) {
		// A concurrent caller changed the state first. Run again: the steps are idempotent, so this
		// finishes any journal it still owes before the resolution is recorded as applied.
		err = run()
	}
	if err != nil {
		if errors.Is(err, domain.ErrInvalidTransition) {
			// Close it so it neither retries forever nor blocks a fresh request for the payout.
			s.d.Log.Warn("approved resolution no longer applies; voided", "resolution", r.ID, "payout", r.Payout)
			v, verr := r.MarkVoid()
			if verr != nil {
				return verr
			}
			if serr := s.d.Resolutions.Save(ctx, r, v); serr != nil {
				if !errors.Is(serr, ErrConcurrentUpdate) {
					return serr
				}
				// Someone else closed it first. If they applied it, it took effect.
				if cur, gerr := s.d.Resolutions.Get(ctx, resolution); gerr == nil && cur.Status == domain.ResolutionApplied {
					return nil
				}
			}
			return ErrNotResolvable
		}
		return err
	}
	done, err := r.MarkApplied(s.d.Clock.Now())
	if err != nil {
		return err
	}
	if err := s.d.Resolutions.Save(ctx, r, done); err != nil && !errors.Is(err, ErrConcurrentUpdate) {
		return err
	}
	return nil
}

func (s *Service) resolveSettled(ctx context.Context, payout id.ID, now time.Time) error {
	p, err := s.d.Repo.Get(ctx, payout)
	if err != nil {
		return err
	}
	if p.State != domain.Settled {
		// Staff, not the provider, vouched for this: no provider reference is recorded.
		// The state is re-checked inside the conditional update, so a racing Reconcile cannot slip past.
		if _, err := s.apply(ctx, payout, func(c domain.Payout) (domain.Payout, error) {
			if c.State != domain.Uncertain {
				return c, domain.ErrInvalidTransition // the payout moved on since the request: never force it
			}
			return c.Settle("", now)
		}); err != nil {
			return err
		}
	}
	return s.finishLedger(ctx, payout)
}

func (s *Service) resolveFailed(ctx context.Context, payout id.ID, now time.Time) error {
	p, err := s.d.Repo.Get(ctx, payout)
	if err != nil {
		return err
	}
	if p.State != domain.Failed && p.State != domain.Reversed {
		if _, err := s.apply(ctx, payout, func(c domain.Payout) (domain.Payout, error) {
			if c.State != domain.Uncertain {
				return c, domain.ErrInvalidTransition // e.g. the provider since accepted it: never refund a maybe-success
			}
			return c.Fail("staff_resolved", now)
		}); err != nil {
			return err
		}
	}
	return s.Reverse(ctx, payout)
}

func (s *Service) resolveReleaseHeld(ctx context.Context, payout id.ID, now time.Time) error {
	p, err := s.d.Repo.Get(ctx, payout)
	if err != nil {
		return err
	}
	if p.ReturnRoute == domain.ReleasedFromHold {
		return nil
	}
	if p.ReturnRoute != domain.Parked {
		return domain.ErrInvalidTransition
	}
	// The journal first (idempotent), then the record: a crash between them replays harmlessly.
	if err := s.d.Ledger.ReleaseSuspense(ctx, s.ref(p)); err != nil {
		return err // ErrWalletUnavailable while the wallet is still frozen: stays approved
	}
	_, err = s.apply(ctx, payout, func(c domain.Payout) (domain.Payout, error) { return c.UnparkReturn(now) })
	return err
}

// reached reports whether the payout is already where the resolution would have put it.
func (s *Service) reached(ctx context.Context, r domain.Resolution) bool {
	p, err := s.d.Repo.Get(ctx, r.Payout)
	if err != nil {
		return false
	}
	switch r.Action {
	case domain.ResolveSettled:
		return p.State == domain.Settled
	case domain.ResolveFailed:
		return p.State == domain.Failed || p.State == domain.Reversed
	case domain.ResolveReleaseHeld:
		return p.ReturnRoute == domain.ReleasedFromHold
	}
	return false
}

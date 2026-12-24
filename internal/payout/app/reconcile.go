package app

import (
	"context"
	"errors"

	"github.com/kwegofx/kwegofx/internal/payout/domain"
	"github.com/kwegofx/kwegofx/internal/platform/id"
)

// Reconcile asks the provider what happened to a payout whose outcome is open:
// `uncertain`, `submitting` (stuck) or `submitted` (no settlement yet). Only a
// definitive answer changes anything. "Unknown" and "never heard of it" leave
// the payout exactly as it is: they are not proof that nothing was paid, so
// funds are never released on them. It reports whether the payout was resolved
// or advanced.
func (s *Service) Reconcile(ctx context.Context, payout id.ID) (bool, error) {
	p, err := s.d.Repo.Get(ctx, payout)
	if err != nil {
		return false, err
	}
	if p.State != domain.Uncertain && p.State != domain.Submitting && p.State != domain.Submitted {
		return false, nil
	}
	prov, err := s.d.Providers.For(p.Provider)
	if err != nil {
		return false, err
	}
	lctx, cancel := context.WithTimeout(ctx, s.d.Config.SubmitTimeout)
	defer cancel()
	res, err := prov.Lookup(lctx, p.ClaimKey)
	// A lookup cut by our own shutdown asked nothing: do not back the payout off as if the
	// provider had been consulted. A lookup cut by the job's deadline still backs off, so one
	// hanging payout cannot use up every pass.
	if err == nil || !errors.Is(ctx.Err(), context.Canceled) {
		mctx, mcancel := s.detached(ctx) // bounded: a stuck database must not hold a shutdown open
		defer mcancel()
		if cerr := s.d.Repo.MarkChecked(mctx, p.ID, s.d.Clock.Now()); cerr != nil {
			s.d.Log.Warn("could not record lookup time", "payout", p.ID, "err", cerr)
		}
	}
	if err != nil {
		// No answer is not an answer: nothing changes. It is returned so a provider
		// outage shows up in SweepResult.Errors instead of looking like a quiet pass.
		s.d.Log.Warn("payout lookup failed", "payout", p.ID, "provider", p.Provider, "err", err)
		return false, err
	}
	now := s.d.Clock.Now()
	// A "pending" or "settled" answer that names nothing and cannot be tied to a
	// reference we already hold is not proof: leave the payout as it is.
	nameless := res.Reference == "" && p.ProviderRef == ""
	switch res.Status {
	case LookupSettled:
		if nameless {
			s.d.Log.Warn("provider reported settled without a reference; left unchanged", "payout", p.ID)
			return false, nil
		}
		return true, s.ApplyProviderEvent(ctx, ProviderEvent{Provider: p.Provider, ClaimKey: p.ClaimKey, Settled: true, Reference: res.Reference})
	case LookupFailed:
		return true, s.ApplyProviderEvent(ctx, ProviderEvent{Provider: p.Provider, ClaimKey: p.ClaimKey, Code: res.Code})
	case LookupPending:
		if (p.State != domain.Submitting && p.State != domain.Uncertain) || nameless {
			return false, nil
		}
		_, err = s.apply(ctx, p.ID, func(c domain.Payout) (domain.Payout, error) { return c.Accept(res.Reference, now) })
	default:
		if p.State != domain.Submitting {
			return false, nil
		}
		_, err = s.apply(ctx, p.ID, func(c domain.Payout) (domain.Payout, error) { return c.MarkUncertain(now) })
	}
	if errors.Is(err, domain.ErrInvalidTransition) {
		return false, nil
	}
	return err == nil, err
}

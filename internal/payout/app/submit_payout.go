package app

import (
	"context"
	"errors"

	"github.com/kwegofx/kwegofx/internal/payout/domain"
	"github.com/kwegofx/kwegofx/internal/platform/id"
)

// SubmitPayout sends a reserved payout to its provider, at most once.
//
//  1. Pre-claim checks. A definitive refusal cancels the payout (Release); a
//     transient problem (provider down, lookup error) just leaves it reserved.
//  2. Claim: a conditional `reserved -> submitting` write. Exactly one caller wins.
//  3. The provider call, outside any database transaction, with a timeout.
//  4. Record the outcome. Anything not certain becomes `uncertain`.
func (s *Service) SubmitPayout(ctx context.Context, payout id.ID) error {
	p, err := s.d.Repo.Get(ctx, payout)
	if err != nil {
		return err
	}
	if p.State == domain.Requested || p.State == domain.Reserving { // reservation never completed: finish it first
		if p, err = s.reserve(ctx, p); err != nil {
			return err
		}
	}
	if p.State != domain.Reserved {
		return nil // already claimed, settled or cancelled: nothing to do
	}

	prov, err := s.d.Providers.For(p.Provider)
	if err != nil {
		return err // ErrProviderUnavailable: stay reserved, retry later
	}
	if err := s.d.Eligibility.Check(ctx, p.Party, ActionPayout, p.Amount); err != nil {
		if errors.Is(err, ErrNotEligible) {
			return s.release(ctx, p.ID)
		}
		s.d.Log.Warn("eligibility could not be determined", "payout", p.ID, "err", err)
		return ErrPolicyUnavailable // stay reserved; never cancel on "could not decide"
	}
	b, err := s.d.Beneficiary.Get(ctx, p.Beneficiary)
	switch {
	case errors.Is(err, ErrBeneficiaryNotFound):
		return s.release(ctx, p.ID) // deleted since the request: definitive, like unverified
	case err != nil:
		return err // could not look it up: stay reserved and retry
	case b.Party != p.Party || !b.Verified:
		return s.release(ctx, p.ID)
	}

	if err := ctx.Err(); err != nil {
		return err // cancelled before we started: do not begin an irreversible step
	}
	// A durable claim must always be followed by the provider call, so the claim
	// write itself must not be abandoned by a client disconnect halfway.
	cctx, ccancel := s.detached(ctx)
	defer ccancel()
	claimed, err := s.apply(cctx, p.ID, func(c domain.Payout) (domain.Payout, error) { return c.Claim(s.d.Clock.Now()) })
	if errors.Is(err, domain.ErrInvalidTransition) {
		return nil // another worker holds the claim
	}
	if err != nil {
		return detachedError{err}
	}

	res := s.callProvider(ctx, prov, claimed, b.Destination)
	return s.record(ctx, claimed.ID, res)
}

func (s *Service) callProvider(ctx context.Context, prov PayoutProvider, p domain.Payout, dest Destination) SubmitResult {
	// Keep the caller's values but not its cancellation: if we are shutting
	// down mid-call we still want to learn and record the outcome.
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.d.Config.SubmitTimeout)
	defer cancel()
	res, err := prov.Submit(cctx, SubmitRequest{ClaimKey: p.ClaimKey, Amount: p.Amount, Destination: dest})
	if err != nil {
		s.d.Log.Warn("payout provider call ended without a certain outcome",
			"payout", p.ID, "provider", p.Provider, "timeout", errors.Is(err, context.DeadlineExceeded), "err", err)
		return SubmitResult{Outcome: Unknown}
	}
	if res.Outcome == Accepted && res.Reference == "" {
		// An acceptance with nothing to cross-check it against is not proof: fail closed.
		s.d.Log.Warn("payout provider accepted without a reference", "payout", p.ID, "provider", p.Provider)
		return SubmitResult{Outcome: Unknown}
	}
	return res
}

func (s *Service) record(ctx context.Context, payout id.ID, res SubmitResult) error {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.d.Config.RecordTimeout)
	defer cancel()
	now := s.d.Clock.Now()
	var fn func(domain.Payout) (domain.Payout, error)
	switch res.Outcome {
	case Accepted:
		fn = func(c domain.Payout) (domain.Payout, error) { return c.Accept(res.Reference, now) }
	case Rejected:
		fn = func(c domain.Payout) (domain.Payout, error) {
			return c.Fail(codeOr(res.Code, "provider_rejected"), now)
		}
	default: // Unknown, or any value we do not recognise: fail closed
		fn = func(c domain.Payout) (domain.Payout, error) { return c.MarkUncertain(now) }
	}
	_, err := s.apply(rctx, payout, fn)
	switch {
	case errors.Is(err, domain.ErrInvalidTransition):
		// A webhook already moved it on; the newer state wins. But if the two answers
		// contradict each other a human must see it.
		cur, gerr := s.d.Repo.Get(rctx, payout)
		if gerr != nil {
			return detachedError{gerr}
		}
		if contradicts(res.Outcome, cur.State) {
			s.d.Log.Error("provider reply contradicts recorded state", "payout", payout, "state", cur.State)
			return detachedError{ErrConflictingOutcome}
		}
		return nil
	case err != nil:
		return detachedError{err} // stays `submitting`; the sweeper reconciles it
	}
	if res.Outcome == Rejected {
		return s.Reverse(ctx, payout)
	}
	return nil
}

// contradicts reports whether a synchronous provider answer is incompatible with
// a state already recorded (usually by a webhook that arrived first).
func contradicts(o Outcome, st domain.State) bool {
	switch o {
	case Rejected:
		return st == domain.Settled
	case Accepted:
		return st == domain.Failed || st == domain.Reversed
	}
	return false
}

func codeOr(c, fallback string) string {
	if c == "" {
		return fallback
	}
	return c
}

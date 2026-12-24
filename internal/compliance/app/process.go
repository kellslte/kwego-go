package app

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"

	"github.com/kwegofx/kwegofx/internal/compliance/domain"
	"github.com/kwegofx/kwegofx/internal/platform/id"
)

// Process asks screening and the provider about a submitted case and records the result.
// Safe to call repeatedly and concurrently: the provider reference is the case id, and the save
// is optimistic.
func (s *Service) Process(ctx context.Context, cid id.ID) (domain.Case, error) {
	c, sealed, err := s.store.GetCase(ctx, cid)
	if err != nil {
		return domain.Case{}, err
	}
	if c.Status != domain.Submitted {
		return c, nil
	}
	raw, err := s.sealer.Open(sealed, aad(cid))
	if err != nil {
		return domain.Case{}, err
	}
	var sub domain.Submission
	if err := json.Unmarshal(raw, &sub); err != nil {
		return domain.Case{}, err
	}
	outcome, reason := domain.Verified, ""
	assured := c.AssuredTier
	if assured == 0 {
		res, err := s.kyc.Verify(ctx, VerifyRequest{Ref: c.ProviderRef, Target: c.Target, Sub: sub, Session: c.ProviderSession})
		if err != nil {
			return domain.Case{}, err
		}
		if res.Outcome == domain.Pending && res.Session != "" && c.ProviderSession != "" && res.Session != c.ProviderSession {
			res = Result{Outcome: domain.Review, Reason: "provider_session_changed"} // a stored session never changes
		}
		if res.Outcome == domain.Pending {
			return s.keepWaiting(ctx, c, res)
		}
		outcome, reason = res.Outcome, res.Reason
		assured = max(res.Assured, domain.Tier1)
		if reason != "" && !reasonRe.MatchString(reason) {
			reason = "unrecognised_reason" // provider text is never stored; only a short code is
		}
		switch outcome {
		case domain.Verified, domain.Failed, domain.Review:
		default:
			outcome, reason = domain.Review, "unrecognised_provider_status" // fail closed to a person
		}
	}
	if outcome == domain.Verified {
		// Screening runs after identity is confirmed. Unwired or failing screening leaves the
		// case waiting (it is retried), never approved.
		clear, serr := s.screen.Screen(ctx, c.ProviderRef, sub)
		switch {
		case errors.Is(serr, ErrScreeningManual):
			outcome, reason = domain.Review, "screening_manual"
		case serr != nil:
			if c.AssuredTier == 0 {
				// Remember the identity answer so retries only repeat screening, not the paid
				// provider lookup. Best effort: if this save loses, the next sweep asks again.
				c.AssuredTier = assured // the reason code is not kept: a retry says only that a person is needed
				_ = s.store.SaveProgress(ctx, c)
			}
			return domain.Case{}, serr
		case !clear:
			outcome, reason = domain.Review, "screening_hit"
		case assured < c.Target:
			// The provider's checks stop short of the tier asked for (for Tier 2: no document and
			// address verification configured), so a person checks the rest.
			outcome, reason = domain.Review, cmp.Or(reason, "tier_two_manual_check") // the provider may say why
		}
	}
	now := s.clk.Now()
	next, err := c.Apply(outcome, reason, now)
	if err != nil {
		return domain.Case{}, err
	}
	action, raise := "sent_to_review", domain.Tier0
	switch next.Status {
	case domain.Approved:
		action, raise = "approved", c.Target
	case domain.Rejected:
		action = "rejected"
	}
	if err := s.store.SaveCase(ctx, c, next, Event{Party: c.Party, Case: &c.ID, Action: action, Detail: reason, At: now}, raise); err != nil {
		if errors.Is(err, domain.ErrConcurrent) {
			got, _, gerr := s.store.GetCase(ctx, cid)
			return got, gerr
		}
		return domain.Case{}, err
	}
	next.Version++
	return next, nil
}

// keepWaiting stores a hosted provider's session and link (so a retry resumes the same session
// instead of opening another) and leaves the case submitted for the next sweep. An empty field in
// the answer means "unchanged": a provider polling an existing session need not repeat the link.
func (s *Service) keepWaiting(ctx context.Context, c domain.Case, res Result) (domain.Case, error) {
	session, link := c.ProviderSession, c.ActionURL
	if res.Session != "" {
		session = res.Session
	}
	if res.ActionURL != "" {
		link = res.ActionURL
	}
	if session == c.ProviderSession && link == c.ActionURL {
		return c, nil
	}
	cid := c.ID
	c.ProviderSession, c.ActionURL = session, link
	if err := s.store.SaveProgress(ctx, c); err != nil {
		if errors.Is(err, domain.ErrConcurrent) {
			// Another call stored its session first: hand back THAT one, never our unsaved
			// session (the customer must be sent to the link we will actually poll).
			got, _, gerr := s.store.GetCase(ctx, cid)
			return got, gerr
		}
		return domain.Case{}, err
	}
	c.Version++
	return c, nil
}

// Sweep retries cases still waiting on a provider.
func (s *Service) Sweep(ctx context.Context) error {
	// A modest batch: each case is stamped as it is claimed, and a slow provider must not make
	// the job time out with many cases claimed but untouched.
	cs, err := s.store.Submitted(ctx, 50)
	if err != nil {
		return err
	}
	var first error
	for _, c := range cs {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if _, err := s.Process(ctx, c.ID); err != nil && first == nil {
			first = err
		}
	}
	return first
}

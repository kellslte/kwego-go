package app

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/kwegofx/kwegofx/internal/compliance/domain"
	"github.com/kwegofx/kwegofx/internal/platform/id"
)

// Refusal is a recorded screening refusal of a hand approval.
type Refusal struct {
	Seq    int64
	Reason string
	At     time.Time
}

// refusalShelfLife: an accepted refusal says what screening answered then. Older, the answer
// may be about a different listing, so it must be shown again.
const refusalShelfLife = 72 * time.Hour

type manualPayload struct {
	Approve bool `json:"approve"`
	// Version is the version of the case the two people decided on. Nothing changes a case in
	// review, so a different version means they decided about something else.
	Version int64 `json:"version"`
	// Overrule names the screening answer the two people accept for an approval: "screening_hit"
	// (they judge the match false) or "screening_manual" (they screened the party themselves).
	Overrule string `json:"overrule,omitempty"`
	// Refusal is the recorded refusal whose answer is accepted; 0 when it is the case's reason.
	Refusal int64 `json:"refusal,omitempty"`
}

var overrules = []string{"screening_hit", "screening_manual"}

// RequestManualDecision asks for a case in review to be approved or rejected; a different person
// with the decide permission must agree. overrule is empty unless the approvers accept a
// screening answer they have been shown, see manualPayload.
func (s *Service) RequestManualDecision(ctx context.Context, actor, cid id.ID, approve bool, overrule, reason string) (id.ID, error) {
	if err := s.auth.Can(ctx, actor, PermManualRequest); err != nil {
		return id.ID{}, ErrForbidden
	}
	c, _, err := s.store.GetCase(ctx, cid)
	if err != nil {
		return id.ID{}, err
	}
	if c.Status != domain.ManualReview {
		return id.ID{}, domain.ErrNotReviewable
	}
	p := manualPayload{Approve: approve, Version: c.Version, Overrule: overrule}
	if overrule != "" {
		latest, err := s.store.LatestRefusal(ctx, cid)
		if err != nil {
			return id.ID{}, err
		}
		if latest.Reason == overrule && s.fresh(latest) {
			p.Refusal = latest.Seq // the answer accepted is the one shown
		}
	}
	if err := s.admissible(ctx, c, p); errors.Is(err, ErrStaleApproval) {
		return id.ID{}, domain.ErrInvalid
	} else if err != nil {
		return id.ID{}, err
	}
	b, _ := json.Marshal(p)
	return s.appr.Request(ctx, actor, KindManual, cid.String(), b, reason)
}

// ValidateManual is the approval kind's request-time check of shape. What the payload may do to
// a case is decided by admissible, when it is applied.
func (s *Service) ValidateManual(subject string, raw []byte) error {
	var p manualPayload
	if _, err := id.Parse(subject); err != nil || json.Unmarshal(raw, &p) != nil || p.Version <= 0 {
		return domain.ErrInvalid
	}
	if p.Refusal < 0 || (p.Overrule != "" && (!p.Approve || !slices.Contains(overrules, p.Overrule))) || (p.Refusal > 0 && p.Overrule == "") {
		return domain.ErrInvalid
	}
	return nil
}

// admissible holds every rule on what a decision may do to a case, wherever it was raised: the
// case is in review at the version decided on, and an approval accepts exactly the screening
// answer last shown, if any: the latest recent refusal, else the case's own screening reason.
// So asking the lists again never gets past an answer shown, and an old acceptance never covers
// a newer answer.
func (s *Service) admissible(ctx context.Context, c domain.Case, p manualPayload) error {
	if c.Status != domain.ManualReview || p.Version != c.Version {
		return ErrStaleApproval
	}
	if !p.Approve {
		if p.Overrule != "" || p.Refusal != 0 {
			return ErrStaleApproval
		}
		return nil
	}
	latest, err := s.store.LatestRefusal(ctx, c.ID)
	if err != nil {
		return err
	}
	switch {
	case latest.Seq > 0 && s.fresh(latest):
		if p.Refusal != latest.Seq || p.Overrule != latest.Reason {
			return ErrStaleApproval
		}
	case slices.Contains(overrules, c.Reason):
		if p.Overrule != c.Reason || p.Refusal != 0 {
			return ErrStaleApproval
		}
	case p.Overrule != "" || p.Refusal != 0:
		return ErrStaleApproval // accepts an answer nobody was shown
	}
	return nil
}

// fresh reports whether a refusal is recent enough to be accepted. A stale one no longer binds:
// the case's own reason does, and screening is asked again at application.
func (s *Service) fresh(r Refusal) bool { return s.clk.Now().Sub(r.At) <= refusalShelfLife }

// screenForApproval asks screening before any hand approval: a case can reach review before
// screening ran, or before a listing. Only the answer the approvers said they accept passes;
// unwired or failing screening approves no one.
func (s *Service) screenForApproval(ctx context.Context, c domain.Case, sealed, overrule string) error {
	raw, err := s.sealer.Open(sealed, aad(c.ID))
	if err != nil {
		return err
	}
	var sub domain.Submission
	if err := json.Unmarshal(raw, &sub); err != nil {
		return err
	}
	clear, err := s.screen.Screen(ctx, c.ProviderRef, sub)
	switch {
	case errors.Is(err, ErrScreeningManual):
		if overrule != "screening_manual" {
			return errScreeningUnshown
		}
	case err != nil:
		return err
	case !clear:
		if overrule != "screening_hit" {
			return ErrScreeningHit
		}
	}
	return nil
}

// ApplyManual runs after the second person agreed. Idempotent: applying the same request again
// once it took effect is a no-op.
func (s *Service) ApplyManual(ctx context.Context, requestID, approver id.ID, subject string, raw []byte) error {
	cid, err := id.Parse(subject)
	if err != nil {
		return domain.ErrInvalid
	}
	var p manualPayload
	if err := json.Unmarshal(raw, &p); err != nil {
		return domain.ErrInvalid
	}
	c, sealed, err := s.store.GetCase(ctx, cid)
	if err != nil {
		return err
	}
	// Decided already: done if by this request, otherwise this one decided something else.
	decided := func() error {
		applied, err := s.store.RequestApplied(ctx, requestID)
		if err != nil {
			return err
		}
		if !applied {
			return ErrStaleApproval
		}
		return nil
	}
	if c.Status == domain.Approved || c.Status == domain.Rejected {
		return decided()
	}
	// Refused once, refused for good: asking the lists again must not be how it gets through.
	if reason, err := s.store.RequestRefused(ctx, requestID); err != nil {
		return err
	} else if reason != "" {
		return screeningRefusal{reason}
	}
	if err := s.admissible(ctx, c, p); err != nil {
		return err
	}
	now := s.clk.Now()
	next, err := c.Decide(p.Approve, now)
	if err != nil {
		return err
	}
	action, raise := "rejected", domain.Tier0
	if p.Approve {
		err := s.screenForApproval(ctx, c, sealed, p.Overrule)
		var refused screeningRefusal
		if errors.As(err, &refused) {
			// Show the reviewers, without replacing the case's own reason (still outstanding), so
			// a new request can accept it. If this write fails the request still ends here, but a
			// concurrent run of it is not stopped: its own screening answer is then the outcome.
			save, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			if aerr := s.store.RecordRefusal(save, Event{Party: c.Party, Case: &cid, RequestID: &requestID, Actor: &approver, Action: "approval_refused", Detail: refused.reason, At: now}); aerr != nil {
				if applied, _ := s.store.RequestApplied(save, requestID); applied {
					return nil // a concurrent run of this request decided the case
				}
				return errors.Join(err, aerr)
			}
			// A request has one outcome (the database holds it): if a concurrent run of this
			// request decided the case first, that is what happened.
			if applied, aerr := s.store.RequestApplied(save, requestID); aerr != nil {
				return aerr // retried: the retry finds out what happened
			} else if applied {
				return nil
			}
		}
		if err != nil {
			return err
		}
		action, raise = "approved", c.Target
	}
	detail := "manual"
	if p.Overrule != "" {
		detail = "manual_" + p.Overrule // the trail shows a screening answer was accepted
	}
	err = s.store.SaveCase(ctx, c, next, Event{Party: c.Party, Case: &cid, RequestID: &requestID, Actor: &approver, Action: action, Detail: detail, At: now}, raise)
	if err != nil && !errors.Is(err, domain.ErrConcurrent) {
		// A concurrent run of this request may have been refused: the database then refuses
		// this outcome, and the refusal is the answer.
		if reason, rerr := s.store.RequestRefused(ctx, requestID); rerr == nil && reason != "" {
			return screeningRefusal{reason}
		}
	}
	if errors.Is(err, domain.ErrConcurrent) {
		got, _, gerr := s.store.GetCase(ctx, cid)
		if gerr != nil {
			return errors.Join(err, gerr)
		}
		if got.Status == domain.Approved || got.Status == domain.Rejected {
			return decided()
		}
	}
	return err
}

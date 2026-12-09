package domain

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kwegofx/kwegofx/internal/platform/id"
)

// Resolution is a staff decision on a payout the system cannot resolve alone:
// an `uncertain` payout (it was paid, or it was not) or funds parked in suspense.
// It needs two different people: one requests, another approves (four-eyes).
type Resolution struct {
	ID          id.ID
	Payout      id.ID
	Action      ResolutionAction
	Reason      string // why, in the requester's words; never customer personal data
	Evidence    string // where the requester verified it, e.g. a provider dashboard reference
	RequestedBy id.ID
	RequestedAt time.Time
	Status      ResolutionStatus
	DecidedBy   *id.ID
	DecidedAt   *time.Time
	AppliedAt   *time.Time
	Version     int64
}

type ResolutionAction string

const (
	ResolveSettled     ResolutionAction = "settled"          // the provider paid it
	ResolveFailed      ResolutionAction = "failed"           // the provider did not pay it: return the funds
	ResolveReleaseHeld ResolutionAction = "release_suspense" // move parked funds to the customer's wallet
)

type ResolutionStatus string

const (
	ResolutionOpen     ResolutionStatus = "open"
	ResolutionApproved ResolutionStatus = "approved"
	ResolutionRejected ResolutionStatus = "rejected"
	ResolutionApplied  ResolutionStatus = "applied"
	ResolutionVoid     ResolutionStatus = "void" // approved, but the payout moved on first: never applied, frees the payout for a new request
)

var (
	ErrBadResolution    = errors.New("payout: invalid resolution")
	ErrSameActor        = errors.New("payout: the approver must differ from the requester")
	ErrResolutionStatus = errors.New("payout: resolution is not in a state that allows this")
)

const maxText = 500

// NewResolution validates and builds an open resolution.
func NewResolution(rid, payout id.ID, action ResolutionAction, reason, evidence string, by id.ID, now time.Time) (Resolution, error) {
	reason, evidence = strings.TrimSpace(reason), strings.TrimSpace(evidence)
	switch {
	case rid == (id.ID{}) || payout == (id.ID{}) || by == (id.ID{}):
		return Resolution{}, fmt.Errorf("%w: missing id", ErrBadResolution)
	case action != ResolveSettled && action != ResolveFailed && action != ResolveReleaseHeld:
		return Resolution{}, fmt.Errorf("%w: unknown action %q", ErrBadResolution, action)
	case reason == "" || evidence == "":
		return Resolution{}, fmt.Errorf("%w: a reason and evidence are required", ErrBadResolution)
	case len(reason) > maxText || len(evidence) > maxText:
		return Resolution{}, fmt.Errorf("%w: reason and evidence are limited to %d characters", ErrBadResolution, maxText)
	}
	return Resolution{ID: rid, Payout: payout, Action: action, Reason: reason, Evidence: evidence,
		RequestedBy: by, RequestedAt: now, Status: ResolutionOpen}, nil
}

// Decide records the approver's decision. Only an open resolution can be decided,
// and never by the person who requested it.
func (r Resolution) Decide(by id.ID, approve bool, now time.Time) (Resolution, error) {
	if by == (id.ID{}) {
		return Resolution{}, fmt.Errorf("%w: missing approver", ErrBadResolution)
	}
	if by == r.RequestedBy {
		return Resolution{}, ErrSameActor
	}
	if r.Status != ResolutionOpen {
		return Resolution{}, fmt.Errorf("%w: %s", ErrResolutionStatus, r.Status)
	}
	r.DecidedBy, r.DecidedAt = &by, &now
	r.Status = ResolutionRejected
	if approve {
		r.Status = ResolutionApproved
	}
	return r, nil
}

// MarkApplied records that an approved resolution has been carried out.
func (r Resolution) MarkApplied(now time.Time) (Resolution, error) {
	if r.Status != ResolutionApproved {
		return Resolution{}, fmt.Errorf("%w: %s", ErrResolutionStatus, r.Status)
	}
	r.Status, r.AppliedAt = ResolutionApplied, &now
	return r, nil
}

// MarkVoid closes an approved resolution that no longer applies because the payout
// moved on before it could be carried out. Nothing was changed on the payout.
func (r Resolution) MarkVoid() (Resolution, error) {
	if r.Status != ResolutionApproved {
		return Resolution{}, fmt.Errorf("%w: %s", ErrResolutionStatus, r.Status)
	}
	r.Status = ResolutionVoid
	return r, nil
}

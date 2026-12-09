// Package domain is the four-eyes change request: one person asks, a different person decides.
package domain

import (
	"errors"
	"strings"
	"time"

	"github.com/kwegofx/kwegofx/internal/platform/id"
)

type Status string

const (
	Pending  Status = "pending"
	Approved Status = "approved" // decided yes, owner not yet applied
	Applied  Status = "applied"
	Rejected Status = "rejected"
	Expired  Status = "expired"
	// ApplyFailed is terminal: the owner could not apply an approved change in time (or at all).
	// A stale approval must never be applied later, so it ends and the subject is freed.
	ApplyFailed Status = "apply_failed"
)

// An approved change must be applied soon or not at all: the world it was approved against moves.
const (
	ApplyWindow      = time.Hour
	MaxApplyAttempts = 5
)

var (
	ErrInvalid     = errors.New("approval: invalid request")
	ErrSamePerson  = errors.New("approval: the requester cannot decide their own request")
	ErrNotPending  = errors.New("approval: request is not pending")
	ErrExpired     = errors.New("approval: request has expired")
	ErrNotApproved = errors.New("approval: request is not approved")
)

type Request struct {
	ID          id.ID
	Kind        string
	Subject     string // what is being changed, e.g. a control key or a party id
	Payload     []byte // JSON, owned and interpreted by the kind's applier
	Reason      string
	RequestedBy id.ID
	RequestedAt time.Time
	ExpiresAt   time.Time
	Status      Status
	DecidedBy   *id.ID
	DecidedAt   *time.Time
	Note        string
	AppliedAt   *time.Time
	Version     int64
}

func New(rid id.ID, kind, subject string, payload []byte, reason string, by id.ID, now time.Time, ttl time.Duration) (Request, error) {
	reason = strings.TrimSpace(reason)
	if kind == "" || subject == "" || len(subject) > 200 || len(payload) == 0 || reason == "" || len(reason) > 1000 || by == (id.ID{}) || ttl <= 0 {
		return Request{}, ErrInvalid
	}
	return Request{ID: rid, Kind: kind, Subject: subject, Payload: payload, Reason: reason, RequestedBy: by,
		RequestedAt: now, ExpiresAt: now.Add(ttl), Status: Pending}, nil
}

// Decide records the second person's answer. The order of checks matters: a finished request is
// never reopened, an expired one cannot be approved, and the requester can never decide.
func (r Request) Decide(by id.ID, approve bool, note string, now time.Time) (Request, error) {
	if r.Status != Pending {
		return Request{}, ErrNotPending
	}
	if by == r.RequestedBy {
		return Request{}, ErrSamePerson
	}
	if !now.Before(r.ExpiresAt) {
		return Request{}, ErrExpired
	}
	r.DecidedBy, r.DecidedAt, r.Note = &by, &now, strings.TrimSpace(note)
	r.Status = Rejected
	if approve {
		r.Status = Approved
	}
	return r, nil
}

// Expire turns a stale pending request into a terminal one.
func (r Request) Expire(now time.Time) (Request, bool) {
	if r.Status != Pending || now.Before(r.ExpiresAt) {
		return r, false
	}
	r.Status = Expired
	return r, true
}

// MarkApplied is called once the owning context has made the change.
func (r Request) MarkApplied(now time.Time) (Request, error) {
	if r.Status != Approved {
		return Request{}, ErrNotApproved
	}
	r.Status, r.AppliedAt = Applied, &now
	return r, nil
}

// Abandon ends an approved request that could not be applied. Only approved requests can.
func (r Request) Abandon() (Request, error) {
	if r.Status != Approved {
		return Request{}, ErrNotApproved
	}
	r.Status = ApplyFailed
	return r, nil
}

// ApplyOverdue reports whether an approved request has waited past ApplyWindow since its decision.
func (r Request) ApplyOverdue(now time.Time) bool {
	return r.Status == Approved && r.DecidedAt != nil && !now.Before(r.DecidedAt.Add(ApplyWindow))
}

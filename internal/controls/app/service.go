// Package app reads and changes runtime controls. Reads fail closed; money-affecting loosening
// goes through four-eyes approval; every change is audited and can be rolled back.
package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/kwegofx/kwegofx/internal/controls/domain"
	"github.com/kwegofx/kwegofx/internal/platform/clock"
	"github.com/kwegofx/kwegofx/internal/platform/id"
)

var (
	ErrForbidden = errors.New("controls: not permitted")
	ErrReason    = errors.New("controls: a reason of 1 to 1000 characters is required")
	ErrNoHistory = errors.New("controls: nothing to roll back to")
	ErrChanged   = errors.New("controls: the value changed while you were deciding; look again")
)

const (
	PermRequest  = "controls.change.request"
	ApprovalKind = "controls.set"
)

type Change struct {
	Key, Old, New, Reason string
	Actor                 id.ID
	ApprovedBy            *id.ID
	RequestID             *id.ID
	At                    time.Time
}

type Store interface {
	// Value returns the stored value, or ok=false when never set.
	Value(ctx context.Context, key string) (value string, ok bool, err error)
	// Apply sets the value and appends history in one locked transaction. old is read under the
	// lock (def is the starting value when the row is new). If c.Old is set and differs from the
	// locked value, nothing is written and ErrChanged returns (a tightening judged on a stale read
	// could otherwise loosen). A request id already applied is a no-op returning applied=false.
	Apply(ctx context.Context, c Change, def string) (applied bool, err error)
	History(ctx context.Context, key string, limit int) ([]Change, error)
	// Applied reports whether a change carried by this approval request already took effect.
	Applied(ctx context.Context, requestID id.ID) (bool, error)
}

type Authorizer interface {
	Can(ctx context.Context, actor id.ID, perm string) error
}

// Approvals is the four-eyes workflow, narrowed to what controls need.
type Approvals interface {
	Request(ctx context.Context, actor id.ID, kind, subject string, payload []byte, reason string) (requestID id.ID, err error)
}

type Service struct {
	reg   domain.Registry
	store Store
	auth  Authorizer
	appr  Approvals
	clk   clock.Clock
}

func New(reg domain.Registry, s Store, a Authorizer, ap Approvals, clk clock.Clock) *Service {
	return &Service{reg: reg, store: s, auth: a, appr: ap, clk: clk}
}

// Value is the current value, or the default. Unknown keys and storage errors are errors; the
// typed readers below turn those into the CLOSED state.
func (s *Service) Value(ctx context.Context, key string) (string, error) {
	d, err := s.reg.Get(key)
	if err != nil {
		return "", err
	}
	v, ok, err := s.store.Value(ctx, key)
	if err != nil {
		return "", err
	}
	if !ok {
		return d.Default, nil
	}
	return v, nil
}

// Enabled reads a bool control. Any problem reads as the control's closed state, so a broken
// store can never open a capability.
func (s *Service) Enabled(ctx context.Context, key string) bool {
	d, err := s.reg.Get(key)
	if err != nil || d.Type != domain.Bool {
		return false
	}
	v, err := s.Value(ctx, key)
	if err != nil {
		return d.ClosedBool
	}
	return v == "true"
}

// Int reads an int control; ok=false on any problem (callers treat that as refusal).
func (s *Service) Int(ctx context.Context, key string) (int64, bool) {
	d, err := s.reg.Get(key)
	if err != nil || d.Type != domain.Int {
		return 0, false
	}
	v, err := s.Value(ctx, key)
	if err != nil {
		return 0, false
	}
	n, err := strconv.ParseInt(v, 10, 64)
	return n, err == nil
}

// Result says what Set did: applied now, or waiting for a second person.
type Result struct {
	Applied   bool
	RequestID *id.ID
}

type payload struct {
	Key   string `json:"key"`
	Value string `json:"value"`
	// From is the value the requester and the approver both saw. The change applies only if the
	// control still holds it: an approval is never a licence to overwrite something decided since
	// (an incident tightening, for instance).
	From string `json:"from"`
}

// stale is an owner error that no retry can fix, so the approval ends instead of waiting around.
type stale struct{ error }

func (stale) Permanent() bool { return true }

// Set changes a control. Non-money controls and tightening changes apply immediately (audited);
// loosening a money-affecting control opens a four-eyes request instead.
func (s *Service) Set(ctx context.Context, actor id.ID, key, value, reason string) (Result, error) {
	if err := s.auth.Can(ctx, actor, PermRequest); err != nil {
		return Result{}, ErrForbidden
	}
	if r := strings.TrimSpace(reason); r == "" || len(r) > 1000 {
		return Result{}, ErrReason
	}
	d, err := s.reg.Get(key)
	if err != nil {
		return Result{}, err
	}
	next, err := d.Canonical(value)
	if err != nil {
		return Result{}, err
	}
	cur, err := s.Value(ctx, key)
	if err != nil {
		return Result{}, err
	}
	if cur == next {
		return Result{Applied: true}, nil
	}
	if d.MoneyAffecting && !d.Restrictive(cur, next) {
		b, _ := json.Marshal(payload{Key: key, Value: next, From: cur})
		rid, err := s.appr.Request(ctx, actor, ApprovalKind, key, b, reason)
		if err != nil {
			return Result{}, err
		}
		return Result{RequestID: &rid}, nil
	}
	_, err = s.store.Apply(ctx, Change{Key: key, Old: cur, New: next, Reason: reason, Actor: actor, At: s.clk.Now()}, d.Default)
	return Result{Applied: err == nil}, err
}

// Rollback sets a control back to what it was before its latest change, through the same rules.
func (s *Service) Rollback(ctx context.Context, actor id.ID, key, reason string) (Result, error) {
	if _, err := s.reg.Get(key); err != nil {
		return Result{}, err
	}
	h, err := s.store.History(ctx, key, 1)
	if err != nil {
		return Result{}, err
	}
	if len(h) == 0 {
		return Result{}, ErrNoHistory
	}
	return s.Set(ctx, actor, key, h[0].Old, reason)
}

// Validate is the approval kind's request-time check.
func (s *Service) Validate(subject string, raw []byte) error {
	p, err := decode(raw)
	if err != nil {
		return err
	}
	if p.Key != subject {
		return domain.ErrBadValue
	}
	d, err := s.reg.Get(p.Key)
	if err != nil {
		return err
	}
	if _, err := d.Canonical(p.Value); err != nil {
		return err
	}
	_, err = d.Canonical(p.From)
	return err
}

func decode(raw []byte) (payload, error) {
	var p payload
	if err := json.Unmarshal(raw, &p); err != nil {
		return payload{}, domain.ErrBadValue
	}
	return p, nil
}

// ApplyApproved is what the approval workflow calls once the second person agreed. It is
// idempotent on the request id (the store refuses a second application).
func (s *Service) ApplyApproved(ctx context.Context, requestID id.ID, requestedBy, approvedBy id.ID, raw []byte, reason string) error {
	p, err := decode(raw)
	if err != nil {
		return err
	}
	d, err := s.reg.Get(p.Key)
	if err != nil {
		return err
	}
	next, err := d.Canonical(p.Value)
	if err != nil {
		return err
	}
	from, err := d.Canonical(p.From)
	if err != nil {
		return stale{err} // a request without a valid "from" cannot be applied safely
	}
	if requestedBy == approvedBy {
		return stale{errors.New("controls: requester and approver are the same person")}
	}
	_, err = s.store.Apply(ctx, Change{Key: p.Key, Old: from, New: next, Reason: reason, Actor: requestedBy, ApprovedBy: &approvedBy, RequestID: &requestID, At: s.clk.Now()}, d.Default)
	if errors.Is(err, ErrChanged) {
		return stale{err}
	}
	return err
}

func (s *Service) History(ctx context.Context, key string, limit int) ([]Change, error) {
	if _, err := s.reg.Get(key); err != nil {
		return nil, err
	}
	return s.store.History(ctx, key, limit)
}

// LimitKey names the per-transaction limit for a KYC tier and currency (minor units).
func LimitKey(action string, tier int, currency string) string {
	return fmt.Sprintf("%s.limit.t%d.%s", action, tier, strings.ToLower(currency))
}

// LimitDefinitions are the limit controls for the given actions, tiers and currencies. Every one
// defaults to 0, which eligibility reads as "nothing allowed": limits are opened deliberately,
// raising one needs a second person, lowering one does not.
func LimitDefinitions(actions []string, tiers []int, currencies []string) []domain.Definition {
	var out []domain.Definition
	for _, a := range actions {
		for _, t := range tiers {
			for _, c := range currencies {
				out = append(out, domain.Definition{
					Key: LimitKey(a, t, c), Type: domain.Int, Default: "0", MoneyAffecting: true, Min: 0, Max: 1_000_000_000_000,
					Description: fmt.Sprintf("Largest single %s for KYC tier %d in %s, in minor units; 0 means none allowed.", a, t, strings.ToUpper(c)),
				})
			}
		}
	}
	return out
}

// AppliedByRequest reports whether the approved request already changed a control.
func (s *Service) AppliedByRequest(ctx context.Context, requestID id.ID) (bool, error) {
	return s.store.Applied(ctx, requestID)
}

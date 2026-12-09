// Package app is the four-eyes workflow. Owning contexts register a Kind (who may ask, who may
// decide, how long it stays open, how to apply it); this package never knows what a change means.
package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/kwegofx/kwegofx/internal/approval/domain"
	"github.com/kwegofx/kwegofx/internal/platform/clock"
	"github.com/kwegofx/kwegofx/internal/platform/id"
)

var (
	ErrNotFound         = errors.New("approval: not found")
	ErrUnknownKind      = errors.New("approval: unknown kind")
	ErrForbidden        = errors.New("approval: not permitted")
	ErrAlreadyOpen      = errors.New("approval: a request for this subject is already open")
	ErrConcurrentUpdate = errors.New("approval: the request changed underneath us")
	ErrApplyAbandoned   = errors.New("approval: the approved change could not be applied in time and was abandoned; ask again")
)

// permanent is implemented by an owner's error that no retry can fix (for example "the value
// changed since this was approved"): the request is abandoned at once.
type permanent interface{ Permanent() bool }

// Request is the change request as owners see it (they apply it; they never build one).
type Request = domain.Request

// Applier makes the approved change in the owning context. It MUST be idempotent on r.ID: it can
// be called again after a crash or a lost race, and must then change nothing a second time.
type Applier interface {
	Apply(ctx context.Context, r Request) error
}

// Kind is registered once at start-up by the context that owns the change.
type Kind struct {
	Name        string
	RequestPerm string // permission the asker needs
	DecidePerm  string // permission the decider needs (a different role)
	TTL         time.Duration
	// Validate runs at request time so garbage never reaches a decider.
	Validate func(subject string, payload []byte) error
	Applier  Applier
}

// Authorizer says whether a staff member holds a permission right now.
type Authorizer interface {
	Can(ctx context.Context, actor id.ID, perm string) error
}

type Event struct {
	Actor  *id.ID
	Action string
	Note   string
	At     time.Time
}

type Store interface {
	Insert(ctx context.Context, r domain.Request, e Event) error // ErrAlreadyOpen
	Get(ctx context.Context, rid id.ID) (domain.Request, error)
	// Save is optimistic (version) and writes the event in the same transaction.
	Save(ctx context.Context, before, after domain.Request, e Event) error // ErrConcurrentUpdate
	AddEvent(ctx context.Context, rid id.ID, e Event) error
	// RecordApplyFailure counts a failed attempt and logs it in one transaction.
	RecordApplyFailure(ctx context.Context, rid id.ID, e Event) (attempts int, err error)
	Events(ctx context.Context, rid id.ID) ([]Event, error)
	Open(ctx context.Context, limit int) ([]domain.Request, error) // pending + approved
}

type Service struct {
	store Store
	auth  Authorizer
	clk   clock.Clock
	ids   id.Generator
	kinds map[string]Kind
	log   *slog.Logger
}

// WithLogger sets where failed applies are logged (request id, kind and error; never the payload).
func (s *Service) WithLogger(l *slog.Logger) *Service { s.log = l; return s }

func New(store Store, auth Authorizer, clk clock.Clock, ids id.Generator, kinds ...Kind) (*Service, error) {
	m := map[string]Kind{}
	for _, k := range kinds {
		if k.Name == "" || k.RequestPerm == "" || k.DecidePerm == "" || k.RequestPerm == k.DecidePerm || k.TTL <= 0 || k.Applier == nil {
			return nil, fmt.Errorf("approval: kind %q is incomplete (it needs distinct request and decide permissions)", k.Name)
		}
		if _, dup := m[k.Name]; dup {
			return nil, fmt.Errorf("approval: kind %q registered twice", k.Name)
		}
		m[k.Name] = k
	}
	return &Service{store: store, auth: auth, clk: clk, ids: ids, kinds: m}, nil
}

func (s *Service) Request(ctx context.Context, actor id.ID, kind, subject string, payload []byte, reason string) (domain.Request, error) {
	k, ok := s.kinds[kind]
	if !ok {
		return domain.Request{}, ErrUnknownKind
	}
	if err := s.auth.Can(ctx, actor, k.RequestPerm); err != nil {
		return domain.Request{}, ErrForbidden
	}
	if k.Validate != nil {
		if err := k.Validate(subject, payload); err != nil {
			return domain.Request{}, err
		}
	}
	now := s.clk.Now()
	r, err := domain.New(s.ids.New(), kind, subject, payload, reason, actor, now, k.TTL)
	if err != nil {
		return domain.Request{}, err
	}
	if err := s.store.Insert(ctx, r, Event{Actor: &actor, Action: "requested", Note: r.Reason, At: now}); err != nil {
		return domain.Request{}, err
	}
	return r, nil
}

// Decide records the second person's answer and, on approval, applies the change. A failed apply
// leaves the request approved so Sweep (or Apply) retries it; the decision is never lost or redone.
func (s *Service) Decide(ctx context.Context, actor, rid id.ID, approve bool, note string) (domain.Request, error) {
	r, err := s.store.Get(ctx, rid)
	if err != nil {
		return domain.Request{}, err
	}
	k, ok := s.kinds[r.Kind]
	if !ok {
		return domain.Request{}, ErrUnknownKind
	}
	if err := s.auth.Can(ctx, actor, k.DecidePerm); err != nil {
		return domain.Request{}, ErrForbidden
	}
	now := s.clk.Now()
	if exp, ok := r.Expire(now); ok { // record the lapse rather than leave it pending
		if err := s.store.Save(ctx, r, exp, Event{Action: "expired", At: now}); err != nil && !errors.Is(err, ErrConcurrentUpdate) {
			return domain.Request{}, err
		}
		return domain.Request{}, domain.ErrExpired
	}
	d, err := r.Decide(actor, approve, note, now)
	if err != nil {
		return domain.Request{}, err
	}
	action := "rejected"
	if approve {
		action = "approved"
	}
	if err := s.store.Save(ctx, r, d, Event{Actor: &actor, Action: action, Note: d.Note, At: now}); err != nil {
		return domain.Request{}, err
	}
	if !approve {
		return d, nil
	}
	return s.Apply(ctx, rid)
}

// Apply runs the owner's change for an approved request. Safe to call repeatedly and concurrently.
func (s *Service) Apply(ctx context.Context, rid id.ID) (domain.Request, error) {
	r, err := s.store.Get(ctx, rid)
	if err != nil {
		return domain.Request{}, err
	}
	if r.Status == domain.Applied {
		return r, nil
	}
	k, ok := s.kinds[r.Kind]
	if !ok {
		return domain.Request{}, ErrUnknownKind
	}
	if r.Status != domain.Approved {
		return domain.Request{}, domain.ErrNotApproved
	}
	if r.ApplyOverdue(s.clk.Now()) {
		// Too late to apply anything new. But if the owner already made the change (we crashed or
		// lost the write that marks it applied) record that instead of calling it a failure.
		if !s.ownerDone(ctx, k, r) {
			s.abandon(ctx, r, "overdue")
			return r, ErrApplyAbandoned
		}
	} else if err := k.Applier.Apply(ctx, r); err != nil {
		if s.log != nil {
			s.log.Warn("approval apply failed", "request", rid, "kind", r.Kind, "err", err)
		}
		attempts, aerr := s.store.RecordApplyFailure(ctx, rid, Event{Action: "apply_failed", Note: "see logs", At: s.clk.Now()})
		var p permanent
		if (errors.As(err, &p) && p.Permanent()) || (aerr == nil && attempts >= domain.MaxApplyAttempts) {
			s.abandon(ctx, r, "gave up")
			return r, fmt.Errorf("%w: %v", ErrApplyAbandoned, err)
		}
		return r, fmt.Errorf("approval: apply %s: %w", rid, err)
	}
	now := s.clk.Now()
	done, err := r.MarkApplied(now)
	if err != nil {
		return domain.Request{}, err
	}
	if err := s.store.Save(ctx, r, done, Event{Action: "applied", At: now}); err != nil {
		if errors.Is(err, ErrConcurrentUpdate) { // another worker finished it first
			return s.store.Get(ctx, rid)
		}
		return r, err
	}
	return done, nil
}

// Sweep expires stale pending requests and retries approved ones that were not applied.
func (s *Service) Sweep(ctx context.Context) error {
	open, err := s.store.Open(ctx, 200)
	if err != nil {
		return err
	}
	var first error
	for _, r := range open {
		now := s.clk.Now()
		if exp, ok := r.Expire(now); ok {
			if err := s.store.Save(ctx, r, exp, Event{Action: "expired", At: now}); err != nil && !errors.Is(err, ErrConcurrentUpdate) && first == nil {
				first = err
			}
			continue
		}
		if r.Status == domain.Approved {
			if _, err := s.Apply(ctx, r.ID); err != nil && first == nil {
				first = err
			}
		}
	}
	return first
}

func (s *Service) Get(ctx context.Context, rid id.ID) (domain.Request, error) {
	return s.store.Get(ctx, rid)
}
func (s *Service) Events(ctx context.Context, rid id.ID) ([]Event, error) {
	return s.store.Events(ctx, rid)
}

// appliedChecker is optionally implemented by an Applier that can say whether it already applied r.
type appliedChecker interface {
	AlreadyApplied(ctx context.Context, r Request) (bool, error)
}

func (s *Service) ownerDone(ctx context.Context, k Kind, r domain.Request) bool {
	ac, ok := k.Applier.(appliedChecker)
	if !ok {
		return false
	}
	done, err := ac.AlreadyApplied(ctx, r)
	return err == nil && done
}

// abandon ends an approved request for good. A concurrent change to it is not an error here.
func (s *Service) abandon(ctx context.Context, r domain.Request, why string) {
	if ab, err := r.Abandon(); err == nil {
		_ = s.store.Save(ctx, r, ab, Event{Action: "apply_abandoned", Note: why, At: s.clk.Now()})
	}
}

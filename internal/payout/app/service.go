package app

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/kwegofx/kwegofx/internal/payout/domain"
	"github.com/kwegofx/kwegofx/internal/platform/clock"
	"github.com/kwegofx/kwegofx/internal/platform/id"
)

// Config holds timing knobs. Zero values get safe defaults, and the stale
// thresholds are clamped above the call timeouts they must outlast, so a
// sweeper never reconciles a call that is still legitimately in flight.
type Config struct {
	SubmitTimeout   time.Duration // bound on one provider call; exceeding it means "unknown", never "failed"
	RecordTimeout   time.Duration // bound on one ledger call or one outcome write
	StaleReserving  time.Duration // a `reserving` payout quiet this long may be reclaimed
	StaleReserved   time.Duration // a `reserved` payout waiting this long is submitted by the sweeper
	StaleSubmitting time.Duration // a `submitting` payout quiet this long is reconciled
	StaleSubmitted  time.Duration // a `submitted` payout with no settlement this long is looked up
	AlertUncertain  time.Duration // an `uncertain` payout unresolved this long is reported as stuck
	LookupBackoff   time.Duration // the sweeper asks the provider about one payout at most this often
	SweepPageSize   int           // rows per page in a sweep pass
	SweepMaxPerStep int           // rows examined per sweep step per pass
}

func (c Config) withDefaults() Config {
	def := func(v *time.Duration, d time.Duration) {
		if *v <= 0 {
			*v = d
		}
	}
	def(&c.SubmitTimeout, 30*time.Second)
	def(&c.RecordTimeout, 10*time.Second)
	def(&c.StaleReserving, time.Minute)
	def(&c.StaleReserved, 10*time.Second)
	def(&c.StaleSubmitting, 2*time.Minute)
	def(&c.StaleSubmitted, 10*time.Minute)
	def(&c.AlertUncertain, time.Hour)
	def(&c.LookupBackoff, 5*time.Minute)
	if c.SweepPageSize <= 0 {
		c.SweepPageSize = 100
	}
	if c.SweepPageSize > MaxPageSize {
		c.SweepPageSize = MaxPageSize // a Repository never returns more, and a short page ends a sweep step
	}
	if c.SweepMaxPerStep <= 0 {
		c.SweepMaxPerStep = 1000
	}
	// Stale thresholds must exceed the longest legitimate operation, plus margin.
	atLeast := func(v *time.Duration, min time.Duration) {
		if *v < min {
			*v = min
		}
	}
	atLeast(&c.StaleSubmitting, c.SubmitTimeout+c.RecordTimeout+5*time.Second)
	atLeast(&c.StaleReserving, 2*c.RecordTimeout+5*time.Second)
	return c
}

type Deps struct {
	Repo        Repository
	Ledger      Ledger
	Providers   Providers
	Resolutions ResolutionRepository // optional: without it the staff flow is disabled
	Quotes      QuoteReader
	Beneficiary BeneficiaryReader
	Eligibility Eligibility
	Clock       clock.Clock
	IDs         id.Generator
	Log         *slog.Logger
	Config      Config
}

// Service is the payout context's application API.
//
// Every step follows one pattern, because the ledger and the payout table are
// separate stores: do the idempotent effect, then make the conditional state
// change (or the reverse when the state change grants the exclusive right to
// act). A crash between the two leaves something a sweeper can finish and a
// retry can repeat without effect.
type Service struct {
	d Deps
}

func NewService(d Deps) *Service {
	d.Config = d.Config.withDefaults()
	if d.Log == nil {
		d.Log = slog.New(slog.DiscardHandler)
	}
	return &Service{d: d}
}

// DetachedStepBound is the longest a sweep's submit keeps running after its context is
// cancelled: the claim write, the provider call, the outcome record and the sweep's re-read
// of the result, each on its own bounded context. A graceful stop must wait at least this
// long, or it abandons a call whose outcome is then left for the stale-submitting sweep.
func (s *Service) DetachedStepBound() time.Duration {
	return 3*s.d.Config.RecordTimeout + s.d.Config.SubmitTimeout
}

// detachedError marks a failure from work that runs on a detached context (the claim, the
// outcome record, ledger journals, the sweep's re-read). Such a failure is real even when the
// caller's context has ended meanwhile; any other error after that is just the cut. The message
// and errors.Is behaviour are those of the wrapped error.
type detachedError struct{ error }

func (e detachedError) Unwrap() error { return e.error }

func detachedFailure(err error) error {
	if err == nil {
		return nil
	}
	return detachedError{err}
}

// cutShort reports whether err is only the consequence of ctx ending.
func cutShort(ctx context.Context, err error) bool {
	_, real := errors.AsType[detachedError](err)
	return ctx.Err() != nil && !real
}

// MaxPageSize is the largest page a Repository.List must honour.
const MaxPageSize = 1000

const maxApplyAttempts = 4

// detached returns a context that keeps the caller's values but not its
// cancellation, bounded by RecordTimeout. Use it for state writes that follow
// an external effect: the effect happened, so the write must not be lost to a
// client disconnect or a shutdown.
func (s *Service) detached(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), s.d.Config.RecordTimeout)
}

// apply loads the payout, runs fn on it, and saves with optimistic locking,
// reloading and retrying when another writer got there first. fn sees fresh
// state on every attempt, so a lost race surfaces as ErrInvalidTransition.
func (s *Service) apply(ctx context.Context, payout id.ID, fn func(domain.Payout) (domain.Payout, error)) (domain.Payout, error) {
	for i := 0; i < maxApplyAttempts; i++ {
		p, err := s.d.Repo.Get(ctx, payout)
		if err != nil {
			return domain.Payout{}, err
		}
		q, err := fn(p)
		if err != nil {
			return p, err
		}
		if err := s.d.Repo.Save(ctx, p, q); err != nil {
			if errors.Is(err, ErrConcurrentUpdate) {
				continue
			}
			return p, err
		}
		q.Version = p.Version + 1 // Save bumped it in the store; keep the returned value in step
		return q, nil
	}
	return domain.Payout{}, ErrConcurrentUpdate
}

func (s *Service) ref(p domain.Payout) LedgerRef {
	return LedgerRef{Payout: p.ID, Party: p.Party, Provider: p.Provider, Amount: p.Amount, Fee: p.Fee, Return: p.ReturnRoute}
}

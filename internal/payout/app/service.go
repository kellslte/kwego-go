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

// RequestPayout creates a payout from a server-priced quote and reserves the
// funds. The client supplies only the quote id: amount, currency, provider and
// beneficiary all come from the quote. Calling it again for the same quote
// resumes the same payout; it never creates a second one.
//
// Callers must inspect the returned State. `reserved` means accepted;
// `reserving` means another caller is mid-reservation (retry shortly); a
// definitive refusal returns ErrInsufficientFunds on every call, first or retry.
func (s *Service) RequestPayout(ctx context.Context, party, quote id.ID) (domain.Payout, error) {
	q, err := s.d.Quotes.Get(ctx, quote)
	if err != nil {
		return domain.Payout{}, err
	}
	if q.Party != party {
		return domain.Payout{}, ErrQuoteNotFound // never reveal that another party's quote exists
	}
	if err := s.d.Eligibility.Check(ctx, party, ActionPayout, q.Amount); err != nil {
		if errors.Is(err, ErrNotEligible) {
			return domain.Payout{}, err
		}
		s.d.Log.Warn("eligibility could not be determined", "party", party, "err", err)
		return domain.Payout{}, ErrPolicyUnavailable // fail closed, retryable, no internal detail in the error
	}

	p, err := s.d.Repo.GetByQuote(ctx, quote)
	switch {
	case err == nil:
		if p.Party != party {
			return domain.Payout{}, ErrQuoteNotFound
		}
	case errors.Is(err, ErrNotFound):
		now := s.d.Clock.Now()
		if !now.Before(q.ExpiresAt) {
			return domain.Payout{}, ErrQuoteExpired
		}
		b, err := s.d.Beneficiary.Get(ctx, q.Beneficiary)
		if err != nil {
			return domain.Payout{}, err
		}
		if b.Party != party || !b.Verified {
			return domain.Payout{}, ErrBeneficiaryNotUsable
		}
		np, err := domain.New(s.d.IDs.New(), party, q.ID, q.Beneficiary, q.Amount, q.Fee, q.Provider, now)
		if err != nil {
			return domain.Payout{}, err
		}
		stored, _, err := s.d.Repo.Insert(ctx, np)
		if err != nil {
			return domain.Payout{}, err
		}
		if stored.Party != party {
			return domain.Payout{}, ErrQuoteNotFound
		}
		p = stored
	default:
		return domain.Payout{}, err
	}
	return s.reserve(ctx, p)
}

// reserve takes a payout from `requested` to `reserved` (or `rejected`).
//
// The conditional write requested -> reserving grants ONE actor the exclusive
// right to post the reservation journal, and every later write by that actor is
// fenced on the version that claim produced. So an actor that went quiet, was
// reclaimed, and then wakes up cannot reject or reserve over the reclaimer: its
// write fails and it stands down. Only the current holder can reject, and a
// replayed journal succeeds rather than being refused, so a refusal is never
// issued for a payout whose funds are already reserved. A holder that crashes
// leaves `reserving`; after StaleReserving the sweeper reclaims it.
func (s *Service) reserve(ctx context.Context, p domain.Payout) (_ domain.Payout, err error) {
	var claim func(domain.Payout) (domain.Payout, error)
	switch p.State {
	case domain.Rejected:
		return p, rejectionError(p)
	case domain.Requested:
		// Readiness fails closed BEFORE any money moves: a payout that cannot be
		// submitted must not hold funds. SubmitPayout checks again (execution boundary).
		if _, err := s.d.Providers.For(p.Provider); err != nil {
			return p, err
		}
		claim = func(c domain.Payout) (domain.Payout, error) { return c.BeginReserve(s.d.Clock.Now()) }
	case domain.Reserving:
		if s.d.Clock.Now().Sub(p.UpdatedAt) < s.d.Config.StaleReserving {
			return p, nil // another actor is on it
		}
		claim = func(c domain.Payout) (domain.Payout, error) {
			now := s.d.Clock.Now()
			if now.Sub(c.UpdatedAt) < s.d.Config.StaleReserving {
				return c, domain.ErrInvalidTransition
			}
			return c.Reclaim(now)
		}
	default:
		return p, nil
	}
	held, err := s.apply(ctx, p.ID, claim)
	if errors.Is(err, domain.ErrInvalidTransition) {
		return s.afterLostRace(ctx, p.ID, err) // lost the claim: report whatever the winner has done
	}
	if err != nil {
		return p, err
	}

	wctx, cancel := s.detached(ctx) // the ledger call and the writes after it must outlive the request
	defer cancel()
	defer func() { err = detachedFailure(err) }()
	fenced := func(f func(domain.Payout, time.Time) (domain.Payout, error)) func(domain.Payout) (domain.Payout, error) {
		return func(c domain.Payout) (domain.Payout, error) {
			if c.Version != held.Version {
				return c, domain.ErrInvalidTransition // someone reclaimed it: stand down
			}
			return f(c, s.d.Clock.Now())
		}
	}
	reject := func(code string, out error) (domain.Payout, error) {
		r, aerr := s.apply(wctx, p.ID, fenced(func(c domain.Payout, now time.Time) (domain.Payout, error) { return c.Reject(code, now) }))
		if aerr != nil {
			return s.afterLostRace(wctx, p.ID, aerr)
		}
		// A stale holder may have posted the reservation after our refusal was
		// decided: if the journal exists, give it back. Failure here is retried by
		// the sweeper (the rejection owes a journal check until ledger_done).
		if ferr := s.finishLedger(wctx, p.ID); ferr != nil {
			s.d.Log.Error("could not confirm a rejected payout holds no reservation", "payout", p.ID, "err", ferr)
		}
		return r, out
	}
	// A reservation not yet posted must not be made at a price the customer was
	// never offered. Once a journal exists the reservation is a fact, and expiry
	// after reservation never authorises a refund, so it is not re-checked then.
	needExpiryCheck := p.State == domain.Requested
	posted := false
	if p.State == domain.Reserving {
		var perr error
		posted, perr = s.d.Ledger.Reserved(wctx, s.ref(held))
		if perr != nil {
			return held, perr
		}
		needExpiryCheck = !posted
	}
	if needExpiryCheck {
		q, qerr := s.d.Quotes.Get(wctx, p.Quote)
		if errors.Is(qerr, ErrQuoteNotFound) && !posted {
			return reject("quote_expired", ErrQuoteExpired) // the offer is gone and nothing is reserved: definitive
		}
		if qerr != nil {
			return held, qerr // stays `reserving`; the sweeper retries
		}
		if !s.d.Clock.Now().Before(q.ExpiresAt) {
			return reject("quote_expired", ErrQuoteExpired)
		}
	}
	switch err := s.d.Ledger.Reserve(wctx, s.ref(held)); {
	case errors.Is(err, ErrInsufficientFunds):
		return reject("insufficient_funds", ErrInsufficientFunds)
	case errors.Is(err, ErrWalletUnavailable):
		return reject("wallet_unavailable", ErrWalletUnavailable)
	case err != nil:
		return held, err // stays `reserving`; the sweeper retries after StaleReserving
	}
	out, err := s.apply(wctx, p.ID, fenced(func(c domain.Payout, now time.Time) (domain.Payout, error) { return c.Reserve(now) }))
	if err != nil {
		cur, rerr := s.afterLostRace(wctx, p.ID, err)
		if cur.State == domain.Rejected {
			// We posted the reservation but the payout was rejected over us (we were
			// reclaimed and the reclaimer refused). The journal is ours and nothing
			// else will release it: give it back. Idempotent.
			// If the wallet cannot take it, the sweeper parks it (finishLedger sees the route).
			if _, uerr := s.d.Ledger.Release(wctx, s.ref(held)); uerr != nil {
				return cur, uerr
			}
		}
		return cur, rerr
	}
	return out, nil
}

// rejectionError maps a rejected payout's recorded reason to its error, so the
// answer is the same on every call.
func rejectionError(p domain.Payout) error {
	switch p.FailureCode {
	case "wallet_unavailable":
		return ErrWalletUnavailable
	case "quote_expired":
		return ErrQuoteExpired
	}
	return ErrInsufficientFunds
}

// afterLostRace turns a refused transition into the payout's real state.
func (s *Service) afterLostRace(ctx context.Context, payout id.ID, err error) (domain.Payout, error) {
	if !errors.Is(err, domain.ErrInvalidTransition) {
		return domain.Payout{}, err
	}
	cur, gerr := s.d.Repo.Get(ctx, payout)
	if gerr != nil {
		return domain.Payout{}, gerr
	}
	if cur.State == domain.Rejected {
		return cur, rejectionError(cur)
	}
	return cur, nil
}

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

// Release cancels a payout that was never submitted and returns the funds.
func (s *Service) release(ctx context.Context, payout id.ID) error {
	now := s.d.Clock.Now()
	if _, err := s.apply(ctx, payout, func(c domain.Payout) (domain.Payout, error) { return c.Release(now) }); err != nil {
		if errors.Is(err, domain.ErrInvalidTransition) {
			return s.finishIfState(ctx, payout, domain.Released) // already cancelled: make sure its journal is done
		}
		return err
	}
	return s.finishLedger(ctx, payout)
}

// Reverse returns the funds of a payout the provider definitively failed.
func (s *Service) Reverse(ctx context.Context, payout id.ID) error {
	now := s.d.Clock.Now()
	if _, err := s.apply(ctx, payout, func(c domain.Payout) (domain.Payout, error) { return c.Reverse(now) }); err != nil {
		if errors.Is(err, domain.ErrInvalidTransition) {
			return s.finishIfState(ctx, payout, domain.Reversed) // already reversed: make sure its journal is done
		}
		return err
	}
	return s.finishLedger(ctx, payout)
}

// finishIfState completes the journal a payout still owes when it is already
// in one of the wanted final states. This is what makes a retry (a redelivered
// webhook, a second Reverse call) heal a crash between the state change and
// the journal, instead of reporting "done" and leaving the funds in flight.
func (s *Service) finishIfState(ctx context.Context, payout id.ID, want ...domain.State) error {
	cur, err := s.d.Repo.Get(ctx, payout)
	if err != nil {
		return err
	}
	for _, w := range want {
		if cur.State == w {
			return s.finishLedger(ctx, payout)
		}
	}
	return nil
}

// finishLedger posts the journal that a settled, released or reversed payout
// still owes, then marks it done. Safe to call any number of times.
func (s *Service) finishLedger(ctx context.Context, payout id.ID) (ferr error) {
	p, err := s.d.Repo.Get(ctx, payout)
	if err != nil {
		return err
	}
	if p.LedgerDone {
		return nil
	}
	ctx, cancel := s.detached(ctx) // the state change already happened: finish the journal even if the caller is gone
	defer cancel()
	defer func() { ferr = detachedFailure(ferr) }()
	switch p.State {
	case domain.Settled:
		err = s.d.Ledger.Settle(ctx, s.ref(p))
	case domain.Released, domain.Reversed:
		var parked bool
		if parked, err = s.returnFunds(ctx, p); parked || err != nil {
			return err
		}
	case domain.Rejected:
		// A refusal means no reservation exists, unless a stale holder posted one
		// over it. Unwind exactly that case.
		var posted bool
		if posted, err = s.d.Ledger.Reserved(ctx, s.ref(p)); err == nil && posted {
			var parked bool
			if parked, err = s.returnFunds(ctx, p); parked || err != nil {
				return err
			}
		} else if err == nil && s.d.Clock.Now().Sub(p.UpdatedAt) < s.d.Config.StaleReserving {
			// A stale holder can still post until its own call times out, which
			// StaleReserving outlasts. Keep the payout on the sweep until then, so
			// a holder that posts and dies cannot strand the funds.
			return nil
		}
	default:
		return nil
	}
	if err != nil {
		return err
	}
	now := s.d.Clock.Now()
	_, err = s.apply(ctx, payout, func(c domain.Payout) (domain.Payout, error) { return c.LedgerApplied(now) })
	if errors.Is(err, domain.ErrInvalidTransition) {
		return nil
	}
	return err
}

// returnFunds gives a payout's reserved funds back. If the customer's wallet
// cannot take them they go to suspense instead, which is recorded on the payout
// (parked=true, and the journal is then done): the money is safe, the customer is
// not yet whole, and staff are alerted.
func (s *Service) returnFunds(ctx context.Context, p domain.Payout) (parked bool, err error) {
	route, err := s.d.Ledger.Release(ctx, s.ref(p))
	if err != nil || route != domain.Parked {
		return false, err
	}
	s.d.Log.Error("returned funds parked in suspense: customer wallet cannot take them", "payout", p.ID)
	now := s.d.Clock.Now()
	_, err = s.apply(ctx, p.ID, func(c domain.Payout) (domain.Payout, error) { return c.ParkReturn(now) })
	if errors.Is(err, domain.ErrInvalidTransition) {
		return true, nil // someone else already recorded it
	}
	return true, err
}

// ProviderEvent is a verified, provider-neutral outcome from a webhook or poll.
type ProviderEvent struct {
	Provider  string // the VERIFIED provider the event came from; must equal the payout's provider
	ClaimKey  string
	Settled   bool // true: settled; false: definitively failed
	Reference string
	Code      string
	// StrictRef: this provider's webhook id is the same id it returned when it accepted the payout,
	// so a settlement naming a different id is a contradiction. A dialect sets it only after confirming
	// that against the provider's documentation: some providers use different ids in different places.
	StrictRef bool
}

// ApplyProviderEvent applies a settlement or failure. Duplicates are no-ops;
// an event that contradicts a final state changes nothing and returns
// ErrConflictingOutcome so a human can look. It cannot resurrect anything.
func (s *Service) ApplyProviderEvent(ctx context.Context, ev ProviderEvent) error {
	p, err := s.d.Repo.GetByClaimKey(ctx, ev.ClaimKey)
	if err != nil {
		return err
	}
	if ev.Provider == "" || ev.Provider != p.Provider {
		s.d.Log.Error("provider event refused: provider mismatch", "payout", p.ID, "payout_provider", p.Provider, "event_provider", ev.Provider)
		return ErrProviderMismatch
	}
	now := s.d.Clock.Now()
	if ev.Settled {
		if ev.StrictRef && p.ProviderRef != "" && ev.Reference != p.ProviderRef {
			s.d.Log.Error("provider event refused: settlement names a different provider reference", "payout", p.ID)
			return ErrConflictingOutcome
		}
		_, err = s.apply(ctx, p.ID, func(c domain.Payout) (domain.Payout, error) { return c.Settle(ev.Reference, now) })
		if err != nil {
			return s.duplicateOrConflict(ctx, err, p.ID, domain.Settled)
		}
		return s.finishLedger(ctx, p.ID)
	}
	_, err = s.apply(ctx, p.ID, func(c domain.Payout) (domain.Payout, error) {
		return c.Fail(codeOr(ev.Code, "provider_failed"), now)
	})
	if err != nil {
		return s.duplicateOrConflict(ctx, err, p.ID, domain.Failed, domain.Reversed)
	}
	return s.Reverse(ctx, p.ID)
}

// duplicateOrConflict: a refused transition is fine if the payout is already in
// the state the event asks for (a duplicate); otherwise it is a conflict.
func (s *Service) duplicateOrConflict(ctx context.Context, err error, payout id.ID, same ...domain.State) error {
	if !errors.Is(err, domain.ErrInvalidTransition) {
		return err
	}
	cur, gerr := s.d.Repo.Get(ctx, payout)
	if gerr != nil {
		return gerr
	}
	for _, st := range same {
		if cur.State == st {
			if st == domain.Failed {
				return s.Reverse(ctx, payout) // a failure whose reversal never ran
			}
			return s.finishLedger(ctx, payout) // settled or reversed: post any journal still owed
		}
	}
	s.d.Log.Error("provider outcome conflicts with recorded state", "payout", payout, "state", cur.State)
	return ErrConflictingOutcome
}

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

// SweepResult counts what one Sweep pass actually changed. A step that looked
// at a payout and learned nothing is not counted.
type SweepResult struct {
	Resumed, Submitted, LedgerFinished, Reversed, Reconciled int
	StuckUncertain                                           int // uncertain payouts unresolved past AlertUncertain: need a staff resolution
	Parked                                                   int // payouts whose returned funds sit in suspense: need a staff resolution
	ResolutionsApplied                                       int // approved staff resolutions the sweeper carried out
	Errors                                                   int
	// Interrupted means ctx ended (shutdown or the job's timeout) before the pass finished:
	// the pass is not a success.
	Interrupted bool
	// StuckCounted and ParkedCounted say the matching count ran, so its gauge may be set even
	// when another step of the pass failed.
	StuckCounted, ParkedCounted bool
}

// Sweep finishes work that a crash, an outage or a lost webhook left open.
// Every action is the same idempotent step a normal request would take.
//
// Each step pages through ALL matching rows (keyset on updated_at, id), up to
// SweepMaxPerStep, so a handful of payouts that cannot make progress never hide
// the ones behind them.
func (s *Service) Sweep(ctx context.Context) SweepResult {
	var r SweepResult
	c := s.d.Config
	now := s.d.Clock.Now()
	step := func(f ListFilter, do func(domain.Payout) (bool, error), count *int) {
		f.Limit = c.SweepPageSize
		seen := 0
		for seen < c.SweepMaxPerStep && ctx.Err() == nil { // a shutdown ends the pass quietly
			ps, err := s.d.Repo.List(ctx, f)
			if err != nil {
				if ctx.Err() == nil {
					r.Errors++
				}
				return
			}
			for _, p := range ps {
				if ctx.Err() != nil {
					return // stop between payouts, not by failing each remaining one
				}
				seen++
				progressed, err := do(p)
				if err != nil && cutShort(ctx, err) {
					// Cut by shutdown or the job timeout: not counted, but named, so a payout that
					// blocks every pass until the deadline can still be found.
					s.d.Log.Warn("sweep step cut short", "payout", p.ID, "state", p.State, "err", err)
					return
				}
				if err != nil {
					r.Errors++
					s.d.Log.Warn("sweep step failed", "payout", p.ID, "state", p.State, "err", err)
				} else if progressed {
					*count++
				}
			}
			if len(ps) < c.SweepPageSize {
				return
			}
			last := ps[len(ps)-1]
			f.After = &Cursor{UpdatedAt: last.UpdatedAt, ID: last.ID}
		}
	}
	moved := func(p domain.Payout, after domain.Payout, err error) (bool, error) {
		return after.State != p.State, ignore(err, ErrInsufficientFunds, ErrWalletUnavailable, ErrQuoteExpired)
	}
	// reread observes a payout after an action that finished on its own detached contexts: the
	// pass's ctx may have ended meanwhile, and a finished action must still be counted as one.
	reread := func(i id.ID) (domain.Payout, error) {
		rctx, cancel := s.detached(ctx)
		defer cancel()
		p, err := s.d.Repo.Get(rctx, i)
		return p, detachedFailure(err) // the action finished; this read failing is a real error
	}
	step(ListFilter{States: []domain.State{domain.Requested}},
		func(p domain.Payout) (bool, error) { a, err := s.reserve(ctx, p); return moved(p, a, err) }, &r.Resumed)
	step(ListFilter{States: []domain.State{domain.Reserving}, UpdatedBefore: now.Add(-c.StaleReserving)},
		func(p domain.Payout) (bool, error) { a, err := s.reserve(ctx, p); return moved(p, a, err) }, &r.Resumed)
	step(ListFilter{States: []domain.State{domain.Reserved}, UpdatedBefore: now.Add(-c.StaleReserved)},
		func(p domain.Payout) (bool, error) {
			if err := s.SubmitPayout(ctx, p.ID); err != nil {
				return false, err
			}
			a, err := reread(p.ID)
			return err == nil && a.State != p.State, err
		}, &r.Submitted)
	step(ListFilter{LedgerPending: true},
		func(p domain.Payout) (bool, error) {
			if err := s.finishLedger(ctx, p.ID); err != nil {
				return false, err
			}
			a, err := reread(p.ID)
			return err == nil && a.LedgerDone, err
		}, &r.LedgerFinished)
	step(ListFilter{States: []domain.State{domain.Failed}},
		func(p domain.Payout) (bool, error) {
			if err := s.Reverse(ctx, p.ID); err != nil {
				return false, err
			}
			a, err := reread(p.ID)
			return err == nil && a.State == domain.Reversed, err
		}, &r.Reversed)
	// Lookups: each payout is asked about at most once per LookupBackoff, so rows that stay
	// legitimately pending leave the candidate set and never crowd out newer ones.
	backoff := now.Add(-c.LookupBackoff)
	reconcile := func(p domain.Payout) (bool, error) { return s.Reconcile(ctx, p.ID) }
	step(ListFilter{States: []domain.State{domain.Submitting}, UpdatedBefore: now.Add(-c.StaleSubmitting), CheckedBefore: backoff}, reconcile, &r.Reconciled)
	step(ListFilter{States: []domain.State{domain.Submitted}, UpdatedBefore: now.Add(-c.StaleSubmitted), CheckedBefore: backoff}, reconcile, &r.Reconciled)
	step(ListFilter{States: []domain.State{domain.Uncertain}, CheckedBefore: backoff}, reconcile, &r.Reconciled)
	if ctx.Err() != nil {
		r.Interrupted = true // the counts below would only fail: report the pass as cut short instead
		return r
	}
	// Stuck count covers every uncertain payout past the alert age, looked up or backed off.
	// It is a COUNT, not a capped scan, so a backlog larger than one pass is still reported in full.
	if n, err := s.d.Repo.Count(ctx, ListFilter{States: []domain.State{domain.Uncertain}, UpdatedBefore: now.Add(-c.AlertUncertain)}); err != nil {
		if ctx.Err() != nil {
			r.Interrupted = true
			return r
		}
		r.Errors++
	} else if r.StuckUncertain, r.StuckCounted = n, true; n > 0 {
		s.d.Log.Error("payouts stuck uncertain: need staff reconciliation", "count", n)
	}
	// Approved staff resolutions whose application was interrupted.
	if s.d.Resolutions != nil {
		// Page with a cursor: resolutions that cannot progress yet (a frozen wallet) must not
		// crowd out newer ones behind them.
		var cursor id.ID
		for seen := 0; seen < c.SweepMaxPerStep && ctx.Err() == nil; {
			approved, err := s.d.Resolutions.ByStatus(ctx, domain.ResolutionApproved, cursor, c.SweepPageSize)
			if err != nil {
				if ctx.Err() == nil {
					r.Errors++
				}
				break
			}
			for _, a := range approved {
				if ctx.Err() != nil {
					break
				}
				seen++
				cursor = a.ID
				if err := s.ApplyResolution(ctx, a.ID); err != nil {
					if cutShort(ctx, err) {
						s.d.Log.Warn("resolution cut short", "resolution", a.ID, "err", err)
						break // not a failure; Interrupted is set below
					}
					if errors.Is(err, ErrNotResolvable) || errors.Is(err, ErrWalletUnavailable) {
						continue // voided, or the wallet is still frozen: stays visible through payout_parked, not as a job failure
					}
					r.Errors++
					s.d.Log.Warn("approved resolution could not be applied yet", "resolution", a.ID, "err", err)
					continue
				}
				r.ResolutionsApplied++
			}
			if len(approved) < c.SweepPageSize {
				break
			}
		}
	}
	if ctx.Err() != nil {
		r.Interrupted = true
		return r
	}
	// Customer funds in suspense are safe but not yet the customer's: always visible.
	if n, err := s.d.Repo.Count(ctx, ListFilter{Parked: true}); err != nil {
		if ctx.Err() != nil {
			r.Interrupted = true
			return r
		}
		r.Errors++
	} else if r.Parked, r.ParkedCounted = n, true; n > 0 {
		s.d.Log.Error("returned funds still in suspense: need a staff resolution", "count", n)
	}
	return r
}

func ignore(err error, targets ...error) error {
	for _, t := range targets {
		if errors.Is(err, t) {
			return nil
		}
	}
	return err
}

// AuditResult is what one reconciliation pass found.
type AuditResult struct{ Checked, Discrepancies, Errors int }

// VerifyLedger reconciles payouts changed since `since` whose journals are
// finished against the ledger: every journal the payout's state requires must
// exist with exactly the legs its amounts require (amount to the provider, fee to
// fee revenue), and no journal it forbids may exist. It only reads and reports.
// Drift is logged at error level with the payout id and nothing else.
func (s *Service) VerifyLedger(ctx context.Context, since time.Time) AuditResult {
	var r AuditResult
	f := ListFilter{
		States:       []domain.State{domain.Settled, domain.Released, domain.Reversed, domain.Rejected},
		UpdatedAfter: since,
		Limit:        s.d.Config.SweepPageSize,
	}
	for {
		ps, err := s.d.Repo.List(ctx, f)
		if err != nil {
			r.Errors++
			return r
		}
		for _, p := range ps {
			if !p.LedgerDone {
				continue // a journal is still owed; the sweeper is on it
			}
			r.Checked++
			ok, err := s.verify(ctx, p)
			switch {
			case err != nil:
				r.Errors++
				s.d.Log.Warn("ledger verification failed", "payout", p.ID, "err", err)
			case !ok:
				r.Discrepancies++
				s.d.Log.Error("ledger does not match payout", "payout", p.ID, "state", p.State)
			}
		}
		if len(ps) < s.d.Config.SweepPageSize {
			return r
		}
		last := ps[len(ps)-1]
		f.After = &Cursor{UpdatedAt: last.UpdatedAt, ID: last.ID}
	}
}

func (s *Service) verify(ctx context.Context, p domain.Payout) (bool, error) {
	ref := s.ref(p)
	var posting [4]Posting
	for i, step := range []Step{StepReserve, StepSettle, StepRelease, StepSuspenseRelease} {
		got, err := s.d.Ledger.Verify(ctx, ref, step)
		if err != nil {
			return false, err
		}
		if got.Posted && !got.Consistent {
			return false, nil // a journal exists with the wrong legs
		}
		posting[i] = got
	}
	reserve, settle, release, fromHold := posting[0].Posted, posting[1].Posted, posting[2].Posted, posting[3].Posted
	if fromHold != (p.ReturnRoute == domain.ReleasedFromHold) {
		return false, nil // funds left suspense without a record, or the record claims a journal that is not there
	}
	switch p.State {
	case domain.Settled:
		return reserve && settle && !release && !fromHold, nil
	case domain.Released, domain.Reversed:
		return reserve && release && !settle, nil
	case domain.Rejected:
		return !settle && reserve == release, nil // nothing was held, or what was held was returned
	}
	return true, nil
}

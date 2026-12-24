package app

import (
	"context"
	"errors"

	"github.com/kwegofx/kwegofx/internal/payout/domain"
	"github.com/kwegofx/kwegofx/internal/platform/id"
)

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

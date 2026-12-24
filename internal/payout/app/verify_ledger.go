package app

import (
	"context"
	"time"

	"github.com/kwegofx/kwegofx/internal/payout/domain"
)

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

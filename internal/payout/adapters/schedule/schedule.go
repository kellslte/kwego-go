// Package schedule turns the payout use cases that must run periodically into
// jobs, and turns what they find into metrics an operator can alert on.
package schedule

import (
	"context"
	"fmt"
	"time"

	"github.com/kwegofx/kwegofx/internal/payout/app"
	"github.com/kwegofx/kwegofx/internal/platform/clock"
	"github.com/kwegofx/kwegofx/internal/platform/jobs"
	"github.com/kwegofx/kwegofx/internal/platform/metrics"
)

// Sweep finishes whatever a crash, an outage or a lost webhook left open.
//
// Metrics (alert rules are in docs/operations.md):
//
//	payout_stuck_uncertain            gauge    uncertain payouts past AlertUncertain: need a staff resolution
//	payout_parked                     gauge    payouts whose returned funds sit in suspense: need a staff resolution
//	payout_sweep_progress_total{step} counter  work the sweeper actually did
//	payout_sweep_errors_total         counter  steps that failed and will be retried
func Sweep(svc *app.Service, m *metrics.Registry, every time.Duration) jobs.Job {
	return jobs.Job{Name: "payout_sweep", Every: every, Timeout: 5 * every, Run: func(ctx context.Context) error {
		r := svc.Sweep(ctx)
		// Each gauge moves only when its count ran: a pass that never reached it keeps the last
		// known value rather than report 0, and one failing payout does not freeze either gauge.
		if r.StuckCounted {
			m.Set("payout_stuck_uncertain", float64(r.StuckUncertain))
		}
		if r.ParkedCounted {
			m.Set("payout_parked", float64(r.Parked))
		}
		for step, n := range map[string]int{
			"resumed": r.Resumed, "submitted": r.Submitted, "ledger_finished": r.LedgerFinished,
			"reversed": r.Reversed, "reconciled": r.Reconciled, "resolutions_applied": r.ResolutionsApplied,
		} {
			m.Add("payout_sweep_progress_total", float64(n), "step", step)
		}
		m.Add("payout_sweep_errors_total", float64(r.Errors))
		if r.Errors > 0 {
			return fmt.Errorf("sweep: %d steps failed", r.Errors)
		}
		if r.Interrupted {
			// Never a success: a sweep that always times out must trip the stale-success alert.
			// (On shutdown the runner sees its own cancellation and does not count this as a failure.)
			return fmt.Errorf("sweep cut short: %w", ctx.Err())
		}
		return nil
	}}
}

// Audit reconciles finished payouts against the ledger over a trailing window.
//
//	payout_audit_checked        gauge  payouts examined in the last pass
//	payout_audit_discrepancies  gauge  payouts whose journals do not match: page someone
//	payout_audit_errors_total   counter  payouts that could not be verified
func Audit(svc *app.Service, m *metrics.Registry, clk clock.Clock, every, window time.Duration) jobs.Job {
	return jobs.Job{Name: "payout_audit", Every: every, Timeout: every, Run: func(ctx context.Context) error {
		r := svc.VerifyLedger(ctx, clk.Now().Add(-window))
		if r.Errors == 0 || r.Discrepancies > 0 { // an incomplete audit must never clear the alert
			m.Set("payout_audit_checked", float64(r.Checked))
			m.Set("payout_audit_discrepancies", float64(r.Discrepancies))
		}
		m.Add("payout_audit_errors_total", float64(r.Errors))
		if r.Errors > 0 {
			return fmt.Errorf("audit: %d payouts could not be verified", r.Errors)
		}
		return nil
	}}
}

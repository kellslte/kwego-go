// Package schedule turns the funding use cases into periodic jobs.
package schedule

import (
	"context"
	"time"

	"github.com/kwegofx/kwegofx/internal/funding/app"
	"github.com/kwegofx/kwegofx/internal/platform/jobs"
)

// Jobs are the follow-up sweep, the ledger audit and the reconciliation with the provider.
func Jobs(svc *app.Service, sweepEvery, auditEvery, auditWindow time.Duration) []jobs.Job {
	return []jobs.Job{
		{Name: "funding_sweep", Every: sweepEvery, Timeout: 5 * time.Minute, Run: svc.Sweep},
		{Name: "funding_audit", Every: auditEvery, Timeout: 5 * time.Minute, Run: func(ctx context.Context) error { return svc.Audit(ctx, auditWindow) }},
		{Name: "funding_reconcile", Every: auditEvery, Timeout: 5 * time.Minute, Run: svc.Reconcile},
	}
}

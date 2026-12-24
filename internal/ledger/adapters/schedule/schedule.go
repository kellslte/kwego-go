// Package schedule runs the ledger's own check as a worker job.
package schedule

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/kwegofx/kwegofx/internal/platform/id"
	"github.com/kwegofx/kwegofx/internal/platform/jobs"
	"github.com/kwegofx/kwegofx/internal/platform/metrics"
)

// Verifier recomputes balances from entries (ledger/app.Service.VerifyBalances).
type Verifier interface {
	VerifyBalances(ctx context.Context) ([]id.ID, error)
}

// Verify proves the materialised balances against the entries.
//
//	ledger_balance_discrepancies  gauge  accounts whose balance differs from their entries: page someone
//
// A pass that fails leaves the gauge as it was, so an error can never clear the alert.
func Verify(v Verifier, m *metrics.Registry, log *slog.Logger, every time.Duration) jobs.Job {
	return jobs.Job{Name: "ledger_verify", Every: every, Timeout: every, Run: func(ctx context.Context) error {
		bad, err := v.VerifyBalances(ctx)
		if err != nil {
			return fmt.Errorf("ledger verify: %w", err)
		}
		m.Set("ledger_balance_discrepancies", float64(len(bad)))
		if len(bad) > 0 {
			ids := make([]string, len(bad))
			for i, a := range bad {
				ids[i] = a.String()
			}
			log.Error("ledger balances disagree with their entries", "accounts", ids)
			return fmt.Errorf("ledger verify: %d accounts disagree with their entries", len(bad))
		}
		return nil
	}}
}

package app_test

import (
	"testing"

	"github.com/kwegofx/kwegogo/internal/payout/app"
	"github.com/kwegofx/kwegogo/internal/payout/ledgertest"
	"github.com/kwegofx/kwegogo/internal/payout/repotest"
	"github.com/kwegofx/kwegogo/internal/platform/id"
)

// The in-memory fakes must satisfy the same contracts as the PostgreSQL adapters.
func TestMemRepoPassesRepositoryContract(t *testing.T) {
	repotest.Run(t, func(*testing.T) app.Repository { return newMemRepo() })
}

func TestMemLedgerPassesLedgerContract(t *testing.T) {
	ledgertest.Run(t, func(*testing.T) ledgertest.Harness {
		l := newMemLedger()
		return ledgertest.Harness{
			Ledger:   l,
			Fund:     func(p id.ID, minor int64) { l.mu.Lock(); l.wallet[p] = minor; l.mu.Unlock() },
			Balances: l.snapshot,
		}
	})
}

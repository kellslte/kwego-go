package app_test

import (
	"testing"

	"github.com/kwegofx/kwegofx/internal/payout/app"
	"github.com/kwegofx/kwegofx/internal/payout/ledgertest"
	"github.com/kwegofx/kwegofx/internal/payout/repotest"
	"github.com/kwegofx/kwegofx/internal/payout/resolutiontest"
	"github.com/kwegofx/kwegofx/internal/platform/id"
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
			Fees:     func() int64 { l.mu.Lock(); defer l.mu.Unlock(); return l.fees },
			Suspense: func() int64 { l.mu.Lock(); defer l.mu.Unlock(); return l.suspense },
			Freeze:   l.freeze,
		}
	})
}

func TestMemResolutionsPassContract(t *testing.T) {
	resolutiontest.Run(t, func(*testing.T) resolutiontest.Harness {
		return resolutiontest.Harness{Repo: newMemResolutions(), Payout: func() id.ID { return id.V7{}.New() }}
	})
}

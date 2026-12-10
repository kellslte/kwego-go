package postgres_test

import (
	"testing"

	"github.com/kwegofx/kwegofx/internal/funding/adapters/postgres"
	"github.com/kwegofx/kwegofx/internal/funding/storetest"
	"github.com/kwegofx/kwegofx/internal/platform/pgtest"
)

func TestStoreContract(t *testing.T) {
	storetest.Run(t, postgres.NewStore(pgtest.New(t)))
}

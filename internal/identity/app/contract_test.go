package app_test

import (
	"testing"

	"github.com/kwegofx/kwegofx/internal/identity/app"
	"github.com/kwegofx/kwegofx/internal/identity/storetest"
)

func TestInMemoryStorePassesStoreContract(t *testing.T) {
	storetest.Run(t, func(*testing.T) app.Store { return newMemStore() })
}

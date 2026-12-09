package fake_test

import (
	"testing"

	"github.com/kwegofx/kwegogo/internal/payout/adapters/provider/fake"
	"github.com/kwegofx/kwegogo/internal/payout/app"
	"github.com/kwegofx/kwegogo/internal/payout/providertest"
)

func TestFakePassesProviderContract(t *testing.T) {
	providertest.Run(t, func(*testing.T) app.PayoutProvider { return fake.New() })
}

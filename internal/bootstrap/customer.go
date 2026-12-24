package bootstrap

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	complianceapi "github.com/kwegofx/kwegofx/internal/compliance/adapters/api"
	identityapi "github.com/kwegofx/kwegofx/internal/identity/adapters/api"
	identityapp "github.com/kwegofx/kwegofx/internal/identity/app"
	"github.com/kwegofx/kwegofx/internal/platform/id"
)

// RegisterCustomerAPI mounts the customer endpoints for accounts and identity verification.
func (c *Core) RegisterCustomerAPI(mux *http.ServeMux, log *slog.Logger) {
	if c == nil {
		return
	}
	(&identityapi.Handler{Accounts: c.Identity, Log: log}).Register(mux)
	(&complianceapi.Handler{Compliance: c.Compliance, Log: log,
		Authenticate: c.authenticate(complianceapi.ErrUnauthenticated)}).Register(mux)
}

// authenticate resolves a bearer token for another context's API, answering that context's own
// "unauthenticated" error for a token that does not entitle its holder.
func (c *Core) authenticate(unauthenticated error) func(context.Context, string) (id.ID, error) {
	return func(ctx context.Context, token string) (id.ID, error) {
		p, err := c.Identity.Authenticate(ctx, token)
		if errors.Is(err, identityapp.ErrSessionInvalid) {
			return id.ID{}, unauthenticated
		}
		return p.Party, err
	}
}

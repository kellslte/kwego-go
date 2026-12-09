// Package screening holds the explicit opt-in screener for deployments with no standalone
// sanctions/PEP vendor. It is never the default: bootstrap wires it only when the operator sets
// KWEGO_SCREENING=provider_embedded, confirming the Didit workflow includes AML screening.
package screening

import (
	"context"

	"github.com/kwegofx/kwegofx/internal/compliance/app"
	"github.com/kwegofx/kwegofx/internal/compliance/domain"
)

// ProviderEmbedded relies on the KYC vendor's own AML step: the Didit adapter already sends any
// AML hit to review. Nigeria goes through the registry lookup, which does no list screening, so
// every Nigerian case is held for a person until a screening vendor is wired.
type ProviderEmbedded struct{}

func (ProviderEmbedded) Screen(_ context.Context, _ string, sub domain.Submission) (bool, error) {
	if sub.Country == "NG" {
		return false, app.ErrScreeningManual
	}
	return true, nil
}

var _ app.Screener = ProviderEmbedded{}

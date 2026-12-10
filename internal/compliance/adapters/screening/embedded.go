// Package screening holds the screener used when foreign customers are screened inside the Didit
// workflow. It is never the default: bootstrap wires it only for KWEGO_SCREENING=provider_embedded.
package screening

import (
	"context"

	"github.com/kwegofx/kwegofx/internal/compliance/app"
	"github.com/kwegofx/kwegofx/internal/compliance/domain"
)

// ProviderEmbedded relies on Didit's AML step abroad (the Didit adapter sends any hit, or a missing
// AML step, to review). Nigeria is screened by Domestic (Dojah AML); without one, a person does it.
type ProviderEmbedded struct{ Domestic app.Screener }

func (s ProviderEmbedded) Screen(ctx context.Context, ref string, sub domain.Submission) (bool, error) {
	if sub.Country != "NG" {
		return true, nil
	}
	if s.Domestic == nil {
		return false, app.ErrScreeningManual
	}
	return s.Domestic.Screen(ctx, ref, sub)
}

var _ app.Screener = ProviderEmbedded{}

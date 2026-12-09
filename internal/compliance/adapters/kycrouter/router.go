// Package kycrouter picks the KYC vendor by country, as the Laravel app does: Nigeria goes to
// the NIN registry lookup (Dojah), everywhere else to Didit's hosted check.
package kycrouter

import (
	"context"

	"github.com/kwegofx/kwegofx/internal/compliance/app"
)

type Router struct {
	Domestic app.KYCProvider // country "NG"
	Foreign  app.KYCProvider
}

func (r Router) Verify(ctx context.Context, req app.VerifyRequest) (app.Result, error) {
	if req.Sub.Country == "NG" {
		return r.Domestic.Verify(ctx, req)
	}
	return r.Foreign.Verify(ctx, req)
}

var _ app.KYCProvider = Router{}

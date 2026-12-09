// Package unwired holds the placeholder KYC and screening providers used until a vendor is chosen.
// They fail every call, so a submission waits as "submitted" (retried by the sweep) and nothing is
// ever approved without a real answer.
package unwired

import (
	"context"
	"errors"

	"github.com/kwegofx/kwegofx/internal/compliance/app"
	"github.com/kwegofx/kwegofx/internal/compliance/domain"
)

var ErrNotWired = errors.New("compliance: no KYC or screening provider is wired in this build")

type KYC struct{}

func (KYC) Verify(context.Context, string, domain.Tier, domain.Submission) (app.Result, error) {
	return app.Result{}, ErrNotWired
}

type Screener struct{}

func (Screener) Screen(context.Context, string, domain.Submission) (bool, error) {
	return false, ErrNotWired
}

var (
	_ app.KYCProvider = KYC{}
	_ app.Screener    = Screener{}
)

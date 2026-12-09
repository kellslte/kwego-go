// Package providertest is the shared contract every payout provider adapter,
// and every fake, must pass (spec §14.4). It exercises only the port, so the
// same suite can run against a recorded fixture or a provider's sandbox.
package providertest

import (
	"context"
	"testing"
	"time"

	"github.com/kwegofx/kwegofx/internal/payout/app"
	"github.com/kwegofx/kwegofx/internal/platform/id"
	"github.com/kwegofx/kwegofx/internal/platform/money"
)

// Run executes the contract. newProvider must return a fresh provider that
// accepts payouts it is asked to submit.
func Run(t *testing.T, newProvider func(t *testing.T) app.PayoutProvider) {
	gbp, _ := money.NewCurrency("GBP", 2)
	req := func() app.SubmitRequest {
		return app.SubmitRequest{
			ClaimKey: "contract-" + id.V7{}.New().String(), Amount: money.New(1000, gbp),
			Destination: app.Destination{BankCode: "000000", AccountNumber: "00000000", AccountName: "Test", Country: "GB"},
		}
	}
	ctx := func() context.Context {
		c, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		t.Cleanup(cancel)
		return c
	}

	t.Run("submit is idempotent on the claim key", func(t *testing.T) {
		p, r := newProvider(t), req()
		first, err := p.Submit(ctx(), r)
		if err != nil || first.Outcome != app.Accepted || first.Reference == "" {
			t.Fatalf("first submit: %+v %v", first, err)
		}
		again, err := p.Submit(ctx(), r)
		if err != nil || again.Outcome != app.Accepted || again.Reference != first.Reference {
			t.Fatalf("repeat submit must return the same reference: %+v %v", again, err)
		}
	})

	t.Run("lookup of a claim never submitted is unknown, not failed", func(t *testing.T) {
		res, err := newProvider(t).Lookup(ctx(), "never-submitted-"+id.V7{}.New().String())
		if err != nil {
			t.Fatal(err)
		}
		if res.Status != app.LookupUnknown {
			t.Fatalf("got %v: 'never heard of it' is not proof that nothing was paid", res.Status)
		}
	})

	t.Run("lookup after acceptance reports pending or settled", func(t *testing.T) {
		p, r := newProvider(t), req()
		if _, err := p.Submit(ctx(), r); err != nil {
			t.Fatal(err)
		}
		res, err := p.Lookup(ctx(), r.ClaimKey)
		if err != nil || (res.Status != app.LookupPending && res.Status != app.LookupSettled) {
			t.Fatalf("got %+v %v", res, err)
		}
	})

	t.Run("a cancelled context never yields an accepted payout", func(t *testing.T) {
		c, cancel := context.WithCancel(context.Background())
		cancel()
		res, err := newProvider(t).Submit(c, req())
		if err == nil && res.Outcome == app.Accepted {
			t.Fatal("cancelled submit reported Accepted")
		}
	})

	t.Run("the zero outcome is unknown", func(t *testing.T) {
		if (app.SubmitResult{}).Outcome != app.Unknown || (app.LookupResult{}).Status != app.LookupUnknown {
			t.Fatal("zero values must fail closed")
		}
	})
}

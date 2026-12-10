package kycrouter_test

import (
	"context"
	"errors"
	"testing"

	"github.com/kwegofx/kwegofx/internal/compliance/adapters/kycrouter"
	"github.com/kwegofx/kwegofx/internal/compliance/adapters/screening"
	"github.com/kwegofx/kwegofx/internal/compliance/app"
	"github.com/kwegofx/kwegofx/internal/compliance/domain"
)

type named string

func (n named) Verify(context.Context, app.VerifyRequest) (app.Result, error) {
	return app.Result{Reason: string(n)}, nil
}

func TestRoutesByCountry(t *testing.T) {
	r := kycrouter.Router{Domestic: named("dojah"), Foreign: named("didit")}
	for c, want := range map[string]string{"NG": "dojah", "GB": "didit", "US": "didit"} {
		res, _ := r.Verify(context.Background(), app.VerifyRequest{Sub: domain.Submission{Country: c}})
		if res.Reason != want {
			t.Errorf("%s -> %s", c, res.Reason)
		}
	}
}

func TestEmbeddedScreeningHoldsNigeria(t *testing.T) {
	s := screening.ProviderEmbedded{}
	if ok, err := s.Screen(context.Background(), "r", domain.Submission{Country: "NG"}); ok || !errors.Is(err, app.ErrScreeningManual) {
		t.Fatalf("NG must be held for a person: %v %v", ok, err)
	}
	if ok, _ := s.Screen(context.Background(), "r", domain.Submission{Country: "GB"}); !ok {
		t.Fatal("foreign relies on the Didit AML step")
	}
}

type domestic struct{ calls *int }

func (d domestic) Screen(context.Context, string, domain.Submission) (bool, error) {
	*d.calls++
	return false, nil
}

func TestNigeriaIsScreenedByTheDomesticScreenerWhenThereIsOne(t *testing.T) {
	n := 0
	s := screening.ProviderEmbedded{Domestic: domestic{&n}}
	if ok, err := s.Screen(context.Background(), "r", domain.Submission{Country: "NG"}); ok || err != nil || n != 1 {
		t.Fatalf("%v %v %d", ok, err, n)
	}
	if ok, _ := s.Screen(context.Background(), "r", domain.Submission{Country: "GB"}); !ok || n != 1 {
		t.Fatal("abroad is screened inside Didit")
	}
}

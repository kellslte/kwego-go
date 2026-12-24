package domain_test

import (
	"errors"
	"math/big"
	"testing"
	"time"

	"github.com/kwegofx/kwegofx/internal/funding/domain"
)

func TestJudgeCreditsOnlyAFinalCleanConsistentPayin(t *testing.T) {
	good := domain.Evidence{TransactionType: "Payin", Status: "captured", OperStatus: "Captured", ComplianceStatus: "approved",
		Currency: "GBP", OperationCurrency: "GBP", Amount: "99.50000000", OperationAmount: "100"}
	if m, reason := domain.Judge(good); reason != "" || m.Minor() != 9950 || m.Currency().Code() != "GBP" {
		t.Fatalf("%v %q", m, reason)
	}
	for name, tc := range map[string]struct {
		change func(*domain.Evidence)
		want   string
	}{
		"payout":               {func(e *domain.Evidence) { e.TransactionType = "Payout" }, domain.ReasonBadEvidence},
		"pending":              {func(e *domain.Evidence) { e.Status = "pending" }, domain.ReasonNotFinal},
		"unknown status":       {func(e *domain.Evidence) { e.Status = "settled" }, domain.ReasonNotFinal},
		"compliance pending":   {func(e *domain.Evidence) { e.ComplianceStatus = "pending" }, domain.ReasonNotFinal},
		"compliance empty":     {func(e *domain.Evidence) { e.ComplianceStatus = "" }, domain.ReasonNotFinal},
		"compliance rejected":  {func(e *domain.Evidence) { e.ComplianceStatus = "rejected" }, domain.ReasonRefused},
		"returned flag":        {func(e *domain.Evidence) { e.Returned = true }, domain.ReasonRefused},
		"expired":              {func(e *domain.Evidence) { e.Status = "expired" }, domain.ReasonRefused},
		"returned":             {func(e *domain.Evidence) { e.Status = "returned" }, domain.ReasonRefused},
		"unsupported currency": {func(e *domain.Evidence) { e.Currency, e.OperationCurrency = "USD", "USD" }, domain.ReasonBadEvidence},
		"currencies differ":    {func(e *domain.Evidence) { e.OperationCurrency = "EUR" }, domain.ReasonBadEvidence},
		"too precise":          {func(e *domain.Evidence) { e.Amount = "99.501" }, domain.ReasonBadEvidence},
		"exponent":             {func(e *domain.Evidence) { e.Amount = "1e2" }, domain.ReasonBadEvidence},
		"zero":                 {func(e *domain.Evidence) { e.Amount = "0.00" }, domain.ReasonBadEvidence},
		"negative":             {func(e *domain.Evidence) { e.Amount = "-1" }, domain.ReasonBadEvidence},
		"net above gross":      {func(e *domain.Evidence) { e.Amount = "100.01" }, domain.ReasonBadEvidence},
		"no gross":             {func(e *domain.Evidence) { e.OperationAmount = "" }, domain.ReasonBadEvidence},
		"overflow":             {func(e *domain.Evidence) { e.Amount = "999999999999999999999" }, domain.ReasonBadEvidence},
	} {
		e := good
		tc.change(&e)
		if m, reason := domain.Judge(e); reason != tc.want || m.Minor() != 0 {
			t.Errorf("%s: %v %q, want %q", name, m, reason, tc.want)
		}
	}
}

func TestDetailsAndTheVerifiedAddressTheProviderTakes(t *testing.T) {
	now := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	addr := domain.Address{Line1: "12 Analytical Row", Line2: "Flat 3", City: "London", PostalCode: "N1 7AA", Country: "GB"}
	good := domain.Details{BirthPlace: "London", DocumentCountry: "GB", DocumentExpiry: "2030-01-01"}
	if err := good.Validate(addr, now); err != nil {
		t.Fatal(err)
	}
	if addr.Street() != "12 Analytical Row, Flat 3" {
		t.Fatalf("street: %q", addr.Street())
	}
	for name, change := range map[string]func(*domain.Details){
		"no document expiry":      func(d *domain.Details) { d.DocumentExpiry = "" },
		"expiring within a month": func(d *domain.Details) { d.DocumentExpiry = "2027-01-09" },
		"bad document country":    func(d *domain.Details) { d.DocumentCountry = "gb" },
		"accented birth place":    func(d *domain.Details) { d.BirthPlace = "Ìbàdàn" },
	} {
		d := good
		change(&d)
		if err := d.Validate(addr, now); !errors.Is(err, domain.ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, change := range map[string]func(*domain.Address){
		"no postal code": func(a *domain.Address) { a.PostalCode = "" },
		"accented city":  func(a *domain.Address) { a.City = "Lóndon" },
		"no country":     func(a *domain.Address) { a.Country = "" },
	} {
		a := addr
		change(&a)
		if err := good.Validate(a, now); !errors.Is(err, domain.ErrAddressUnsupported) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestOnlyDocumentsTheProviderAccepts(t *testing.T) {
	for in, want := range map[string]string{"Passport": "passport", "drivers_license": "driverLicense", "Driving Licence": "driverLicense", "national_id": "idCard", "residence_permit": "other", "": ""} {
		if got, ok := domain.DocumentType(in); got != want || ok != (want != "") {
			t.Errorf("%q: %q %v", in, got, ok)
		}
	}
}

// Whatever the provider sends as amounts, a credit is positive, exact and never above the gross.
func FuzzJudgeAmounts(f *testing.F) {
	for _, s := range []string{"10.00", "9.995", "-1", "0", "1e3", "10.000", " 5", "92233720368547758.08"} {
		f.Add(s, "10.00")
	}
	f.Fuzz(func(t *testing.T, net, gross string) {
		amount, reason := domain.Judge(domain.Evidence{TransactionType: "Payin", Status: "captured", OperStatus: "captured",
			ComplianceStatus: "clean", Currency: "GBP", OperationCurrency: "GBP", Amount: net, OperationAmount: gross})
		if reason != domain.ReasonNone {
			if amount.Minor() != 0 {
				t.Fatalf("held %q/%q with an amount", net, gross)
			}
			return
		}
		n, ok1 := new(big.Rat).SetString(net)
		g, ok2 := new(big.Rat).SetString(gross)
		if !ok1 || !ok2 || amount.Minor() <= 0 || n.Cmp(g) > 0 || n.Cmp(big.NewRat(amount.Minor(), 100)) != 0 {
			t.Fatalf("credited %d for %q of %q", amount.Minor(), net, gross)
		}
	})
}

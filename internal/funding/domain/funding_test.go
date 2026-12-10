package domain_test

import (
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

func TestDetailsMayStructureTheVerifiedAddressButNotReplaceIt(t *testing.T) {
	now := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	const verified = "12 Analytical Row, London, N1 7AA"
	good := domain.Details{BirthPlace: "London", Street: "12 Analytical Row", City: "London", PostCode: "N1 7AA", Country: "GB", DocumentCountry: "GB", DocumentExpiry: "2030-01-01"}
	if err := good.Validate(verified, "GB", now); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*domain.Details){
		"other street":               func(d *domain.Details) { d.Street = "99 Elsewhere Road" },
		"other post code":            func(d *domain.Details) { d.PostCode = "E1 1AA" },
		"house number dropped":       func(d *domain.Details) { d.Street = "Analytical Row" },
		"words moved about":          func(d *domain.Details) { d.Street, d.City = "London AA", "Row" },
		"city taken from the street": func(d *domain.Details) { d.City = "Row" },
		"punctuation only":           func(d *domain.Details) { d.Street, d.PostCode = ".", "-" },
		"one word street":            func(d *domain.Details) { d.Street = "Row" },
		"other city":                 func(d *domain.Details) { d.City = "Anywhere" },
		"other state":                func(d *domain.Details) { d.State = "Elsewhere" },
		"other residence":            func(d *domain.Details) { d.Country = "FR" },
		"accented city":              func(d *domain.Details) { d.City = "Lóndon" },
		"no document expiry":         func(d *domain.Details) { d.DocumentExpiry = "" },
		"expiring within a month":    func(d *domain.Details) { d.DocumentExpiry = "2027-01-09" },
		"bad country":                func(d *domain.Details) { d.Country = "gb" },
		"expired document":           func(d *domain.Details) { d.DocumentExpiry = "2026-12-10" },
	} {
		d := good
		change(&d)
		if d.Validate(verified, "GB", now) == nil {
			t.Errorf("%s accepted", name)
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

func TestAFlatNumberAndAnUnspacedPostCodeAreAccepted(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	verified := "Flat 5, 12 Example Street, London E1 4AB"
	d := domain.Details{Street: "12 Example Street", City: "London", PostCode: "E14AB", Country: "GB", DocumentCountry: "GB", DocumentExpiry: "2030-01-01"}
	if err := d.Validate(verified, "GB", now); err != nil {
		t.Fatal(err)
	}
	d.Street = "Example Street" // the house number dropped
	if err := d.Validate(verified, "GB", now); err == nil {
		t.Fatal("a street without its number must be refused")
	}
	d.Street, d.PostCode = "12 Example Street", "E14"
	if err := d.Validate(verified, "GB", now); err == nil {
		t.Fatal("half a post code must be refused")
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

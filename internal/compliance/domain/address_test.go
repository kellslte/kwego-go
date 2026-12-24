package domain_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/kwegofx/kwegofx/internal/compliance/domain"
)

func TestAddressValidatesPrintsAndReadsTheOldForm(t *testing.T) {
	a := domain.Address{Line1: "12 Analytical Row", Line2: "Flat 3", City: "London", PostalCode: "N1 7AA", Country: "GB"}
	if err := a.Validate(); err != nil {
		t.Fatal(err)
	}
	if got := a.String(); got != "12 Analytical Row, Flat 3, London, N1 7AA, GB" {
		t.Fatalf("one line: %q", got)
	}
	if got := (domain.Address{Line1: "1 Marina", City: "Lagos", State: "Lagos", Country: "NG"}).String(); got != "1 Marina, Lagos, Lagos, NG" {
		t.Fatalf("no postal code: %q", got)
	}
	for name, bad := range map[string]domain.Address{
		"no street": {City: "London", Country: "GB"}, "no city": {Line1: "1 Row", Country: "GB"},
		"bad country": {Line1: "1 Row", City: "London", Country: "gb"}, "a newline": {Line1: "1 Row\nX", City: "London", Country: "GB"},
	} {
		if bad.Validate() == nil {
			t.Errorf("%s accepted", name)
		}
	}
	// A submission sealed before addresses had parts still opens.
	var sub domain.Submission
	if err := json.Unmarshal([]byte(`{"FullName":"Ada","Address":"12 Analytical Row, London"}`), &sub); err != nil || sub.Address.Line1 != "12 Analytical Row, London" {
		t.Fatalf("old form: %+v %v", sub.Address, err)
	}
	if err := json.Unmarshal([]byte(`{"line1":"1 Row","city":"London","country":"GB","postcode":"N1"}`), &domain.Address{}); err == nil {
		t.Fatal("a misspelt part was dropped silently")
	}
	raw, _ := json.Marshal(domain.Submission{Address: a})
	var back domain.Submission
	if err := json.Unmarshal(raw, &back); err != nil || back.Address != a {
		t.Fatalf("round trip: %+v %v", back.Address, err)
	}
	if (domain.Address{Line1: " 1 Row ", City: "London ", Country: "GB"}).Trimmed() != (domain.Address{Line1: "1 Row", City: "London", Country: "GB"}) {
		t.Error("not trimmed")
	}
	other := domain.Submission{FullName: "Ada", DateOfBirth: "1990-01-01", Country: "NG", NationalID: "12345678901", DocumentType: "passport", DocumentNumber: "A1",
		Address: domain.Address{Line1: "1 Row", City: "London", Country: "GB"}}
	if other.Validate(domain.Tier2, time.Now()) == nil {
		t.Error("an address in another country than the residence was accepted")
	}
}

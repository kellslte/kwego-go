package adapters_test

import (
	"testing"

	"github.com/kwegofx/kwegofx/internal/compliance/adapters"
)

func TestNamesMatchIsExactOnComponentsAndRequiresDistinctOnes(t *testing.T) {
	for _, c := range []struct {
		full  string
		comps []string
		want  bool
	}{
		{"Ada Lovelace", []string{"ADA", "LOVELACE"}, true},
		{"Ada Byron Lovelace", []string{"Lovelace", "Augusta", "Ada"}, true}, // middle names ignored, order free
		{"Ọlá Adé", []string{"Ola", "Ade"}, true},                            // accents folded
		{"Ada Lovelace", []string{"Ada"}, false},                             // one component cannot be both
		{"Ada Ada", []string{"Ada"}, true},                                   // identical first and last
		{"Ada Lovelace", []string{"Adaline", "Lovelace"}, false},             // no substring matching
		{"Ada Lovelace", []string{"Adda", "Lovelace"}, false},                // no fuzzy matching
		{"Ada", []string{"Ada", "Lovelace"}, false},                          // one word cannot show first and last
		{"Иван Петров", []string{"ИВАН", "ПЕТРОВ"}, true},                    // non-Latin scripts work
		{"Иван Петров", []string{"Иван", "Сидоров"}, false},
		{"", []string{"Ada"}, false},
		{"Ada Lovelace", nil, false},
	} {
		if got := adapters.NamesMatch(c.full, c.comps); got != c.want {
			t.Errorf("%q vs %v: got %v", c.full, c.comps, got)
		}
	}
}

func TestSameDocumentIgnoresFormattingButNeverMatchesEmpty(t *testing.T) {
	if !adapters.SameDocument("a 123-456", "A123456") || adapters.SameDocument("", "") || adapters.SameDocument("---", "") || adapters.SameDocument("A1", "A2") {
		t.Fatal("document comparison")
	}
}

func TestAnAddressMatchesOnlyTheWholeVerifiedAddress(t *testing.T) {
	type parts struct{ line1, line2, city, state, postal string }
	const akure = "Flat 2, 1 Example Street, Akure, Ondo, Nigeria"
	for name, c := range map[string]struct {
		p        parts
		verified string
		want     bool
	}{
		"whole":                      {parts{"1 Example Street", "Flat 2", "Akure", "Ondo", ""}, akure, true},
		"flat written last":          {parts{"1 Example Street", "Flat 2", "Akure", "Ondo", ""}, "1 Example Street, Flat 2, Akure, Ondo, Nigeria", true},
		"flat in line 1":             {parts{"Flat 2, 1 Example Street", "", "Akure", "Ondo", ""}, akure, true},
		"case and punctuation":       {parts{"1 Example Street", "", "akure", "", ""}, "1, EXAMPLE STREET, Akure", true},
		"postcode after the city":    {parts{"1 Example Street", "", "Akure", "Ondo", "340110"}, "1 Example Street, Akure 340110, Ondo, Nigeria", true},
		"postcode after the state":   {parts{"1 Example Street", "", "Akure", "Ondo", "340 110"}, "1 Example Street, Akure, Ondo 340110, Nigeria", true},
		"postcode after the country": {parts{"1 Example Street", "", "Akure", "Ondo", "340110"}, "1 Example Street, Akure, Ondo, Nigeria 340110", true},
		"number and one word":        {parts{"12 Marina", "", "Lagos", "", ""}, "12 Marina, Lagos, Nigeria", true},
		"city and state of one name": {parts{"12 Marina", "", "Lagos", "Lagos", ""}, "12 Marina, Lagos, Nigeria", true},
		"both written":               {parts{"12 Marina", "", "Lagos", "Lagos", ""}, "12 Marina, Lagos, Lagos, Nigeria", true},
		"another city":               {parts{"1 Example Street", "Flat 2", "Ibadan", "Ondo", ""}, akure, false},
		"another state":              {parts{"1 Example Street", "Flat 2", "Akure", "Ogun", ""}, akure, false},
		"another number":             {parts{"2 Example Street", "Flat 2", "Akure", "Ondo", ""}, akure, false},
		"another flat":               {parts{"1 Example Street", "Flat 3", "Akure", "Ondo", ""}, akure, false},
		"flat left off":              {parts{"1 Example Street", "", "Akure", "Ondo", ""}, akure, false},
		"state left off":             {parts{"1 Example Street", "Flat 2", "Akure", "", ""}, akure, false},
		"street left off":            {parts{"Plot 12", "", "Lekki", "Lagos", ""}, "Plot 12, Admiralty Way, Lekki, Lagos, Nigeria", false},
		"no city":                    {parts{"1 Example Street", "Flat 2", "", "Ondo", ""}, akure, false},
		"house number left off":      {parts{"5th Avenue", "", "Festac Town", "Lagos", ""}, "12 5th Avenue, Festac Town, Lagos, Nigeria", false},
		"half a number range":        {parts{"14 Allen Avenue", "", "Ikeja", "", ""}, "12-14 Allen Avenue, Ikeja, Nigeria", false},
		"range split into line 2":    {parts{"14 Allen Avenue", "12", "Ikeja", "", ""}, "12-14 Allen Avenue, Ikeja, Nigeria", false},
		"flat number as house":       {parts{"5 Park Road", "", "Ikeja", "", ""}, "Flat No. 5, Park Road, Ikeja, Nigeria", false},
		"flat split into line 2":     {parts{"5 Park Road", "Flat No", "Ikeja", "", ""}, "Flat No. 5, Park Road, Ikeja, Nigeria", false},
		"city from a landmark":       {parts{"1 Example Street", "", "Ibadan", "Ondo", ""}, "1 Example Street, Off Ibadan Road, Akure, Ondo, Nigeria", false},
		"city from the street's end": {parts{"12 Example", "", "Street", "Akure", ""}, "12 Example Street, Akure, Nigeria", false},
		"country as city":            {parts{"1 Example Street", "", "Nigeria", "", ""}, "1 Example Street, Akure, Nigeria", false},
		"country as postcode":        {parts{"1 Example Street", "", "Akure", "", "Nigeria"}, "1 Example Street, Akure, Nigeria", false},
		"flat as postcode":           {parts{"1 Example Street", "", "Akure", "", "Flat 2"}, "1 Example Street, Flat 2, Akure, Nigeria", false},
		"phase as postcode":          {parts{"12 Admiralty Way", "", "Lekki", "Lagos", "1"}, "12 Admiralty Way, Lekki Phase 1, Lagos, Nigeria", false},
		"a postcode nobody verified": {parts{"1 Example Street", "Flat 2", "Akure", "Ondo", "340110"}, akure, false},
		"no number":                  {parts{"Adeola Street", "", "Lagos", "", ""}, "Adeola Street, Lagos, Nigeria", false},
		"nothing verified":           {parts{"1 Example Street", "", "Akure", "", ""}, "", false},
		"nothing typed":              {parts{}, akure, false},
	} {
		if got := adapters.NigerianAddressMatches(c.p.line1, c.p.line2, c.p.city, c.p.state, c.p.postal, c.verified); got != c.want {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
	}
}

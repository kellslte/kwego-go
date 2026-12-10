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

func TestAddressMatchNeedsEveryTypedWord(t *testing.T) {
	if !adapters.AddressMatches("1 Example Street", "1, EXAMPLE STREET, Akure, Nigeria") ||
		adapters.AddressMatches("1 Example Street", "12 Example Close") || adapters.AddressMatches("Akure", "Akure") ||
		adapters.AddressMatches("12 Allen Avenue Ikeja", "5 Allen Avenue, Block 12, Ikeja") ||
		adapters.AddressMatches("Lagos Nigeria", "12 Adeola Street, Lagos, Nigeria") || adapters.AddressMatches("Adeola Street Lagos", "12 Adeola Street, Lagos") || adapters.AddressMatches("", "") {
		t.Fatal("address comparison")
	}
}

func TestAFlatNumberIsNotAHouseNumber(t *testing.T) {
	if adapters.AddressMatches("5 Park Road", "Unit 5, Park Road, Ikeja") {
		t.Fatal("matched a unit number")
	}
}

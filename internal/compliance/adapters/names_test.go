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

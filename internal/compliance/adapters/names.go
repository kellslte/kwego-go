// Package adapters holds helpers shared by the KYC provider adapters of the compliance context.
package adapters

import (
	"slices"
	"strings"
	"unicode"

	"golang.org/x/text/runes"
	"golang.org/x/text/transform"
	"golang.org/x/text/unicode/norm"
)

var fold = transform.Chain(norm.NFD, runes.Remove(runes.In(unicode.Mn)), norm.NFC)

// NormaliseName lower-cases, strips accents and keeps letters of any script, so "Ọlá-Adé" and "olaade"
// compare equal. Matching stays exact on the result: no fuzzy, substring or phonetic matching.
func NormaliseName(s string) string {
	out, _, err := transform.String(fold, strings.TrimSpace(s))
	if err != nil {
		out = s
	}
	var b strings.Builder
	for _, r := range strings.ToLower(out) {
		if unicode.IsLetter(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// FirstLast returns the first and last whitespace-separated parts of a full name, normalised.
// A single-part name returns the same value twice (NamesMatch itself refuses those).
func FirstLast(full string) (first, last string) {
	parts := strings.Fields(full)
	if len(parts) == 0 {
		return "", ""
	}
	return NormaliseName(parts[0]), NormaliseName(parts[len(parts)-1])
}

// NamesMatch applies the Laravel rule: the submitted first and last names must each equal a
// provider-verified name component exactly, and when they differ they must be two DISTINCT
// components (one provider field cannot satisfy both).
func NamesMatch(fullName string, providerComponents []string) bool {
	if len(strings.Fields(fullName)) < 2 {
		return false // one word cannot show first AND last name: a person decides
	}
	first, last := FirstLast(fullName)
	if first == "" || last == "" {
		return false
	}
	var comps []string
	for _, c := range providerComponents {
		if n := NormaliseName(c); n != "" {
			comps = append(comps, n)
		}
	}
	var fi, li []int
	for i, c := range comps {
		if c == first {
			fi = append(fi, i)
		}
		if c == last {
			li = append(li, i)
		}
	}
	if len(fi) == 0 || len(li) == 0 {
		return false
	}
	if first == last {
		return true
	}
	for _, a := range fi {
		for _, b := range li {
			if a != b {
				return true
			}
		}
	}
	return false
}

// SameDocument compares document numbers ignoring case, spaces and punctuation. Empty never matches.
func SameDocument(typed, verified string) bool {
	clean := func(v string) string {
		return strings.Map(func(r rune) rune {
			if unicode.IsLetter(r) || unicode.IsDigit(r) {
				return unicode.ToUpper(r)
			}
			return -1
		}, v)
	}
	a := clean(typed)
	return a != "" && a == clean(verified)
}

// subUnits are words after which a number names a part of a building.
var subUnits = []string{"flat", "unit", "apartment", "apt", "suite", "block", "shop", "room", "office"}

// AddressMatches is deliberately strict: the typed address must be street level (at least three
// words, one holding a number) and appear in the verified address as one run of words, so a house
// number cannot be borrowed from a block or flat elsewhere in it. Anything looser ("1 Example
// Street" against "12 Example Close") goes to a person.
func AddressMatches(typed, verified string) bool {
	words := func(v string) []string {
		return strings.FieldsFunc(strings.ToLower(v), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
	}
	have, want := words(verified), words(typed)
	if len(want) < 3 || !slices.ContainsFunc(want, func(w string) bool { return strings.IndexFunc(w, unicode.IsDigit) >= 0 }) {
		return false
	}
	for i := 0; i+len(want) <= len(have); i++ {
		// "Flat 5, Park Road" is not "5 Park Road".
		if slices.Equal(have[i:i+len(want)], want) && (i == 0 || !slices.Contains(subUnits, have[i-1])) {
			return true
		}
	}
	return false
}

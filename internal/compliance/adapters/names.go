// Package adapters holds helpers shared by the KYC provider adapters of the compliance context.
package adapters

import (
	"regexp"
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

var nigerianPostcode = regexp.MustCompile(`^[0-9]{6}$`)

// NigerianAddressMatches checks a structured address against the one line a provider verified.
// The parts, in order, must account for ALL of the verified address: nothing typed that was not
// verified, and nothing verified left out. So a part cannot be borrowed from elsewhere in the
// address, nor a house number, flat or state dropped. Whatever does not fit goes to a person.
//
// The order is line 1 and line 2 (either first), city, state, country, with the postal code
// anywhere from the city on. Each part but the postal code starts where a comma does. A state
// may be missing from the verified address only when it has the city's name.
func NigerianAddressMatches(line1, line2, city, state, postal, verified string) bool {
	words := func(v string) []string {
		return strings.FieldsFunc(strings.ToLower(v), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
	}
	var have []string
	starts := map[int]bool{} // where a comma-separated segment begins
	for _, segment := range strings.Split(verified, ",") {
		starts[len(have)] = true
		have = append(have, words(segment)...)
	}
	l1, l2, c, st := words(line1), words(line2), words(city), words(state)
	code := strings.Join(strings.Fields(postal), "")
	if len(l1) < 2 || strings.IndexFunc(line1, unicode.IsDigit) < 0 || len(c) == 0 || (code != "" && !nigerianPostcode.MatchString(code)) {
		return false
	}
	fits := func(parts ...[]string) bool {
		var all []string
		for _, part := range parts {
			isCode := len(part) == 1 && part[0] == code
			if len(part) > 0 && !isCode && !starts[len(all)] {
				return false
			}
			all = append(all, part...)
		}
		return slices.Equal(all, have)
	}
	states := [][]string{st}
	if slices.Equal(st, c) {
		states = append(states, nil) // "Lagos" once for both
	}
	for _, lines := range [][2][]string{{l1, l2}, {l2, l1}} {
		for _, s := range states {
			for _, country := range [][]string{{"nigeria"}, nil} {
				if code == "" {
					if fits(lines[0], lines[1], c, s, country) {
						return true
					}
					continue
				}
				zip := []string{code}
				if fits(lines[0], lines[1], c, zip, s, country) || fits(lines[0], lines[1], c, s, zip, country) || fits(lines[0], lines[1], c, s, country, zip) {
					return true
				}
			}
		}
	}
	return false
}

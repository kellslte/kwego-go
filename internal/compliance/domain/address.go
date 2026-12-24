package domain

import (
	"bytes"
	"encoding/json"
	"strings"
	"unicode/utf8"
)

// Address is a postal address as the customer gives it for verification. Providers that want
// parts get the parts; those that want one line get String.
type Address struct {
	Line1      string `json:"line1"`                 // street and number; required
	Line2      string `json:"line2,omitempty"`       // flat, building
	City       string `json:"city"`                  // required
	State      string `json:"state,omitempty"`       // state, province or county
	PostalCode string `json:"postal_code,omitempty"` // not every country has one
	Country    string `json:"country"`               // ISO 3166-1 alpha-2; required
}

// Trimmed is the address without surrounding spaces in any part.
func (a Address) Trimmed() Address {
	t := strings.TrimSpace
	return Address{Line1: t(a.Line1), Line2: t(a.Line2), City: t(a.City), State: t(a.State), PostalCode: t(a.PostalCode), Country: t(a.Country)}
}

// Validate requires the street, city and country, and bounds every part.
func (a Address) Validate() error {
	for _, p := range []string{a.Line1, a.Line2, a.City, a.State, a.PostalCode} {
		if utf8.RuneCountInString(p) > 120 || strings.ContainsAny(p, "\r\n\t") {
			return ErrInvalid
		}
	}
	if strings.TrimSpace(a.Line1) == "" || strings.TrimSpace(a.City) == "" || len(a.Country) != 2 || a.Country != strings.ToUpper(a.Country) {
		return ErrInvalid
	}
	return nil
}

// String is the address on one line: "Line1, Line2, City, State PostalCode, Country".
func (a Address) String() string {
	var parts []string
	for _, p := range []string{a.Line1, a.Line2, a.City, strings.TrimSpace(a.State + " " + a.PostalCode), a.Country} {
		if p = strings.TrimSpace(p); p != "" {
			parts = append(parts, p)
		}
	}
	return strings.Join(parts, ", ")
}

// UnmarshalJSON also reads a submission sealed before addresses had parts: the old one-line
// address becomes Line1, and the case is then judged as it was.
func (a *Address) UnmarshalJSON(b []byte) error {
	var line string
	if json.Unmarshal(b, &line) == nil {
		*a = Address{Line1: line}
		return nil
	}
	type plain Address
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields() // a misspelt part must not be dropped silently
	return dec.Decode((*plain)(a))
}

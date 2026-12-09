// Package domain defines the runtime controls: typed, default-safe, and classified by whether a
// change can move money.
package domain

import (
	"errors"
	"fmt"
	"strconv"
)

type Type string

const (
	Bool Type = "bool"
	Int  Type = "int"
)

var (
	ErrUnknownControl = errors.New("controls: unknown control")
	ErrBadValue       = errors.New("controls: value is not valid for this control")
)

// Definition is code, not data: adding a control is a reviewed change, and a key with no
// definition can never be read as anything but an error.
type Definition struct {
	Key     string
	Type    Type
	Default string // the safe state before anyone has set it
	// MoneyAffecting changes need a second person (four-eyes) unless they only tighten (see Restrictive).
	MoneyAffecting bool
	Min, Max       int64 // Int only
	// ClosedBool is the Bool value that restricts activity (e.g. false for "payout.enabled").
	ClosedBool  bool
	Description string
}

// Canonical validates and normalizes a value ("TRUE" is not accepted; one spelling only).
func (d Definition) Canonical(v string) (string, error) {
	switch d.Type {
	case Bool:
		if v == "true" || v == "false" {
			return v, nil
		}
	case Int:
		n, err := strconv.ParseInt(v, 10, 64)
		if err == nil && n >= d.Min && n <= d.Max && strconv.FormatInt(n, 10) == v {
			return v, nil
		}
	}
	return "", fmt.Errorf("%w: %s", ErrBadValue, d.Key)
}

// Restrictive reports whether moving cur -> next only tightens things: closing a switch or
// lowering a limit. Tightening is what an operator needs in an incident, so it must not wait for
// a second person; loosening always does when the control is money-affecting.
func (d Definition) Restrictive(cur, next string) bool {
	switch d.Type {
	case Bool:
		return next == strconv.FormatBool(d.ClosedBool) && cur != next
	case Int:
		c, _ := strconv.ParseInt(cur, 10, 64)
		n, _ := strconv.ParseInt(next, 10, 64)
		return n < c
	}
	return false
}

// Registry is the set of known controls.
type Registry struct{ defs map[string]Definition }

func NewRegistry(defs ...Definition) (Registry, error) {
	m := map[string]Definition{}
	for _, d := range defs {
		if _, dup := m[d.Key]; dup {
			return Registry{}, fmt.Errorf("controls: %s defined twice", d.Key)
		}
		if _, err := d.Canonical(d.Default); err != nil {
			return Registry{}, fmt.Errorf("controls: default of %s is invalid: %w", d.Key, err)
		}
		if d.Description == "" {
			return Registry{}, fmt.Errorf("controls: %s has no description", d.Key)
		}
		m[d.Key] = d
	}
	return Registry{defs: m}, nil
}

// All lists the definitions (for composing a larger registry).
func (r Registry) All() []Definition {
	out := make([]Definition, 0, len(r.defs))
	for _, d := range r.defs {
		out = append(out, d)
	}
	return out
}

func (r Registry) Get(key string) (Definition, error) {
	d, ok := r.defs[key]
	if !ok {
		return Definition{}, ErrUnknownControl
	}
	return d, nil
}

// Keys of the controls the platform itself reads.
const (
	PayoutEnabled  = "payout.enabled"
	FundingEnabled = "funding.enabled"
	SMSRequired    = "identity.sms_required"
	SignupEnabled  = "identity.signup_enabled"
)

// Platform is the real registry. Capabilities start closed: nothing moves until someone opens it.
func Platform() Registry {
	r, err := NewRegistry(
		Definition{Key: PayoutEnabled, Type: Bool, Default: "false", MoneyAffecting: true, ClosedBool: false, Description: "Customers may withdraw money."},
		Definition{Key: FundingEnabled, Type: Bool, Default: "false", MoneyAffecting: true, ClosedBool: false, Description: "Customers may add money."},
		Definition{Key: SMSRequired, Type: Bool, Default: "true", MoneyAffecting: true, ClosedBool: true, Description: "A verified phone is required before money moves."},
		Definition{Key: SignupEnabled, Type: Bool, Default: "true", MoneyAffecting: false, ClosedBool: false, Description: "New customers may register."},
	)
	if err != nil {
		panic(err) // a code mistake caught by tests, never a runtime condition
	}
	return r
}

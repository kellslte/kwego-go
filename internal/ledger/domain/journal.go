// Package domain holds the ledger's rules. It imports only the standard
// library and internal/platform. The database enforces the same rules a second
// time (see db/migrations), so a bug in one layer cannot corrupt money.
package domain

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/kwegofx/kwegofx/internal/platform/id"
	"github.com/kwegofx/kwegofx/internal/platform/money"
)

var (
	ErrTooFewLegs  = errors.New("ledger: a journal needs at least two legs")
	ErrZeroLeg     = errors.New("ledger: a leg amount must not be zero")
	ErrUnbalanced  = errors.New("ledger: journal does not balance to zero per currency")
	ErrNoKey       = errors.New("ledger: journal needs an idempotency key")
	ErrNoReference = errors.New("ledger: journal needs a reference")
	// ErrAccountCurrency: one journal names the same account in two currencies.
	ErrAccountCurrency = errors.New("ledger: an account appears in more than one currency")
)

// Leg is one signed amount on one account: positive increases the account,
// negative decreases it.
type Leg struct {
	Account id.ID
	Amount  money.Money
}

// Journal is an atomic, balanced set of legs. It is immutable once built;
// construct it only with NewJournal.
type Journal struct {
	id      id.ID
	key     string
	kind    string
	refType string
	refID   id.ID
	legs    []Leg
}

// NewJournal validates the invariants: at least two non-zero legs, each
// currency summing to exactly zero, and an idempotency key and reference.
func NewJournal(jid id.ID, key, kind, refType string, refID id.ID, legs []Leg) (Journal, error) {
	switch {
	case key == "":
		return Journal{}, ErrNoKey
	case kind == "" || refType == "" || refID == (id.ID{}):
		return Journal{}, ErrNoReference
	case len(legs) < 2:
		return Journal{}, ErrTooFewLegs
	}
	sums := map[string]int64{}
	acctCur := map[id.ID]string{}
	for _, l := range legs {
		if l.Amount.IsZero() {
			return Journal{}, ErrZeroLeg
		}
		code := l.Amount.Currency().Code()
		if prev, seen := acctCur[l.Account]; seen && prev != code {
			return Journal{}, ErrAccountCurrency
		}
		acctCur[l.Account] = code
		s, ok := money.AddInt64(sums[code], l.Amount.Minor())
		if !ok {
			return Journal{}, money.ErrOverflow
		}
		sums[code] = s
	}
	for _, s := range sums {
		if s != 0 {
			return Journal{}, ErrUnbalanced
		}
	}
	return Journal{id: jid, key: key, kind: kind, refType: refType, refID: refID, legs: append([]Leg(nil), legs...)}, nil
}

func (j Journal) ID() id.ID       { return j.id }
func (j Journal) Key() string     { return j.key }
func (j Journal) Kind() string    { return j.kind }
func (j Journal) RefType() string { return j.refType }
func (j Journal) RefID() id.ID    { return j.refID }
func (j Journal) Legs() []Leg     { return append([]Leg(nil), j.legs...) }

// Fingerprint identifies the journal's content independent of leg order and of
// its generated id. A repeated idempotency key with a different fingerprint is
// a client bug and must be refused, not replayed.
func (j Journal) Fingerprint() []byte {
	lines := make([]string, 0, len(j.legs))
	for _, l := range j.legs {
		lines = append(lines, fmt.Sprintf("%s|%s|%d", l.Account, l.Amount.Currency().Code(), l.Amount.Minor()))
	}
	sort.Strings(lines)
	h := sha256.Sum256([]byte(strings.Join([]string{j.kind, j.refType, j.refID.String(), strings.Join(lines, ";")}, "\n")))
	return h[:]
}

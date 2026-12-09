// Package domain is the payout state machine. It imports only the standard
// library and internal/platform, performs no I/O, and takes time as a parameter.
//
//	requested ─begin──▶ reserving ─reserve─▶ reserved ─claim──▶ submitting ─accept──▶ submitted ─settle──▶ settled
//	                       │                    │                   │                     │
//	                       └─reject─▶ rejected  └─release─▶ released│                     │
//	                                            (pre-submission    ├──fail──▶ failed ─reverse─▶ reversed
//	                                             only)             └─unknown─▶ uncertain ─settle/fail (reconcile only)
//
// `reserving` and `submitting` are the same idea at two points: a conditional
// write that grants ONE actor the exclusive right to perform an external effect
// (post the reservation, call the provider). Whoever loses that write does nothing.
//
// Invariants (also enforced by CHECK constraints in db/migrations):
//   - Only a payout that never reached `submitting` can be released.
//   - `submitting` means "we may have called the provider": from there a
//     failure to learn the outcome becomes `uncertain`, never a release.
//   - `settled`, `released`, `reversed` and `rejected` are terminal.
//   - Every transition returns a new value; a Payout is never mutated in place.
package domain

import (
	"errors"
	"fmt"
	"time"

	"github.com/kwegofx/kwegofx/internal/platform/id"
	"github.com/kwegofx/kwegofx/internal/platform/money"
)

type State string

const (
	Requested  State = "requested"  // row exists, money not yet reserved
	Reserving  State = "reserving"  // one actor holds the exclusive right to post the reservation
	Rejected   State = "rejected"   // reservation refused (insufficient funds); terminal
	Reserved   State = "reserved"   // funds moved wallet -> in-flight; no provider call yet
	Submitting State = "submitting" // claim taken; the provider MAY have been called
	Submitted  State = "submitted"  // provider accepted; awaiting settlement
	Settled    State = "settled"    // provider confirmed; terminal
	Failed     State = "failed"     // provider definitively did not pay; awaiting reversal
	Uncertain  State = "uncertain"  // outcome unknown; resolved only by reconciliation
	Released   State = "released"   // cancelled before any submission; funds returned; terminal
	Reversed   State = "reversed"   // failed payout's funds returned; terminal
)

var (
	ErrInvalidTransition = errors.New("payout: invalid state transition")
	ErrBadPayout         = errors.New("payout: invalid payout")
)

// ReturnRoute is where the funds of a released or reversed payout went.
type ReturnRoute string

const (
	ToWallet         ReturnRoute = ""                  // back in the customer's wallet
	Parked           ReturnRoute = "suspense"          // held in suspense: the wallet could not take them
	ReleasedFromHold ReturnRoute = "suspense_released" // staff moved them from suspense to the wallet
)

// Payout is immutable: use the transition methods, which return a new value.
type Payout struct {
	ID          id.ID
	Party       id.ID
	Quote       id.ID // one payout per quote, ever (UNIQUE in the database)
	Beneficiary id.ID
	Amount      money.Money // what the provider receives
	Fee         money.Money // the platform fee, same currency; the wallet is debited Amount + Fee
	Provider    string
	ClaimKey    string // server-generated, stable, the only identity the provider sees
	State       State

	ProviderRef string
	FailureCode string

	SubmissionStartedAt *time.Time // set when the claim is taken; never cleared
	// LedgerDone is false while a settle/release/reverse journal still has to be
	// posted. State changes first (it grants the exclusive right to act); the
	// idempotent journal follows, and a sweeper finishes any that crashed between.
	LedgerDone bool
	// ReturnRoute says where a released or reversed payout's funds went. Normally
	// the customer's wallet (""). If the wallet cannot take them (frozen, closed)
	// they are parked in suspense until staff release them.
	ReturnRoute ReturnRoute

	Version   int64
	CreatedAt time.Time
	UpdatedAt time.Time
}

// New builds a payout in `requested`. The claim key derives from the payout's
// own id, so it is stable across every retry and never comes from the client.
func New(pid, party, quote, beneficiary id.ID, amount, fee money.Money, provider string, now time.Time) (Payout, error) {
	if fee == (money.Money{}) {
		fee = money.New(0, amount.Currency()) // an unset fee means no fee
	}
	if _, err := amount.Add(fee); err != nil { // same currency, and the total cannot overflow
		return Payout{}, fmt.Errorf("%w: amount and fee: %v", ErrBadPayout, err)
	}
	switch {
	case fee.Minor() < 0:
		return Payout{}, fmt.Errorf("%w: fee must not be negative", ErrBadPayout)
	case pid == (id.ID{}) || party == (id.ID{}) || quote == (id.ID{}) || beneficiary == (id.ID{}):
		return Payout{}, fmt.Errorf("%w: missing id", ErrBadPayout)
	case amount.Minor() <= 0:
		return Payout{}, fmt.Errorf("%w: amount must be positive", ErrBadPayout)
	case provider == "":
		return Payout{}, fmt.Errorf("%w: missing provider", ErrBadPayout)
	}
	return Payout{
		ID: pid, Party: party, Quote: quote, Beneficiary: beneficiary, Amount: amount, Fee: fee,
		Provider: provider, ClaimKey: "kwego-po-" + pid.String(), State: Requested,
		LedgerDone: true, CreatedAt: now, UpdatedAt: now,
	}, nil
}

// Total is what leaves the customer's wallet: amount plus fee.
func (p Payout) Total() (money.Money, error) { return p.Amount.Add(p.Fee) }

func (p Payout) move(now time.Time, to State, from ...State) (Payout, error) {
	for _, f := range from {
		if p.State == f {
			p.State, p.UpdatedAt = to, now
			return p, nil
		}
	}
	return Payout{}, fmt.Errorf("%w: %s -> %s", ErrInvalidTransition, p.State, to)
}

// BeginReserve grants the caller the exclusive right to post the reservation.
func (p Payout) BeginReserve(now time.Time) (Payout, error) { return p.move(now, Reserving, Requested) }

// Reclaim renews the exclusive right on a reservation whose holder went quiet.
// The caller decides staleness; the version check makes one reclaimer win.
func (p Payout) Reclaim(now time.Time) (Payout, error) { return p.move(now, Reserving, Reserving) }

func (p Payout) Reserve(now time.Time) (Payout, error) { return p.move(now, Reserved, Reserving) }

// Reject ends a payout whose reservation was refused. Only the holder of the
// exclusive reserving right can reject, so no concurrent resume can have posted
// the reservation journal: a replayed journal succeeds, it is never "refused".
func (p Payout) Reject(code string, now time.Time) (Payout, error) {
	q, err := p.move(now, Rejected, Reserving)
	q.FailureCode = code
	q.LedgerDone = false // a stale holder may have posted the reservation over us: check and unwind
	return q, err
}

// Claim takes the exclusive right to call the provider. From here on the
// payout can never be released, only settled, failed or flagged uncertain.
func (p Payout) Claim(now time.Time) (Payout, error) {
	q, err := p.move(now, Submitting, Reserved)
	if err == nil {
		q.SubmissionStartedAt = &now
	}
	return q, err
}

// Release cancels a payout that was never submitted. It is the only path that
// returns funds without the provider's say-so, and only before any claim.
func (p Payout) Release(now time.Time) (Payout, error) {
	if p.SubmissionStartedAt != nil {
		return Payout{}, fmt.Errorf("%w: released after submission", ErrInvalidTransition)
	}
	q, err := p.move(now, Released, Reserved)
	q.LedgerDone = false
	return q, err
}

// Accept records that the provider took the payout. Only valid from submitting;
// if a webhook already moved the payout on, the caller treats this as stale.
func (p Payout) Accept(ref string, now time.Time) (Payout, error) {
	q, err := p.move(now, Submitted, Submitting, Uncertain) // uncertain: a late reply or lookup proves it was accepted
	q.ProviderRef = ref
	return q, err
}

// Fail records a definitive provider failure (never a timeout or unknown).
func (p Payout) Fail(code string, now time.Time) (Payout, error) {
	q, err := p.move(now, Failed, Submitting, Submitted, Uncertain)
	q.FailureCode = code
	return q, err
}

// MarkUncertain records that the outcome of the submission call is unknown. It never releases funds.
func (p Payout) MarkUncertain(now time.Time) (Payout, error) {
	return p.move(now, Uncertain, Submitting) // never from submitted: an accepted payout is not "unknown"
}

// Settle records provider-confirmed payment. Allowed from submitting because a
// webhook can beat our own bookkeeping, and from uncertain via reconciliation.
func (p Payout) Settle(ref string, now time.Time) (Payout, error) {
	q, err := p.move(now, Settled, Submitting, Submitted, Uncertain)
	if err == nil {
		if ref != "" && q.ProviderRef == "" { // the reference recorded at acceptance is evidence: never overwritten
			q.ProviderRef = ref
		}
		q.LedgerDone = false
	}
	return q, err
}

// Reverse returns the funds of a definitively failed payout.
func (p Payout) Reverse(now time.Time) (Payout, error) {
	q, err := p.move(now, Reversed, Failed)
	q.LedgerDone = false
	return q, err
}

// ParkReturn records that the return journal was posted to suspense, not to the
// wallet, so the journal is done but the customer is not yet whole.
func (p Payout) ParkReturn(now time.Time) (Payout, error) {
	if (p.State != Released && p.State != Reversed && p.State != Rejected) || p.ReturnRoute != ToWallet {
		return Payout{}, fmt.Errorf("%w: park return in %s/%q", ErrInvalidTransition, p.State, p.ReturnRoute)
	}
	p.ReturnRoute, p.LedgerDone, p.UpdatedAt = Parked, true, now
	return p, nil
}

// UnparkReturn records that staff moved parked funds from suspense to the wallet.
func (p Payout) UnparkReturn(now time.Time) (Payout, error) {
	if p.ReturnRoute != Parked {
		return Payout{}, fmt.Errorf("%w: nothing parked (%q)", ErrInvalidTransition, p.ReturnRoute)
	}
	p.ReturnRoute, p.UpdatedAt = ReleasedFromHold, now
	return p, nil
}

// LedgerApplied records that the settle/release/reverse journal is posted.
func (p Payout) LedgerApplied(now time.Time) (Payout, error) {
	switch p.State {
	case Settled, Released, Reversed, Rejected:
		p.LedgerDone, p.UpdatedAt = true, now
		return p, nil
	}
	return Payout{}, fmt.Errorf("%w: no ledger effect in state %s", ErrInvalidTransition, p.State)
}

func (s State) Terminal() bool {
	return s == Settled || s == Released || s == Reversed || s == Rejected
}

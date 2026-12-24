package app

import (
	"context"
	"errors"
	"time"

	"github.com/kwegofx/kwegofx/internal/payout/domain"
	"github.com/kwegofx/kwegofx/internal/platform/id"
)

// RequestPayout creates a payout from a server-priced quote and reserves the
// funds. The client supplies only the quote id: amount, currency, provider and
// beneficiary all come from the quote. Calling it again for the same quote
// resumes the same payout; it never creates a second one.
//
// Callers must inspect the returned State. `reserved` means accepted;
// `reserving` means another caller is mid-reservation (retry shortly); a
// definitive refusal returns ErrInsufficientFunds on every call, first or retry.
func (s *Service) RequestPayout(ctx context.Context, party, quote id.ID) (domain.Payout, error) {
	q, err := s.d.Quotes.Get(ctx, quote)
	if err != nil {
		return domain.Payout{}, err
	}
	if q.Party != party {
		return domain.Payout{}, ErrQuoteNotFound // never reveal that another party's quote exists
	}
	if err := s.d.Eligibility.Check(ctx, party, ActionPayout, q.Amount); err != nil {
		if errors.Is(err, ErrNotEligible) {
			return domain.Payout{}, err
		}
		s.d.Log.Warn("eligibility could not be determined", "party", party, "err", err)
		return domain.Payout{}, ErrPolicyUnavailable // fail closed, retryable, no internal detail in the error
	}

	p, err := s.d.Repo.GetByQuote(ctx, quote)
	switch {
	case err == nil:
		if p.Party != party {
			return domain.Payout{}, ErrQuoteNotFound
		}
	case errors.Is(err, ErrNotFound):
		now := s.d.Clock.Now()
		if !now.Before(q.ExpiresAt) {
			return domain.Payout{}, ErrQuoteExpired
		}
		b, err := s.d.Beneficiary.Get(ctx, q.Beneficiary)
		if err != nil {
			return domain.Payout{}, err
		}
		if b.Party != party || !b.Verified {
			return domain.Payout{}, ErrBeneficiaryNotUsable
		}
		np, err := domain.New(s.d.IDs.New(), party, q.ID, q.Beneficiary, q.Amount, q.Fee, q.Provider, now)
		if err != nil {
			return domain.Payout{}, err
		}
		stored, _, err := s.d.Repo.Insert(ctx, np)
		if err != nil {
			return domain.Payout{}, err
		}
		if stored.Party != party {
			return domain.Payout{}, ErrQuoteNotFound
		}
		p = stored
	default:
		return domain.Payout{}, err
	}
	return s.reserve(ctx, p)
}

// reserve takes a payout from `requested` to `reserved` (or `rejected`).
//
// The conditional write requested -> reserving grants ONE actor the exclusive
// right to post the reservation journal, and every later write by that actor is
// fenced on the version that claim produced. So an actor that went quiet, was
// reclaimed, and then wakes up cannot reject or reserve over the reclaimer: its
// write fails and it stands down. Only the current holder can reject, and a
// replayed journal succeeds rather than being refused, so a refusal is never
// issued for a payout whose funds are already reserved. A holder that crashes
// leaves `reserving`; after StaleReserving the sweeper reclaims it.
func (s *Service) reserve(ctx context.Context, p domain.Payout) (_ domain.Payout, err error) {
	var claim func(domain.Payout) (domain.Payout, error)
	switch p.State {
	case domain.Rejected:
		return p, rejectionError(p)
	case domain.Requested:
		// Readiness fails closed BEFORE any money moves: a payout that cannot be
		// submitted must not hold funds. SubmitPayout checks again (execution boundary).
		if _, err := s.d.Providers.For(p.Provider); err != nil {
			return p, err
		}
		claim = func(c domain.Payout) (domain.Payout, error) { return c.BeginReserve(s.d.Clock.Now()) }
	case domain.Reserving:
		if s.d.Clock.Now().Sub(p.UpdatedAt) < s.d.Config.StaleReserving {
			return p, nil // another actor is on it
		}
		claim = func(c domain.Payout) (domain.Payout, error) {
			now := s.d.Clock.Now()
			if now.Sub(c.UpdatedAt) < s.d.Config.StaleReserving {
				return c, domain.ErrInvalidTransition
			}
			return c.Reclaim(now)
		}
	default:
		return p, nil
	}
	held, err := s.apply(ctx, p.ID, claim)
	if errors.Is(err, domain.ErrInvalidTransition) {
		return s.afterLostRace(ctx, p.ID, err) // lost the claim: report whatever the winner has done
	}
	if err != nil {
		return p, err
	}

	wctx, cancel := s.detached(ctx) // the ledger call and the writes after it must outlive the request
	defer cancel()
	defer func() { err = detachedFailure(err) }()
	fenced := func(f func(domain.Payout, time.Time) (domain.Payout, error)) func(domain.Payout) (domain.Payout, error) {
		return func(c domain.Payout) (domain.Payout, error) {
			if c.Version != held.Version {
				return c, domain.ErrInvalidTransition // someone reclaimed it: stand down
			}
			return f(c, s.d.Clock.Now())
		}
	}
	reject := func(code string, out error) (domain.Payout, error) {
		r, aerr := s.apply(wctx, p.ID, fenced(func(c domain.Payout, now time.Time) (domain.Payout, error) { return c.Reject(code, now) }))
		if aerr != nil {
			return s.afterLostRace(wctx, p.ID, aerr)
		}
		// A stale holder may have posted the reservation after our refusal was
		// decided: if the journal exists, give it back. Failure here is retried by
		// the sweeper (the rejection owes a journal check until ledger_done).
		if ferr := s.finishLedger(wctx, p.ID); ferr != nil {
			s.d.Log.Error("could not confirm a rejected payout holds no reservation", "payout", p.ID, "err", ferr)
		}
		return r, out
	}
	// A reservation not yet posted must not be made at a price the customer was
	// never offered. Once a journal exists the reservation is a fact, and expiry
	// after reservation never authorises a refund, so it is not re-checked then.
	needExpiryCheck := p.State == domain.Requested
	posted := false
	if p.State == domain.Reserving {
		var perr error
		posted, perr = s.d.Ledger.Reserved(wctx, s.ref(held))
		if perr != nil {
			return held, perr
		}
		needExpiryCheck = !posted
	}
	if needExpiryCheck {
		q, qerr := s.d.Quotes.Get(wctx, p.Quote)
		if errors.Is(qerr, ErrQuoteNotFound) && !posted {
			return reject("quote_expired", ErrQuoteExpired) // the offer is gone and nothing is reserved: definitive
		}
		if qerr != nil {
			return held, qerr // stays `reserving`; the sweeper retries
		}
		if !s.d.Clock.Now().Before(q.ExpiresAt) {
			return reject("quote_expired", ErrQuoteExpired)
		}
	}
	switch err := s.d.Ledger.Reserve(wctx, s.ref(held)); {
	case errors.Is(err, ErrInsufficientFunds):
		return reject("insufficient_funds", ErrInsufficientFunds)
	case errors.Is(err, ErrWalletUnavailable):
		return reject("wallet_unavailable", ErrWalletUnavailable)
	case err != nil:
		return held, err // stays `reserving`; the sweeper retries after StaleReserving
	}
	out, err := s.apply(wctx, p.ID, fenced(func(c domain.Payout, now time.Time) (domain.Payout, error) { return c.Reserve(now) }))
	if err != nil {
		cur, rerr := s.afterLostRace(wctx, p.ID, err)
		if cur.State == domain.Rejected {
			// We posted the reservation but the payout was rejected over us (we were
			// reclaimed and the reclaimer refused). The journal is ours and nothing
			// else will release it: give it back. Idempotent.
			// If the wallet cannot take it, the sweeper parks it (finishLedger sees the route).
			if _, uerr := s.d.Ledger.Release(wctx, s.ref(held)); uerr != nil {
				return cur, uerr
			}
		}
		return cur, rerr
	}
	return out, nil
}

// rejectionError maps a rejected payout's recorded reason to its error, so the
// answer is the same on every call.
func rejectionError(p domain.Payout) error {
	switch p.FailureCode {
	case "wallet_unavailable":
		return ErrWalletUnavailable
	case "quote_expired":
		return ErrQuoteExpired
	}
	return ErrInsufficientFunds
}

// afterLostRace turns a refused transition into the payout's real state.
func (s *Service) afterLostRace(ctx context.Context, payout id.ID, err error) (domain.Payout, error) {
	if !errors.Is(err, domain.ErrInvalidTransition) {
		return domain.Payout{}, err
	}
	cur, gerr := s.d.Repo.Get(ctx, payout)
	if gerr != nil {
		return domain.Payout{}, gerr
	}
	if cur.State == domain.Rejected {
		return cur, rejectionError(cur)
	}
	return cur, nil
}

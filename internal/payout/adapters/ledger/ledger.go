// Package ledger adapts the ledger context to the payout context's Ledger port.
// It is the only place payout code touches ledger types, and it imports the
// ledger's app package only, never its domain.
package ledger

import (
	"context"
	"errors"
	"fmt"

	ledgerapp "github.com/kwegofx/kwegofx/internal/ledger/app"
	"github.com/kwegofx/kwegofx/internal/payout/app"
	"github.com/kwegofx/kwegofx/internal/payout/domain"
	"github.com/kwegofx/kwegofx/internal/platform/id"
	"github.com/kwegofx/kwegofx/internal/platform/money"
)

type Adapter struct{ svc *ledgerapp.Service }

func New(svc *ledgerapp.Service) *Adapter { return &Adapter{svc: svc} }

var _ app.Ledger = (*Adapter)(nil)

// Idempotency keys derive from the payout id and the step, so a retry (or a
// sweeper) can never post a step twice.
func key(p id.ID, step app.Step) string { return "payout:" + p.String() + ":" + string(step) }

// Each step looks up only the accounts it posts to: a missing provider
// clearing account must never block reserving, and must never block returning
// a customer's money.
func (a *Adapter) wallet(ctx context.Context, r app.LedgerRef) (id.ID, error) {
	w, err := a.svc.FindAccount(ctx, &r.Party, ledgerapp.CustomerWallet, r.Amount.Currency().Code(), "")
	if errors.Is(err, ledgerapp.ErrAccountNotFound) {
		return id.ID{}, app.ErrWalletUnavailable // the customer has no wallet in this currency: definitive
	}
	if err != nil {
		return id.ID{}, fmt.Errorf("wallet: %w", err)
	}
	return w, nil
}

// platform looks up a platform-owned account. A failure is a setup problem, not
// the customer's: it is retried, never turned into a rejection.
func (a *Adapter) platform(ctx context.Context, r app.LedgerRef, kind ledgerapp.AccountKind, label string) (id.ID, error) {
	acc, err := a.svc.FindAccount(ctx, nil, kind, r.Amount.Currency().Code(), label)
	if err != nil {
		return id.ID{}, fmt.Errorf("%s account: %w", kind, err)
	}
	return acc, nil
}

// suspenseLabel names the platform account that holds customer funds the wallet
// could not take back.
const suspenseLabel = "payout_returns"

// plan is the single source of truth for the legs of a step. Posting and
// verification both use it, so what is posted and what is checked cannot differ.
// It also returns the customer's wallet account (zero for settle).
func (a *Adapter) plan(ctx context.Context, r app.LedgerRef, step app.Step) ([]ledgerapp.Leg, id.ID, error) {
	total, err := r.Total()
	if err != nil {
		return nil, id.ID{}, err
	}
	negTotal, err := total.Neg()
	if err != nil {
		return nil, id.ID{}, err
	}
	inflight, err := a.platform(ctx, r, ledgerapp.PayoutInFlight, "")
	if err != nil {
		return nil, id.ID{}, err
	}
	switch step {
	case app.StepReserve:
		w, err := a.wallet(ctx, r)
		if err != nil {
			return nil, id.ID{}, err
		}
		return []ledgerapp.Leg{{Account: w, Amount: negTotal}, {Account: inflight, Amount: total}}, w, nil
	case app.StepRelease:
		if r.Return != domain.ToWallet { // the return went to suspense
			sus, err := a.platform(ctx, r, ledgerapp.Suspense, suspenseLabel)
			if err != nil {
				return nil, id.ID{}, err
			}
			return []ledgerapp.Leg{{Account: inflight, Amount: negTotal}, {Account: sus, Amount: total}}, id.ID{}, nil
		}
		w, err := a.wallet(ctx, r)
		if err != nil {
			return nil, id.ID{}, err
		}
		return []ledgerapp.Leg{{Account: inflight, Amount: negTotal}, {Account: w, Amount: total}}, w, nil
	case app.StepSuspenseRelease:
		sus, err := a.platform(ctx, r, ledgerapp.Suspense, suspenseLabel)
		if err != nil {
			return nil, id.ID{}, err
		}
		w, err := a.wallet(ctx, r)
		if err != nil {
			return nil, id.ID{}, err
		}
		return []ledgerapp.Leg{{Account: sus, Amount: negTotal}, {Account: w, Amount: total}}, w, nil
	case app.StepSettle:
		clearing, err := a.platform(ctx, r, ledgerapp.ProviderClearing, r.Provider)
		if err != nil {
			return nil, id.ID{}, err
		}
		legs := []ledgerapp.Leg{{Account: inflight, Amount: negTotal}, {Account: clearing, Amount: r.Amount}}
		if r.Fee.Minor() > 0 {
			fees, err := a.platform(ctx, r, ledgerapp.FeeRevenue, "")
			if err != nil {
				return nil, id.ID{}, err
			}
			legs = append(legs, ledgerapp.Leg{Account: fees, Amount: r.Fee})
		}
		return legs, id.ID{}, nil
	}
	return nil, id.ID{}, fmt.Errorf("ledger: unknown step %q", step)
}

func (a *Adapter) post(ctx context.Context, r app.LedgerRef, step app.Step, legs []ledgerapp.Leg) error {
	_, _, err := a.svc.PostJournal(ctx, ledgerapp.PostJournal{
		Key: key(r.Payout, step), Kind: "payout_" + string(step), RefType: "payout", RefID: r.Payout, Legs: legs,
	})
	return err
}

func (a *Adapter) Reserve(ctx context.Context, r app.LedgerRef) error {
	legs, w, err := a.plan(ctx, r, app.StepReserve)
	if err != nil {
		return err
	}
	err = a.post(ctx, r, app.StepReserve, legs)
	if errors.Is(err, ledgerapp.ErrInsufficientFunds) {
		return app.ErrInsufficientFunds // only here is a short account the CUSTOMER's problem; elsewhere it is a ledger inconsistency
	}
	var na ledgerapp.NotActiveError
	if errors.As(err, &na) && na.Account == w {
		return app.ErrWalletUnavailable // the CUSTOMER's wallet is frozen or closed: definitive
	}
	return err // including a frozen platform account: a setup problem, retried, never a rejection
}

func (a *Adapter) Settle(ctx context.Context, r app.LedgerRef) error {
	legs, _, err := a.plan(ctx, r, app.StepSettle)
	if err != nil {
		return err
	}
	return a.post(ctx, r, app.StepSettle, legs)
}

// Release serves both cancellation before submission and reversal after a
// definitive failure. The two states are mutually exclusive, so one key is safe.
//
// The money goes back to the customer's wallet. If the wallet cannot take it
// (frozen, closed, missing) it goes to suspense instead and the route says so.
// The route is decided once: an existing journal under the key fixes it, so a retry
// after the wallet changed status never posts different content under one key.
func (a *Adapter) Release(ctx context.Context, r app.LedgerRef) (domain.ReturnRoute, error) {
	if legs, found, err := a.svc.JournalLegs(ctx, key(r.Payout, app.StepRelease)); err != nil {
		return "", err
	} else if found {
		return a.routeOf(ctx, r, legs)
	}
	walletRef := r
	walletRef.Return = domain.ToWallet
	legs, w, err := a.plan(ctx, walletRef, app.StepRelease)
	if err == nil {
		err = a.post(ctx, walletRef, app.StepRelease, legs)
	}
	var na ledgerapp.NotActiveError
	switch {
	case err == nil:
		return domain.ToWallet, nil
	case errors.Is(err, app.ErrWalletUnavailable) || (errors.As(err, &na) && na.Account == w):
		parkRef := r
		parkRef.Return = domain.Parked
		legs, _, err := a.plan(ctx, parkRef, app.StepRelease)
		if err != nil {
			return "", err
		}
		if err := a.post(ctx, parkRef, app.StepRelease, legs); err != nil {
			return "", err
		}
		return domain.Parked, nil
	}
	return "", err
}

// routeOf reads which way an already-posted release went: to the wallet, or not.
func (a *Adapter) routeOf(ctx context.Context, r app.LedgerRef, legs []ledgerapp.Leg) (domain.ReturnRoute, error) {
	w, err := a.wallet(ctx, r)
	if errors.Is(err, app.ErrWalletUnavailable) {
		return domain.Parked, nil
	}
	if err != nil {
		return "", err
	}
	for _, l := range legs {
		if l.Account == w {
			return domain.ToWallet, nil
		}
	}
	return domain.Parked, nil
}

// ReleaseSuspense moves parked funds from suspense to the customer's wallet.
func (a *Adapter) ReleaseSuspense(ctx context.Context, r app.LedgerRef) error {
	legs, w, err := a.plan(ctx, r, app.StepSuspenseRelease)
	if err != nil {
		return err
	}
	err = a.post(ctx, r, app.StepSuspenseRelease, legs)
	var na ledgerapp.NotActiveError
	if errors.As(err, &na) && na.Account == w {
		return app.ErrWalletUnavailable
	}
	return err
}

func (a *Adapter) Reserved(ctx context.Context, r app.LedgerRef) (bool, error) {
	return a.svc.JournalExists(ctx, key(r.Payout, app.StepReserve))
}

// Verify reports whether a step's journal exists and whether its legs equal the
// plan, account by account and amount by amount.
func (a *Adapter) Verify(ctx context.Context, r app.LedgerRef, step app.Step) (app.Posting, error) {
	got, found, err := a.svc.JournalLegs(ctx, key(r.Payout, step))
	if err != nil || !found {
		return app.Posting{}, err
	}
	want, _, err := a.plan(ctx, r, step)
	if err != nil {
		return app.Posting{}, err
	}
	return app.Posting{Posted: true, Consistent: sameLegs(got, want)}, nil
}

func sameLegs(got, want []ledgerapp.Leg) bool {
	sum := func(legs []ledgerapp.Leg) map[id.ID]money.Money {
		m := map[id.ID]money.Money{}
		for _, l := range legs {
			cur, ok := m[l.Account]
			if !ok {
				m[l.Account] = l.Amount
				continue
			}
			s, err := cur.Add(l.Amount)
			if err != nil {
				return nil
			}
			m[l.Account] = s
		}
		return m
	}
	g, w := sum(got), sum(want)
	if g == nil || w == nil || len(g) != len(w) {
		return false
	}
	for acc, amt := range w {
		if g[acc] != amt {
			return false
		}
	}
	return true
}

// accountSpec is a platform-owned account a payout needs.
type accountSpec struct {
	kind  ledgerapp.AccountKind
	label string
}

// required lists the platform accounts that payouts in one currency touch.
// plan() looks the same ones up, so this is the single list to keep in step with it.
func required(providers []string) []accountSpec {
	specs := []accountSpec{
		{ledgerapp.PayoutInFlight, ""},
		{ledgerapp.Suspense, suspenseLabel},
		{ledgerapp.FeeRevenue, ""},
	}
	for _, p := range providers {
		specs = append(specs, accountSpec{ledgerapp.ProviderClearing, p})
	}
	return specs
}

// Provision opens, if they are missing, the platform accounts that payouts need for each
// currency and provider. It is idempotent and safe to run concurrently or repeatedly.
// Floors are zero: these accounts hold what the platform owes or is owed in flight and
// must never go negative.
func (a *Adapter) Provision(ctx context.Context, currencies []money.Currency, providers []string) error {
	for _, c := range currencies {
		for _, sp := range required(providers) {
			_, err := a.svc.FindAccount(ctx, nil, sp.kind, c.Code(), sp.label)
			if err == nil {
				continue
			}
			if !errors.Is(err, ledgerapp.ErrAccountNotFound) {
				return fmt.Errorf("%s account: %w", sp.kind, err)
			}
			if _, oerr := a.svc.OpenAccount(ctx, nil, sp.kind, c, sp.label, 0); oerr != nil {
				// A concurrent provisioner may have won the unique index: that is success.
				if _, ferr := a.svc.FindAccount(ctx, nil, sp.kind, c.Code(), sp.label); ferr != nil {
					return fmt.Errorf("open %s account: %w", sp.kind, oerr)
				}
			}
		}
	}
	return nil
}

// Check fails closed if any required platform account is missing. It changes nothing.
// Readiness uses it: without these accounts a frozen-wallet return or a fee fails on every sweep.
func (a *Adapter) Check(ctx context.Context, currencies []money.Currency, providers []string) error {
	for _, c := range currencies {
		for _, sp := range required(providers) {
			if _, err := a.svc.FindAccount(ctx, nil, sp.kind, c.Code(), sp.label); err != nil {
				return fmt.Errorf("missing platform account %s/%q for %s: %w (run cmd/provision)", sp.kind, sp.label, c.Code(), err)
			}
		}
	}
	return nil
}

// Package ledger adapts the ledger context to the payout context's Ledger port.
// It is the only place payout code touches ledger types, and it imports the
// ledger's app package only, never its domain.
package ledger

import (
	"context"
	"errors"
	"fmt"

	ledgerapp "github.com/kwegofx/kwegogo/internal/ledger/app"
	"github.com/kwegofx/kwegogo/internal/payout/app"
	"github.com/kwegofx/kwegogo/internal/platform/id"
)

type Adapter struct{ svc *ledgerapp.Service }

func New(svc *ledgerapp.Service) *Adapter { return &Adapter{svc: svc} }

var _ app.Ledger = (*Adapter)(nil)

// Idempotency keys derive from the payout id and the step, so a retry (or a
// sweeper) can never post a step twice.
func key(p id.ID, step string) string { return "payout:" + p.String() + ":" + step }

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

func (a *Adapter) inflight(ctx context.Context, r app.LedgerRef) (id.ID, error) {
	f, err := a.svc.FindAccount(ctx, nil, ledgerapp.PayoutInFlight, r.Amount.Currency().Code(), "")
	if err != nil {
		return id.ID{}, fmt.Errorf("in-flight account: %w", err) // a platform setup problem, not the customer's: retry, don't reject
	}
	return f, nil
}

func (a *Adapter) clearing(ctx context.Context, r app.LedgerRef) (id.ID, error) {
	c, err := a.svc.FindAccount(ctx, nil, ledgerapp.ProviderClearing, r.Amount.Currency().Code(), r.Provider)
	if err != nil {
		return id.ID{}, fmt.Errorf("clearing account: %w", err)
	}
	return c, nil
}

func (a *Adapter) post(ctx context.Context, r app.LedgerRef, step string, debit, credit id.ID) error {
	neg, err := r.Amount.Neg()
	if err != nil {
		return err
	}
	_, _, err = a.svc.PostJournal(ctx, ledgerapp.PostJournal{
		Key: key(r.Payout, step), Kind: "payout_" + step, RefType: "payout", RefID: r.Payout,
		Legs: []ledgerapp.Leg{{Account: debit, Amount: neg}, {Account: credit, Amount: r.Amount}},
	})
	return err
}

func (a *Adapter) Reserve(ctx context.Context, r app.LedgerRef) error {
	w, err := a.wallet(ctx, r)
	if err != nil {
		return err
	}
	f, err := a.inflight(ctx, r)
	if err != nil {
		return err
	}
	err = a.post(ctx, r, "reserve", w, f)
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
	f, err := a.inflight(ctx, r)
	if err != nil {
		return err
	}
	c, err := a.clearing(ctx, r)
	if err != nil {
		return err
	}
	return a.post(ctx, r, "settle", f, c)
}

// Release serves both cancellation before submission and reversal after a
// definitive failure. The two states are mutually exclusive, so one key is safe.
// It needs only the in-flight account and the customer's wallet.
func (a *Adapter) Release(ctx context.Context, r app.LedgerRef) error {
	f, err := a.inflight(ctx, r)
	if err != nil {
		return err
	}
	w, err := a.wallet(ctx, r)
	if err != nil {
		return err
	}
	return a.post(ctx, r, "release", f, w)
}

func (a *Adapter) Reserved(ctx context.Context, r app.LedgerRef) (bool, error) {
	return a.svc.JournalExists(ctx, key(r.Payout, "reserve"))
}

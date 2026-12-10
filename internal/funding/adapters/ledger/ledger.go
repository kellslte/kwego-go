// Package ledger adapts the ledger context to the funding context's Ledger port.
package ledger

import (
	"context"
	"errors"
	"fmt"

	"github.com/kwegofx/kwegofx/internal/funding/app"
	"github.com/kwegofx/kwegofx/internal/funding/domain"
	ledgerapp "github.com/kwegofx/kwegofx/internal/ledger/app"
	"github.com/kwegofx/kwegofx/internal/platform/id"
	"github.com/kwegofx/kwegofx/internal/platform/money"
)

// floor lets the clearing account run negative: it is what the provider holds for us, and
// money arriving makes it more negative.
const floor = -(1 << 62)

// label keeps funding's clearing account apart from payout's for the same provider.
func label(provider string) string { return "funding:" + provider }

type Adapter struct{ svc *ledgerapp.Service }

func New(svc *ledgerapp.Service) *Adapter { return &Adapter{svc: svc} }

var _ app.Ledger = (*Adapter)(nil)

func key(p domain.Payin) string { return "funding:" + p.ID.String() }

func (a *Adapter) ensure(ctx context.Context, party *id.ID, kind ledgerapp.AccountKind, c money.Currency, name string, min int64) error {
	_, err := a.svc.FindAccount(ctx, party, kind, c.Code(), name)
	if !errors.Is(err, ledgerapp.ErrAccountNotFound) {
		return err
	}
	if _, oerr := a.svc.OpenAccount(ctx, party, kind, c, name, min); oerr != nil {
		// A concurrent opener winning the unique index is success.
		if _, ferr := a.svc.FindAccount(ctx, party, kind, c.Code(), name); ferr != nil {
			return oerr
		}
	}
	return nil
}

func (a *Adapter) OpenWallet(ctx context.Context, party id.ID, c money.Currency) error {
	return a.ensure(ctx, &party, ledgerapp.CustomerWallet, c, "", 0)
}

// Provision opens the provider's clearing accounts. Idempotent.
func (a *Adapter) Provision(ctx context.Context, provider string, currencies []money.Currency) error {
	for _, c := range currencies {
		if err := a.ensure(ctx, nil, ledgerapp.ProviderClearing, c, label(provider), floor); err != nil {
			return fmt.Errorf("funding clearing %s: %w", c.Code(), err)
		}
	}
	return nil
}

// Check fails when a clearing account is missing. It changes nothing.
func (a *Adapter) Check(ctx context.Context, provider string, currencies []money.Currency) error {
	for _, c := range currencies {
		if _, err := a.svc.FindAccount(ctx, nil, ledgerapp.ProviderClearing, c.Code(), label(provider)); err != nil {
			return fmt.Errorf("missing funding clearing account for %s: %w (run cmd/provision)", c.Code(), err)
		}
	}
	return nil
}

func (a *Adapter) legs(ctx context.Context, p domain.Payin) (legs []ledgerapp.Leg, wallet id.ID, err error) {
	code := p.Amount.Currency().Code()
	wallet, err = a.svc.FindAccount(ctx, &p.Party, ledgerapp.CustomerWallet, code, "")
	if err != nil {
		return nil, id.ID{}, fmt.Errorf("wallet: %w", err)
	}
	clearing, err := a.svc.FindAccount(ctx, nil, ledgerapp.ProviderClearing, code, label(p.Provider))
	if err != nil {
		return nil, id.ID{}, fmt.Errorf("clearing: %w", err)
	}
	neg, err := p.Amount.Neg()
	if err != nil {
		return nil, id.ID{}, err
	}
	return []ledgerapp.Leg{{Account: clearing, Amount: neg}, {Account: wallet, Amount: p.Amount}}, wallet, nil
}

func (a *Adapter) Credit(ctx context.Context, p domain.Payin) error {
	legs, wallet, err := a.legs(ctx, p)
	if err != nil {
		return err
	}
	_, _, err = a.svc.PostJournal(ctx, ledgerapp.PostJournal{Key: key(p), Kind: "funding_credit", RefType: "payin", RefID: p.ID, Legs: legs})
	var na ledgerapp.NotActiveError
	if errors.As(err, &na) && na.Account == wallet {
		return app.ErrWalletUnavailable
	}
	return err
}

func (a *Adapter) Posted(ctx context.Context, p domain.Payin) (bool, error) {
	return a.svc.JournalExists(ctx, key(p))
}

func (a *Adapter) Verify(ctx context.Context, p domain.Payin) (bool, error) {
	got, found, err := a.svc.JournalLegs(ctx, key(p))
	if err != nil || !found {
		return false, err
	}
	want, _, err := a.legs(ctx, p)
	if err != nil {
		return false, err
	}
	if len(got) != len(want) {
		return false, nil
	}
	amounts := map[id.ID]money.Money{}
	for _, l := range got {
		amounts[l.Account] = l.Amount
	}
	for _, l := range want {
		if amounts[l.Account] != l.Amount {
			return false, nil
		}
	}
	return true, nil
}

package domain

import (
	"errors"
	"fmt"

	"github.com/kwegofx/kwegogo/internal/platform/id"
	"github.com/kwegofx/kwegogo/internal/platform/money"
)

type AccountKind string

const (
	CustomerWallet   AccountKind = "customer_wallet"
	ProviderClearing AccountKind = "provider_clearing"
	PayoutInFlight   AccountKind = "payout_in_flight"
	FeeRevenue       AccountKind = "fee_revenue"
	Suspense         AccountKind = "suspense"
	Reserve          AccountKind = "reserve"
	EquityOpening    AccountKind = "equity_opening"
)

var validKinds = map[AccountKind]bool{
	CustomerWallet: true, ProviderClearing: true, PayoutInFlight: true,
	FeeRevenue: true, Suspense: true, Reserve: true, EquityOpening: true,
}

var (
	ErrUnknownKind      = errors.New("ledger: unknown account kind")
	ErrWalletOverdraft  = errors.New("ledger: a customer wallet cannot have a negative minimum balance")
	ErrPositiveMinimum  = errors.New("ledger: minimum balance cannot be positive")
	ErrWalletNeedsParty = errors.New("ledger: a customer wallet needs an owning party")
)

// Account is a single-currency bucket. Its currency never changes.
type Account struct {
	ID         id.ID
	Party      *id.ID // nil for platform-owned accounts
	Kind       AccountKind
	Currency   money.Currency
	Label      string // distinguishes platform accounts of one kind, e.g. a provider name
	MinBalance int64  // 0 for wallets; negative only for named internal accounts
}

// NewAccount enforces: known kind, a wallet belongs to a party and can never
// go below zero, and no account starts with a positive floor.
func NewAccount(aid id.ID, party *id.ID, kind AccountKind, c money.Currency, label string, minBalance int64) (Account, error) {
	if !validKinds[kind] {
		return Account{}, fmt.Errorf("%w: %q", ErrUnknownKind, kind)
	}
	if kind == CustomerWallet {
		if party == nil {
			return Account{}, ErrWalletNeedsParty
		}
		if minBalance != 0 {
			return Account{}, ErrWalletOverdraft
		}
	}
	if minBalance > 0 {
		return Account{}, ErrPositiveMinimum
	}
	return Account{ID: aid, Party: party, Kind: kind, Currency: c, Label: label, MinBalance: minBalance}, nil
}

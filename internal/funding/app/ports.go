// Package app holds the funding use cases and the ports they need.
package app

import (
	"context"
	"errors"
	"time"

	"github.com/kwegofx/kwegofx/internal/funding/domain"
	"github.com/kwegofx/kwegofx/internal/platform/id"
	"github.com/kwegofx/kwegofx/internal/platform/money"
)

// Eligibility actions. They match eligibility/domain.
const (
	ActionAccount = "fund_account"
	ActionCredit  = "fund_credit"
)

var (
	// ErrProviderNotFound: the provider has no such order (yet).
	ErrProviderNotFound = errors.New("funding: the provider does not know this order")
	// ErrProviderRejected: the provider definitively refused the request. Anything else is uncertain.
	ErrProviderRejected = errors.New("funding: the provider refused the request")
	// ErrWalletUnavailable: the customer's wallet takes no postings.
	ErrWalletUnavailable = errors.New("funding: wallet unavailable")
)

type Store interface {
	// InsertAccount fails with domain.ErrExists when the party already has a live account.
	InsertAccount(ctx context.Context, a domain.Account, nextCheck time.Time) error
	LiveAccount(ctx context.Context, party id.ID, provider string) (domain.Account, error)
	Account(ctx context.Context, aid id.ID) (domain.Account, error)
	// AccountByIBAN matches either hash: of the IBAN, or of its sort code and account number.
	AccountByIBAN(ctx context.Context, provider string, hash []byte) (domain.Account, error)
	Accounts(ctx context.Context, party id.ID) ([]domain.Account, error)
	// UpdateAccount is optimistic on before.Version. A nil nextCheck stops polling.
	UpdateAccount(ctx context.Context, before, after domain.Account, nextCheck *time.Time) error
	// WakeAccount makes a pending account due now (a notification said it changed).
	WakeAccount(ctx context.Context, aid id.ID, now time.Time) error
	// DueAccounts claims accounts whose check is due, pushing the next check out with backoff.
	DueAccounts(ctx context.Context, now time.Time, limit int) ([]domain.Account, error)

	// RecordPayin inserts the order if new and makes it due now; it is a no-op for the content.
	RecordPayin(ctx context.Context, p domain.Payin, now time.Time) error
	// WakePayin makes a known order due now; an unknown one is left unknown.
	WakePayin(ctx context.Context, provider, orderReference string, now time.Time) error
	// RecordRefund remembers an announced refund of an order, seen or not, and makes a known
	// payin of that order due now. Repeating it changes nothing but the wake-up.
	RecordRefund(ctx context.Context, provider, orderReference, refundReference string, now time.Time) error
	DuePayins(ctx context.Context, now time.Time, limit int) ([]domain.Payin, error)
	UpdatePayin(ctx context.Context, before, after domain.Payin, nextCheck *time.Time, now time.Time) error
	CreditedSince(ctx context.Context, since time.Time) ([]domain.Payin, error)
	// PayinByOrder fails with domain.ErrNotFound for an order we have not recorded.
	PayinByOrder(ctx context.Context, provider, orderReference string) (domain.Payin, error)
	// ReconciledUntil is the end of the latest period compared; zero before the first.
	ReconciledUntil(ctx context.Context, provider string) (time.Time, error)
	// CreditedBetween lists the payins credited from from until to.
	CreditedBetween(ctx context.Context, from, to time.Time) ([]domain.Payin, error)
	// SaveReconciliation records the run, opens or refreshes its differences, closes those it
	// resolved, and closes every "not credited" one whose order is now credited as reported.
	SaveReconciliation(ctx context.Context, provider string, r Reconciliation) error
	OpenDifferences(ctx context.Context, provider string) ([]OpenDifference, error)
	// StuckPayins counts money-bearing or unresolved payins older than the cutoff.
	StuckPayins(ctx context.Context, before time.Time) (int, error)
}

// IBANRequest is what the provider needs to open an account. It is personal data: never logged.
type IBANRequest struct {
	ClientOrder    string
	CustomerID     string
	FirstName      string
	MiddleName     string
	LastName       string
	Email          string
	Phone          string
	BirthDate      string
	DocumentType   string
	DocumentNumber string
	Address        domain.Address
	Details        domain.Details
}

type IBANState string

const (
	IBANPending   IBANState = "pending"
	IBANAllocated IBANState = "allocated"
	IBANDeclined  IBANState = "declined"
)

type IBANResult struct {
	State IBANState
	IBAN  string
}

type Provider interface {
	Name() string
	CreateIBAN(ctx context.Context, r IBANRequest) (IBANResult, error)
	IBANStatus(ctx context.Context, clientOrder string) (IBANResult, error)
	Payin(ctx context.Context, orderReference string) (domain.Evidence, error)
	// Report is the provider's transaction report for the period, at most seven days.
	Report(ctx context.Context, from, to time.Time) ([]domain.ReportEntry, error)
	// RefundedOrder is the order a refund was made against.
	RefundedOrder(ctx context.Context, refundReference string) (string, error)
	// RefundDeclined asks about a refund. Only a definite "declined" is true.
	RefundDeclined(ctx context.Context, refundReference string) (bool, error)
}

// Customer is the verified identity and contact details of a party.
type Customer struct {
	FullName       string
	DateOfBirth    string
	DocumentType   string
	DocumentNumber string
	Address        domain.Address
	Country        string
	Email          string
	Phone          string
}

type Customers interface {
	Customer(ctx context.Context, party id.ID) (Customer, error)
}

// Eligibility returns domain.ErrNotEligible for a refusal and any other error when it could
// not decide.
type Eligibility interface {
	Check(ctx context.Context, party id.ID, action string, amount money.Money) error
}

type Ledger interface {
	OpenWallet(ctx context.Context, party id.ID, c money.Currency) error
	// Credit posts the payin exactly once, however often it is called.
	Credit(ctx context.Context, p domain.Payin) error
	// Posted reports whether the payin's journal exists.
	Posted(ctx context.Context, p domain.Payin) (bool, error)
	// Verify reports whether the journal exists and matches the payin.
	Verify(ctx context.Context, p domain.Payin) (bool, error)
}

type Sealer interface {
	Seal(plaintext []byte, aad string) (string, error)
	Open(sealed, aad string) ([]byte, error)
}

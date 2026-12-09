// Package app holds the payout use cases and the ports they depend on.
// Ports are defined here, where they are consumed; adapters implement them.
package app

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/kwegofx/kwegogo/internal/payout/domain"
	"github.com/kwegofx/kwegogo/internal/platform/id"
	"github.com/kwegofx/kwegogo/internal/platform/money"
)

var (
	// Definitive refusals. Only these may cancel a payout before submission.
	ErrNotEligible          = errors.New("payout: party is not eligible")
	ErrBeneficiaryNotUsable = errors.New("payout: beneficiary is not usable")
	ErrInsufficientFunds    = errors.New("payout: insufficient funds")
	ErrWalletUnavailable    = errors.New("payout: wallet is missing or not active")
	ErrPolicyUnavailable    = errors.New("payout: eligibility could not be determined, try again")

	// Lookups. Quote and beneficiary misses and wrong owners look identical to callers.
	ErrQuoteNotFound       = errors.New("payout: quote not found")
	ErrQuoteExpired        = errors.New("payout: quote expired")
	ErrBeneficiaryNotFound = errors.New("payout: beneficiary not found")
	ErrNotFound            = errors.New("payout: not found")

	// Infrastructure and conflicts. These never cancel a payout.
	ErrProviderUnavailable = errors.New("payout: provider unavailable")
	ErrConcurrentUpdate    = errors.New("payout: concurrent update")
	// ErrConflictingOutcome: the provider reported an outcome that contradicts
	// the recorded final state. Nothing is changed; a human must reconcile.
	ErrConflictingOutcome = errors.New("payout: provider outcome conflicts with recorded state")
)

// ActionPayout is the action name the eligibility policy is asked about.
const ActionPayout = "payout"

// Eligibility is the single policy chain (spec §7). Return ErrNotEligible for a
// definitive refusal. Any other error means "could not decide": the caller
// fails closed (no new payout) but never cancels one already reserved.
type Eligibility interface {
	Check(ctx context.Context, party id.ID, action string) error
}

// Quote is a server-priced, time-limited offer. The amount is what is debited.
// ponytail: fees are not separate yet; add fee legs when the pricing context exists.
type Quote struct {
	ID          id.ID
	Party       id.ID
	Beneficiary id.ID
	Amount      money.Money
	Provider    string
	ExpiresAt   time.Time
}

type QuoteReader interface {
	Get(ctx context.Context, quote id.ID) (Quote, error) // ErrQuoteNotFound
}

// Destination holds bank details. It is personal data: it redacts itself when
// printed or logged, and must never be persisted by this context.
type Destination struct {
	BankCode, AccountNumber, AccountName, Country string
}

func (Destination) String() string       { return "[redacted destination]" }
func (Destination) GoString() string     { return "[redacted destination]" }
func (Destination) LogValue() slog.Value { return slog.StringValue("[redacted destination]") }

type Beneficiary struct {
	ID          id.ID
	Party       id.ID
	Verified    bool
	Destination Destination
}

type BeneficiaryReader interface {
	Get(ctx context.Context, beneficiary id.ID) (Beneficiary, error) // ErrBeneficiaryNotFound
}

// Repository persists payouts. Save is optimistic: it succeeds only if the
// stored version equals before.Version, else ErrConcurrentUpdate.
type Repository interface {
	// Insert stores p. If a payout already exists for p.Quote it is returned
	// instead with inserted=false (one payout per quote, ever).
	Insert(ctx context.Context, p domain.Payout) (stored domain.Payout, inserted bool, err error)
	Get(ctx context.Context, payout id.ID) (domain.Payout, error)
	GetByQuote(ctx context.Context, quote id.ID) (domain.Payout, error)
	GetByClaimKey(ctx context.Context, claimKey string) (domain.Payout, error)
	Save(ctx context.Context, before, after domain.Payout) error
	List(ctx context.Context, f ListFilter) ([]domain.Payout, error)
}

// ListFilter selects payouts for the sweepers. Zero fields mean "any".
type ListFilter struct {
	States        []domain.State
	LedgerPending bool      // only payouts whose settle/release/reverse journal is not yet posted
	UpdatedBefore time.Time // only payouts untouched since then
	After         *Cursor   // keyset: continue after this row, so a pass can page past rows that make no progress
	Limit         int
}

// Cursor is a position in the (updated_at, id) ordering that List uses.
type Cursor struct {
	UpdatedAt time.Time
	ID        id.ID
}

// LedgerRef identifies the money movement of one payout.
type LedgerRef struct {
	Payout   id.ID
	Party    id.ID
	Provider string
	Amount   money.Money
}

// Ledger is the payout context's view of the ledger. Every method is idempotent
// per payout: calling it again after a crash posts nothing twice.
type Ledger interface {
	Reserve(ctx context.Context, r LedgerRef) error // wallet -> in-flight; ErrInsufficientFunds
	Settle(ctx context.Context, r LedgerRef) error  // in-flight -> provider clearing
	Release(ctx context.Context, r LedgerRef) error // in-flight -> wallet
	// Reserved reports whether this payout's reservation journal was ever posted.
	// It is how a payout rejected over a late-posted reservation is unwound.
	Reserved(ctx context.Context, r LedgerRef) (bool, error)
}

// Outcome is what a provider call or lookup concluded. The zero value is
// Unknown, so an adapter that forgets to set it fails closed.
type Outcome int

const (
	Unknown  Outcome = iota // timeout, 5xx, malformed body, anything not certain
	Accepted                // provider took the payout
	Rejected                // provider certainly did not take it
)

type SubmitRequest struct {
	ClaimKey    string // the provider-side idempotency reference; stable across retries
	Amount      money.Money
	Destination Destination
}

type SubmitResult struct {
	Outcome   Outcome
	Reference string
	Code      string // provider-neutral reason for Rejected; never raw provider text
}

type LookupStatus int

const (
	LookupUnknown LookupStatus = iota // no answer, or "never heard of it": NOT proof of non-submission
	LookupPending
	LookupSettled
	LookupFailed // definitive failure
)

type LookupResult struct {
	Status    LookupStatus
	Reference string
	Code      string
}

// PayoutProvider is the anti-corruption port (spec §9.1). Implementations map
// every ambiguous condition to Unknown/LookupUnknown and return no
// provider-specific types, statuses or messages.
type PayoutProvider interface {
	// Submit must be idempotent on ClaimKey: repeating it never pays twice.
	// Returned errors are logged: they must carry no personal data.
	Submit(ctx context.Context, req SubmitRequest) (SubmitResult, error)
	// Lookup is read-only and safe to repeat.
	Lookup(ctx context.Context, claimKey string) (LookupResult, error)
}

// Providers resolves a provider by name. It returns ErrProviderUnavailable for
// unknown, disabled or not-ready providers (readiness fails closed).
type Providers interface {
	For(name string) (PayoutProvider, error)
}

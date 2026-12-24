// Package app is KYC and standing: submit, verify through a provider, review, and expose the
// tier and access flag that eligibility reads. Personal data is sealed at rest and never logged.
package app

import (
	"context"
	"errors"
	"regexp"
	"time"

	"github.com/kwegofx/kwegofx/internal/compliance/domain"
	"github.com/kwegofx/kwegofx/internal/platform/clock"
	"github.com/kwegofx/kwegofx/internal/platform/id"
)

var (
	ErrForbidden  = errors.New("compliance: not permitted")
	ErrNotActive  = errors.New("compliance: the account is not active")
	ErrNotWired   = errors.New("compliance: provider is not connected")
	ErrUnknown    = errors.New("compliance: unrecognised provider answer")
	ErrNotBlocked = errors.New("compliance: the party is not blocked")
	// ErrKeyReused: an idempotency key already opened a case for a different tier.
	ErrKeyReused = errors.New("compliance: the idempotency key was used for another submission")
	// ErrScreeningManual is what a Screener returns when it cannot screen this party and a person must.
	ErrScreeningManual = errors.New("compliance: screening for this party is manual")
	// ErrScreeningHit refuses a hand approval: the lists name this party and no reviewer was told.
	// It is recorded as a case event, so a new request is made knowing it.
	ErrScreeningHit     error = screeningRefusal{"screening_hit"}
	errScreeningUnshown error = screeningRefusal{"screening_manual"}
)

// staleApproval is permanent: the approval was for an earlier block and must not lift this one.
type staleApproval struct{}

func (staleApproval) Error() string {
	return "compliance: the approval was raised against an earlier state of what it decides"
}
func (staleApproval) Permanent() bool { return true }

// screeningRefusal is permanent: asking the lists again must not be how an approval gets
// through. reason is the overrule a new request would need.
type screeningRefusal struct{ reason string }

func (r screeningRefusal) Error() string {
	return "compliance: " + r.reason + ": ask again, knowing it"
}
func (screeningRefusal) Permanent() bool { return true }

// ErrStaleApproval is what a Store returns for an unblock whose marker no longer matches.
var ErrStaleApproval error = staleApproval{}

var reasonRe = regexp.MustCompile(`^[a-z_]{2,40}$`)

const (
	PermReview        = "kyc.review"
	PermManualRequest = "kyc.manual.request"
	PermAccessRequest = "access.grant.request"
	KindManual        = "kyc.manual"
	KindUnblock       = "access.unblock"
)

// Result is a provider's answer.
type Result struct {
	Outcome domain.Outcome
	Reason  string // a code from the provider, no personal data
	// Assured is the highest tier a Verified answer actually covers. A provider that only confirmed
	// who the person is says Tier1; Tier2 needs the document and the address checked too. Zero
	// means Tier1.
	Assured domain.Tier
	// Session and ActionURL are set by hosted providers while Outcome is Pending.
	Session   string
	ActionURL string
}

// VerifyRequest is what a provider is asked. Ref is OUR case id (the idempotency reference).
// Session is the provider's session from an earlier call for this case, empty on the first.
type VerifyRequest struct {
	Ref     string
	Target  domain.Tier
	Sub     domain.Submission
	Session string
}

// KYCProvider verifies a submission. ref is OUR case id: the provider must treat a repeat of the
// same ref as the same request. An error means "unknown outcome": the case stays submitted and
// is retried; it is never rejected on a transport failure.
type KYCProvider interface {
	Verify(ctx context.Context, req VerifyRequest) (Result, error)
}

// Screener checks sanctions/PEP lists. clear=false sends the case to a person.
type Screener interface {
	Screen(ctx context.Context, ref string, sub domain.Submission) (clear bool, err error)
}

type Sealer interface {
	Seal(plaintext []byte, aad string) (string, error)
	Open(sealed, aad string) ([]byte, error)
}

type Parties interface {
	Active(ctx context.Context, party id.ID) (bool, error)
}

type Authorizer interface {
	Can(ctx context.Context, actor id.ID, perm string) error
}

type Approvals interface {
	Request(ctx context.Context, actor id.ID, kind, subject string, payload []byte, reason string) (id.ID, error)
}

type Event struct {
	Party     id.ID
	Case      *id.ID
	RequestID *id.ID
	Actor     *id.ID
	Action    string
	Detail    string
	At        time.Time
}

type Standing struct {
	Tier    domain.Tier
	Blocked bool
}

type Store interface {
	InsertCase(ctx context.Context, c domain.Case, sealed string, e Event) error // domain.ErrCaseOpen, domain.ErrDuplicateKey
	// CaseByKey is the party's case opened with this idempotency key; domain.ErrNotFound if none.
	CaseByKey(ctx context.Context, party id.ID, key string) (domain.Case, error)
	GetCase(ctx context.Context, cid id.ID) (domain.Case, string, error) // case + sealed PII
	// SaveCase is optimistic and, when raiseTo > 0, raises the party's tier in the same transaction.
	SaveCase(ctx context.Context, before, after domain.Case, e Event, raiseTo domain.Tier) error
	// SaveProgress records a hosted provider's session and link on a still-submitted case.
	SaveProgress(ctx context.Context, c domain.Case) error
	Standing(ctx context.Context, party id.ID) (Standing, error)
	// SetBlocked is idempotent per request id; applied=false when that request already took effect.
	// For an unblock, expectMarker is the block the approval was raised against: if a newer block
	// exists the approval is stale and ErrStaleApproval returns.
	SetBlocked(ctx context.Context, party id.ID, blocked bool, e Event, expectMarker int64) (applied bool, err error)
	// BlockMarker identifies the party's latest block (0 = never blocked).
	BlockMarker(ctx context.Context, party id.ID) (int64, error)
	// RequestApplied reports whether a decision carried by this approval request already took effect.
	RequestApplied(ctx context.Context, requestID id.ID) (bool, error)
	// RequestRefused returns why screening refused this approval request, or "" if it did not.
	RequestRefused(ctx context.Context, requestID id.ID) (string, error)
	// RecordRefusal records a screening refusal of a hand approval and moves the case's version,
	// so every decision raised before it is stale. A repeat for the same request changes nothing.
	RecordRefusal(ctx context.Context, e Event) error
	// LatestRefusal is the case's most recent screening refusal of a hand approval; zero Seq if none.
	LatestRefusal(ctx context.Context, caseID id.ID) (Refusal, error)
	Submitted(ctx context.Context, limit int) ([]domain.Case, error)
	// LatestCase is the party's most recent case; domain.ErrNotFound when there is none.
	LatestCase(ctx context.Context, party id.ID) (domain.Case, error)
	// ApprovedCase is the party's approved case of the highest tier, latest first.
	ApprovedCase(ctx context.Context, party id.ID) (domain.Case, string, error)
	AddEvent(ctx context.Context, e Event) error
}

type Service struct {
	store   Store
	kyc     KYCProvider
	screen  Screener
	sealer  Sealer
	parties Parties
	auth    Authorizer
	appr    Approvals
	clk     clock.Clock
	ids     id.Generator
}

// RateLimit refuses a submission; waiting Period always clears it.
type RateLimit struct{ Period time.Duration }

func (RateLimit) Error() string { return "compliance: too many submissions; try again later" }

type Deps struct {
	Store   Store
	KYC     KYCProvider
	Screen  Screener
	Sealer  Sealer
	Parties Parties
	Auth    Authorizer
	Appr    Approvals
	Clock   clock.Clock
	IDs     id.Generator
}

func New(d Deps) *Service {
	return &Service{store: d.Store, kyc: d.KYC, screen: d.Screen, sealer: d.Sealer, parties: d.Parties, auth: d.Auth, appr: d.Appr, clk: d.Clock, ids: d.IDs}
}

func aad(cid id.ID) string { return "compliance.pii:" + cid.String() }

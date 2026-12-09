// Package app is KYC and standing: submit, verify through a provider, review, and expose the
// tier and access flag that eligibility reads. Personal data is sealed at rest and never logged.
package app

import (
	"context"
	"encoding/json"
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
	// ErrScreeningManual is what a Screener returns when it cannot screen this party and a person must.
	ErrScreeningManual = errors.New("compliance: screening for this party is manual")
)

// staleApproval is permanent: the approval was for an earlier block and must not lift this one.
type staleApproval struct{}

func (staleApproval) Error() string {
	return "compliance: the approval was raised against an earlier block"
}
func (staleApproval) Permanent() bool { return true }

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
	InsertCase(ctx context.Context, c domain.Case, sealed string, e Event) error // domain.ErrCaseOpen
	GetCase(ctx context.Context, cid id.ID) (domain.Case, string, error)         // case + sealed PII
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
	Submitted(ctx context.Context, limit int) ([]domain.Case, error)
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

// Submit opens a verification for the party's next tier and tries the provider once. A provider
// that is down does not fail the submission: the case waits and Sweep retries.
func (s *Service) Submit(ctx context.Context, party id.ID, target domain.Tier, sub domain.Submission) (domain.Case, error) {
	now := s.clk.Now()
	if err := sub.Validate(target, now); err != nil {
		return domain.Case{}, err
	}
	if ok, err := s.parties.Active(ctx, party); err != nil || !ok {
		return domain.Case{}, ErrNotActive
	}
	st, err := s.store.Standing(ctx, party)
	if err != nil {
		return domain.Case{}, err
	}
	if target <= st.Tier {
		return domain.Case{}, domain.ErrNotUpgrade
	}
	c, err := domain.NewCase(s.ids.New(), party, target, now)
	if err != nil {
		return domain.Case{}, err
	}
	raw, err := json.Marshal(sub)
	if err != nil {
		return domain.Case{}, err
	}
	sealed, err := s.sealer.Seal(raw, aad(c.ID))
	if err != nil {
		return domain.Case{}, err
	}
	if err := s.store.InsertCase(ctx, c, sealed, Event{Party: party, Case: &c.ID, Action: "submitted", At: now}); err != nil {
		return domain.Case{}, err
	}
	if got, err := s.Process(ctx, c.ID); err == nil {
		return got, nil
	}
	return c, nil // provider trouble is not the customer's failure; the case stays submitted
}

// Process asks screening and the provider about a submitted case and records the result.
// Safe to call repeatedly and concurrently: the provider reference is the case id, and the save
// is optimistic.
func (s *Service) Process(ctx context.Context, cid id.ID) (domain.Case, error) {
	c, sealed, err := s.store.GetCase(ctx, cid)
	if err != nil {
		return domain.Case{}, err
	}
	if c.Status != domain.Submitted {
		return c, nil
	}
	raw, err := s.sealer.Open(sealed, aad(cid))
	if err != nil {
		return domain.Case{}, err
	}
	var sub domain.Submission
	if err := json.Unmarshal(raw, &sub); err != nil {
		return domain.Case{}, err
	}
	outcome, reason := domain.Verified, ""
	if !c.IdentityVerified {
		res, err := s.kyc.Verify(ctx, VerifyRequest{Ref: c.ProviderRef, Target: c.Target, Sub: sub, Session: c.ProviderSession})
		if err != nil {
			return domain.Case{}, err
		}
		if res.Outcome == domain.Pending && res.Session != "" && c.ProviderSession != "" && res.Session != c.ProviderSession {
			res = Result{Outcome: domain.Review, Reason: "provider_session_changed"} // a stored session never changes
		}
		if res.Outcome == domain.Pending {
			return s.keepWaiting(ctx, c, res)
		}
		outcome, reason = res.Outcome, res.Reason
		if reason != "" && !reasonRe.MatchString(reason) {
			reason = "unrecognised_reason" // provider text is never stored; only a short code is
		}
		switch outcome {
		case domain.Verified, domain.Failed, domain.Review:
		default:
			outcome, reason = domain.Review, "unrecognised_provider_status" // fail closed to a person
		}
	}
	if outcome == domain.Verified {
		// Screening runs after identity is confirmed. Unwired or failing screening leaves the
		// case waiting (it is retried), never approved.
		clear, serr := s.screen.Screen(ctx, c.ProviderRef, sub)
		switch {
		case errors.Is(serr, ErrScreeningManual):
			outcome, reason = domain.Review, "screening_manual"
		case serr != nil:
			if !c.IdentityVerified {
				// Remember the identity answer so retries only repeat screening, not the paid
				// provider lookup. Best effort: if this save loses, the next sweep asks again.
				c.IdentityVerified = true
				_ = s.store.SaveProgress(ctx, c)
			}
			return domain.Case{}, serr
		case !clear:
			outcome, reason = domain.Review, "screening_hit"
		case c.Target >= domain.Tier2:
			// The providers confirm who the person is, not the Tier 2 document number or address
			// the customer typed, so a person checks those before the higher tier.
			outcome, reason = domain.Review, "tier_two_manual_check"
		}
	}
	now := s.clk.Now()
	next, err := c.Apply(outcome, reason, now)
	if err != nil {
		return domain.Case{}, err
	}
	action, raise := "sent_to_review", domain.Tier0
	switch next.Status {
	case domain.Approved:
		action, raise = "approved", c.Target
	case domain.Rejected:
		action = "rejected"
	}
	if err := s.store.SaveCase(ctx, c, next, Event{Party: c.Party, Case: &c.ID, Action: action, Detail: reason, At: now}, raise); err != nil {
		if errors.Is(err, domain.ErrConcurrent) {
			got, _, gerr := s.store.GetCase(ctx, cid)
			return got, gerr
		}
		return domain.Case{}, err
	}
	next.Version++
	return next, nil
}

// keepWaiting stores a hosted provider's session and link (so a retry resumes the same session
// instead of opening another) and leaves the case submitted for the next sweep. An empty field in
// the answer means "unchanged": a provider polling an existing session need not repeat the link.
func (s *Service) keepWaiting(ctx context.Context, c domain.Case, res Result) (domain.Case, error) {
	session, link := c.ProviderSession, c.ActionURL
	if res.Session != "" {
		session = res.Session
	}
	if res.ActionURL != "" {
		link = res.ActionURL
	}
	if session == c.ProviderSession && link == c.ActionURL {
		return c, nil
	}
	cid := c.ID
	c.ProviderSession, c.ActionURL = session, link
	if err := s.store.SaveProgress(ctx, c); err != nil {
		if errors.Is(err, domain.ErrConcurrent) {
			// Another call stored its session first: hand back THAT one, never our unsaved
			// session (the customer must be sent to the link we will actually poll).
			got, _, gerr := s.store.GetCase(ctx, cid)
			return got, gerr
		}
		return domain.Case{}, err
	}
	c.Version++
	return c, nil
}

// Sweep retries cases still waiting on a provider.
func (s *Service) Sweep(ctx context.Context) error {
	// A modest batch: each case is stamped as it is claimed, and a slow provider must not make
	// the job time out with many cases claimed but untouched.
	cs, err := s.store.Submitted(ctx, 50)
	if err != nil {
		return err
	}
	var first error
	for _, c := range cs {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if _, err := s.Process(ctx, c.ID); err != nil && first == nil {
			first = err
		}
	}
	return first
}

// Standing is the tier and access flag eligibility reads. Callers treat an error as refusal.
func (s *Service) Standing(ctx context.Context, party id.ID) (Standing, error) {
	return s.store.Standing(ctx, party)
}

// Review shows a reviewer the submitted details, and records that they looked.
func (s *Service) Review(ctx context.Context, actor, cid id.ID) (domain.Submission, error) {
	if err := s.auth.Can(ctx, actor, PermReview); err != nil {
		return domain.Submission{}, ErrForbidden
	}
	c, sealed, err := s.store.GetCase(ctx, cid)
	if err != nil {
		return domain.Submission{}, err
	}
	raw, err := s.sealer.Open(sealed, aad(cid))
	if err != nil {
		return domain.Submission{}, err
	}
	// Record the look BEFORE revealing; if the audit write fails, nothing is shown.
	if err := s.store.AddEvent(ctx, Event{Party: c.Party, Case: &cid, Actor: &actor, Action: "pii_viewed", At: s.clk.Now()}); err != nil {
		return domain.Submission{}, err
	}
	var sub domain.Submission
	return sub, json.Unmarshal(raw, &sub)
}

type manualPayload struct {
	Approve bool `json:"approve"`
}

// RequestManualDecision asks for a case in review to be approved or rejected; a different person
// with the decide permission must agree.
func (s *Service) RequestManualDecision(ctx context.Context, actor, cid id.ID, approve bool, reason string) (id.ID, error) {
	if err := s.auth.Can(ctx, actor, PermManualRequest); err != nil {
		return id.ID{}, ErrForbidden
	}
	c, _, err := s.store.GetCase(ctx, cid)
	if err != nil {
		return id.ID{}, err
	}
	if c.Status != domain.ManualReview {
		return id.ID{}, domain.ErrNotReviewable
	}
	b, _ := json.Marshal(manualPayload{Approve: approve})
	return s.appr.Request(ctx, actor, KindManual, cid.String(), b, reason)
}

// ValidateManual is the approval kind's request-time check.
func (s *Service) ValidateManual(subject string, raw []byte) error {
	var p manualPayload
	if _, err := id.Parse(subject); err != nil || json.Unmarshal(raw, &p) != nil {
		return domain.ErrInvalid
	}
	return nil
}

// ApplyManual runs after the second person agreed. Idempotent: a case already decided is left alone.
func (s *Service) ApplyManual(ctx context.Context, requestID, approver id.ID, subject string, raw []byte) error {
	cid, err := id.Parse(subject)
	if err != nil {
		return domain.ErrInvalid
	}
	var p manualPayload
	if err := json.Unmarshal(raw, &p); err != nil {
		return domain.ErrInvalid
	}
	c, _, err := s.store.GetCase(ctx, cid)
	if err != nil {
		return err
	}
	now := s.clk.Now()
	next, err := c.Decide(p.Approve, now)
	if err != nil {
		if c.Status == domain.Approved || c.Status == domain.Rejected {
			return nil // already decided (a retry); nothing to do
		}
		return err
	}
	action, raise := "rejected", domain.Tier0
	if p.Approve {
		action, raise = "approved", c.Target
	}
	err = s.store.SaveCase(ctx, c, next, Event{Party: c.Party, Case: &cid, RequestID: &requestID, Actor: &approver, Action: action, Detail: "manual", At: now}, raise)
	if errors.Is(err, domain.ErrConcurrent) {
		return nil
	}
	return err
}

// BlockAccess stops a party transacting at once. Tightening is immediate and audited. The reason
// is a short code (the audit log holds codes, never narrative that could carry personal data).
func (s *Service) BlockAccess(ctx context.Context, actor, party id.ID, reason string) error {
	if err := s.auth.Can(ctx, actor, PermAccessRequest); err != nil {
		return ErrForbidden
	}
	if !reasonRe.MatchString(reason) {
		return domain.ErrInvalid
	}
	_, err := s.store.SetBlocked(ctx, party, true, Event{Party: party, Actor: &actor, Action: "access_blocked", Detail: reason, At: s.clk.Now()}, 0)
	return err
}

type unblockPayload struct {
	Blocked bool  `json:"blocked"`
	Marker  int64 `json:"marker"` // the block this request was raised against
}

// RequestUnblock asks for access to be restored; a different person must agree. The request is
// tied to the block that exists now: if the party is blocked again, the approval is void.
func (s *Service) RequestUnblock(ctx context.Context, actor, party id.ID, reason string) (id.ID, error) {
	if err := s.auth.Can(ctx, actor, PermAccessRequest); err != nil {
		return id.ID{}, ErrForbidden
	}
	cur, err := s.store.Standing(ctx, party)
	if err != nil {
		return id.ID{}, err
	}
	m, err := s.store.BlockMarker(ctx, party)
	if err != nil {
		return id.ID{}, err
	}
	if !cur.Blocked || m == 0 {
		return id.ID{}, ErrNotBlocked
	}
	b, _ := json.Marshal(unblockPayload{Marker: m})
	return s.appr.Request(ctx, actor, KindUnblock, party.String(), b, reason)
}

func (s *Service) ValidateUnblock(subject string, raw []byte) error {
	var p unblockPayload
	if _, err := id.Parse(subject); err != nil || json.Unmarshal(raw, &p) != nil || p.Blocked || p.Marker <= 0 {
		return domain.ErrInvalid
	}
	return nil
}

func (s *Service) ApplyUnblock(ctx context.Context, requestID, approver id.ID, subject string, raw []byte) error {
	party, err := id.Parse(subject)
	var p unblockPayload
	if err != nil || json.Unmarshal(raw, &p) != nil || p.Marker <= 0 {
		return domain.ErrInvalid
	}
	_, err = s.store.SetBlocked(ctx, party, false, Event{Party: party, RequestID: &requestID, Actor: &approver, Action: "access_unblocked", At: s.clk.Now()}, p.Marker)
	return err
}

// AppliedByRequest reports whether the approved request already took effect.
func (s *Service) AppliedByRequest(ctx context.Context, requestID id.ID) (bool, error) {
	return s.store.RequestApplied(ctx, requestID)
}

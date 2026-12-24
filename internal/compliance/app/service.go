// Package app is KYC and standing: submit, verify through a provider, review, and expose the
// tier and access flag that eligibility reads. Personal data is sealed at rest and never logged.
package app

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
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

// Submit opens a verification for the party's next tier and tries the provider once. A provider
// that is down does not fail the submission: the case waits and Sweep retries.
func (s *Service) Submit(ctx context.Context, party id.ID, target domain.Tier, sub domain.Submission) (domain.Case, error) {
	return s.SubmitOnce(ctx, party, "", target, sub)
}

// SubmitOnce is Submit for a client request: the same key answers with the case it opened first,
// however that case has moved on, and never opens or pays for another. Only a submission that
// would open a case counts against the daily limit (the store counts it as it inserts).
//
// The key is matched to the party and tier, not to the personal details: those are sealed, and
// a repeat with other details under the same key gets the first case.
func (s *Service) SubmitOnce(ctx context.Context, party id.ID, key string, target domain.Tier, sub domain.Submission) (domain.Case, error) {
	replay := func() (domain.Case, bool, error) {
		if key == "" {
			return domain.Case{}, false, nil
		}
		c, err := s.store.CaseByKey(ctx, party, key)
		if errors.Is(err, domain.ErrNotFound) {
			return domain.Case{}, false, nil
		}
		if err == nil && c.Target != target {
			err = ErrKeyReused
		}
		return c, err == nil, err
	}
	if c, found, err := replay(); found || err != nil {
		return c, err
	}
	sub.Address = sub.Address.Trimmed()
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
	c.IdempotencyKey = key
	raw, err := json.Marshal(sub)
	if err != nil {
		return domain.Case{}, err
	}
	sealed, err := s.sealer.Seal(raw, aad(c.ID))
	if err != nil {
		return domain.Case{}, err
	}
	if err := s.store.InsertCase(ctx, c, sealed, Event{Party: party, Case: &c.ID, Action: "submitted", At: now}); err != nil {
		// A concurrent request with the same key won: either index can be the one that says so.
		if errors.Is(err, domain.ErrDuplicateKey) || (key != "" && errors.Is(err, domain.ErrCaseOpen)) {
			if c, found, rerr := replay(); found || rerr != nil {
				return c, rerr
			}
		}
		if errors.Is(err, domain.ErrDailyLimit) {
			return domain.Case{}, RateLimit{Period: 24 * time.Hour}
		}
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
	assured := c.AssuredTier
	if assured == 0 {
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
		assured = max(res.Assured, domain.Tier1)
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
			if c.AssuredTier == 0 {
				// Remember the identity answer so retries only repeat screening, not the paid
				// provider lookup. Best effort: if this save loses, the next sweep asks again.
				c.AssuredTier = assured // the reason code is not kept: a retry says only that a person is needed
				_ = s.store.SaveProgress(ctx, c)
			}
			return domain.Case{}, serr
		case !clear:
			outcome, reason = domain.Review, "screening_hit"
		case assured < c.Target:
			// The provider's checks stop short of the tier asked for (for Tier 2: no document and
			// address verification configured), so a person checks the rest.
			outcome, reason = domain.Review, cmp.Or(reason, "tier_two_manual_check") // the provider may say why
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

// LatestCase is the party's most recent verification, for the party itself. It carries no
// personal data, but its link and reason are sensitive: show the link to its owner only, and the
// reason to nobody outside staff.
func (s *Service) LatestCase(ctx context.Context, party id.ID) (domain.Case, error) {
	return s.store.LatestCase(ctx, party)
}

// Identity is what verification established about a party, for a use that has to pass it to a
// provider. It is personal data: never log it.
type Identity struct {
	FullName, DateOfBirth, Country, DocumentType, DocumentNumber string
	Address                                                      domain.Address
}

// VerifiedIdentity opens the details of the party's best approved case, and records why before
// revealing them. domain.ErrNotFound when nothing is approved.
func (s *Service) VerifiedIdentity(ctx context.Context, party id.ID, purpose string) (Identity, error) {
	c, sealed, err := s.store.ApprovedCase(ctx, party)
	if err != nil {
		return Identity{}, err
	}
	raw, err := s.sealer.Open(sealed, aad(c.ID))
	if err != nil {
		return Identity{}, err
	}
	var sub domain.Submission
	if err := json.Unmarshal(raw, &sub); err != nil {
		return Identity{}, err
	}
	if err := s.store.AddEvent(ctx, Event{Party: party, Case: &c.ID, Action: "pii_viewed", Detail: purpose, At: s.clk.Now()}); err != nil {
		return Identity{}, err
	}
	return Identity{FullName: sub.FullName, DateOfBirth: sub.DateOfBirth, Country: sub.Country,
		DocumentType: sub.DocumentType, DocumentNumber: sub.DocumentNumber, Address: sub.Address}, nil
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

// Refusal is a recorded screening refusal of a hand approval.
type Refusal struct {
	Seq    int64
	Reason string
	At     time.Time
}

// refusalShelfLife: an accepted refusal says what screening answered then. Older, the answer
// may be about a different listing, so it must be shown again.
const refusalShelfLife = 72 * time.Hour

type manualPayload struct {
	Approve bool `json:"approve"`
	// Version is the version of the case the two people decided on. Nothing changes a case in
	// review, so a different version means they decided about something else.
	Version int64 `json:"version"`
	// Overrule names the screening answer the two people accept for an approval: "screening_hit"
	// (they judge the match false) or "screening_manual" (they screened the party themselves).
	Overrule string `json:"overrule,omitempty"`
	// Refusal is the recorded refusal whose answer is accepted; 0 when it is the case's reason.
	Refusal int64 `json:"refusal,omitempty"`
}

var overrules = []string{"screening_hit", "screening_manual"}

// RequestManualDecision asks for a case in review to be approved or rejected; a different person
// with the decide permission must agree. overrule is empty unless the approvers accept a
// screening answer they have been shown, see manualPayload.
func (s *Service) RequestManualDecision(ctx context.Context, actor, cid id.ID, approve bool, overrule, reason string) (id.ID, error) {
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
	p := manualPayload{Approve: approve, Version: c.Version, Overrule: overrule}
	if overrule != "" {
		latest, err := s.store.LatestRefusal(ctx, cid)
		if err != nil {
			return id.ID{}, err
		}
		if latest.Reason == overrule && s.fresh(latest) {
			p.Refusal = latest.Seq // the answer accepted is the one shown
		}
	}
	if err := s.admissible(ctx, c, p); errors.Is(err, ErrStaleApproval) {
		return id.ID{}, domain.ErrInvalid
	} else if err != nil {
		return id.ID{}, err
	}
	b, _ := json.Marshal(p)
	return s.appr.Request(ctx, actor, KindManual, cid.String(), b, reason)
}

// ValidateManual is the approval kind's request-time check of shape. What the payload may do to
// a case is decided by admissible, when it is applied.
func (s *Service) ValidateManual(subject string, raw []byte) error {
	var p manualPayload
	if _, err := id.Parse(subject); err != nil || json.Unmarshal(raw, &p) != nil || p.Version <= 0 {
		return domain.ErrInvalid
	}
	if p.Refusal < 0 || (p.Overrule != "" && (!p.Approve || !slices.Contains(overrules, p.Overrule))) || (p.Refusal > 0 && p.Overrule == "") {
		return domain.ErrInvalid
	}
	return nil
}

// admissible holds every rule on what a decision may do to a case, wherever it was raised: the
// case is in review at the version decided on, and an approval accepts exactly the screening
// answer last shown, if any: the latest recent refusal, else the case's own screening reason.
// So asking the lists again never gets past an answer shown, and an old acceptance never covers
// a newer answer.
func (s *Service) admissible(ctx context.Context, c domain.Case, p manualPayload) error {
	if c.Status != domain.ManualReview || p.Version != c.Version {
		return ErrStaleApproval
	}
	if !p.Approve {
		if p.Overrule != "" || p.Refusal != 0 {
			return ErrStaleApproval
		}
		return nil
	}
	latest, err := s.store.LatestRefusal(ctx, c.ID)
	if err != nil {
		return err
	}
	switch {
	case latest.Seq > 0 && s.fresh(latest):
		if p.Refusal != latest.Seq || p.Overrule != latest.Reason {
			return ErrStaleApproval
		}
	case slices.Contains(overrules, c.Reason):
		if p.Overrule != c.Reason || p.Refusal != 0 {
			return ErrStaleApproval
		}
	case p.Overrule != "" || p.Refusal != 0:
		return ErrStaleApproval // accepts an answer nobody was shown
	}
	return nil
}

// fresh reports whether a refusal is recent enough to be accepted. A stale one no longer binds:
// the case's own reason does, and screening is asked again at application.
func (s *Service) fresh(r Refusal) bool { return s.clk.Now().Sub(r.At) <= refusalShelfLife }

// screenForApproval asks screening before any hand approval: a case can reach review before
// screening ran, or before a listing. Only the answer the approvers said they accept passes;
// unwired or failing screening approves no one.
func (s *Service) screenForApproval(ctx context.Context, c domain.Case, sealed, overrule string) error {
	raw, err := s.sealer.Open(sealed, aad(c.ID))
	if err != nil {
		return err
	}
	var sub domain.Submission
	if err := json.Unmarshal(raw, &sub); err != nil {
		return err
	}
	clear, err := s.screen.Screen(ctx, c.ProviderRef, sub)
	switch {
	case errors.Is(err, ErrScreeningManual):
		if overrule != "screening_manual" {
			return errScreeningUnshown
		}
	case err != nil:
		return err
	case !clear:
		if overrule != "screening_hit" {
			return ErrScreeningHit
		}
	}
	return nil
}

// ApplyManual runs after the second person agreed. Idempotent: applying the same request again
// once it took effect is a no-op.
func (s *Service) ApplyManual(ctx context.Context, requestID, approver id.ID, subject string, raw []byte) error {
	cid, err := id.Parse(subject)
	if err != nil {
		return domain.ErrInvalid
	}
	var p manualPayload
	if err := json.Unmarshal(raw, &p); err != nil {
		return domain.ErrInvalid
	}
	c, sealed, err := s.store.GetCase(ctx, cid)
	if err != nil {
		return err
	}
	// Decided already: done if by this request, otherwise this one decided something else.
	decided := func() error {
		applied, err := s.store.RequestApplied(ctx, requestID)
		if err != nil {
			return err
		}
		if !applied {
			return ErrStaleApproval
		}
		return nil
	}
	if c.Status == domain.Approved || c.Status == domain.Rejected {
		return decided()
	}
	// Refused once, refused for good: asking the lists again must not be how it gets through.
	if reason, err := s.store.RequestRefused(ctx, requestID); err != nil {
		return err
	} else if reason != "" {
		return screeningRefusal{reason}
	}
	if err := s.admissible(ctx, c, p); err != nil {
		return err
	}
	now := s.clk.Now()
	next, err := c.Decide(p.Approve, now)
	if err != nil {
		return err
	}
	action, raise := "rejected", domain.Tier0
	if p.Approve {
		err := s.screenForApproval(ctx, c, sealed, p.Overrule)
		var refused screeningRefusal
		if errors.As(err, &refused) {
			// Show the reviewers, without replacing the case's own reason (still outstanding), so
			// a new request can accept it. If this write fails the request still ends here, but a
			// concurrent run of it is not stopped: its own screening answer is then the outcome.
			save, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			if aerr := s.store.RecordRefusal(save, Event{Party: c.Party, Case: &cid, RequestID: &requestID, Actor: &approver, Action: "approval_refused", Detail: refused.reason, At: now}); aerr != nil {
				if applied, _ := s.store.RequestApplied(save, requestID); applied {
					return nil // a concurrent run of this request decided the case
				}
				return errors.Join(err, aerr)
			}
			// A request has one outcome (the database holds it): if a concurrent run of this
			// request decided the case first, that is what happened.
			if applied, aerr := s.store.RequestApplied(save, requestID); aerr != nil {
				return aerr // retried: the retry finds out what happened
			} else if applied {
				return nil
			}
		}
		if err != nil {
			return err
		}
		action, raise = "approved", c.Target
	}
	detail := "manual"
	if p.Overrule != "" {
		detail = "manual_" + p.Overrule // the trail shows a screening answer was accepted
	}
	err = s.store.SaveCase(ctx, c, next, Event{Party: c.Party, Case: &cid, RequestID: &requestID, Actor: &approver, Action: action, Detail: detail, At: now}, raise)
	if err != nil && !errors.Is(err, domain.ErrConcurrent) {
		// A concurrent run of this request may have been refused: the database then refuses
		// this outcome, and the refusal is the answer.
		if reason, rerr := s.store.RequestRefused(ctx, requestID); rerr == nil && reason != "" {
			return screeningRefusal{reason}
		}
	}
	if errors.Is(err, domain.ErrConcurrent) {
		got, _, gerr := s.store.GetCase(ctx, cid)
		if gerr != nil {
			return errors.Join(err, gerr)
		}
		if got.Status == domain.Approved || got.Status == domain.Rejected {
			return decided()
		}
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

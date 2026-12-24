// Package domain holds KYC: tiers, cases and what a provider's answer means. No I/O.
package domain

import (
	"errors"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/kwegofx/kwegofx/internal/platform/id"
)

// Tier is how far a party has been verified. Higher tiers unlock higher limits (eligibility).
type Tier int

const (
	Tier0 Tier = 0 // email/phone only
	Tier1 Tier = 1 // identity details verified
	Tier2 Tier = 2 // document and address verified
)

type Status string

const (
	Submitted    Status = "submitted"     // waiting for a provider answer (or a retry of one)
	ManualReview Status = "manual_review" // a person decides, four-eyes
	Approved     Status = "approved"
	Rejected     Status = "rejected"
)

var (
	ErrInvalid       = errors.New("compliance: submission is not valid")
	ErrNotUpgrade    = errors.New("compliance: that tier is not above the current one")
	ErrCaseOpen      = errors.New("compliance: a verification is already in progress")
	ErrNotFound      = errors.New("compliance: not found")
	ErrNotReviewable = errors.New("compliance: the case is not waiting for review")
	ErrConcurrent    = errors.New("compliance: the record changed underneath us")
	ErrDuplicateKey  = errors.New("compliance: a case already carries this idempotency key")
	// ErrDailyLimit: the party opened SubmissionsPerDay cases in the last day. Each may call a
	// paid provider.
	ErrDailyLimit = errors.New("compliance: too many verifications opened today")
)

// SubmissionsPerDay is how many cases a party may open in any 24 hours.
const SubmissionsPerDay = 5

// Submission is personal data. It is only ever held in memory, passed to a provider, and sealed
// for storage; it is never logged and never part of a Case.
type Submission struct {
	FullName       string
	DateOfBirth    string  // YYYY-MM-DD
	Country        string  // ISO 3166-1 alpha-2
	DocumentType   string  // required for tier 2
	DocumentNumber string  // required for tier 2
	Address        Address // required for tier 2
	NationalID     string  // required for Nigeria: the 11-digit NIN
}

func (s Submission) Validate(target Tier, now time.Time) error {
	name := strings.TrimSpace(s.FullName)
	if name == "" || utf8.RuneCountInString(name) > 120 || len(s.Country) != 2 || s.Country != strings.ToUpper(s.Country) {
		return ErrInvalid
	}
	dob, err := time.Parse("2006-01-02", s.DateOfBirth)
	if err != nil || dob.Year() < 1900 || dob.After(now) {
		return ErrInvalid
	}
	if s.Country == "NG" && !ninRe.MatchString(s.NationalID) {
		return ErrInvalid
	}
	if target >= Tier2 {
		if s.DocumentType == "" || s.DocumentNumber == "" || len(s.DocumentNumber) > 50 || s.Address.Validate() != nil ||
			s.Address.Country != s.Country { // the residence verification was routed by

			return ErrInvalid
		}
	}
	return nil
}

var ninRe = regexp.MustCompile(`^[0-9]{11}$`)

type Case struct {
	ID          id.ID
	Party       id.ID
	Target      Tier
	Status      Status
	ProviderRef string // our case id, sent as the provider's idempotency reference
	// ProviderSession and ActionURL exist for hosted providers (Didit): the provider's own session
	// id, and the link the customer opens to complete verification. Both are sensitive; never log.
	ProviderSession string
	ActionURL       string
	// AssuredTier is what the provider already verified (0 = nothing yet). Once set, only screening
	// (or a person) is left, so a retry must not call, and pay, the provider again.
	AssuredTier Tier
	// IdempotencyKey is the client's key for the submission that opened the case, if any.
	IdempotencyKey string
	Reason         string // reason code, never personal data
	SubmittedAt    time.Time
	DecidedAt      *time.Time
	Version        int64
}

func NewCase(cid, party id.ID, target Tier, now time.Time) (Case, error) {
	if target < Tier1 || target > Tier2 {
		return Case{}, ErrInvalid
	}
	return Case{ID: cid, Party: party, Target: target, Status: Submitted, ProviderRef: cid.String(), SubmittedAt: now}, nil
}

// Outcome is a provider answer reduced to what we act on.
type Outcome string

const (
	Verified Outcome = "verified"
	Failed   Outcome = "failed"
	Review   Outcome = "review"
	// Pending means the provider has not decided yet (a hosted session the customer is still
	// completing). The case stays submitted and is polled again.
	Pending Outcome = "pending"
)

// Apply moves a submitted case on a provider outcome. Anything that is not a clear verified or
// failed answer goes to a person; the system never approves on an unclear answer.
func (c Case) Apply(o Outcome, reason string, now time.Time) (Case, error) {
	if c.Status != Submitted {
		return Case{}, ErrNotReviewable
	}
	c.Reason = reason
	switch o {
	case Verified:
		c.Status, c.DecidedAt = Approved, &now
	case Failed:
		c.Status, c.DecidedAt = Rejected, &now
	default:
		c.Status = ManualReview
	}
	return c, nil
}

// Decide is the four-eyes result of a manual review.
func (c Case) Decide(approve bool, now time.Time) (Case, error) {
	if c.Status != ManualReview {
		return Case{}, ErrNotReviewable
	}
	c.Status, c.DecidedAt = Rejected, &now
	if approve {
		c.Status = Approved
	}
	return c, nil
}

package app

import (
	"context"
	"encoding/json"

	"github.com/kwegofx/kwegofx/internal/compliance/domain"
	"github.com/kwegofx/kwegofx/internal/platform/id"
)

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

package app

import (
	"context"
	"encoding/json"

	"github.com/kwegofx/kwegofx/internal/compliance/domain"
	"github.com/kwegofx/kwegofx/internal/platform/id"
)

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

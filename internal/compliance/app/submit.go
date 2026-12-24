package app

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/kwegofx/kwegofx/internal/compliance/domain"
	"github.com/kwegofx/kwegofx/internal/platform/id"
)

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

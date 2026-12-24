// Package postgres persists KYC cases, standing and the compliance audit trail.
package postgres

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kwegofx/kwegofx/internal/compliance/app"
	"github.com/kwegofx/kwegofx/internal/compliance/domain"
	"github.com/kwegofx/kwegofx/internal/platform/id"
)

type Store struct{ pool *pgxpool.Pool }

func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

var _ app.Store = (*Store)(nil)

type execer interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}

func addEvent(ctx context.Context, q execer, e app.Event) error {
	_, err := q.Exec(ctx, `INSERT INTO compliance.events (party_id,case_id,request_id,actor,action,detail,at) VALUES ($1,$2,$3,$4,$5,$6,$7)`,
		e.Party, e.Case, e.RequestID, e.Actor, e.Action, e.Detail, e.At)
	return err
}

func isUnique(err error) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == "23505"
}

func (s *Store) InsertCase(ctx context.Context, c domain.Case, sealed string, e app.Event) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `INSERT INTO compliance.cases (id,party_id,target_tier,status,provider_ref,pii_sealed,submitted_at,last_polled_at,idempotency_key)
	  VALUES ($1,$2,$3,$4,$5,$6,$7,now(),NULLIF($8,''))`,
		c.ID, c.Party, int(c.Target), string(c.Status), c.ProviderRef, sealed, c.SubmittedAt, c.IdempotencyKey); err != nil {
		var pe *pgconn.PgError
		if errors.As(err, &pe) && pe.ConstraintName == "cases_idempotency" {
			return domain.ErrDuplicateKey
		}
		if isUnique(err) {
			return domain.ErrCaseOpen
		}
		return err
	}
	// Counted after the insert, in its transaction: only a case that opens counts, and two cannot
	// open at once (cases_one_open), so the count cannot be raced past.
	var opened int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM compliance.cases WHERE party_id=$1 AND submitted_at > $2`,
		c.Party, c.SubmittedAt.Add(-24*time.Hour)).Scan(&opened); err != nil {
		return err
	}
	if opened > domain.SubmissionsPerDay {
		return domain.ErrDailyLimit
	}
	if err := addEvent(ctx, tx, e); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

const caseCols = `id,party_id,target_tier,status,provider_ref,reason_code,submitted_at,decided_at,version,pii_sealed,provider_session,action_url,assured_tier`

func scanCase(row pgx.Row) (domain.Case, string, error) {
	var c domain.Case
	var tier, assured int
	var st string
	var ref, reason, session, url *string
	var sealed string
	if err := row.Scan(&c.ID, &c.Party, &tier, &st, &ref, &reason, &c.SubmittedAt, &c.DecidedAt, &c.Version, &sealed, &session, &url, &assured); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.Case{}, "", domain.ErrNotFound
		}
		return domain.Case{}, "", err
	}
	c.Target, c.Status, c.AssuredTier = domain.Tier(tier), domain.Status(st), domain.Tier(assured)
	if ref != nil {
		c.ProviderRef = *ref
	}
	if reason != nil {
		c.Reason = *reason
	}
	if session != nil {
		c.ProviderSession = *session
	}
	if url != nil {
		c.ActionURL = *url
	}
	return c, sealed, nil
}

func (s *Store) GetCase(ctx context.Context, cid id.ID) (domain.Case, string, error) {
	return scanCase(s.pool.QueryRow(ctx, `SELECT `+caseCols+` FROM compliance.cases WHERE id=$1`, cid))
}

func (s *Store) CaseByKey(ctx context.Context, party id.ID, key string) (domain.Case, error) {
	c, _, err := scanCase(s.pool.QueryRow(ctx, `SELECT `+caseCols+` FROM compliance.cases WHERE party_id=$1 AND idempotency_key=$2`, party, key))
	return c, err
}

func (s *Store) LatestCase(ctx context.Context, party id.ID) (domain.Case, error) {
	c, _, err := scanCase(s.pool.QueryRow(ctx, `SELECT `+caseCols+` FROM compliance.cases WHERE party_id=$1 ORDER BY submitted_at DESC, id DESC LIMIT 1`, party))
	return c, err
}

func (s *Store) ApprovedCase(ctx context.Context, party id.ID) (domain.Case, string, error) {
	return scanCase(s.pool.QueryRow(ctx, `SELECT `+caseCols+` FROM compliance.cases WHERE party_id=$1 AND status='approved'
	  ORDER BY target_tier DESC, decided_at DESC LIMIT 1`, party))
}

func (s *Store) SaveCase(ctx context.Context, before, after domain.Case, e app.Event, raiseTo domain.Tier) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tag, err := tx.Exec(ctx, `UPDATE compliance.cases SET status=$3, reason_code=$4, decided_at=$5, version=version+1 WHERE id=$1 AND version=$2`,
		before.ID, before.Version, string(after.Status), nullable(after.Reason), after.DecidedAt)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return domain.ErrConcurrent
	}
	if raiseTo > 0 {
		// Lock the row, then only ever raise: a late approval of a lower tier cannot lower a higher one.
		if _, err := tx.Exec(ctx, `INSERT INTO compliance.standing (party_id,tier,updated_at) VALUES ($1,$2,$3)
		  ON CONFLICT (party_id) DO UPDATE SET tier = GREATEST(compliance.standing.tier, EXCLUDED.tier), updated_at = EXCLUDED.updated_at, version = compliance.standing.version + 1`,
			before.Party, int(raiseTo), e.At); err != nil {
			return err
		}
	}
	if err := addEvent(ctx, tx, e); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func nullable(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func (s *Store) Standing(ctx context.Context, party id.ID) (app.Standing, error) {
	var tier int
	var blocked bool
	err := s.pool.QueryRow(ctx, `SELECT tier, access_blocked FROM compliance.standing WHERE party_id=$1`, party).Scan(&tier, &blocked)
	if errors.Is(err, pgx.ErrNoRows) {
		return app.Standing{Tier: domain.Tier0}, nil // never assessed: tier 0, not blocked
	}
	return app.Standing{Tier: domain.Tier(tier), Blocked: blocked}, err
}

func (s *Store) BlockMarker(ctx context.Context, party id.ID) (int64, error) {
	var m int64
	err := s.pool.QueryRow(ctx, `SELECT COALESCE(max(seq),0) FROM compliance.events WHERE party_id=$1 AND action='access_blocked'`, party).Scan(&m)
	return m, err
}

func (s *Store) SetBlocked(ctx context.Context, party id.ID, blocked bool, e app.Event, expectMarker int64) (bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// Serialise with other changes to this party's standing (a block racing an unblock).
	if _, err := tx.Exec(ctx, `INSERT INTO compliance.standing (party_id,updated_at) VALUES ($1,$2) ON CONFLICT (party_id) DO NOTHING`, party, e.At); err != nil {
		return false, err
	}
	var cur bool
	if err := tx.QueryRow(ctx, `SELECT access_blocked FROM compliance.standing WHERE party_id=$1 FOR UPDATE`, party).Scan(&cur); err != nil {
		return false, err
	}
	if blocked && cur {
		return false, nil // already blocked: no second event, so a pending unblock approval stays valid
	}
	if e.RequestID != nil { // a repeat of an approval that already took effect is a no-op
		var done bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM compliance.events WHERE request_id=$1 AND action=$2)`, *e.RequestID, e.Action).Scan(&done); err != nil {
			return false, err
		}
		if done {
			return false, nil
		}
	}
	if err := addEvent(ctx, tx, e); err != nil {
		if isUnique(err) {
			return false, nil
		}
		return false, err
	}
	if !blocked {
		var latest int64
		if err := tx.QueryRow(ctx, `SELECT COALESCE(max(seq),0) FROM compliance.events WHERE party_id=$1 AND action='access_blocked'`, party).Scan(&latest); err != nil {
			return false, err
		}
		if latest != expectMarker {
			return false, app.ErrStaleApproval
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE compliance.standing SET access_blocked=$2, updated_at=$3, version=version+1 WHERE party_id=$1`, party, blocked, e.At); err != nil {
		return false, err
	}
	return true, tx.Commit(ctx)
}

func (s *Store) Submitted(ctx context.Context, limit int) ([]domain.Case, error) {
	// Least-recently-polled first, stamped as it is taken, and never a case polled in the last 30s
	// (a brand-new case is stamped on insert, so Submit's own call and the sweep do not overlap,
	// and a vendor is not polled every minute for one case): sessions the customer has not finished
	// cannot crowd newer submissions out of the batch, and two sweepers do not take the same rows.
	rows, err := s.pool.Query(ctx, `UPDATE compliance.cases SET last_polled_at=now() WHERE id IN (
	  SELECT id FROM compliance.cases WHERE status='submitted'
	    AND (last_polled_at IS NULL OR last_polled_at < now() - interval '30 seconds')
	  ORDER BY last_polled_at NULLS FIRST, submitted_at LIMIT $1 FOR UPDATE SKIP LOCKED) RETURNING `+caseCols, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.Case
	for rows.Next() {
		c, _, err := scanCase(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *Store) AddEvent(ctx context.Context, e app.Event) error { return addEvent(ctx, s.pool, e) }

func (s *Store) RequestApplied(ctx context.Context, requestID id.ID) (bool, error) {
	var done bool
	err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM compliance.events WHERE request_id=$1 AND action IN ('approved','rejected','access_unblocked'))`, requestID).Scan(&done)
	return done, err
}

func (s *Store) RequestRefused(ctx context.Context, requestID id.ID) (string, error) {
	var reason string
	err := s.pool.QueryRow(ctx, `SELECT detail FROM compliance.events WHERE request_id=$1 AND action='approval_refused'`, requestID).Scan(&reason)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return reason, err
}

func (s *Store) RecordRefusal(ctx context.Context, e app.Event) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// The case row first, as SaveCase locks it: the same order, so the two never deadlock.
	if _, err := tx.Exec(ctx, `UPDATE compliance.cases SET version=version+1 WHERE id=$1`, e.Case); err != nil {
		return err
	}
	// Under that lock: a run of this request that already decided the case is its outcome.
	var decided bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM compliance.events WHERE request_id=$1 AND action IN ('approved','rejected','approval_refused'))`, e.RequestID).Scan(&decided); err != nil {
		return err
	}
	if decided {
		return nil // nothing moves
	}
	if err := addEvent(ctx, tx, e); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *Store) LatestRefusal(ctx context.Context, caseID id.ID) (app.Refusal, error) {
	var r app.Refusal
	err := s.pool.QueryRow(ctx, `SELECT seq, detail, at FROM compliance.events WHERE case_id=$1 AND action='approval_refused' ORDER BY seq DESC LIMIT 1`, caseID).Scan(&r.Seq, &r.Reason, &r.At)
	if errors.Is(err, pgx.ErrNoRows) {
		return app.Refusal{}, nil
	}
	return r, err
}

func (s *Store) SaveProgress(ctx context.Context, c domain.Case) error {
	tag, err := s.pool.Exec(ctx, `UPDATE compliance.cases SET provider_session=$3, action_url=$4, assured_tier=$5, version=version+1
	  WHERE id=$1 AND version=$2 AND status='submitted'`, c.ID, c.Version, nullable(c.ProviderSession), nullable(c.ActionURL), int(c.AssuredTier))
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return domain.ErrConcurrent
	}
	return nil
}

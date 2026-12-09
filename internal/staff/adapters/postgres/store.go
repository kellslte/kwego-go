// Package postgres persists staff members, credentials and sessions.
package postgres

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kwegofx/kwegofx/internal/platform/id"
	"github.com/kwegofx/kwegofx/internal/staff/app"
	"github.com/kwegofx/kwegofx/internal/staff/domain"
)

type Store struct{ pool *pgxpool.Pool }

func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

var _ app.Store = (*Store)(nil)

func notFound(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return app.ErrNotFound
	}
	return err
}

func (s *Store) InsertStaff(ctx context.Context, m domain.Staff, c app.Credential, operator string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	roles := make([]string, len(m.Roles))
	for i, r := range m.Roles {
		roles[i] = string(r)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO staff.members (id,email,name,roles,status,created_at) VALUES ($1,$2,$3,$4,$5,$6)`,
		m.ID, m.Email, m.Name, roles, string(m.Status), m.CreatedAt); err != nil {
		var pe *pgconn.PgError
		if errors.As(err, &pe) && pe.Code == "23505" {
			return app.ErrEmailTaken
		}
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO staff.credentials (staff_id,hash,totp_sealed) VALUES ($1,$2,$3)`, m.ID, c.Hash, c.TOTPSealed); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO staff.events (staff_id,action,detail,operator,at) VALUES ($1,'enrolled',$2,$3,$4)`, m.ID, strings.Join(roles, ","), operator, m.CreatedAt); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

const memberCols = `id,email,name,roles,status,created_at`

func scanMember(row pgx.Row) (domain.Staff, error) {
	var m domain.Staff
	var roles []string
	var st string
	if err := row.Scan(&m.ID, &m.Email, &m.Name, &roles, &st, &m.CreatedAt); err != nil {
		return domain.Staff{}, notFound(err)
	}
	for _, r := range roles {
		m.Roles = append(m.Roles, domain.Role(r))
	}
	m.Status = domain.Status(st)
	return m, nil
}

func (s *Store) GetStaff(ctx context.Context, sid id.ID) (domain.Staff, error) {
	return scanMember(s.pool.QueryRow(ctx, `SELECT `+memberCols+` FROM staff.members WHERE id=$1`, sid))
}

func (s *Store) GetStaffByEmail(ctx context.Context, email string) (domain.Staff, error) {
	return scanMember(s.pool.QueryRow(ctx, `SELECT `+memberCols+` FROM staff.members WHERE email=$1`, email))
}

func (s *Store) SetStatus(ctx context.Context, sid id.ID, st domain.Status, operator string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var old string
	if err := tx.QueryRow(ctx, `SELECT status FROM staff.members WHERE id=$1 FOR UPDATE`, sid).Scan(&old); err != nil {
		return notFound(err)
	}
	if old == string(st) {
		return nil // already there: idempotent, nothing to record
	}
	if _, err := tx.Exec(ctx, `UPDATE staff.members SET status=$2 WHERE id=$1`, sid, string(st)); err != nil {
		return err
	}
	action := map[domain.Status]string{domain.Disabled: "disabled", domain.Active: "enabled"}[st]
	if _, err := tx.Exec(ctx, `INSERT INTO staff.events (staff_id,action,operator,at) VALUES ($1,$2,$3,now())`, sid, action, operator); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *Store) GetCredential(ctx context.Context, sid id.ID) (app.Credential, error) {
	var c app.Credential
	err := s.pool.QueryRow(ctx, `SELECT hash,totp_sealed,totp_last_step,failed,locked_until FROM staff.credentials WHERE staff_id=$1`, sid).
		Scan(&c.Hash, &c.TOTPSealed, &c.LastStep, &c.Failed, &c.LockedUntil)
	return c, notFound(err)
}

func (s *Store) RecordFailure(ctx context.Context, sid id.ID, now time.Time) error {
	// One statement, so concurrent guesses cannot undercount. A lock that has run out starts the
	// count again from this failure; old typos never add up across months.
	_, err := s.pool.Exec(ctx, `UPDATE staff.credentials SET
	    failed = CASE WHEN locked_until IS NOT NULL AND locked_until <= $4 THEN 1 ELSE failed + 1 END,
	    locked_until = CASE
	      WHEN (CASE WHEN locked_until IS NOT NULL AND locked_until <= $4 THEN 1 ELSE failed + 1 END) >= $2 THEN $3::timestamptz
	      WHEN locked_until IS NOT NULL AND locked_until <= $4 THEN NULL
	      ELSE locked_until END
	  WHERE staff_id=$1`, sid, domain.MaxFailures, now.Add(domain.LockFor), now)
	return err
}

func (s *Store) AcceptStep(ctx context.Context, sid id.ID, step int64, now time.Time) (bool, error) {
	tag, err := s.pool.Exec(ctx, `UPDATE staff.credentials SET totp_last_step=$2, failed=0, locked_until=NULL
	  WHERE staff_id=$1 AND totp_last_step < $2 AND (locked_until IS NULL OR locked_until <= $3)`, sid, step, now)
	return tag.RowsAffected() == 1, err
}

func (s *Store) InsertSession(ctx context.Context, x domain.Session) error {
	_, err := s.pool.Exec(ctx, `INSERT INTO staff.sessions (id,staff_id,access_hash,created_at,expires_at) VALUES ($1,$2,$3,$4,$5)`,
		x.ID, x.Staff, x.AccessHash, x.CreatedAt, x.ExpiresAt)
	return err
}

func (s *Store) SessionByAccess(ctx context.Context, hash []byte) (domain.Session, error) {
	var x domain.Session
	err := s.pool.QueryRow(ctx, `SELECT id,staff_id,access_hash,created_at,expires_at,revoked_at FROM staff.sessions WHERE access_hash=$1`, hash).
		Scan(&x.ID, &x.Staff, &x.AccessHash, &x.CreatedAt, &x.ExpiresAt, &x.RevokedAt)
	return x, notFound(err)
}

func (s *Store) RevokeSession(ctx context.Context, sid id.ID, now time.Time) error {
	_, err := s.pool.Exec(ctx, `UPDATE staff.sessions SET revoked_at=$2 WHERE id=$1 AND revoked_at IS NULL`, sid, now)
	return err
}

func (s *Store) RevokeSessions(ctx context.Context, staff id.ID, now time.Time) error {
	_, err := s.pool.Exec(ctx, `UPDATE staff.sessions SET revoked_at=$2 WHERE staff_id=$1 AND revoked_at IS NULL`, staff, now)
	return err
}

func (s *Store) ClearLock(ctx context.Context, sid id.ID, operator string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tag, err := tx.Exec(ctx, `UPDATE staff.credentials SET failed=0, locked_until=NULL WHERE staff_id=$1`, sid)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return app.ErrNotFound
	}
	if _, err := tx.Exec(ctx, `INSERT INTO staff.events (staff_id,action,operator,at) VALUES ($1,'unlocked',$2,now())`, sid, operator); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

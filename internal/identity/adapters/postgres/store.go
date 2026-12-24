// Package postgres persists the identity aggregates.
package postgres

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kwegofx/kwegofx/internal/identity/app"
	"github.com/kwegofx/kwegofx/internal/identity/domain"
	"github.com/kwegofx/kwegofx/internal/platform/id"
)

type Store struct{ pool *pgxpool.Pool }

func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

var _ app.Store = (*Store)(nil)

func pgCode(err error) string {
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		return pe.Code
	}
	return ""
}

func notFound(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return app.ErrNotFound
	}
	return err
}

const partyCols = `id, email, email_verified_at, phone, phone_verified_at, roles, status, created_at, version`

func scanParty(row pgx.Row) (domain.Party, error) {
	var p domain.Party
	var phone *string
	var roles []string
	var status string
	if err := row.Scan(&p.ID, &p.Email, &p.EmailVerifiedAt, &phone, &p.PhoneVerifiedAt, &roles, &status, &p.CreatedAt, &p.Version); err != nil {
		return domain.Party{}, notFound(err)
	}
	if phone != nil {
		p.Phone = *phone
	}
	for _, r := range roles {
		p.Roles = append(p.Roles, domain.Role(r))
	}
	p.Status = domain.Status(status)
	return p, nil
}

func roleStrings(rs []domain.Role) []string {
	out := make([]string, len(rs))
	for i, r := range rs {
		out[i] = string(r)
	}
	return out
}

func nullable(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func (s *Store) InsertParty(ctx context.Context, p domain.Party, c domain.Credential, ch domain.Challenge) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, `INSERT INTO identity.parties (id, email, phone, roles, status, created_at) VALUES ($1,$2,$3,$4,$5,$6)`,
		p.ID, p.Email, nullable(p.Phone), roleStrings(p.Roles), string(p.Status), p.CreatedAt)
	if pgCode(err) == "23505" {
		return app.ErrEmailTaken
	}
	if err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO identity.credentials (party_id, hash) VALUES ($1,$2)`, c.Party, c.Hash); err != nil {
		return err
	}
	if err = putChallenge(ctx, tx, ch); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *Store) GetParty(ctx context.Context, party id.ID) (domain.Party, error) {
	return scanParty(s.pool.QueryRow(ctx, `SELECT `+partyCols+` FROM identity.parties WHERE id = $1`, party))
}

func (s *Store) GetPartyByEmail(ctx context.Context, email string) (domain.Party, error) {
	return scanParty(s.pool.QueryRow(ctx, `SELECT `+partyCols+` FROM identity.parties WHERE email = $1`, email))
}

func (s *Store) SaveParty(ctx context.Context, before, after domain.Party) error {
	tag, err := s.pool.Exec(ctx, `UPDATE identity.parties SET email_verified_at=$3, phone=$4, phone_verified_at=$5, roles=$6, status=$7, version=version+1
		WHERE id=$1 AND version=$2`, before.ID, before.Version, after.EmailVerifiedAt, nullable(after.Phone), after.PhoneVerifiedAt,
		roleStrings(after.Roles), string(after.Status))
	return saved(tag, err)
}

func saved(tag pgconn.CommandTag, err error) error {
	var pe *pgconn.PgError
	if errors.As(err, &pe) && pe.Code == "23505" {
		if pe.ConstraintName == "parties_verified_phone" {
			return app.ErrPhoneTaken
		}
		return app.ErrEmailTaken
	}
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return app.ErrConcurrentUpdate
	}
	return nil
}

func (s *Store) GetCredential(ctx context.Context, party id.ID) (domain.Credential, error) {
	var c domain.Credential
	err := s.pool.QueryRow(ctx, `SELECT party_id, hash, failed, locked_until, version FROM identity.credentials WHERE party_id=$1`, party).
		Scan(&c.Party, &c.Hash, &c.Failed, &c.LockedUntil, &c.Version)
	return c, notFound(err)
}

func (s *Store) SaveCredential(ctx context.Context, before, after domain.Credential) error {
	tag, err := s.pool.Exec(ctx, `UPDATE identity.credentials SET hash=$3, failed=$4, locked_until=$5, version=version+1 WHERE party_id=$1 AND version=$2`,
		before.Party, before.Version, after.Hash, after.Failed, after.LockedUntil)
	return saved(tag, err)
}

type execer interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

func putChallenge(ctx context.Context, q execer, ch domain.Challenge) error {
	_, err := q.Exec(ctx, `INSERT INTO identity.challenges (id, party_id, purpose, target, code_hash, expires_at, attempts) VALUES ($1,$2,$3,$4,$5,$6,$7)
		ON CONFLICT (party_id, purpose) DO UPDATE SET id=EXCLUDED.id, target=EXCLUDED.target, code_hash=EXCLUDED.code_hash,
		  expires_at=EXCLUDED.expires_at, attempts=EXCLUDED.attempts, consumed=false, version=identity.challenges.version+1`,
		ch.ID, ch.Party, string(ch.Purpose), ch.Target, ch.CodeHash, ch.ExpiresAt, ch.Attempts)
	return err
}

func (s *Store) ReplaceChallenge(ctx context.Context, before *domain.Challenge, ch domain.Challenge) error {
	if before == nil {
		tag, err := s.pool.Exec(ctx, `INSERT INTO identity.challenges (id, party_id, purpose, target, code_hash, expires_at, attempts) VALUES ($1,$2,$3,$4,$5,$6,$7)
		  ON CONFLICT (party_id, purpose) DO NOTHING`, ch.ID, ch.Party, string(ch.Purpose), ch.Target, ch.CodeHash, ch.ExpiresAt, ch.Attempts)
		return saved(tag, err)
	}
	tag, err := s.pool.Exec(ctx, `UPDATE identity.challenges SET id=$5, target=$6, code_hash=$7, expires_at=$8, attempts=$9, consumed=false, version=version+1
	  WHERE party_id=$1 AND purpose=$2 AND id=$3 AND version=$4`,
		ch.Party, string(ch.Purpose), before.ID, before.Version, ch.ID, ch.Target, ch.CodeHash, ch.ExpiresAt, ch.Attempts)
	return saved(tag, err)
}

func (s *Store) LiveChallenge(ctx context.Context, party id.ID, p domain.Purpose) (domain.Challenge, error) {
	var c domain.Challenge
	var purpose string
	err := s.pool.QueryRow(ctx, `SELECT id, party_id, purpose, target, code_hash, expires_at, attempts, consumed, version
		FROM identity.challenges WHERE party_id=$1 AND purpose=$2`, party, string(p)).
		Scan(&c.ID, &c.Party, &purpose, &c.Target, &c.CodeHash, &c.ExpiresAt, &c.Attempts, &c.Consumed, &c.Version)
	c.Purpose = domain.Purpose(purpose)
	return c, notFound(err)
}

func (s *Store) SaveChallenge(ctx context.Context, before, after domain.Challenge) error {
	tag, err := s.pool.Exec(ctx, `UPDATE identity.challenges SET attempts=$3, consumed=$4, version=version+1 WHERE id=$1 AND version=$2`,
		before.ID, before.Version, after.Attempts, after.Consumed)
	return saved(tag, err)
}

const sessCols = `id, party_id, access_hash, access_expires, refresh_hash, refresh_expires, device_label, created_at, revoked_at, version`

func scanSession(row pgx.Row) (domain.Session, error) {
	var s domain.Session
	err := row.Scan(&s.ID, &s.Party, &s.AccessHash, &s.AccessExpires, &s.RefreshHash, &s.RefreshExpires,
		&s.DeviceLabel, &s.CreatedAt, &s.RevokedAt, &s.Version)
	return s, notFound(err)
}

func (s *Store) InsertSession(ctx context.Context, x domain.Session) error {
	_, err := s.pool.Exec(ctx, `INSERT INTO identity.sessions (`+sessCols[:len(sessCols)-len(", version")]+`) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)`,
		x.ID, x.Party, x.AccessHash, x.AccessExpires, x.RefreshHash, x.RefreshExpires, x.DeviceLabel, x.CreatedAt, x.RevokedAt)
	return err
}

func (s *Store) SessionByAccess(ctx context.Context, hash []byte) (domain.Session, error) {
	return scanSession(s.pool.QueryRow(ctx, `SELECT `+sessCols+` FROM identity.sessions WHERE access_hash=$1`, hash))
}

// SessionByRefresh finds the session a refresh token belongs to: reused is true when the token is
// one the session has already spent (at any earlier rotation).
func (s *Store) SessionByRefresh(ctx context.Context, hash []byte) (domain.Session, bool, error) {
	x, err := scanSession(s.pool.QueryRow(ctx, `SELECT `+sessCols+` FROM identity.sessions WHERE refresh_hash=$1`, hash))
	if err == nil {
		return x, false, nil
	}
	if !errors.Is(err, app.ErrNotFound) {
		return domain.Session{}, false, err
	}
	x, err = scanSession(s.pool.QueryRow(ctx, `SELECT `+sessCols+` FROM identity.sessions WHERE id = (SELECT session_id FROM identity.spent_refresh WHERE hash=$1)`, hash))
	return x, err == nil, err
}

// SaveSession is version-checked. When the refresh token changes, the old one joins the spent set in
// the same transaction, so there is no window in which a replaced token is neither current nor spent.
func (s *Store) SaveSession(ctx context.Context, before, after domain.Session) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tag, err := tx.Exec(ctx, `UPDATE identity.sessions SET access_hash=$3, access_expires=$4, refresh_hash=$5,
		refresh_expires=$6, revoked_at=$7, version=version+1 WHERE id=$1 AND version=$2`,
		before.ID, before.Version, after.AccessHash, after.AccessExpires, after.RefreshHash, after.RefreshExpires, after.RevokedAt)
	if err := saved(tag, err); err != nil {
		return err
	}
	if string(before.RefreshHash) != string(after.RefreshHash) {
		if _, err := tx.Exec(ctx, `INSERT INTO identity.spent_refresh (hash, session_id) VALUES ($1,$2) ON CONFLICT DO NOTHING`, before.RefreshHash, before.ID); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func (s *Store) RevokeSessions(ctx context.Context, party id.ID, now time.Time) error {
	_, err := s.pool.Exec(ctx, `UPDATE identity.sessions SET revoked_at=$2, version=version+1 WHERE party_id=$1 AND revoked_at IS NULL`, party, now)
	return err
}

// RecordLoginFailure is one UPDATE, so concurrent wrong guesses are all counted: a read-modify-write
// would let parallel attempts overwrite each other and never reach the lock threshold.
func (s *Store) RecordLoginFailure(ctx context.Context, party id.ID, now time.Time) error {
	tag, err := s.pool.Exec(ctx, `UPDATE identity.credentials SET
		  failed       = CASE WHEN failed + 1 >= $2 THEN 0 ELSE failed + 1 END,
		  locked_until = CASE WHEN failed + 1 >= $2 THEN $3::timestamptz + make_interval(secs => $4) ELSE locked_until END,
		  version      = version + 1
		WHERE party_id = $1`, party, domain.MaxFailedAttempts, now, domain.LockoutFor.Seconds())
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return app.ErrNotFound
	}
	return nil
}

func (s *Store) RevokeSession(ctx context.Context, session id.ID, now time.Time) error {
	_, err := s.pool.Exec(ctx, `UPDATE identity.sessions SET revoked_at = COALESCE(revoked_at, $2), version = version + 1 WHERE id = $1`, session, now)
	return err
}

func (s *Store) SetPassword(ctx context.Context, party id.ID, hash string) error {
	tag, err := s.pool.Exec(ctx, `UPDATE identity.credentials SET hash=$2, failed=0, locked_until=NULL, version=version+1 WHERE party_id=$1`, party, hash)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return app.ErrNotFound
	}
	return nil
}

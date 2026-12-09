package postgres

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kwegofx/kwegofx/internal/payout/app"
	"github.com/kwegofx/kwegofx/internal/payout/domain"
	"github.com/kwegofx/kwegofx/internal/platform/id"
)

// Resolutions implements app.ResolutionRepository.
type Resolutions struct{ pool *pgxpool.Pool }

func NewResolutions(pool *pgxpool.Pool) *Resolutions { return &Resolutions{pool: pool} }

var _ app.ResolutionRepository = (*Resolutions)(nil)

const resCols = `id, payout_id, action, reason, evidence, requested_by, requested_at, status,
	decided_by, decided_at, applied_at, version`

func scanRes(row pgx.Row) (domain.Resolution, error) {
	var (
		r      domain.Resolution
		action string
		status string
	)
	err := row.Scan(&r.ID, &r.Payout, &action, &r.Reason, &r.Evidence, &r.RequestedBy, &r.RequestedAt, &status,
		&r.DecidedBy, &r.DecidedAt, &r.AppliedAt, &r.Version)
	r.Action, r.Status = domain.ResolutionAction(action), domain.ResolutionStatus(status)
	return r, err
}

func (s *Resolutions) Insert(ctx context.Context, r domain.Resolution) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO payout.resolutions (id, payout_id, action, reason, evidence, requested_by, requested_at, status, version)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,0)`,
		r.ID, r.Payout, string(r.Action), r.Reason, r.Evidence, r.RequestedBy, r.RequestedAt, string(r.Status))
	var pg *pgconn.PgError
	if errors.As(err, &pg) && pg.Code == "23505" && pg.ConstraintName == "one_live_resolution" {
		return app.ErrResolutionOpen
	}
	return err
}

func (s *Resolutions) Get(ctx context.Context, resolution id.ID) (domain.Resolution, error) {
	r, err := scanRes(s.pool.QueryRow(ctx, `SELECT `+resCols+` FROM payout.resolutions WHERE id = $1`, resolution))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Resolution{}, app.ErrResolutionNotFound
	}
	return r, err
}

func (s *Resolutions) Save(ctx context.Context, before, after domain.Resolution) error {
	tag, err := s.pool.Exec(ctx, `
		UPDATE payout.resolutions SET status = $3, decided_by = $4, decided_at = $5, applied_at = $6, version = version + 1
		WHERE id = $1 AND version = $2`,
		before.ID, before.Version, string(after.Status), after.DecidedBy, after.DecidedAt, after.AppliedAt)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return app.ErrConcurrentUpdate
	}
	return nil
}

func (s *Resolutions) ByStatus(ctx context.Context, status domain.ResolutionStatus, after id.ID, limit int) ([]domain.Resolution, error) {
	if limit <= 0 || limit > app.MaxPageSize {
		limit = app.MaxPageSize
	}
	rows, err := s.pool.Query(ctx, `SELECT `+resCols+` FROM payout.resolutions WHERE status = $1
		AND ($2::uuid IS NULL OR (requested_at, id) > (SELECT requested_at, id FROM payout.resolutions WHERE id = $2))
		ORDER BY requested_at, id LIMIT $3`, string(status), nilIfZero(after), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.Resolution
	for rows.Next() {
		r, err := scanRes(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func nilIfZero(v id.ID) any {
	if v == (id.ID{}) {
		return nil
	}
	return v
}

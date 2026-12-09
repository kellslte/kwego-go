// Package postgres persists control values and their history.
package postgres

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kwegofx/kwegofx/internal/controls/app"
	"github.com/kwegofx/kwegofx/internal/platform/id"
)

type Store struct{ pool *pgxpool.Pool }

func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

var _ app.Store = (*Store)(nil)

func (s *Store) Value(ctx context.Context, key string) (string, bool, error) {
	var v string
	err := s.pool.QueryRow(ctx, `SELECT value FROM controls.values WHERE key=$1`, key).Scan(&v)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	return v, err == nil, err
}

func (s *Store) Apply(ctx context.Context, c app.Change, def string) (bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// The row always exists after this, so the lock below always has something to hold.
	if _, err := tx.Exec(ctx, `INSERT INTO controls.values (key,value,updated_at) VALUES ($1,$2,$3) ON CONFLICT (key) DO NOTHING`, c.Key, def, c.At); err != nil {
		return false, err
	}
	var old string
	if err := tx.QueryRow(ctx, `SELECT value FROM controls.values WHERE key=$1 FOR UPDATE`, c.Key).Scan(&old); err != nil {
		return false, err
	}
	if c.RequestID != nil {
		var done bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM controls.history WHERE request_id=$1)`, *c.RequestID).Scan(&done); err != nil {
			return false, err
		}
		if done {
			return false, nil
		}
	}
	if c.Old != "" && c.Old != old {
		return false, app.ErrChanged
	}
	if _, err := tx.Exec(ctx, `UPDATE controls.values SET value=$2, version=version+1, updated_at=$3 WHERE key=$1`, c.Key, c.New, c.At); err != nil {
		return false, err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO controls.history (key,old_value,new_value,actor,approved_by,request_id,reason,at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8)`,
		c.Key, old, c.New, c.Actor, c.ApprovedBy, c.RequestID, c.Reason, c.At); err != nil {
		return false, err
	}
	return true, tx.Commit(ctx)
}

func (s *Store) History(ctx context.Context, key string, limit int) ([]app.Change, error) {
	rows, err := s.pool.Query(ctx, `SELECT key,old_value,new_value,actor,approved_by,request_id,reason,at FROM controls.history WHERE key=$1 ORDER BY seq DESC LIMIT $2`, key, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []app.Change
	for rows.Next() {
		var c app.Change
		if err := rows.Scan(&c.Key, &c.Old, &c.New, &c.Actor, &c.ApprovedBy, &c.RequestID, &c.Reason, &c.At); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *Store) Applied(ctx context.Context, requestID id.ID) (bool, error) {
	var done bool
	err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM controls.history WHERE request_id=$1)`, requestID).Scan(&done)
	return done, err
}

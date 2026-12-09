// Package postgres persists approval requests and their event log.
package postgres

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kwegofx/kwegofx/internal/approval/app"
	"github.com/kwegofx/kwegofx/internal/approval/domain"
	"github.com/kwegofx/kwegofx/internal/platform/id"
)

type Store struct{ pool *pgxpool.Pool }

func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

var _ app.Store = (*Store)(nil)

const cols = `id,kind,subject,payload,reason,requested_by,requested_at,expires_at,status,decided_by,decided_at,decision_note,applied_at,version`

func scan(row pgx.Row) (domain.Request, error) {
	var r domain.Request
	var st string
	var note *string
	err := row.Scan(&r.ID, &r.Kind, &r.Subject, &r.Payload, &r.Reason, &r.RequestedBy, &r.RequestedAt, &r.ExpiresAt, &st,
		&r.DecidedBy, &r.DecidedAt, &note, &r.AppliedAt, &r.Version)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Request{}, app.ErrNotFound
	}
	r.Status = domain.Status(st)
	if note != nil {
		r.Note = *note
	}
	return r, err
}

func addEvent(ctx context.Context, q interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}, rid id.ID, e app.Event) error {
	_, err := q.Exec(ctx, `INSERT INTO approval.events (request_id,at,actor,action,note) VALUES ($1,$2,$3,$4,$5)`, rid, e.At, e.Actor, e.Action, e.Note)
	return err
}

func (s *Store) Insert(ctx context.Context, r domain.Request, e app.Event) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `INSERT INTO approval.requests (id,kind,subject,payload,reason,requested_by,requested_at,expires_at,status)
	  VALUES ($1,$2,$3,$4,$5,$6,$7,$8,'pending')`, r.ID, r.Kind, r.Subject, r.Payload, r.Reason, r.RequestedBy, r.RequestedAt, r.ExpiresAt); err != nil {
		var pe *pgconn.PgError
		if errors.As(err, &pe) && pe.Code == "23505" {
			return app.ErrAlreadyOpen
		}
		return err
	}
	if err := addEvent(ctx, tx, r.ID, e); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *Store) Get(ctx context.Context, rid id.ID) (domain.Request, error) {
	return scan(s.pool.QueryRow(ctx, `SELECT `+cols+` FROM approval.requests WHERE id=$1`, rid))
}

func (s *Store) Save(ctx context.Context, before, after domain.Request, e app.Event) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tag, err := tx.Exec(ctx, `UPDATE approval.requests SET status=$3, decided_by=$4, decided_at=$5, decision_note=$6, applied_at=$7, version=version+1
	  WHERE id=$1 AND version=$2`, before.ID, before.Version, string(after.Status), after.DecidedBy, after.DecidedAt, nullIfEmpty(after.Note), after.AppliedAt)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return app.ErrConcurrentUpdate
	}
	if err := addEvent(ctx, tx, before.ID, e); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func nullIfEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func (s *Store) AddEvent(ctx context.Context, rid id.ID, e app.Event) error {
	return addEvent(ctx, s.pool, rid, e)
}

func (s *Store) Events(ctx context.Context, rid id.ID) ([]app.Event, error) {
	rows, err := s.pool.Query(ctx, `SELECT actor,action,note,at FROM approval.events WHERE request_id=$1 ORDER BY seq`, rid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []app.Event
	for rows.Next() {
		var e app.Event
		if err := rows.Scan(&e.Actor, &e.Action, &e.Note, &e.At); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func (s *Store) Open(ctx context.Context, limit int) ([]domain.Request, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+cols+` FROM approval.requests WHERE status IN ('pending','approved') ORDER BY requested_at LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.Request
	for rows.Next() {
		r, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) RecordApplyFailure(ctx context.Context, rid id.ID, e app.Event) (int, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var n int
	if err := tx.QueryRow(ctx, `UPDATE approval.requests SET apply_attempts = apply_attempts + 1 WHERE id=$1 RETURNING apply_attempts`, rid).Scan(&n); err != nil {
		return 0, err
	}
	if err := addEvent(ctx, tx, rid, e); err != nil {
		return 0, err
	}
	return n, tx.Commit(ctx)
}

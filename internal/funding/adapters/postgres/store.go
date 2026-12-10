// Package postgres persists receiving accounts and payins.
package postgres

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kwegofx/kwegofx/internal/funding/app"
	"github.com/kwegofx/kwegofx/internal/funding/domain"
	"github.com/kwegofx/kwegofx/internal/platform/id"
	"github.com/kwegofx/kwegofx/internal/platform/money"
)

type Store struct{ pool *pgxpool.Pool }

func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

var _ app.Store = (*Store)(nil)

const accountCols = `id,party_id,provider,status,COALESCE(iban_sealed,''),iban_hash,submitted_at,created_at,attempts,version,local_hash`

func scanAccount(r pgx.Row) (domain.Account, error) {
	var a domain.Account
	var status string
	err := r.Scan(&a.ID, &a.Party, &a.Provider, &status, &a.SealedIBAN, &a.IBANHash, &a.SubmittedAt, &a.CreatedAt, &a.Attempts, &a.Version, &a.LocalHash)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Account{}, domain.ErrNotFound
	}
	a.Status = domain.AccountStatus(status)
	return a, err
}

func (s *Store) accounts(ctx context.Context, q string, args ...any) ([]domain.Account, error) {
	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (domain.Account, error) { return scanAccount(r) })
}

func (s *Store) InsertAccount(ctx context.Context, a domain.Account, nextCheck time.Time) error {
	_, err := s.pool.Exec(ctx, `INSERT INTO funding.accounts (id,party_id,provider,status,submitted_at,next_check_at,created_at)
	  VALUES ($1,$2,$3,$4,$5,$6,$7)`, a.ID, a.Party, a.Provider, string(a.Status), a.SubmittedAt, nextCheck, a.CreatedAt)
	var pg *pgconn.PgError
	if errors.As(err, &pg) && pg.ConstraintName == "accounts_one_live" {
		return domain.ErrExists
	}
	return err
}

func (s *Store) LiveAccount(ctx context.Context, party id.ID, provider string) (domain.Account, error) {
	return scanAccount(s.pool.QueryRow(ctx, `SELECT `+accountCols+` FROM funding.accounts WHERE party_id=$1 AND provider=$2 AND status<>'failed'`, party, provider))
}

func (s *Store) Account(ctx context.Context, aid id.ID) (domain.Account, error) {
	return scanAccount(s.pool.QueryRow(ctx, `SELECT `+accountCols+` FROM funding.accounts WHERE id=$1`, aid))
}

func (s *Store) AccountByIBAN(ctx context.Context, provider string, hash []byte) (domain.Account, error) {
	return scanAccount(s.pool.QueryRow(ctx, `SELECT `+accountCols+` FROM funding.accounts WHERE provider=$1 AND (iban_hash=$2 OR local_hash=$2)`, provider, hash))
}

func (s *Store) Accounts(ctx context.Context, party id.ID) ([]domain.Account, error) {
	return s.accounts(ctx, `SELECT `+accountCols+` FROM funding.accounts WHERE party_id=$1 ORDER BY created_at`, party)
}

func (s *Store) UpdateAccount(ctx context.Context, before, after domain.Account, nextCheck *time.Time) error {
	tag, err := s.pool.Exec(ctx, `UPDATE funding.accounts SET status=$3, iban_sealed=NULLIF($4,''), iban_hash=$5, submitted_at=$6, next_check_at=$7, local_hash=$8, version=version+1
	  WHERE id=$1 AND version=$2`, before.ID, before.Version, string(after.Status), after.SealedIBAN, after.IBANHash, after.SubmittedAt, nextCheck, after.LocalHash)
	if err == nil && tag.RowsAffected() != 1 {
		return domain.ErrConcurrent
	}
	return err
}

func (s *Store) WakeAccount(ctx context.Context, aid id.ID, now time.Time) error {
	_, err := s.pool.Exec(ctx, `UPDATE funding.accounts SET next_check_at=$2, attempts=0 WHERE id=$1 AND status='pending'`, aid, now)
	return err
}

// The claim itself schedules the retry, so a crash or an error needs no further write.
const claimNext = `next_check_at = $1::timestamptz + LEAST(interval '30 seconds' * (2 ^ LEAST(attempts, 7)), interval '1 hour'), attempts = attempts + 1`

func (s *Store) DueAccounts(ctx context.Context, now time.Time, limit int) ([]domain.Account, error) {
	return s.accounts(ctx, `UPDATE funding.accounts SET `+claimNext+` WHERE id IN (
	  SELECT id FROM funding.accounts WHERE next_check_at <= $1 ORDER BY next_check_at LIMIT $2 FOR UPDATE SKIP LOCKED) RETURNING `+accountCols, now, limit)
}

const payinCols = `id,provider,order_reference,state,reason,party_id,account_id,amount,currency,created_at,attempts,version`

func scanPayin(r pgx.CollectableRow) (domain.Payin, error) {
	var p domain.Payin
	var state string
	var party, account *id.ID
	var amount *int64
	var currency *string
	if err := r.Scan(&p.ID, &p.Provider, &p.OrderReference, &state, &p.Reason, &party, &account, &amount, &currency, &p.CreatedAt, &p.Attempts, &p.Version); err != nil {
		return p, err
	}
	p.State = domain.PayinState(state)
	if party != nil && account != nil && amount != nil && currency != nil {
		cur, ok := domain.Currency(*currency)
		if !ok {
			return p, domain.ErrInvalid
		}
		p.Party, p.AccountID, p.Amount = *party, *account, money.New(*amount, cur)
	}
	return p, nil
}

func (s *Store) payins(ctx context.Context, q string, args ...any) ([]domain.Payin, error) {
	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, scanPayin)
}

func (s *Store) RecordPayin(ctx context.Context, p domain.Payin, now time.Time) error {
	// A repeat only wakes the row; the version moves so that a worker holding the older read
	// cannot put the row back to sleep over this wake-up.
	_, err := s.pool.Exec(ctx, `INSERT INTO funding.payins (id,provider,order_reference,state,next_check_at,created_at) VALUES ($1,$2,$3,'received',$4,$5)
	  ON CONFLICT (provider, order_reference) DO UPDATE SET next_check_at=EXCLUDED.next_check_at, attempts=0, version=funding.payins.version+1`,
		p.ID, p.Provider, p.OrderReference, now, p.CreatedAt)
	return err
}

func (s *Store) WakePayin(ctx context.Context, provider, orderReference string, now time.Time) error {
	_, err := s.pool.Exec(ctx, `UPDATE funding.payins SET next_check_at=$3, attempts=0, version=version+1 WHERE provider=$1 AND order_reference=$2`, provider, orderReference, now)
	return err
}

func (s *Store) RecordRefund(ctx context.Context, provider, orderReference, refundReference string, now time.Time) error {
	// Two statements, in this order, never one: a payin inserted meanwhile is either seen by the
	// wake-up or sees the committed refund. If the wake-up fails the provider resends the notice.
	if _, err := s.pool.Exec(ctx, `INSERT INTO funding.refunds (provider,refund_reference,order_reference,created_at) VALUES ($1,$2,$3,$4) ON CONFLICT DO NOTHING`,
		provider, refundReference, orderReference, now); err != nil {
		return err
	}
	return s.WakePayin(ctx, provider, orderReference, now)
}

func (s *Store) DuePayins(ctx context.Context, now time.Time, limit int) ([]domain.Payin, error) {
	due, err := s.payins(ctx, `UPDATE funding.payins SET `+claimNext+` WHERE id IN (
	  SELECT id FROM funding.payins WHERE next_check_at <= $1 ORDER BY next_check_at LIMIT $2 FOR UPDATE SKIP LOCKED) RETURNING `+payinCols, now, limit)
	if err != nil {
		return nil, err
	}
	// Read after the claim, never within it: the claim's snapshot can miss a refund whose
	// wake-up it nevertheless picks up. A later refund bumps the version.
	for i := range due {
		rows, err := s.pool.Query(ctx, `SELECT refund_reference FROM funding.refunds WHERE provider=$1 AND order_reference=$2 ORDER BY created_at`,
			due[i].Provider, due[i].OrderReference)
		if err != nil {
			return nil, err
		}
		if due[i].Refunds, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
			return nil, err
		}
	}
	return due, nil
}

func (s *Store) UpdatePayin(ctx context.Context, before, after domain.Payin, nextCheck *time.Time, now time.Time) error {
	var party, account *id.ID
	var amount *int64
	var currency *string
	var creditedAt *time.Time
	if after.State != domain.Received {
		m, c := after.Amount.Minor(), after.Amount.Currency().Code()
		party, account, amount, currency = &after.Party, &after.AccountID, &m, &c
	}
	if after.State == domain.Credited {
		creditedAt = &now
	}
	tag, err := s.pool.Exec(ctx, `UPDATE funding.payins SET state=$3, reason=$4, party_id=$5, account_id=$6, amount=$7, currency=$8,
	  next_check_at=$9, credited_at=COALESCE(credited_at,$10), version=version+1 WHERE id=$1 AND version=$2`,
		before.ID, before.Version, string(after.State), after.Reason, party, account, amount, currency, nextCheck, creditedAt)
	if err == nil && tag.RowsAffected() != 1 {
		return domain.ErrConcurrent
	}
	return err
}

func (s *Store) CreditedSince(ctx context.Context, since time.Time) ([]domain.Payin, error) {
	return s.payins(ctx, `SELECT `+payinCols+` FROM funding.payins WHERE state='credited' AND (credited_at >= $1 OR reason <> '') ORDER BY credited_at`, since)
}

func (s *Store) StuckPayins(ctx context.Context, before time.Time) (int, error) {
	var n int
	err := s.pool.QueryRow(ctx, `SELECT count(*) FROM funding.payins WHERE state<>'credited' AND reason<>'provider_refused' AND created_at < $1`, before).Scan(&n)
	return n, err
}

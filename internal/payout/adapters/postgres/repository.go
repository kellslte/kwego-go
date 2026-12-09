// Package postgres implements the payout Repository on PostgreSQL via pgx.
package postgres

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kwegofx/kwegofx/internal/payout/app"
	"github.com/kwegofx/kwegofx/internal/payout/domain"
	"github.com/kwegofx/kwegofx/internal/platform/id"
	"github.com/kwegofx/kwegofx/internal/platform/money"
)

type Repository struct{ pool *pgxpool.Pool }

func NewRepository(pool *pgxpool.Pool) *Repository { return &Repository{pool: pool} }

var _ app.Repository = (*Repository)(nil)

const cols = `p.id, p.party_id, p.quote_id, p.beneficiary_id, p.amount, p.fee, p.currency, c.exponent, p.provider,
	p.claim_key, p.state, p.provider_reference, p.failure_code, p.submission_started_at, p.ledger_done,
	p.return_route, p.version, p.created_at, p.updated_at`

const from = ` FROM payout.payouts p JOIN ref.currencies c ON c.code = p.currency`

func scan(row pgx.Row) (domain.Payout, error) {
	var (
		p       domain.Payout
		amount  int64
		fee     int64
		code    string
		exp     int16
		state   string
		route   string
		ref, fc *string
	)
	if err := row.Scan(&p.ID, &p.Party, &p.Quote, &p.Beneficiary, &amount, &fee, &code, &exp, &p.Provider,
		&p.ClaimKey, &state, &ref, &fc, &p.SubmissionStartedAt, &p.LedgerDone,
		&route, &p.Version, &p.CreatedAt, &p.UpdatedAt); err != nil {
		return domain.Payout{}, err
	}
	if exp < 0 || exp > 4 {
		return domain.Payout{}, fmt.Errorf("payout: bad exponent %d for %s", exp, code)
	}
	cur, err := money.NewCurrency(code, uint8(exp))
	if err != nil {
		return domain.Payout{}, err
	}
	p.Amount, p.Fee, p.State = money.New(amount, cur), money.New(fee, cur), domain.State(state)
	p.ReturnRoute = domain.ReturnRoute(route)
	if ref != nil {
		p.ProviderRef = *ref
	}
	if fc != nil {
		p.FailureCode = *fc
	}
	return p, nil
}

func one(row pgx.Row) (domain.Payout, error) {
	p, err := scan(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Payout{}, app.ErrNotFound
	}
	return p, err
}

func (r *Repository) Get(ctx context.Context, payout id.ID) (domain.Payout, error) {
	return one(r.pool.QueryRow(ctx, `SELECT `+cols+from+` WHERE p.id = $1`, payout))
}

func (r *Repository) GetByQuote(ctx context.Context, quote id.ID) (domain.Payout, error) {
	return one(r.pool.QueryRow(ctx, `SELECT `+cols+from+` WHERE p.quote_id = $1`, quote))
}

func (r *Repository) GetByClaimKey(ctx context.Context, key string) (domain.Payout, error) {
	return one(r.pool.QueryRow(ctx, `SELECT `+cols+from+` WHERE p.claim_key = $1`, key))
}

func (r *Repository) Insert(ctx context.Context, p domain.Payout) (domain.Payout, bool, error) {
	tag, err := r.pool.Exec(ctx, `
		INSERT INTO payout.payouts (id, party_id, quote_id, beneficiary_id, amount, fee, currency, provider, claim_key,
		                            state, ledger_done, version, created_at, updated_at)
		VALUES ($1,$2,$3,$4,$5,$13,$6,$7,$8,$9,$10,0,$11,$12)
		ON CONFLICT (quote_id) DO NOTHING`,
		p.ID, p.Party, p.Quote, p.Beneficiary, p.Amount.Minor(), p.Amount.Currency().Code(), p.Provider,
		p.ClaimKey, string(p.State), p.LedgerDone, p.CreatedAt, p.UpdatedAt, p.Fee.Minor())
	if err != nil {
		return domain.Payout{}, false, err
	}
	if tag.RowsAffected() == 1 {
		return p, true, nil
	}
	existing, err := r.GetByQuote(ctx, p.Quote)
	return existing, false, err
}

// Save is a conditional update on the version we read. Zero rows means someone
// else wrote first (or the row is gone): the caller reloads and decides again.
func (r *Repository) Save(ctx context.Context, before, after domain.Payout) error {
	tag, err := r.pool.Exec(ctx, `
		UPDATE payout.payouts SET state = $3, provider_reference = $4, failure_code = $5,
		       submission_started_at = $6, ledger_done = $7, updated_at = $8, return_route = $9, version = version + 1
		WHERE id = $1 AND version = $2`,
		before.ID, before.Version, string(after.State), nullable(after.ProviderRef), nullable(after.FailureCode),
		after.SubmissionStartedAt, after.LedgerDone, after.UpdatedAt, string(after.ReturnRoute))
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return app.ErrConcurrentUpdate
	}
	return nil
}

// MarkChecked is deliberately not versioned: it must never make a concurrent
// state change fail, and it carries no state.
func (r *Repository) MarkChecked(ctx context.Context, payout id.ID, at time.Time) error {
	_, err := r.pool.Exec(ctx, `UPDATE payout.payouts SET checked_at = $2 WHERE id = $1`, payout, at)
	return err
}

func nullable(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// Count is how many payouts match the filter (Limit and After are ignored). The alert
// gauges use it so a backlog larger than one sweep pass is still reported in full.
func (r *Repository) Count(ctx context.Context, f app.ListFilter) (int, error) {
	f.After = nil
	where, _, args := filterSQL(f)
	var n int
	err := r.pool.QueryRow(ctx, `SELECT count(*)`+from+` WHERE `+where, args()...).Scan(&n)
	return n, err
}

// filterSQL builds the WHERE clause for f. It returns the clause, a placeholder-adding function
// (so callers can append LIMIT) and a getter for the arguments gathered so far.
func filterSQL(f app.ListFilter) (string, func(any) string, func() []any) {
	where, args := []string{"TRUE"}, []any{}
	arg := func(v any) string { args = append(args, v); return "$" + strconv.Itoa(len(args)) }
	if len(f.States) > 0 {
		ss := make([]string, len(f.States))
		for i, s := range f.States {
			ss[i] = string(s)
		}
		where = append(where, "p.state = ANY("+arg(ss)+")")
	}
	if f.Parked {
		where = append(where, "p.return_route = 'suspense'")
	}
	if f.LedgerPending {
		where = append(where, "NOT p.ledger_done")
	}
	if !f.UpdatedBefore.IsZero() {
		where = append(where, "p.updated_at < "+arg(f.UpdatedBefore))
	}
	if !f.UpdatedAfter.IsZero() {
		where = append(where, "p.updated_at > "+arg(f.UpdatedAfter))
	}
	if !f.CheckedBefore.IsZero() {
		where = append(where, "(p.checked_at IS NULL OR p.checked_at < "+arg(f.CheckedBefore)+")")
	}
	if f.After != nil {
		where = append(where, "(p.updated_at, p.id) > ("+arg(f.After.UpdatedAt)+", "+arg(f.After.ID)+")")
	}
	return strings.Join(where, " AND "), arg, func() []any { return args }
}

func (r *Repository) List(ctx context.Context, f app.ListFilter) ([]domain.Payout, error) {
	where, arg, args := filterSQL(f)
	limit := f.Limit
	if limit <= 0 {
		limit = 100
	}
	if limit > app.MaxPageSize {
		limit = app.MaxPageSize
	}
	rows, err := r.pool.Query(ctx, `SELECT `+cols+from+` WHERE `+where+
		` ORDER BY p.updated_at, p.id LIMIT `+arg(limit), args()...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.Payout
	for rows.Next() {
		p, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

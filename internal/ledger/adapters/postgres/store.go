// Package postgres implements the ledger Store on PostgreSQL via pgx.
// ponytail: hand-written SQL, not sqlc yet; adopt sqlc when the query count
// makes hand-mapping error-prone (the spec's chosen tool).
package postgres

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sort"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kwegofx/kwegofx/internal/ledger/app"
	"github.com/kwegofx/kwegofx/internal/ledger/domain"
	"github.com/kwegofx/kwegofx/internal/platform/id"
	"github.com/kwegofx/kwegofx/internal/platform/money"
)

type Store struct{ pool *pgxpool.Pool }

func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

var _ app.Store = (*Store)(nil)

const maxTxAttempts = 3

// inTx runs fn in a read-committed transaction, retrying on serialization
// failure or deadlock. fn must be safe to re-run.
func (s *Store) inTx(ctx context.Context, fn func(pgx.Tx) error) error {
	var err error
	for attempt := 0; attempt < maxTxAttempts; attempt++ {
		err = pgx.BeginFunc(ctx, s.pool, fn)
		if !retryable(err) {
			return err
		}
	}
	return err
}

func pgCode(err error) string {
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		return pe.Code
	}
	return ""
}

func retryable(err error) bool { c := pgCode(err); return c == "40001" || c == "40P01" }

func (s *Store) OpenAccount(ctx context.Context, a domain.Account) error {
	return s.inTx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx,
			`INSERT INTO ledger.accounts (id, party_id, kind, currency, label) VALUES ($1,$2,$3,$4,$5)`,
			a.ID, a.Party, string(a.Kind), a.Currency.Code(), a.Label); err != nil {
			if pgCode(err) == "23505" {
				return app.ErrAccountExists
			}
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO ledger.balances (account_id, min_balance) VALUES ($1,$2)`, a.ID, a.MinBalance)
		return err
	})
}

func (s *Store) Post(ctx context.Context, j domain.Journal) (id.ID, bool, error) {
	var (
		jid      id.ID
		replayed bool
	)
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		jid, replayed = id.ID{}, false

		// 1. Idempotency: the unique index decides. A concurrent duplicate blocks
		//    here until the first commits, then falls through to the replay path.
		err := tx.QueryRow(ctx, `
			INSERT INTO ledger.journals (id, idempotency_key, request_hash, kind, reference_type, reference_id)
			VALUES ($1,$2,$3,$4,$5,$6)
			ON CONFLICT (idempotency_key) DO NOTHING RETURNING id`,
			j.ID(), j.Key(), j.Fingerprint(), j.Kind(), j.RefType(), j.RefID()).Scan(&jid)
		if errors.Is(err, pgx.ErrNoRows) {
			var hash []byte
			if err := tx.QueryRow(ctx,
				`SELECT id, request_hash FROM ledger.journals WHERE idempotency_key = $1`, j.Key()).Scan(&jid, &hash); err != nil {
				return err
			}
			if !bytes.Equal(hash, j.Fingerprint()) {
				return app.ErrKeyConflict
			}
			replayed = true
			return nil
		}
		if err != nil {
			return err
		}

		// 2. Lock every touched balance row in a fixed order: no deadlocks.
		deltas := map[id.ID]int64{}
		cur := map[id.ID]string{}
		for _, l := range j.Legs() {
			s, ok := money.AddInt64(deltas[l.Account], l.Amount.Minor())
			if !ok {
				return money.ErrOverflow
			}
			deltas[l.Account] = s
			code := l.Amount.Currency().Code()
			if prev, seen := cur[l.Account]; seen && prev != code {
				return app.ErrCurrencyMismatch // defence in depth: the domain already refuses this
			}
			cur[l.Account] = code
		}
		accounts := make([]id.ID, 0, len(deltas))
		for a := range deltas {
			accounts = append(accounts, a)
		}
		sort.Slice(accounts, func(i, k int) bool { return bytes.Compare(accounts[i][:], accounts[k][:]) < 0 })

		ids := make([][16]byte, len(accounts))
		for i, a := range accounts {
			ids[i] = a
		}
		rows, err := tx.Query(ctx, `
			SELECT a.id, a.currency, a.status
			FROM ledger.balances b JOIN ledger.accounts a ON a.id = b.account_id
			WHERE b.account_id = ANY($1) ORDER BY b.account_id FOR UPDATE OF b`, ids)
		if err != nil {
			return err
		}
		found := 0
		for rows.Next() {
			var aid id.ID
			var currency, status string
			if err := rows.Scan(&aid, &currency, &status); err != nil {
				rows.Close()
				return err
			}
			found++
			if currency != cur[aid] {
				rows.Close()
				return app.ErrCurrencyMismatch
			}
			if status != "active" {
				rows.Close()
				return app.NotActiveError{Account: aid}
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		if found != len(accounts) {
			return app.ErrAccountNotFound
		}

		// 3. Entries, then 4. balances. The CHECK rejects an overdraft atomically;
		//    the deferred trigger re-verifies the journal sums to zero at commit.
		batch := &pgx.Batch{}
		for _, l := range j.Legs() {
			batch.Queue(`INSERT INTO ledger.entries (journal_id, account_id, currency, amount) VALUES ($1,$2,$3,$4)`,
				jid, l.Account, l.Amount.Currency().Code(), l.Amount.Minor())
		}
		for _, a := range accounts {
			batch.Queue(`UPDATE ledger.balances SET balance = balance + $2, version = version + 1 WHERE account_id = $1`, a, deltas[a])
		}
		br := tx.SendBatch(ctx, batch)
		for i := 0; i < batch.Len(); i++ {
			if _, err := br.Exec(); err != nil {
				_ = br.Close()
				return err
			}
		}
		return br.Close()
	})
	if err != nil {
		return id.ID{}, false, mapPostError(err)
	}
	return jid, replayed, nil
}

// mapPostError turns database errors into ledger errors. Only the balance floor
// means "insufficient funds": other callers make irreversible decisions on that
// answer, so any other CHECK violation stays an internal error.
func mapPostError(err error) error {
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		switch {
		case pe.Code == "23514" && pe.ConstraintName == "balance_above_minimum":
			return app.ErrInsufficientFunds
		case pe.Code == "22003":
			return money.ErrOverflow
		}
	}
	return err
}

func (s *Store) FindAccount(ctx context.Context, party *id.ID, kind domain.AccountKind, currency, label string) (id.ID, error) {
	// Two plain predicates, so the unique index on (party_id, kind, currency, label) serves the lookup.
	q, args := `SELECT id FROM ledger.accounts WHERE party_id IS NULL AND kind = $1 AND currency = $2 AND label = $3`,
		[]any{string(kind), currency, label}
	if party != nil {
		q = `SELECT id FROM ledger.accounts WHERE party_id = $4 AND kind = $1 AND currency = $2 AND label = $3`
		args = append(args, *party)
	}
	var a id.ID
	err := s.pool.QueryRow(ctx, q, args...).Scan(&a)
	if errors.Is(err, pgx.ErrNoRows) {
		return id.ID{}, app.ErrAccountNotFound
	}
	return a, err
}

func (s *Store) JournalExists(ctx context.Context, key string) (bool, error) {
	var ok bool
	err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM ledger.journals WHERE idempotency_key = $1)`, key).Scan(&ok)
	return ok, err
}

func (s *Store) JournalLegs(ctx context.Context, key string) ([]domain.Leg, bool, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT e.account_id, e.amount, e.currency, c.exponent
		FROM ledger.journals j
		JOIN ledger.entries e ON e.journal_id = j.id
		JOIN ref.currencies c ON c.code = e.currency
		WHERE j.idempotency_key = $1 ORDER BY e.id`, key)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	var legs []domain.Leg
	for rows.Next() {
		var (
			acc    id.ID
			amount int64
			code   string
			exp    int16
		)
		if err := rows.Scan(&acc, &amount, &code, &exp); err != nil {
			return nil, false, err
		}
		if exp < 0 || exp > 4 {
			return nil, false, fmt.Errorf("ledger: bad exponent %d for %s", exp, code)
		}
		cur, err := money.NewCurrency(code, uint8(exp))
		if err != nil {
			return nil, false, err
		}
		legs = append(legs, domain.Leg{Account: acc, Amount: money.New(amount, cur)})
	}
	return legs, len(legs) > 0, rows.Err()
}

func (s *Store) Balance(ctx context.Context, account id.ID) (money.Money, error) {
	var (
		bal  int64
		code string
		exp  int16
	)
	err := s.pool.QueryRow(ctx, `
		SELECT b.balance, a.currency, c.exponent
		FROM ledger.balances b
		JOIN ledger.accounts a ON a.id = b.account_id
		JOIN ref.currencies c ON c.code = a.currency
		WHERE b.account_id = $1`, account).Scan(&bal, &code, &exp)
	if errors.Is(err, pgx.ErrNoRows) {
		return money.Money{}, app.ErrAccountNotFound
	}
	if err != nil {
		return money.Money{}, err
	}
	if exp < 0 || exp > 4 { // the table's CHECK guarantees this; fail closed if it ever does not
		return money.Money{}, fmt.Errorf("ledger: bad exponent %d for %s", exp, code)
	}
	c, err := money.NewCurrency(code, uint8(exp))
	if err != nil {
		return money.Money{}, fmt.Errorf("ledger: bad currency row %q: %w", code, err)
	}
	return money.New(bal, c), nil
}

// VerifyBalances recomputes every balance from its entries and returns the
// accounts that disagree. A non-empty result is an incident: page someone.
// The worker runs it as the ledger_verify job.
// ponytail: one scan of every entry; fine at today's volume. Make it incremental (per account
// since a checkpoint) once ledger.entries is large enough for the scan to matter.
func (s *Store) VerifyBalances(ctx context.Context) ([]id.ID, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT b.account_id FROM ledger.balances b
		LEFT JOIN ledger.entries e ON e.account_id = b.account_id
		GROUP BY b.account_id, b.balance
		HAVING b.balance <> COALESCE(sum(e.amount), 0)`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var bad []id.ID
	for rows.Next() {
		var a id.ID
		if err := rows.Scan(&a); err != nil {
			return nil, err
		}
		bad = append(bad, a)
	}
	return bad, rows.Err()
}

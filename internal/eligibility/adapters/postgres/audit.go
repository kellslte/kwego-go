// Package postgres records eligibility decisions.
package postgres

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kwegofx/kwegofx/internal/eligibility/app"
)

type Audit struct{ pool *pgxpool.Pool }

func NewAudit(pool *pgxpool.Pool) *Audit { return &Audit{pool: pool} }

var _ app.Audit = (*Audit)(nil)

// Record writes the decision unless the party's latest decision for this action already says the
// same thing (same outcome, currency and amount) within the hour: the worker re-checks reserved payouts every sweep, and a log with one
// identical row per sweep would drown the real changes. A change of outcome is always written.
func (a *Audit) Record(ctx context.Context, d app.Decision, at time.Time) error {
	_, err := a.pool.Exec(ctx, `INSERT INTO eligibility.decisions (party_id,action,allowed,reason,currency,minor,at)
	  SELECT $1,$2,$3,$4,$5,$6,$7
	  WHERE NOT EXISTS (
	    SELECT 1 FROM (SELECT reason, currency, minor, at FROM eligibility.decisions WHERE party_id=$1 AND action=$2 ORDER BY seq DESC LIMIT 1) last
	    WHERE last.reason = $4 AND last.currency IS NOT DISTINCT FROM $5 AND last.minor IS NOT DISTINCT FROM $6 AND last.at > $7::timestamptz - interval '1 hour')`,
		d.Party, d.Action, d.Allowed, d.Reason, d.Currency, d.Minor, at)
	return err
}

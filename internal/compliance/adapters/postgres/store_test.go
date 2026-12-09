package postgres_test

import (
	"context"
	"testing"
	"time"

	"github.com/kwegofx/kwegofx/internal/compliance/adapters/postgres"
	"github.com/kwegofx/kwegofx/internal/compliance/app"
	"github.com/kwegofx/kwegofx/internal/compliance/domain"
	"github.com/kwegofx/kwegofx/internal/platform/id"
	"github.com/kwegofx/kwegofx/internal/platform/pgtest"
)

func TestDatabaseProtectsCasesStandingAndAudit(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.New(t)
	st := postgres.NewStore(pool)
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	party := id.V7{}.New()
	c, _ := domain.NewCase(id.V7{}.New(), party, domain.Tier2, now)
	if err := st.InsertCase(ctx, c, "k1.n.c", app.Event{Party: party, Case: &c.ID, Action: "submitted", At: now}); err != nil {
		t.Fatal(err)
	}
	c2, _ := domain.NewCase(id.V7{}.New(), party, domain.Tier1, now)
	if err := st.InsertCase(ctx, c2, "k1.n.c", app.Event{Party: party, Case: &c2.ID, Action: "submitted", At: now}); err != domain.ErrCaseOpen {
		t.Fatalf("second open case: %v", err)
	}
	a, _ := c.Apply(domain.Verified, "", now)
	if err := st.SaveCase(ctx, c, a, app.Event{Party: party, Case: &c.ID, Action: "approved", At: now}, domain.Tier2); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveCase(ctx, c, a, app.Event{Party: party, Case: &c.ID, Action: "approved", At: now}, domain.Tier2); err != domain.ErrConcurrent {
		t.Fatalf("stale save: %v", err)
	}
	for name, sql := range map[string]string{
		"reopen decided case": `UPDATE compliance.cases SET status='submitted', decided_at=NULL`,
		"swap sealed data":    `UPDATE compliance.cases SET pii_sealed='x'`,
		"change party":        `UPDATE compliance.cases SET party_id=gen_random_uuid()`,
		"delete case":         `DELETE FROM compliance.cases`,
		"lower tier":          `UPDATE compliance.standing SET tier=0`,
		"edit event":          `UPDATE compliance.events SET action='rejected'`,
		"delete event":        `DELETE FROM compliance.events`,
		"unknown action":      `INSERT INTO compliance.events (party_id,action,at) VALUES (gen_random_uuid(),'shrug',now())`,
		"long detail":         `INSERT INTO compliance.events (party_id,action,detail,at) SELECT party_id,'pii_viewed',repeat('x',500),now() FROM compliance.events LIMIT 1`,
		"approved no time":    `INSERT INTO compliance.cases (id,party_id,target_tier,status,pii_sealed,submitted_at) VALUES (gen_random_uuid(),gen_random_uuid(),1,'approved','s',now())`,
	} {
		if _, err := pool.Exec(ctx, sql); err == nil {
			t.Errorf("%s: database allowed it", name)
		}
	}
}

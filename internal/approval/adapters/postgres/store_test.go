package postgres_test

import (
	"context"
	"testing"
	"time"

	"github.com/kwegofx/kwegofx/internal/approval/adapters/postgres"
	"github.com/kwegofx/kwegofx/internal/approval/app"
	"github.com/kwegofx/kwegofx/internal/approval/domain"
	"github.com/kwegofx/kwegofx/internal/platform/id"
	"github.com/kwegofx/kwegofx/internal/platform/pgtest"
)

func TestDatabaseEnforcesFourEyesAndAppendOnly(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.New(t)
	st := postgres.NewStore(pool)
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	by := id.V7{}.New()
	r, _ := domain.New(id.V7{}.New(), "x.set", "s", []byte(`{"v":1}`), "why", by, now, time.Hour)
	if err := st.Insert(ctx, r, app.Event{Actor: &by, Action: "requested", At: now}); err != nil {
		t.Fatal(err)
	}
	for name, sql := range map[string]string{
		"requester decides":        `UPDATE approval.requests SET status='approved', decided_by=requested_by, decided_at=now()`,
		"approved without decider": `UPDATE approval.requests SET status='approved'`,
		"applied without decision": `UPDATE approval.requests SET status='applied', applied_at=now()`,
		"payload rewritten":        `UPDATE approval.requests SET payload='{"v":2}'`,
		"delete request":           `DELETE FROM approval.requests`,
		"edit event":               `UPDATE approval.events SET action='approved'`,
		"delete event":             `DELETE FROM approval.events`,
		"unknown action":           `INSERT INTO approval.events (request_id,at,action) SELECT id, now(), 'shrug' FROM approval.requests`,
	} {
		if _, err := pool.Exec(ctx, sql); err == nil {
			t.Errorf("%s: database allowed it", name)
		}
	}
	// A finished request cannot be reopened even by a direct UPDATE.
	other := id.V7{}.New()
	d, _ := r.Decide(other, false, "no", now)
	if err := st.Save(ctx, r, d, app.Event{Actor: &other, Action: "rejected", At: now}); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE approval.requests SET status='pending', decided_by=NULL, decided_at=NULL`); err == nil {
		t.Error("a rejected request was reopened")
	}
	// A stale writer loses.
	if err := st.Save(ctx, r, d, app.Event{Action: "rejected", At: now}); err != app.ErrConcurrentUpdate {
		t.Errorf("stale save: %v", err)
	}
}

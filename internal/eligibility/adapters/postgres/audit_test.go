package postgres_test

import (
	"context"
	"testing"
	"time"

	"github.com/kwegofx/kwegofx/internal/eligibility/adapters/postgres"
	"github.com/kwegofx/kwegofx/internal/eligibility/app"
	"github.com/kwegofx/kwegofx/internal/platform/id"
	"github.com/kwegofx/kwegofx/internal/platform/pgtest"
)

func TestDecisionLogIsAppendOnlyAndCodeOnly(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.New(t)
	a := postgres.NewAudit(pool)
	p := id.V7{}.New()
	if err := a.Record(ctx, app.Decision{Party: p, Action: "payout", Allowed: true, Reason: "ok", Currency: "NGN", Minor: 5}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := a.Record(ctx, app.Decision{Party: p, Action: "payout", Allowed: true, Reason: "limit_exceeded"}, time.Now()); err == nil {
		t.Error("an allowed decision with a refusal reason was stored")
	}
	if err := a.Record(ctx, app.Decision{Party: p, Action: "payout", Reason: "Not a code!"}, time.Now()); err == nil {
		t.Error("free text accepted as a reason")
	}
	for name, sql := range map[string]string{"edit": `UPDATE eligibility.decisions SET allowed=false`, "delete": `DELETE FROM eligibility.decisions`, "truncate": `TRUNCATE eligibility.decisions`} {
		if _, err := pool.Exec(ctx, sql); err == nil {
			t.Errorf("%s allowed", name)
		}
	}
}

func TestRepeatedIdenticalDecisionsAreNotLoggedEverySweep(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.New(t)
	a := postgres.NewAudit(pool)
	p, t0 := id.V7{}.New(), time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	ok := app.Decision{Party: p, Action: "payout", Allowed: true, Reason: "ok", Currency: "NGN", Minor: 1}
	no := app.Decision{Party: p, Action: "payout", Reason: "capability_off", Currency: "NGN", Minor: 1}
	for _, c := range []struct {
		d  app.Decision
		at time.Duration
	}{{ok, 0}, {ok, time.Minute}, {ok, 2 * time.Minute}, {no, 3 * time.Minute}, {ok, 4 * time.Minute}, {ok, 2 * time.Hour}} {
		if err := a.Record(ctx, c.d, t0.Add(c.at)); err != nil {
			t.Fatal(err)
		}
	}
	// A different amount is a different decision, even with the same outcome.
	bigger := ok
	bigger.Minor = 99_999
	_ = a.Record(ctx, bigger, t0.Add(3*time.Hour+time.Minute))
	var n int
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM eligibility.decisions`).Scan(&n)
	if n != 5 { // ok, no (change), ok (change), ok again after an hour
		t.Fatalf("%d rows", n)
	}
}

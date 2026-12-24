package postgres_test

import (
	"context"
	"errors"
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

func TestHostedSessionIsWriteOnceHttpsOnlyAndFrozenOnceDecided(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.New(t)
	st := postgres.NewStore(pool)
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	party := id.V7{}.New()
	c, _ := domain.NewCase(id.V7{}.New(), party, domain.Tier1, now)
	if err := st.InsertCase(ctx, c, "k1.n.c", app.Event{Party: party, Case: &c.ID, Action: "submitted", At: now}); err != nil {
		t.Fatal(err)
	}
	c.ProviderSession, c.ActionURL = "sess-1", "https://verify.didit.me/s/abc"
	if err := st.SaveProgress(ctx, c); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveProgress(ctx, c); err != domain.ErrConcurrent {
		t.Fatalf("a stale progress save must lose: %v", err)
	}
	got, _, err := st.GetCase(ctx, c.ID)
	if err != nil || got.ProviderSession != "sess-1" || got.ActionURL != c.ActionURL || got.Version != c.Version+1 {
		t.Fatalf("%+v %v", got, err)
	}
	for name, sql := range map[string]string{
		"swap session":    `UPDATE compliance.cases SET provider_session='sess-2'`,
		"clear session":   `UPDATE compliance.cases SET provider_session=NULL`,
		"plain http link": `UPDATE compliance.cases SET action_url='http://verify.didit.me/x'`,
		"javascript link": `UPDATE compliance.cases SET action_url='javascript:alert(1)'`,
		"oversized link":  `UPDATE compliance.cases SET action_url='https://' || repeat('a',2100)`,
		"empty session":   `UPDATE compliance.cases SET provider_session=''`,
	} {
		if _, err := pool.Exec(ctx, sql); err == nil {
			t.Errorf("%s: database allowed it", name)
		}
	}
	a, _ := got.Apply(domain.Verified, "", now)
	if err := st.SaveCase(ctx, got, a, app.Event{Party: party, Case: &c.ID, Action: "approved", At: now}, domain.Tier1); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveProgress(ctx, a); err != domain.ErrConcurrent {
		t.Fatalf("a decided case takes no more progress: %v", err)
	}
}

func TestVerifiedIdentityIsStoredAndNeverUnset(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.New(t)
	st := postgres.NewStore(pool)
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	party := id.V7{}.New()
	c, _ := domain.NewCase(id.V7{}.New(), party, domain.Tier1, now)
	if err := st.InsertCase(ctx, c, "k1.n.c", app.Event{Party: party, Case: &c.ID, Action: "submitted", At: now}); err != nil {
		t.Fatal(err)
	}
	c.AssuredTier = domain.Tier1
	if err := st.SaveProgress(ctx, c); err != nil {
		t.Fatal(err)
	}
	got, _, _ := st.GetCase(ctx, c.ID)
	if got.AssuredTier != domain.Tier1 {
		t.Fatal("not stored")
	}
	if _, err := pool.Exec(ctx, `UPDATE compliance.cases SET assured_tier=0`); err == nil {
		t.Fatal("database allowed un-verifying an identity")
	}
}

func TestLatestCaseIsTheNewest(t *testing.T) {
	ctx := context.Background()
	st := postgres.NewStore(pgtest.New(t))
	party := id.V7{}.New()
	if _, err := st.LatestCase(ctx, party); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("no case: %v", err)
	}
	at := time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC)
	var last domain.Case
	for i := range 2 {
		c, err := domain.NewCase(id.V7{}.New(), party, domain.Tier1, at.Add(time.Duration(i)*time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		if err := st.InsertCase(ctx, c, "sealed", app.Event{Party: party, Case: &c.ID, Action: "submitted", At: c.SubmittedAt}); err != nil {
			t.Fatal(err)
		}
		if i == 0 { // decide it, so that a second may open
			done, err := c.Apply(domain.Failed, "doc_mismatch", c.SubmittedAt)
			if err != nil {
				t.Fatal(err)
			}
			if err := st.SaveCase(ctx, c, done, app.Event{Party: party, Case: &c.ID, Action: "rejected", At: c.SubmittedAt}, 0); err != nil {
				t.Fatal(err)
			}
		}
		last = c
	}
	if got, err := st.LatestCase(ctx, party); err != nil || got.ID != last.ID {
		t.Fatalf("%+v %v", got, err)
	}
}

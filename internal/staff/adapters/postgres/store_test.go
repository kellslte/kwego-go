package postgres_test

import (
	"context"
	"testing"
	"time"

	"github.com/kwegofx/kwegofx/internal/platform/id"
	"github.com/kwegofx/kwegofx/internal/platform/pgtest"
	"github.com/kwegofx/kwegofx/internal/staff/adapters/postgres"
	"github.com/kwegofx/kwegofx/internal/staff/app"
	"github.com/kwegofx/kwegofx/internal/staff/domain"
)

func TestAtomicFailureCounterReplayGuardAndTamperResistance(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.New(t)
	st := postgres.NewStore(pool)
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	m, _ := domain.NewStaff(id.V7{}.New(), "a@b.co", "A", []domain.Role{domain.RoleAuditor}, now)
	if err := st.InsertStaff(ctx, m, app.Credential{Hash: "$argon2id$x", TOTPSealed: "k1.n.c"}, "op"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < domain.MaxFailures; i++ {
		_ = st.RecordFailure(ctx, m.ID, now)
	}
	c, _ := st.GetCredential(ctx, m.ID)
	if c.Failed != domain.MaxFailures || c.LockedUntil == nil {
		t.Fatalf("%+v", c)
	}
	if ok, _ := st.AcceptStep(ctx, m.ID, 100, now.Add(time.Hour)); !ok {
		t.Fatal("first step")
	}
	if ok, _ := st.AcceptStep(ctx, m.ID, 100, now.Add(time.Hour)); ok {
		t.Fatal("same step accepted twice")
	}
	if ok, _ := st.AcceptStep(ctx, m.ID, 99, now.Add(time.Hour)); ok {
		t.Fatal("older step accepted")
	}
	sess := domain.NewSession(id.V7{}.New(), m.ID, make([]byte, 32), now)
	if err := st.InsertSession(ctx, sess); err != nil {
		t.Fatal(err)
	}
	_ = st.RevokeSession(ctx, sess.ID, now)
	for name, sql := range map[string]string{
		"roles change":     `UPDATE staff.members SET roles='{staff_admin}'`,
		"email change":     `UPDATE staff.members SET email='x@b.co'`,
		"delete member":    `DELETE FROM staff.members`,
		"unknown role":     `UPDATE staff.members SET roles='{root}'`,
		"step backwards":   `UPDATE staff.credentials SET totp_last_step=1`,
		"plaintext hash":   `UPDATE staff.credentials SET hash='plain'`,
		"revived session":  `UPDATE staff.sessions SET revoked_at=NULL`,
		"extended session": `UPDATE staff.sessions SET expires_at=expires_at+interval '1 hour'`,
		"delete session":   `DELETE FROM staff.sessions`,
		"truncate members": `TRUNCATE staff.members CASCADE`,
	} {
		if _, err := pool.Exec(ctx, sql); err == nil {
			t.Errorf("%s: database allowed it", name)
		}
	}
	if _, err := pool.Exec(ctx, `INSERT INTO staff.sessions (id,staff_id,access_hash,created_at,expires_at) VALUES ($1,$2,$3,$4,$5)`,
		id.V7{}.New(), m.ID, append(make([]byte, 31), 9), now, now.Add(13*time.Hour)); err == nil {
		t.Error("a 13 hour staff session was accepted")
	}
}

func TestLockExpiryRestartsTheCountAndALockedAccountAcceptsNoCode(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.New(t)
	st := postgres.NewStore(pool)
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	m, _ := domain.NewStaff(id.V7{}.New(), "a@b.co", "A", []domain.Role{domain.RoleAuditor}, now)
	if err := st.InsertStaff(ctx, m, app.Credential{Hash: "$argon2id$x", TOTPSealed: "k1.n.c"}, "op"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < domain.MaxFailures; i++ {
		_ = st.RecordFailure(ctx, m.ID, now)
	}
	if ok, _ := st.AcceptStep(ctx, m.ID, 5, now.Add(time.Minute)); ok {
		t.Fatal("a locked account accepted a code")
	}
	later := now.Add(domain.LockFor + time.Minute)
	_ = st.RecordFailure(ctx, m.ID, later)
	c, _ := st.GetCredential(ctx, m.ID)
	if c.Failed != 1 || c.LockedUntil != nil {
		t.Fatalf("one typo after an expired lock must not relock: %+v", c)
	}
	if ok, _ := st.AcceptStep(ctx, m.ID, 5, later); !ok {
		t.Fatal("an unlocked account must accept a fresh code")
	}
	var n int
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM staff.events WHERE action='enrolled' AND operator='op' AND detail='auditor'`).Scan(&n)
	if n != 1 {
		t.Fatal("enrolment must be recorded with the operator and roles")
	}
	if _, err := pool.Exec(ctx, `UPDATE staff.events SET operator='x'`); err == nil {
		t.Fatal("staff events must be append-only")
	}
}

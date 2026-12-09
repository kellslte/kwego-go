package postgres_test

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/kwegofx/kwegofx/internal/identity/adapters/postgres"
	"github.com/kwegofx/kwegofx/internal/identity/app"
	"github.com/kwegofx/kwegofx/internal/identity/domain"
	"github.com/kwegofx/kwegofx/internal/identity/storetest"
	"github.com/kwegofx/kwegofx/internal/platform/id"
	"github.com/kwegofx/kwegofx/internal/platform/pgtest"
)

func TestPostgresStorePassesStoreContract(t *testing.T) {
	storetest.Run(t, func(t *testing.T) app.Store { return postgres.NewStore(pgtest.New(t)) })
}

// The database refuses what the domain would never do, so a buggy writer cannot either.
func TestDatabaseRefusesTamperingWithIdentityRecords(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.New(t)
	store := postgres.NewStore(pool)
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	p, _ := domain.NewParty(id.V7{}.New(), "t@example.com", []domain.Role{domain.RoleCustomer}, now)
	ch := domain.NewChallenge(id.V7{}.New(), p.ID, domain.PurposeEmail, p.Email, bytes.Repeat([]byte{1}, 32), now)
	if err := store.InsertParty(ctx, p, domain.Credential{Party: p.ID, Hash: "$argon2id$v=19$m=8,t=1,p=1$c2FsdA$aGFzaA"}, ch); err != nil {
		t.Fatal(err)
	}
	sess := domain.NewSession(id.V7{}.New(), p.ID, bytes.Repeat([]byte{2}, 32), bytes.Repeat([]byte{3}, 32), "d", now)
	if err := store.InsertSession(ctx, sess); err != nil {
		t.Fatal(err)
	}
	_ = store.RevokeSession(ctx, sess.ID, now)
	live, _ := store.LiveChallenge(ctx, p.ID, domain.PurposeEmail)
	spent, _ := live.Attempt(true, now)
	_ = store.SaveChallenge(ctx, live, spent)

	for name, sql := range map[string]string{
		"roles change":            `UPDATE identity.parties SET roles = '{merchant}'`,
		"email change":            `UPDATE identity.parties SET email = 'x@example.com'`,
		"active without email":    `UPDATE identity.parties SET status = 'active'`,
		"delete party":            `DELETE FROM identity.parties`,
		"unknown role":            `UPDATE identity.parties SET roles = '{admin}'`,
		"revived session":         `UPDATE identity.sessions SET revoked_at = NULL`,
		"reopened challenge":      `UPDATE identity.challenges SET consumed = false`,
		"challenge attempts down": `UPDATE identity.challenges SET attempts = 0`,
		"non-argon hash":          `UPDATE identity.credentials SET hash = 'plaintext'`,
		"bad phone":               `UPDATE identity.parties SET phone = '0123'`,
	} {
		if _, err := pool.Exec(ctx, sql); err == nil {
			t.Errorf("%s: the database accepted it", name)
		}
	}
}

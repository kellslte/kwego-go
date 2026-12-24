// Package storetest is the contract every identity Store must pass: the in-memory fake
// used by use-case tests and the PostgreSQL store.
package storetest

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/kwegofx/kwegofx/internal/identity/app"
	"github.com/kwegofx/kwegofx/internal/identity/domain"
	"github.com/kwegofx/kwegofx/internal/platform/id"
)

var ctx = context.Background()
var base = time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)

func h(b byte) []byte { return bytes.Repeat([]byte{b}, 32) }

func newParty(t *testing.T, email string) (domain.Party, domain.Credential, domain.Challenge) {
	t.Helper()
	ids := id.V7{}
	p, err := domain.NewParty(ids.New(), email, []domain.Role{domain.RoleCustomer}, base)
	if err != nil {
		t.Fatal(err)
	}
	return p, domain.Credential{Party: p.ID, Hash: "$argon2id$v=19$m=8,t=1,p=1$c2FsdA$aGFzaA"},
		domain.NewChallenge(ids.New(), p.ID, domain.PurposeEmail, p.Email, h(1), base)
}

func Run(t *testing.T, newStore func(t *testing.T) app.Store) {
	t.Run("a party is stored with its credential and challenge, and emails are unique", func(t *testing.T) {
		s := newStore(t)
		p, c, ch := newParty(t, "a@example.com")
		if err := s.InsertParty(ctx, p, c, ch); err != nil {
			t.Fatal(err)
		}
		got, err := s.GetPartyByEmail(ctx, "a@example.com")
		if err != nil || got.ID != p.ID || got.Status != domain.Pending || len(got.Roles) != 1 {
			t.Fatalf("%+v %v", got, err)
		}
		if _, err := s.GetCredential(ctx, p.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := s.LiveChallenge(ctx, p.ID, domain.PurposeEmail); err != nil {
			t.Fatal(err)
		}
		p2, c2, ch2 := newParty(t, "a@example.com")
		if err := s.InsertParty(ctx, p2, c2, ch2); !errors.Is(err, app.ErrEmailTaken) {
			t.Fatalf("%v", err)
		}
		if _, err := s.GetParty(ctx, p2.ID); !errors.Is(err, app.ErrNotFound) {
			t.Fatalf("a refused registration must leave nothing behind: %v", err)
		}
		if _, err := s.GetPartyByEmail(ctx, "nobody@example.com"); !errors.Is(err, app.ErrNotFound) {
			t.Fatalf("%v", err)
		}
	})

	t.Run("saves are optimistic", func(t *testing.T) {
		s := newStore(t)
		p, c, ch := newParty(t, "b@example.com")
		_ = s.InsertParty(ctx, p, c, ch)
		got, _ := s.GetParty(ctx, p.ID)
		v, _ := got.VerifyEmail(base)
		if err := s.SaveParty(ctx, got, v); err != nil {
			t.Fatal(err)
		}
		if err := s.SaveParty(ctx, got, v); !errors.Is(err, app.ErrConcurrentUpdate) {
			t.Fatalf("a stale save must lose: %v", err)
		}
		after, _ := s.GetParty(ctx, p.ID)
		if after.Status != domain.Active || after.EmailVerifiedAt == nil || after.Version != got.Version+1 {
			t.Fatalf("%+v", after)
		}
		cred, _ := s.GetCredential(ctx, p.ID)
		if err := s.SaveCredential(ctx, cred, cred.RecordFailure(base)); err != nil {
			t.Fatal(err)
		}
		if err := s.SaveCredential(ctx, cred, cred.RecordFailure(base)); !errors.Is(err, app.ErrConcurrentUpdate) {
			t.Fatalf("%v", err)
		}
	})

	t.Run("failed logins are counted atomically and lock at the threshold", func(t *testing.T) {
		s := newStore(t)
		p, c, ch := newParty(t, "e@example.com")
		_ = s.InsertParty(ctx, p, c, ch)
		var wg sync.WaitGroup
		for i := 0; i < 20; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if err := s.RecordLoginFailure(ctx, p.ID, base); err != nil {
					t.Error(err)
				}
			}()
		}
		wg.Wait()
		cred, _ := s.GetCredential(ctx, p.ID)
		if cred.Failed != 0 || !cred.Locked(base) || cred.Locked(base.Add(domain.LockoutFor)) {
			t.Fatalf("20 parallel failures are 4 lockouts and none may be lost: %+v", cred)
		}
		if err := s.RecordLoginFailure(ctx, id.V7{}.New(), base); !errors.Is(err, app.ErrNotFound) {
			t.Fatalf("%v", err)
		}
	})

	t.Run("setting a password is unconditional and clears the lock", func(t *testing.T) {
		s := newStore(t)
		p, c, ch := newParty(t, "i@example.com")
		_ = s.InsertParty(ctx, p, c, ch)
		for i := 0; i < domain.MaxFailedAttempts; i++ {
			_ = s.RecordLoginFailure(ctx, p.ID, base)
		}
		if err := s.SetPassword(ctx, p.ID, "$argon2id$v=19$m=8,t=1,p=1$bmV3$aGFzaA"); err != nil {
			t.Fatal(err)
		}
		got, _ := s.GetCredential(ctx, p.ID)
		if got.Hash != "$argon2id$v=19$m=8,t=1,p=1$bmV3$aGFzaA" || got.Failed != 0 || got.Locked(base) {
			t.Fatalf("%+v", got)
		}
		if err := s.SetPassword(ctx, id.V7{}.New(), "$argon2id$x"); !errors.Is(err, app.ErrNotFound) {
			t.Fatalf("%v", err)
		}
	})

	t.Run("a verified phone belongs to one party", func(t *testing.T) {
		s := newStore(t)
		verified := func(email string) (domain.Party, error) {
			p, c, ch := newParty(t, email)
			_ = s.InsertParty(ctx, p, c, ch)
			got, _ := s.GetParty(ctx, p.ID)
			v, _ := got.VerifyEmail(base)
			if err := s.SaveParty(ctx, got, v); err != nil {
				t.Fatal(err)
			}
			cur, _ := s.GetParty(ctx, p.ID)
			ph, _ := cur.SetPhone("+447700900123")
			ph, _ = ph.VerifyPhone(base)
			return cur, s.SaveParty(ctx, cur, ph)
		}
		if _, err := verified("f@example.com"); err != nil {
			t.Fatal(err)
		}
		if _, err := verified("g@example.com"); !errors.Is(err, app.ErrPhoneTaken) {
			t.Fatalf("%v", err)
		}
	})

	t.Run("revoking a session is unconditional and idempotent", func(t *testing.T) {
		s := newStore(t)
		p, c, ch := newParty(t, "h@example.com")
		_ = s.InsertParty(ctx, p, c, ch)
		sess := domain.NewSession(id.V7{}.New(), p.ID, h(20), h(21), "x", base)
		_ = s.InsertSession(ctx, sess)
		if err := s.RevokeSession(ctx, sess.ID, base); err != nil {
			t.Fatal(err)
		}
		if err := s.RevokeSession(ctx, sess.ID, base.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		got, _ := s.SessionByAccess(ctx, h(20))
		if got.RevokedAt == nil || !got.RevokedAt.Equal(base) {
			t.Fatalf("the first revoke time stands: %+v", got.RevokedAt)
		}
		next, _ := sess.Rotate(h(22), h(23), base)
		if err := s.SaveSession(ctx, sess, next); !errors.Is(err, app.ErrConcurrentUpdate) {
			t.Fatalf("a rotation from before the revoke must lose: %v", err)
		}
	})

	t.Run("one live challenge per purpose; a new one replaces the old", func(t *testing.T) {
		s := newStore(t)
		p, c, ch := newParty(t, "c@example.com")
		_ = s.InsertParty(ctx, p, c, ch)
		first, _ := s.LiveChallenge(ctx, p.ID, domain.PurposeEmail)
		spent, _ := first.Attempt(false, base)
		if err := s.SaveChallenge(ctx, first, spent); err != nil {
			t.Fatal(err)
		}
		fresh := domain.NewChallenge(id.V7{}.New(), p.ID, domain.PurposeEmail, p.Email, h(2), base)
		if err := s.ReplaceChallenge(ctx, &first, fresh); !errors.Is(err, app.ErrConcurrentUpdate) {
			t.Fatalf("a replacement over a stale read must lose: %v", err)
		}
		if err := s.ReplaceChallenge(ctx, nil, fresh); !errors.Is(err, app.ErrConcurrentUpdate) {
			t.Fatalf("one already exists: %v", err)
		}
		now, _ := s.LiveChallenge(ctx, p.ID, domain.PurposeEmail)
		if err := s.ReplaceChallenge(ctx, &now, fresh); err != nil {
			t.Fatal(err)
		}
		got, _ := s.LiveChallenge(ctx, p.ID, domain.PurposeEmail)
		if !bytes.Equal(got.CodeHash, h(2)) || got.Attempts != 0 || got.Consumed {
			t.Fatalf("the new code starts clean: %+v", got)
		}
		// A spent code is never put back.
		used, _ := got.Attempt(true, base)
		if err := s.SaveChallenge(ctx, got, used); err != nil {
			t.Fatal(err)
		}
		used, _ = s.LiveChallenge(ctx, p.ID, domain.PurposeEmail)
		if err := s.ReplaceChallenge(ctx, &used, used); err == nil {
			t.Fatal("a spent code was put back")
		}
		if _, err := s.LiveChallenge(ctx, p.ID, domain.PurposePhone); !errors.Is(err, app.ErrNotFound) {
			t.Fatalf("%v", err)
		}
	})

	t.Run("sessions: lookup by access, rotation, reuse detection and revoke all", func(t *testing.T) {
		s := newStore(t)
		p, c, ch := newParty(t, "d@example.com")
		_ = s.InsertParty(ctx, p, c, ch)
		sess := domain.NewSession(id.V7{}.New(), p.ID, h(10), h(11), "phone", base)
		if err := s.InsertSession(ctx, sess); err != nil {
			t.Fatal(err)
		}
		got, err := s.SessionByAccess(ctx, h(10))
		if err != nil || got.ID != sess.ID {
			t.Fatalf("%v", err)
		}
		if _, err := s.SessionByAccess(ctx, h(99)); !errors.Is(err, app.ErrNotFound) {
			t.Fatalf("%v", err)
		}
		cur, reused, err := s.SessionByRefresh(ctx, h(11))
		if err != nil || reused {
			t.Fatalf("%v %v", err, reused)
		}
		next, _ := cur.Rotate(h(12), h(13), base.Add(time.Minute))
		if err := s.SaveSession(ctx, cur, next); err != nil {
			t.Fatal(err)
		}
		if _, reused, err := s.SessionByRefresh(ctx, h(13)); err != nil || reused {
			t.Fatalf("the current token is not reuse: %v %v", err, reused)
		}
		if _, reused, err := s.SessionByRefresh(ctx, h(11)); err != nil || !reused {
			t.Fatalf("the replaced token is reuse: %v %v", err, reused)
		}
		// A second rotation: the first token is still recognised as spent (a whole family, not one generation).
		cur2, _, _ := s.SessionByRefresh(ctx, h(13))
		next2, _ := cur2.Rotate(h(14), h(15), base.Add(2*time.Minute))
		if err := s.SaveSession(ctx, cur2, next2); err != nil {
			t.Fatal(err)
		}
		for _, old := range [][]byte{h(11), h(13)} {
			if _, reused, err := s.SessionByRefresh(ctx, old); err != nil || !reused {
				t.Fatalf("every spent token is reuse: %v %v", err, reused)
			}
		}
		if _, reused, err := s.SessionByRefresh(ctx, h(15)); err != nil || reused {
			t.Fatalf("%v %v", err, reused)
		}
		if _, err := s.SessionByAccess(ctx, h(10)); !errors.Is(err, app.ErrNotFound) {
			t.Fatalf("the replaced access token must not resolve: %v", err)
		}
		if err := s.RevokeSessions(ctx, p.ID, base.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		live, _ := s.SessionByAccess(ctx, h(14))
		if !live.Revoked() {
			t.Fatal("RevokeSessions must revoke every live session")
		}
	})
}

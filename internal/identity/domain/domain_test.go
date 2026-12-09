package domain_test

import (
	"errors"
	"testing"
	"time"

	"github.com/kwegofx/kwegofx/internal/identity/domain"
	"github.com/kwegofx/kwegofx/internal/platform/id"
)

var now = time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)

func newP(t *testing.T) domain.Party {
	p, err := domain.NewParty(id.V7{}.New(), "Ada@Example.com", []domain.Role{domain.RoleCustomer, domain.RoleCustomer}, now)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestPartyLifecycle(t *testing.T) {
	p := newP(t)
	if p.Email != "ada@example.com" || len(p.Roles) != 1 || p.Status != domain.Pending || p.CanSignIn() {
		t.Fatalf("%+v", p)
	}
	p, _ = p.VerifyEmail(now)
	if p.Status != domain.Active || !p.CanSignIn() {
		t.Fatalf("%+v", p)
	}
	s, _ := p.Suspend()
	v, _ := s.VerifyEmail(now.Add(time.Hour))
	if v.Status != domain.Suspended {
		t.Fatal("verification must not lift a suspension")
	}
	if v.EmailVerifiedAt == nil || !v.EmailVerifiedAt.Equal(now) {
		t.Fatal("email verification is write-once")
	}
	r, _ := s.Reinstate()
	if r.Status != domain.Active {
		t.Fatal(r.Status)
	}
	c, _ := r.Close()
	if _, err := c.Reinstate(); !errors.Is(err, domain.ErrInvalidState) {
		t.Fatalf("%v", err)
	}
	if _, err := c.Suspend(); !errors.Is(err, domain.ErrInvalidState) {
		t.Fatalf("%v", err)
	}
	if _, err := c.Close(); !errors.Is(err, domain.ErrInvalidState) {
		t.Fatalf("%v", err)
	}
	if _, err := c.VerifyEmail(now); !errors.Is(err, domain.ErrInvalidState) {
		t.Fatalf("%v", err)
	}
	pending := newP(t)
	sp, _ := pending.Suspend()
	if ri, _ := sp.Reinstate(); ri.Status != domain.Pending {
		t.Fatal("an account that never verified its email goes back to pending, not active")
	}
}

func TestPhoneRules(t *testing.T) {
	p, _ := newP(t).VerifyEmail(now)
	if _, err := p.VerifyPhone(now); !errors.Is(err, domain.ErrInvalidState) {
		t.Fatal("no phone to verify")
	}
	p, err := p.SetPhone("+44 7700-900123")
	if err != nil || p.Phone != "+447700900123" {
		t.Fatalf("%v %q", err, p.Phone)
	}
	p, _ = p.VerifyPhone(now)
	same, _ := p.SetPhone("+447700900123")
	if !same.PhoneVerified() {
		t.Fatal("setting the same number keeps its verification")
	}
	changed, _ := p.SetPhone("+447700900124")
	if changed.PhoneVerified() {
		t.Fatal("a different number starts unverified")
	}
	for _, bad := range []string{"", "07700900123", "+0123456789", "+44", "+4477009001234567890"} {
		if _, err := domain.NormalizePhone(bad); !errors.Is(err, domain.ErrInvalidPhone) {
			t.Errorf("%q", bad)
		}
	}
}

func TestEmailRules(t *testing.T) {
	for _, bad := range []string{"", "x", "a@", "Ada <a@example.com>", "a@example.com, b@example.com"} {
		if _, err := domain.NormalizeEmail(bad); !errors.Is(err, domain.ErrInvalidEmail) {
			t.Errorf("%q", bad)
		}
	}
}

func TestCredentialLockout(t *testing.T) {
	c := domain.Credential{}
	for i := 0; i < domain.MaxFailedAttempts-1; i++ {
		c = c.RecordFailure(now)
		if c.Locked(now) {
			t.Fatalf("locked after %d", i+1)
		}
	}
	c = c.RecordFailure(now)
	if !c.Locked(now) || c.Locked(now.Add(domain.LockoutFor)) {
		t.Fatal("locks for exactly LockoutFor")
	}
	if c.RecordSuccess().Locked(now) {
		t.Fatal("success clears the lock")
	}
}

func TestChallengeAttempts(t *testing.T) {
	ch := domain.NewChallenge(id.V7{}.New(), id.V7{}.New(), domain.PurposeEmail, "a@example.com", nil, now)
	ch, err := ch.Attempt(false, now)
	if !errors.Is(err, domain.ErrWrongCode) || ch.Attempts != 1 {
		t.Fatalf("%v", err)
	}
	if _, err := ch.Attempt(true, now.Add(domain.ChallengeTTL)); !errors.Is(err, domain.ErrChallengeExpired) {
		t.Fatalf("%v", err)
	}
	ok, err := ch.Attempt(true, now)
	if err != nil || !ok.Consumed {
		t.Fatalf("%v", err)
	}
	if _, err := ok.Attempt(true, now); !errors.Is(err, domain.ErrChallengeSpent) {
		t.Fatalf("%v", err)
	}
}

func TestSessionRotation(t *testing.T) {
	s := domain.NewSession(id.V7{}.New(), id.V7{}.New(), []byte("a1"), []byte("r1"), "d", now)
	n, err := s.Rotate([]byte("a2"), []byte("r2"), now.Add(time.Hour))
	if err != nil || string(n.RefreshHash) != "r2" || n.RefreshExpires != now.Add(time.Hour+domain.RefreshTTL) {
		t.Fatalf("%v", err)
	}
	if _, err := s.Rotate([]byte("a"), []byte("r"), now.Add(domain.RefreshTTL)); !errors.Is(err, domain.ErrSessionInvalid) {
		t.Fatal("expired sessions cannot rotate")
	}
	if _, err := s.Revoke(now).Rotate([]byte("a"), []byte("r"), now); !errors.Is(err, domain.ErrSessionInvalid) {
		t.Fatal("revoked sessions cannot rotate")
	}
	if s.Revoke(now).AccessValid(now) {
		t.Fatal("revoked access is invalid")
	}
}

// Rotation slides the refresh expiry, but a session has an absolute age.
func TestSessionNeverOutlivesItsMaximumAge(t *testing.T) {
	s := domain.NewSession(id.V7{}.New(), id.V7{}.New(), []byte("a"), []byte("r"), "d", now)
	at := now
	var err error
	for i := 0; i < 3; i++ { // days 25, 50, 75: each rotation would extend to +30 days
		at = at.Add(25 * 24 * time.Hour)
		if s, err = s.Rotate([]byte("a"), []byte("r"), at); err != nil {
			t.Fatalf("rotation %d: %v", i, err)
		}
		if s.RefreshExpires.After(now.Add(domain.MaxSessionLifetime)) {
			t.Fatalf("rotation %d extended the session past its maximum age: %v", i, s.RefreshExpires)
		}
	}
	at = at.Add(25 * 24 * time.Hour) // day 100, past the 90-day maximum
	if _, err := s.Rotate([]byte("a"), []byte("r"), at); !errors.Is(err, domain.ErrSessionInvalid) {
		t.Fatalf("past the maximum age the session is over: %v", err)
	}
}

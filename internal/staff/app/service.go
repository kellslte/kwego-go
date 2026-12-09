package app

import (
	"context"
	"crypto/sha256"
	"errors"
	"strings"
	"time"

	"github.com/kwegofx/kwegofx/internal/platform/clock"
	"github.com/kwegofx/kwegofx/internal/platform/id"
	"github.com/kwegofx/kwegofx/internal/staff/domain"
)

type Deps struct {
	Store   Store
	Hasher  PasswordHasher
	Limiter Limiter
	Sealer  Sealer
	Secrets Secrets
	Clock   clock.Clock
	IDs     id.Generator
}

type Service struct {
	d    Deps
	burn string // a hash to verify against when the email is unknown, so timing does not tell
}

func New(ctx context.Context, d Deps) (*Service, error) {
	b, err := d.Hasher.Hash(ctx, d.Secrets.Token())
	if err != nil {
		return nil, err
	}
	return &Service{d: d, burn: b}, nil
}

func hashToken(t string) []byte { h := sha256.Sum256([]byte(t)); return h[:] }

func aad(sid id.ID) string { return "staff.totp:" + sid.String() }

// Enrolment is what the new member needs once: the secret to put in an authenticator app.
type Enrolment struct {
	Staff     domain.Staff
	TOTPSetup string // otpauth:// URI; shown once, never stored in the clear
}

// Enrol creates a staff member. It is the operator path (cmd/staffadmin, with database access);
// an HTTP surface must require domain.PermStaffManage and, for role grants, a four-eyes approval.
func (s *Service) Enrol(ctx context.Context, operator, email, name string, roles []domain.Role, password string) (Enrolment, error) {
	if strings.TrimSpace(operator) == "" || len(operator) > 100 {
		return Enrolment{}, ErrInvalidOperator
	}
	if len([]rune(password)) < 12 || len(password) > 1024 {
		return Enrolment{}, ErrWeakPassword
	}
	m, err := domain.NewStaff(s.d.IDs.New(), email, name, roles, s.d.Clock.Now())
	if err != nil {
		return Enrolment{}, err
	}
	hash, err := s.d.Hasher.Hash(ctx, password)
	if err != nil {
		return Enrolment{}, err
	}
	secret := s.d.Secrets.TOTPSecret()
	sealed, err := s.d.Sealer.Seal(secret, aad(m.ID))
	if err != nil {
		return Enrolment{}, err
	}
	if err := s.d.Store.InsertStaff(ctx, m, Credential{Hash: hash, TOTPSealed: sealed}, operator); err != nil {
		return Enrolment{}, err
	}
	return Enrolment{Staff: m, TOTPSetup: domain.ProvisioningURI("KwegoFx", m.Email, secret)}, nil
}

// Session is what a good sign-in returns; the raw token exists only here.
type Session struct {
	Token   string
	Expires time.Time
	Staff   id.ID
}

// Login needs the password AND a current authenticator code, and answers every failure the same.
// A wrong password or wrong code counts toward the lockout; a replayed code is refused.
func (s *Service) Login(ctx context.Context, source, email, password, code string) (Session, error) {
	now := s.d.Clock.Now()
	email = strings.ToLower(strings.TrimSpace(email))
	if len(email) > 254 || len(password) > 1024 || len(code) > 16 || len(source) > 100 {
		return Session{}, ErrInvalidCredentials // bounded before it can become a limiter key or reach the hasher
	}
	if !s.d.Limiter.Allow(ctx, "staff.login.src:"+source, 30, 10*time.Minute) ||
		!s.d.Limiter.Allow(ctx, "staff.login.tgt:"+email, 20, 10*time.Minute) {
		return Session{}, ErrRateLimited
	}
	fail := func() (Session, error) { return Session{}, ErrInvalidCredentials }
	m, err := s.d.Store.GetStaffByEmail(ctx, email)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			_, _, _ = s.d.Hasher.Verify(ctx, password, s.burn)
			return fail()
		}
		return Session{}, err
	}
	c, err := s.d.Store.GetCredential(ctx, m.ID)
	if err != nil {
		return Session{}, err
	}
	locked := c.LockedUntil != nil && now.Before(*c.LockedUntil)
	ok, _, err := s.d.Hasher.Verify(ctx, password, c.Hash)
	if err != nil {
		return Session{}, err
	}
	if locked || m.Status != domain.Active {
		return fail()
	}
	// Re-read: a guess that finished hashing after the account locked must not succeed.
	if c2, err := s.d.Store.GetCredential(ctx, m.ID); err != nil {
		return Session{}, err
	} else if c2.LockedUntil != nil && now.Before(*c2.LockedUntil) {
		return fail()
	}
	secret, err := s.d.Sealer.Open(c.TOTPSealed, aad(m.ID))
	if err != nil {
		return Session{}, err
	}
	step, codeOK := domain.VerifyTOTP(secret, code, now)
	if !ok || !codeOK {
		if err := s.d.Store.RecordFailure(ctx, m.ID, now); err != nil {
			return Session{}, err
		}
		return fail()
	}
	fresh, err := s.d.Store.AcceptStep(ctx, m.ID, step, now)
	if err != nil {
		return Session{}, err
	}
	if !fresh { // replayed code
		return fail()
	}
	tok := s.d.Secrets.Token()
	sess := domain.NewSession(s.d.IDs.New(), m.ID, hashToken(tok), now)
	if err := s.d.Store.InsertSession(ctx, sess); err != nil {
		return Session{}, err
	}
	return Session{Token: tok, Expires: sess.ExpiresAt, Staff: m.ID}, nil
}

// Authenticate resolves a token to a principal, reading the member fresh so a disabled member or
// changed roles take effect on the next request.
func (s *Service) Authenticate(ctx context.Context, token string) (Principal, error) {
	now := s.d.Clock.Now()
	sess, err := s.d.Store.SessionByAccess(ctx, hashToken(token))
	if err != nil || !sess.Live(now) {
		if err != nil && !errors.Is(err, ErrNotFound) {
			return Principal{}, err
		}
		return Principal{}, ErrSessionInvalid
	}
	m, err := s.d.Store.GetStaff(ctx, sess.Staff)
	if err != nil {
		return Principal{}, err
	}
	if m.Status != domain.Active {
		return Principal{}, ErrSessionInvalid
	}
	return Principal{Staff: m.ID, Session: sess.ID, Roles: m.Roles}, nil
}

// Authorize re-reads the member, so a stale Principal cannot outlive a disable.
func (s *Service) Authorize(ctx context.Context, p Principal, perm domain.Permission) error {
	m, err := s.d.Store.GetStaff(ctx, p.Staff)
	if err != nil {
		return ErrForbidden
	}
	if !m.Can(perm) {
		return ErrForbidden
	}
	return nil
}

func (s *Service) Logout(ctx context.Context, p Principal) error {
	return s.d.Store.RevokeSession(ctx, p.Session, s.d.Clock.Now())
}

// Disable ends access at once: status first, then every session. Idempotent.
func (s *Service) Disable(ctx context.Context, operator string, sid id.ID) error {
	if strings.TrimSpace(operator) == "" {
		return ErrInvalidOperator
	}
	if err := s.d.Store.SetStatus(ctx, sid, domain.Disabled, operator); err != nil {
		return err
	}
	return s.d.Store.RevokeSessions(ctx, sid, s.d.Clock.Now())
}

var _ Authorizer = (*Service)(nil)

// Unlock lifts a lockout. It is an operator action (cmd/staffadmin): someone who knows a staff
// member's email can trigger lockouts, and nobody locked out can unlock themselves.
func (s *Service) Unlock(ctx context.Context, operator, email string) error {
	if strings.TrimSpace(operator) == "" {
		return ErrInvalidOperator
	}
	m, err := s.d.Store.GetStaffByEmail(ctx, strings.ToLower(strings.TrimSpace(email)))
	if err != nil {
		return err
	}
	return s.d.Store.ClearLock(ctx, m.ID, operator)
}

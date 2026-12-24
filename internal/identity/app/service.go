package app

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"log/slog"
	"time"

	"github.com/kwegofx/kwegofx/internal/identity/domain"
	"github.com/kwegofx/kwegofx/internal/platform/clock"
	"github.com/kwegofx/kwegofx/internal/platform/id"
	"github.com/kwegofx/kwegofx/internal/platform/ratelimit"
)

type Deps struct {
	Store    Store
	Hasher   PasswordHasher
	Limiter  Limiter
	Secrets  Secrets
	Notifier Notifier
	Clock    clock.Clock
	IDs      id.Generator
	Log      *slog.Logger
}

type Service struct {
	d Deps
	// dummy is a real hash we verify against when an account does not exist or is locked,
	// so those paths cost the same as a wrong password and timing reveals nothing.
	dummy string
}

func NewService(d Deps) (*Service, error) {
	h, err := d.Hasher.Hash(context.Background(), "not-a-real-password-just-for-timing")
	if err != nil {
		return nil, err
	}
	return &Service{d: d, dummy: h}, nil
}

func hashToken(s string) []byte { h := sha256.Sum256([]byte(s)); return h[:] }

func codeMatches(stored []byte, code string) bool {
	return subtle.ConstantTimeCompare(stored, hashToken(code)) == 1
}

// Register creates a pending customer account and mails a verification code. There is NO
// password yet: the person who proves they own the inbox chooses it at VerifyEmail, so
// nobody can register someone else's address and keep a password on it. It answers the same
// way whether or not the email is already registered (the existing owner is told by message
// instead). Agent and merchant roles are never self-assigned: they are granted later through
// an approved step.
func (s *Service) Register(ctx context.Context, email string) error {
	e, err := domain.NormalizeEmail(email)
	if err != nil {
		return err
	}
	if err := s.limits(ctx, "register", e, 10, hour, 5, hour); err != nil {
		return err
	}
	now := s.d.Clock.Now()
	p, err := domain.NewParty(s.d.IDs.New(), e, []domain.Role{domain.RoleCustomer}, now)
	if err != nil {
		return err
	}
	// A placeholder nobody knows keeps the credential row valid until VerifyEmail sets the real
	// password. It is hashed on both paths so a new and an existing address cost the same.
	hash, err := s.d.Hasher.Hash(ctx, s.d.Secrets.Token())
	if err != nil {
		return err
	}
	code := s.d.Secrets.Code()
	ch := domain.NewChallenge(s.d.IDs.New(), p.ID, domain.PurposeEmail, e, hashToken(code), now)
	err = s.d.Store.InsertParty(ctx, p, domain.Credential{Party: p.ID, Hash: hash}, ch)
	if errors.Is(err, ErrEmailTaken) {
		// An address that registered but never verified gets a fresh code (so its real owner can
		// finish); a verified one gets a notice. The caller cannot tell the cases apart.
		if cur, gerr := s.d.Store.GetPartyByEmail(ctx, e); gerr == nil && !cur.EmailVerified() && cur.Status != domain.Closed {
			if ierr := s.issue(ctx, cur.ID, domain.PurposeEmail, e); ierr != nil && !errors.Is(ierr, ErrThrottled) {
				s.d.Log.Warn("register: could not re-issue a code", "party", cur.ID, "err", ierr)
			}
			return nil
		}
		return s.d.Notifier.SendAccountExists(ctx, e)
	}
	if err != nil {
		return err
	}
	return s.d.Notifier.SendCode(ctx, e, domain.PurposeEmail, code)
}

// ResendEmailCode issues a fresh code to an unverified account. It always returns nil for a
// valid address and never reports a send failure, so it cannot be used to learn which
// addresses have an unverified account. Residual: response time still differs a little;
// sending will move to the outbox (asynchronous) when the notification context exists.
func (s *Service) ResendEmailCode(ctx context.Context, email string) error {
	e, err := domain.NormalizeEmail(email)
	if err != nil {
		return err
	}
	if err := s.limits(ctx, "resend", e, 10, hour, 5, hour); err != nil {
		return err
	}
	p, err := s.d.Store.GetPartyByEmail(ctx, e)
	if err != nil || p.EmailVerified() || p.Status == domain.Closed {
		return nil
	}
	if err := s.issue(ctx, p.ID, domain.PurposeEmail, e); err != nil && !errors.Is(err, ErrThrottled) {
		s.d.Log.Warn("resend email code failed", "party", p.ID, "err", err)
	}
	return nil
}

// issue sends a fresh code. Within ResendEvery of the previous one for the same party and purpose
// (whatever the target) it refuses with ErrThrottled, so neither an inbox nor a phone can be
// flooded from one account. While the previous code is still live the attempt count carries
// over, so a resend never resets the guessing budget.
//
// The code is sent before it is stored: a send that fails changes nothing, so the user keeps the
// code they had, and a spent code is never written back. (Sending only queues the message in the
// outbox; a store that then fails leaves one dead code in the queue, and the user asks again.)
func (s *Service) issue(ctx context.Context, party id.ID, purpose domain.Purpose, to string) error {
	now := s.d.Clock.Now()
	code := s.d.Secrets.Code()
	prev, err := s.d.Store.LiveChallenge(ctx, party, purpose)
	var ch domain.Challenge
	var prevID id.ID // zero: there was none
	switch {
	case err == nil:
		prevID = prev.ID
		if now.Before(prev.IssuedAt().Add(domain.ResendEvery)) {
			return ErrThrottled
		}
		ch = prev.Successor(s.d.IDs.New(), to, hashToken(code), now)
	case errors.Is(err, ErrNotFound):
		ch = domain.NewChallenge(s.d.IDs.New(), party, purpose, to, hashToken(code), now)
	default:
		return err
	}
	if err := s.d.Notifier.SendCode(ctx, to, purpose, code); err != nil {
		return err
	}
	// The code is queued: store it even if the client has gone, or the message carries a dead code.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	// Over the code read at the start, re-read so that guesses made meanwhile still count. If
	// another request issued a code meanwhile, that one stands and this queued one is dead.
	for range maxAttempts {
		cur, err := s.d.Store.LiveChallenge(ctx, party, purpose)
		var before *domain.Challenge
		switch {
		case err == nil && cur.ID == prevID:
			before = &cur
			ch = cur.Successor(ch.ID, to, ch.CodeHash, now)
		case err == nil:
			return ErrThrottled
		case errors.Is(err, ErrNotFound) && prevID == (id.ID{}):
			ch = domain.NewChallenge(ch.ID, party, purpose, to, ch.CodeHash, now)
		case errors.Is(err, ErrNotFound):
			return ErrThrottled
		default:
			return err
		}
		if err := s.d.Store.ReplaceChallenge(ctx, before, ch); !errors.Is(err, ErrConcurrentUpdate) {
			return err
		}
	}
	return ErrBusy
}

// attempt checks a code against the party's live challenge, counting the attempt first.
func (s *Service) attempt(ctx context.Context, party id.ID, purpose domain.Purpose, target, code string) error {
	ch, err := s.d.Store.LiveChallenge(ctx, party, purpose)
	if err != nil || ch.Target != target { // a changed address voids the old code
		return ErrVerificationFailed
	}
	next, aerr := ch.Attempt(codeMatches(ch.CodeHash, code), s.d.Clock.Now())
	if next.Version == ch.Version && aerr != nil && next.Attempts == ch.Attempts {
		return ErrVerificationFailed // spent or expired: nothing to record
	}
	if serr := s.d.Store.SaveChallenge(ctx, ch, next); serr != nil {
		return ErrVerificationFailed // a racing attempt: fail closed rather than double-spend
	}
	if aerr != nil {
		return ErrVerificationFailed
	}
	return nil
}

// VerifyEmail proves control of the inbox, sets the password the owner chose and activates
// the account. The password policy is checked first and does not depend on the account, and every
// way of not proving the code (unknown, verified, closed, wrong, expired, spent) is the same
// error after the same amount of hashing, so the call cannot be used to find registered
// addresses. A weak password does not burn a valid code.
func (s *Service) VerifyEmail(ctx context.Context, email, code, password string) error {
	e, nerr := domain.NormalizeEmail(email)
	if err := s.limits(ctx, "verify", e, 30, 10*time.Minute, 20, hour); err != nil {
		return err
	}
	if perr := domain.CheckPassword(password, e); perr != nil {
		return perr
	}
	fail := func() error {
		s.burn(ctx, password) // every failure costs one hash
		return ErrVerificationFailed
	}
	if nerr != nil {
		return fail()
	}
	p, err := s.d.Store.GetPartyByEmail(ctx, e)
	if err != nil || p.EmailVerified() || p.Status == domain.Closed {
		return fail()
	}
	if err := s.attempt(ctx, p.ID, domain.PurposeEmail, e, code); err != nil {
		return fail()
	}
	hash, err := s.d.Hasher.Hash(ctx, password)
	if err != nil {
		return err
	}
	// Unconditional: the code is spent, so the write must not lose a race to a stranger's failed login.
	if err := s.d.Store.SetPassword(ctx, p.ID, hash); err != nil {
		return err
	}
	return s.saveParty(ctx, p.ID, func(c domain.Party) (domain.Party, error) { return c.VerifyEmail(s.d.Clock.Now()) })
}

// StartPhoneVerification sends a code to a new number. The number is held only by the code until
// it is proved: the account keeps its verified number meanwhile, so neither a throttled request
// nor someone holding a session can strip it. The caller is an authenticated party acting on
// itself.
func (s *Service) StartPhoneVerification(ctx context.Context, party id.ID, phone string) error {
	// At most five distinct sends a day per account, and ten an hour per source: caps SMS pumping.
	if err := s.limits(ctx, "phone", party.String(), 10, hour, 5, day); err != nil {
		return err
	}
	n, err := domain.NormalizePhone(phone)
	if err != nil {
		return err
	}
	p, err := s.d.Store.GetParty(ctx, party)
	if err != nil {
		return err
	}
	if p.Status == domain.Closed {
		return domain.ErrInvalidState
	}
	if p.Phone == n && p.PhoneVerified() {
		return domain.ErrAlreadyVerified
	}
	return s.issue(ctx, party, domain.PurposePhone, n)
}

func (s *Service) VerifyPhone(ctx context.Context, party id.ID, code string) error {
	if err := s.limits(ctx, "phoneverify", party.String(), 30, 10*time.Minute, 20, hour); err != nil {
		return err
	}
	ch, err := s.d.Store.LiveChallenge(ctx, party, domain.PurposePhone)
	if errors.Is(err, ErrNotFound) {
		return ErrPhoneNotSet
	}
	if err != nil {
		return err
	}
	// From the attempt on, finish even if the client has gone: a code spent and a number left
	// unsaved would cost the customer a new code. A save that still fails (a database error)
	// leaves the number unverified: ask for a new code.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	// Every answer that is not a proof is a failure, including a repeat of a proof whose reply was
	// lost: the code is spent, and a repeat that said "verified" would be a guess that always wins
	// on an already-verified number. After a lost reply the customer asks for a new code.
	if err := s.attempt(ctx, party, domain.PurposePhone, ch.Target, code); err != nil {
		return err
	}
	// The number the code went to becomes the account's, verified.
	err = s.saveParty(ctx, party, func(c domain.Party) (domain.Party, error) {
		next, err := c.SetPhone(ch.Target)
		if err != nil {
			return next, err
		}
		return next.VerifyPhone(s.d.Clock.Now())
	})
	if errors.Is(err, ErrPhoneTaken) {
		return ErrVerificationFailed // do not reveal that the number is verified on another account
	}
	return err
}

// burn spends one password hash and ignores the result: it keeps the paths that do not verify a real
// password as slow as the ones that do, so timing does not reveal which accounts exist.
func (s *Service) burn(ctx context.Context, password string) {
	_, _, _ = s.d.Hasher.Verify(ctx, password, s.dummy)
}

// Request limits. Keys never depend on whether an account exists, so being limited reveals nothing.
const (
	hour = time.Hour
	day  = 24 * time.Hour
)

// RateLimit is ErrRateLimited with the window that refused. Waiting that long always clears it.
type RateLimit struct{ Period time.Duration }

func (RateLimit) Error() string        { return ErrRateLimited.Error() }
func (RateLimit) Is(target error) bool { return target == ErrRateLimited }

func (s *Service) allow(ctx context.Context, key string, limit int, period time.Duration) error {
	if !s.d.Limiter.Allow(ctx, key, limit, period) {
		return RateLimit{Period: period}
	}
	return nil
}

// limits applies a per-source and a per-target limit for an operation.
func (s *Service) limits(ctx context.Context, op, target string, srcLimit int, srcPeriod time.Duration, tgtLimit int, tgtPeriod time.Duration) error {
	if err := s.allow(ctx, op+":src:"+ratelimit.Source(ctx), srcLimit, srcPeriod); err != nil {
		return err
	}
	if target == "" {
		return nil
	}
	return s.allow(ctx, op+":tgt:"+target, tgtLimit, tgtPeriod)
}

const maxAttempts = 3

func (s *Service) saveParty(ctx context.Context, party id.ID, fn func(domain.Party) (domain.Party, error)) error {
	for i := 0; i < maxAttempts; i++ {
		cur, err := s.d.Store.GetParty(ctx, party)
		if err != nil {
			return err
		}
		next, err := fn(cur)
		if err != nil {
			return err
		}
		if err := s.d.Store.SaveParty(ctx, cur, next); err != nil {
			if errors.Is(err, ErrConcurrentUpdate) {
				continue
			}
			return err
		}
		return nil
	}
	return ErrConcurrentUpdate
}

// RequestPasswordReset mails a reset code to a verified account. It answers the same way for every
// address. A reset is also how an owner gets back into an account an attacker keeps locking: the
// email code is the out-of-band proof, and it clears the lock.
func (s *Service) RequestPasswordReset(ctx context.Context, email string) error {
	e, err := domain.NormalizeEmail(email)
	if err != nil {
		return err
	}
	if err := s.limits(ctx, "reset", e, 10, hour, 5, hour); err != nil {
		return err
	}
	p, err := s.d.Store.GetPartyByEmail(ctx, e)
	if err != nil || !p.EmailVerified() || p.Status == domain.Closed {
		return nil
	}
	if err := s.issue(ctx, p.ID, domain.PurposeReset, e); err != nil && !errors.Is(err, ErrThrottled) {
		s.d.Log.Warn("password reset code failed", "party", p.ID, "err", err)
	}
	return nil
}

// ResetPassword sets a new password on proof of the emailed code, clears the lockout and ends every
// session (whoever held the old password or a stolen token is signed out).
func (s *Service) ResetPassword(ctx context.Context, email, code, password string) error {
	e, nerr := domain.NormalizeEmail(email)
	if err := s.limits(ctx, "resetverify", e, 30, 10*time.Minute, 20, hour); err != nil {
		return err
	}
	if perr := domain.CheckPassword(password, e); perr != nil {
		return perr
	}
	fail := func() error { s.burn(ctx, password); return ErrVerificationFailed }
	if nerr != nil {
		return fail()
	}
	p, err := s.d.Store.GetPartyByEmail(ctx, e)
	if err != nil || !p.EmailVerified() || p.Status == domain.Closed {
		return fail()
	}
	if err := s.attempt(ctx, p.ID, domain.PurposeReset, e, code); err != nil {
		return fail()
	}
	hash, err := s.d.Hasher.Hash(ctx, password)
	if err != nil {
		return err
	}
	if err := s.d.Store.SetPassword(ctx, p.ID, hash); err != nil {
		return err
	}
	return s.d.Store.RevokeSessions(ctx, p.ID, s.d.Clock.Now())
}

// Login checks the password and opens a session. Unknown email, wrong password and a
// locked account all answer ErrInvalidCredentials after the same amount of hashing.
func (s *Service) Login(ctx context.Context, email, password, device string) (Tokens, error) {
	e, err := domain.NormalizeEmail(email)
	if lerr := s.limits(ctx, "login", e, 30, 10*time.Minute, 20, 10*time.Minute); lerr != nil {
		return Tokens{}, lerr
	}
	if err != nil || len(password) > domain.MaxPassword*4 { // bound the work a caller can request
		s.burn(ctx, "x")
		return Tokens{}, ErrInvalidCredentials
	}
	now := s.d.Clock.Now()
	p, err := s.d.Store.GetPartyByEmail(ctx, e)
	if err != nil {
		s.burn(ctx, password)
		return Tokens{}, ErrInvalidCredentials
	}
	cred, err := s.d.Store.GetCredential(ctx, p.ID)
	if err != nil {
		s.burn(ctx, password)
		return Tokens{}, ErrInvalidCredentials
	}
	if cred.Locked(now) {
		s.burn(ctx, password)
		return Tokens{}, ErrInvalidCredentials
	}
	ok, rehash, herr := s.d.Hasher.Verify(ctx, password, cred.Hash)
	if herr != nil {
		return Tokens{}, herr
	}
	if !ok {
		if err := s.d.Store.RecordLoginFailure(ctx, p.ID, now); err != nil {
			s.d.Log.Error("could not record a failed login", "party", p.ID, "err", err) // lockout depends on this
		}
		return Tokens{}, ErrInvalidCredentials
	}
	// Guesses that were already hashing when the account locked must not succeed late.
	if fresh, ferr := s.d.Store.GetCredential(ctx, p.ID); ferr != nil || fresh.Locked(s.d.Clock.Now()) {
		return Tokens{}, ErrInvalidCredentials
	}
	next := cred.RecordSuccess()
	if rehash {
		if h, herr := s.d.Hasher.Hash(ctx, password); herr == nil {
			next = next.WithHash(h)
		}
	}
	if next.Failed != cred.Failed || next.LockedUntil != cred.LockedUntil || next.Hash != cred.Hash {
		if err := s.d.Store.SaveCredential(ctx, cred, next); err != nil && !errors.Is(err, ErrConcurrentUpdate) {
			s.d.Log.Error("could not update the credential after login", "party", p.ID, "err", err)
		}
	}
	if !p.CanSignIn() {
		return Tokens{}, ErrAccountNotActive // they proved the password, so this reveals nothing new
	}
	return s.open(ctx, p.ID, device, now)
}

func (s *Service) open(ctx context.Context, party id.ID, device string, now time.Time) (Tokens, error) {
	access, refresh := s.d.Secrets.Token(), s.d.Secrets.Token()
	sess := domain.NewSession(s.d.IDs.New(), party, hashToken(access), hashToken(refresh), device, now)
	if err := s.d.Store.InsertSession(ctx, sess); err != nil {
		return Tokens{}, err
	}
	return Tokens{Party: party, Access: access, AccessExpires: sess.AccessExpires, Refresh: refresh, RefreshExpires: sess.RefreshExpires}, nil
}

// Refresh exchanges a refresh token for a new pair. The old refresh token stops working.
// Presenting one that was already exchanged means it leaked: the session is revoked.
// There is no grace window, so a client must not send two refreshes at once.
func (s *Service) Refresh(ctx context.Context, refresh string) (Tokens, error) {
	now := s.d.Clock.Now()
	sess, reused, err := s.d.Store.SessionByRefresh(ctx, hashToken(refresh))
	if err != nil {
		return Tokens{}, ErrSessionInvalid
	}
	if reused {
		if err := s.d.Store.RevokeSession(ctx, sess.ID, now); err != nil {
			return Tokens{}, err // fail loudly: a stolen token must not be left alive
		}
		s.d.Log.Warn("refresh token reuse: session revoked", "session", sess.ID, "party", sess.Party)
		return Tokens{}, ErrSessionInvalid
	}
	p, err := s.d.Store.GetParty(ctx, sess.Party)
	if err != nil || !p.CanSignIn() {
		return Tokens{}, ErrSessionInvalid
	}
	access, newRefresh := s.d.Secrets.Token(), s.d.Secrets.Token()
	next, err := sess.Rotate(hashToken(access), hashToken(newRefresh), now)
	if err != nil {
		return Tokens{}, ErrSessionInvalid
	}
	if err := s.d.Store.SaveSession(ctx, sess, next); err != nil {
		return Tokens{}, ErrSessionInvalid // lost a race on the same token: only one caller gets the new pair
	}
	return Tokens{Party: sess.Party, Access: access, AccessExpires: next.AccessExpires, Refresh: newRefresh, RefreshExpires: next.RefreshExpires}, nil
}

// Logout ends the session an access token belongs to. It is idempotent and wins over a
// racing refresh (the revoke is unconditional).
func (s *Service) Logout(ctx context.Context, access string) error {
	sess, err := s.d.Store.SessionByAccess(ctx, hashToken(access))
	if err != nil {
		return nil
	}
	return s.d.Store.RevokeSession(ctx, sess.ID, s.d.Clock.Now())
}

// Authenticate resolves an access token to a principal. A token that does not entitle its holder
// is ErrSessionInvalid; failing to find out is a different error.
func (s *Service) Authenticate(ctx context.Context, access string) (Principal, error) {
	sess, err := s.d.Store.SessionByAccess(ctx, hashToken(access))
	if err != nil && !errors.Is(err, ErrNotFound) {
		return Principal{}, err
	}
	if err != nil || !sess.AccessValid(s.d.Clock.Now()) {
		return Principal{}, ErrSessionInvalid
	}
	p, err := s.d.Store.GetParty(ctx, sess.Party)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return Principal{}, err
	}
	if err != nil || !p.CanSignIn() {
		return Principal{}, ErrSessionInvalid
	}
	return Principal{Party: p.ID, Session: sess.ID, Roles: p.Roles, EmailVerified: p.EmailVerified(), PhoneVerified: p.PhoneVerified()}, nil
}

// Contact is where a party is reached; empty phone means none is verified.
func (s *Service) Contact(ctx context.Context, party id.ID) (email, phone string, err error) {
	p, err := s.d.Store.GetParty(ctx, party)
	if err != nil {
		return "", "", err
	}
	if p.PhoneVerified() {
		phone = p.Phone
	}
	return p.Email, phone, nil
}

// Suspend blocks a party and ends all its sessions. It performs no authorisation: it is
// not exposed until staff principals and the four-eyes approval context exist.
func (s *Service) Suspend(ctx context.Context, party id.ID) error {
	err := s.saveParty(ctx, party, func(c domain.Party) (domain.Party, error) {
		if c.Status == domain.Suspended {
			return c, nil // retrying after a failed revoke must still revoke
		}
		return c.Suspend()
	})
	if err != nil {
		return err
	}
	return s.d.Store.RevokeSessions(ctx, party, s.d.Clock.Now())
}

// Standing is the account facts other contexts (eligibility, compliance) need, read fresh.
type Standing struct {
	Active        bool // can sign in: not pending, suspended or closed
	EmailVerified bool
	PhoneVerified bool
}

// Standing reads a party's standing. An unknown party is ErrNotFound; callers treat any error as refusal.
func (s *Service) Standing(ctx context.Context, party id.ID) (Standing, error) {
	p, err := s.d.Store.GetParty(ctx, party)
	if err != nil {
		return Standing{}, err
	}
	return Standing{Active: p.CanSignIn(), EmailVerified: p.EmailVerified(), PhoneVerified: p.PhoneVerified()}, nil
}

package app_test

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/kwegofx/kwegofx/internal/identity/app"
	"github.com/kwegofx/kwegofx/internal/identity/domain"
	"github.com/kwegofx/kwegofx/internal/platform/clock"
	"github.com/kwegofx/kwegofx/internal/platform/id"
	"github.com/kwegofx/kwegofx/internal/platform/ratelimit"
)

var ctx = context.Background()

const pw = "correct horse battery"

type env struct {
	t     *testing.T
	svc   *app.Service
	store *memStore
	hash  *plainHasher
	out   *outbox
	sec   *seqSecrets
	clk   *clock.Fixed
}

func newEnv(t *testing.T) *env { return newEnvWith(t, allowAll{}) }

func newEnvWith(t *testing.T, lim app.Limiter) *env {
	e := &env{t: t, store: newMemStore(), hash: &plainHasher{}, out: &outbox{}, sec: &seqSecrets{}, clk: clock.NewFixed(time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC))}
	svc, err := app.NewService(app.Deps{Store: e.store, Hasher: e.hash, Limiter: lim, Secrets: e.sec, Notifier: e.out, Clock: e.clk,
		IDs: id.V7{}, Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	e.svc = svc
	return e
}

// active registers and verifies an account.
func (e *env) active(email string) id.ID {
	e.t.Helper()
	if err := e.svc.Register(ctx, email); err != nil {
		e.t.Fatal(err)
	}
	if err := e.svc.VerifyEmail(ctx, email, "123456", pw); err != nil {
		e.t.Fatal(err)
	}
	p, _ := e.store.GetPartyByEmail(ctx, email)
	return p.ID
}

func (e *env) login(email string) app.Tokens {
	e.t.Helper()
	tk, err := e.svc.Login(ctx, email, pw, "test")
	if err != nil {
		e.t.Fatal(err)
	}
	return tk
}

func TestRegisterVerifyLoginAuthenticate(t *testing.T) {
	e := newEnv(t)
	if err := e.svc.Register(ctx, "  Ada@Example.COM "); err != nil {
		t.Fatal(err)
	}
	if len(e.out.codes) != 1 || e.out.codes[0].To != "ada@example.com" || e.out.codes[0].Purpose != domain.PurposeEmail {
		t.Fatalf("%+v", e.out.codes)
	}
	if p, _ := e.store.GetPartyByEmail(ctx, "ada@example.com"); len(p.Roles) != 1 || p.Roles[0] != domain.RoleCustomer {
		t.Fatalf("self-registration is customer only: %+v", p.Roles)
	}
	if _, err := e.svc.Login(ctx, "ada@example.com", pw, "d"); !errors.Is(err, app.ErrInvalidCredentials) {
		t.Fatalf("there is no password before the email is verified: %v", err)
	}
	if err := e.svc.VerifyEmail(ctx, "ada@example.com", "000000", pw); !errors.Is(err, app.ErrVerificationFailed) {
		t.Fatalf("%v", err)
	}
	if err := e.svc.VerifyEmail(ctx, "ada@example.com", "123456", "short"); !errors.Is(err, domain.ErrWeakPassword) {
		t.Fatalf("%v", err)
	}
	if err := e.svc.VerifyEmail(ctx, "ada@example.com", "123456", pw); err != nil {
		t.Fatalf("a weak password must not have burned the code: %v", err)
	}
	tk := e.login("ada@example.com")
	pr, err := e.svc.Authenticate(ctx, tk.Access)
	if err != nil || !pr.EmailVerified || pr.PhoneVerified || len(pr.Roles) != 1 || pr.Party != tk.Party {
		t.Fatalf("%+v %v", pr, err)
	}
	if _, err := e.svc.Authenticate(ctx, "not-a-token"); !errors.Is(err, app.ErrSessionInvalid) {
		t.Fatalf("%v", err)
	}
	e.clk.Advance(domain.AccessTTL + time.Second)
	if _, err := e.svc.Authenticate(ctx, tk.Access); !errors.Is(err, app.ErrSessionInvalid) {
		t.Fatalf("an expired access token must not authenticate: %v", err)
	}
}

// The attacker registers the victim's address first. The victim verifies with the code that
// arrives and chooses their own password: the attacker's guess at a password never existed.
func TestNobodyCanPreRegisterSomeoneElsesAddressAndKeepAccess(t *testing.T) {
	e := newEnv(t)
	_ = e.svc.Register(ctx, "victim@example.com") // by the attacker; no password is accepted at all
	if err := e.svc.VerifyEmail(ctx, "victim@example.com", "123456", "victims own password"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Login(ctx, "victim@example.com", "attacker guess password", "d"); !errors.Is(err, app.ErrInvalidCredentials) {
		t.Fatalf("%v", err)
	}
	if _, err := e.svc.Login(ctx, "victim@example.com", "victims own password", "d"); err != nil {
		t.Fatal(err)
	}
}

func TestRegisterValidatesInputAndFailsWhenTheCodeCannotBeSent(t *testing.T) {
	e := newEnv(t)
	for name, email := range map[string]string{"bad email": "not-an-email", "display name": "Ada <ada@example.com>"} {
		if err := e.svc.Register(ctx, email); !errors.Is(err, domain.ErrInvalidEmail) {
			t.Errorf("%s: %v", name, err)
		}
	}
	e.out.err = errors.New("smtp down")
	if err := e.svc.Register(ctx, "b@example.com"); err == nil {
		t.Fatal("a registration whose code cannot be sent must say so")
	}
	e.out.err = nil
	_ = e.svc.Register(ctx, "c@example.com")
	for name, c := range map[string]struct{ pass string }{
		"too short": {"short"}, "is the email": {"c@example.com"}, "too long": {string(make([]rune, 129)) + "x"},
	} {
		if err := e.svc.VerifyEmail(ctx, "c@example.com", "123456", c.pass); !errors.Is(err, domain.ErrWeakPassword) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestRegisteringAnExistingEmailLooksTheSameAndNotifiesTheOwner(t *testing.T) {
	e := newEnv(t)
	owner := e.active("ada@example.com")
	if err := e.svc.Register(ctx, "ADA@example.com"); err != nil {
		t.Fatalf("must answer like a new registration: %v", err)
	}
	if len(e.out.exists) != 1 || e.out.exists[0] != "ada@example.com" {
		t.Fatalf("%+v", e.out.exists)
	}
	// The original credentials still work; the second registration changed nothing.
	if tk := e.login("ada@example.com"); tk.Party != owner {
		t.Fatal("a second registration must not touch the existing account")
	}
}

func TestLoginDoesNotRevealWhichAccountsExist(t *testing.T) {
	e := newEnv(t)
	e.active("ada@example.com")
	cases := []struct{ email, pass string }{{"ada@example.com", "wrong password here"}, {"nobody@example.com", pw}, {"not-an-email", pw}}
	for _, c := range cases {
		before := e.hash.verifies.Load()
		if _, err := e.svc.Login(ctx, c.email, c.pass, "d"); !errors.Is(err, app.ErrInvalidCredentials) {
			t.Fatalf("%s: %v", c.email, err)
		}
		if e.hash.verifies.Load()-before != 1 {
			t.Fatalf("%s: %d hash verifications; every failure path must cost the same", c.email, e.hash.verifies.Load()-before)
		}
	}
}

func TestFiveFailuresLockTheAccountForFifteenMinutes(t *testing.T) {
	e := newEnv(t)
	e.active("ada@example.com")
	for i := 0; i < domain.MaxFailedAttempts; i++ {
		_, _ = e.svc.Login(ctx, "ada@example.com", "wrong password here", "d")
	}
	if _, err := e.svc.Login(ctx, "ada@example.com", pw, "d"); !errors.Is(err, app.ErrInvalidCredentials) {
		t.Fatalf("while locked even the right password is refused: %v", err)
	}
	e.clk.Advance(domain.LockoutFor + time.Second)
	e.login("ada@example.com")
	// A success resets the counter: four more failures do not lock.
	for i := 0; i < domain.MaxFailedAttempts-1; i++ {
		_, _ = e.svc.Login(ctx, "ada@example.com", "wrong password here", "d")
	}
	e.login("ada@example.com")
}

func TestVerificationCodeIsBoundedSingleUseAndExpires(t *testing.T) {
	e := newEnv(t)
	_ = e.svc.Register(ctx, "ada@example.com")
	for i := 0; i < domain.MaxChallengeAttempts; i++ {
		_ = e.svc.VerifyEmail(ctx, "ada@example.com", "000000", pw)
	}
	if err := e.svc.VerifyEmail(ctx, "ada@example.com", "123456", pw); !errors.Is(err, app.ErrVerificationFailed) {
		t.Fatalf("guessing is bounded: the right code after five misses must fail: %v", err)
	}
	// Asking for a new code must not reset the budget while the old one is still live: the one
	// guessing limit the database enforces, whatever the number of API processes.
	e.clk.Advance(domain.ResendEvery + time.Second)
	if err := e.svc.ResendEmailCode(ctx, "ada@example.com"); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.VerifyEmail(ctx, "ada@example.com", "123456", pw); !errors.Is(err, app.ErrVerificationFailed) {
		t.Fatalf("a resend must not hand out five fresh guesses: %v", err)
	}
	e.clk.Advance(domain.ChallengeTTL + time.Second)
	if err := e.svc.VerifyEmail(ctx, "ada@example.com", "123456", pw); !errors.Is(err, app.ErrVerificationFailed) {
		t.Fatalf("expired: %v", err)
	}
	if err := e.svc.ResendEmailCode(ctx, "ada@example.com"); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.VerifyEmail(ctx, "ada@example.com", "123456", pw); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.VerifyEmail(ctx, "ada@example.com", "123456", pw); !errors.Is(err, app.ErrVerificationFailed) {
		t.Fatalf("single use: %v", err)
	}
	if err := e.svc.VerifyEmail(ctx, "nobody@example.com", "123456", pw); !errors.Is(err, app.ErrVerificationFailed) {
		t.Fatalf("an unknown email fails the same way: %v", err)
	}
	n := len(e.out.codes)
	if err := e.svc.ResendEmailCode(ctx, "ada@example.com"); err != nil || len(e.out.codes) != n {
		t.Fatal("resend for an already verified account says nothing and sends nothing")
	}
	if err := e.svc.ResendEmailCode(ctx, "nobody@example.com"); err != nil || len(e.out.codes) != n {
		t.Fatal("resend for an unknown account says nothing and sends nothing")
	}
}

func TestResendIsThrottledAndNeverReportsSendFailures(t *testing.T) {
	e := newEnv(t)
	_ = e.svc.Register(ctx, "ada@example.com")
	for i := 0; i < 5; i++ {
		_ = e.svc.ResendEmailCode(ctx, "ada@example.com")
	}
	if len(e.out.codes) != 1 {
		t.Fatalf("%d codes sent inside the resend interval; an inbox must not be floodable", len(e.out.codes))
	}
	e.clk.Advance(domain.ResendEvery + time.Second)
	e.out.err = errors.New("smtp down")
	if err := e.svc.ResendEmailCode(ctx, "ada@example.com"); err != nil {
		t.Fatalf("a send failure must not be an oracle for which addresses exist: %v", err)
	}
}

func TestRegisteringAPendingAddressAgainReissuesTheCode(t *testing.T) {
	e := newEnv(t)
	_ = e.svc.Register(ctx, "ada@example.com")
	e.clk.Advance(domain.ResendEvery + time.Second)
	if err := e.svc.Register(ctx, "ada@example.com"); err != nil {
		t.Fatal(err)
	}
	if len(e.out.codes) != 2 || len(e.out.exists) != 0 {
		t.Fatalf("the real owner of an unfinished registration gets a code, not a notice: %+v %+v", e.out.codes, e.out.exists)
	}
}

func TestDeviceLabelIsCleaned(t *testing.T) {
	e := newEnv(t)
	e.active("ada@example.com")
	long := string(make([]rune, 0))
	for i := 0; i < 150; i++ {
		long += "x"
	}
	for _, label := range []string{long, "phone\x00\n", "  "} {
		if _, err := e.svc.Login(ctx, "ada@example.com", pw, label); err != nil {
			t.Fatalf("%q: %v", label, err)
		}
	}
	if got := domain.CleanDevice(long); len([]rune(got)) != 100 || domain.CleanDevice("a\x00b\n") != "ab" {
		t.Fatalf("%d", len([]rune(got)))
	}
}

func TestRefreshRotatesAndReuseRevokesTheSession(t *testing.T) {
	e := newEnv(t)
	e.active("ada@example.com")
	tk := e.login("ada@example.com")
	e.clk.Advance(time.Minute)
	next, err := e.svc.Refresh(ctx, tk.Refresh)
	if err != nil || next.Access == tk.Access || next.Refresh == tk.Refresh {
		t.Fatalf("%v", err)
	}
	if _, err := e.svc.Authenticate(ctx, tk.Access); !errors.Is(err, app.ErrSessionInvalid) {
		t.Fatalf("the replaced access token must stop working: %v", err)
	}
	if _, err := e.svc.Authenticate(ctx, next.Access); err != nil {
		t.Fatal(err)
	}
	// The old refresh token shows up again: someone copied it. Everyone is signed out.
	if _, err := e.svc.Refresh(ctx, tk.Refresh); !errors.Is(err, app.ErrSessionInvalid) {
		t.Fatalf("%v", err)
	}
	if _, err := e.svc.Authenticate(ctx, next.Access); !errors.Is(err, app.ErrSessionInvalid) {
		t.Fatalf("reuse must revoke the whole session, including the new tokens: %v", err)
	}
	if _, err := e.svc.Refresh(ctx, next.Refresh); !errors.Is(err, app.ErrSessionInvalid) {
		t.Fatalf("%v", err)
	}
}

func TestRefreshExpiresAndOnlyOneConcurrentCallerWins(t *testing.T) {
	e := newEnv(t)
	e.active("ada@example.com")
	tk := e.login("ada@example.com")
	var wg sync.WaitGroup
	var mu sync.Mutex
	wins := 0
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := e.svc.Refresh(ctx, tk.Refresh); err == nil {
				mu.Lock()
				wins++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if wins != 1 {
		t.Fatalf("%d callers rotated the same refresh token", wins)
	}
	e2 := newEnv(t)
	e2.active("ada@example.com")
	old := e2.login("ada@example.com")
	e2.clk.Advance(domain.RefreshTTL + time.Second)
	if _, err := e2.svc.Refresh(ctx, old.Refresh); !errors.Is(err, app.ErrSessionInvalid) {
		t.Fatalf("%v", err)
	}
}

func TestLogoutAndSuspensionEndSessions(t *testing.T) {
	e := newEnv(t)
	e.active("ada@example.com")
	tk := e.login("ada@example.com")
	if err := e.svc.Logout(ctx, tk.Access); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.Logout(ctx, tk.Access); err != nil {
		t.Fatalf("logout is idempotent: %v", err)
	}
	if _, err := e.svc.Authenticate(ctx, tk.Access); !errors.Is(err, app.ErrSessionInvalid) {
		t.Fatalf("%v", err)
	}
	tk2 := e.login("ada@example.com")
	if err := e.svc.Suspend(ctx, tk2.Party); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Authenticate(ctx, tk2.Access); !errors.Is(err, app.ErrSessionInvalid) {
		t.Fatalf("a suspended party's sessions end at once: %v", err)
	}
	if _, err := e.svc.Refresh(ctx, tk2.Refresh); !errors.Is(err, app.ErrSessionInvalid) {
		t.Fatalf("%v", err)
	}
	if _, err := e.svc.Login(ctx, "ada@example.com", pw, "d"); !errors.Is(err, app.ErrAccountNotActive) {
		t.Fatalf("%v", err)
	}
	// Verifying an email again must not lift a suspension.
	// A verified address has no live code, and nothing a verification does can lift a suspension.
	if err := e.svc.VerifyEmail(ctx, "ada@example.com", "123456", pw); !errors.Is(err, app.ErrVerificationFailed) {
		t.Fatalf("%v", err)
	}
	if p, _ := e.store.GetParty(ctx, tk2.Party); p.Status != domain.Suspended {
		t.Fatalf("%s", p.Status)
	}
}

func TestPhoneVerification(t *testing.T) {
	e := newEnv(t)
	party := e.active("ada@example.com")
	if err := e.svc.VerifyPhone(ctx, party, "123456"); !errors.Is(err, app.ErrPhoneNotSet) {
		t.Fatalf("%v", err)
	}
	if err := e.svc.StartPhoneVerification(ctx, party, "not a number"); !errors.Is(err, domain.ErrInvalidPhone) {
		t.Fatalf("%v", err)
	}
	if err := e.svc.StartPhoneVerification(ctx, party, "+44 7700 900123"); err != nil {
		t.Fatal(err)
	}
	if last := e.out.codes[len(e.out.codes)-1]; last.To != "+447700900123" || last.Purpose != domain.PurposePhone {
		t.Fatalf("%+v", last)
	}
	// Changing the number voids the code sent to the old one (after the throttle interval).
	e.clk.Advance(domain.ResendEvery + time.Second)
	if err := e.svc.StartPhoneVerification(ctx, party, "+2348012345678"); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.VerifyPhone(ctx, party, "123456"); err != nil {
		t.Fatal(err)
	}
	p, _ := e.store.GetParty(ctx, party)
	if !p.PhoneVerified() || p.Phone != "+2348012345678" {
		t.Fatalf("%+v", p)
	}
	tk := e.login("ada@example.com")
	if pr, _ := e.svc.Authenticate(ctx, tk.Access); !pr.PhoneVerified {
		t.Fatal("the principal carries phone verification for the eligibility policy")
	}
	// A new number replaces the verified one only once it is proved.
	if err := e.svc.StartPhoneVerification(ctx, party, "+2348012345678"); !errors.Is(err, domain.ErrAlreadyVerified) {
		t.Fatalf("the same number again: %v", err)
	}
	e.clk.Advance(domain.ResendEvery + time.Second)
	if err := e.svc.StartPhoneVerification(ctx, party, "+447700900999"); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.StartPhoneVerification(ctx, party, "+447700900998"); !errors.Is(err, app.ErrThrottled) {
		t.Fatalf("throttled: %v", err)
	}
	if p, _ = e.store.GetParty(ctx, party); !p.PhoneVerified() || p.Phone != "+2348012345678" {
		t.Fatalf("the verified number was dropped before the new one was proved: %+v", p)
	}
	if err := e.svc.VerifyPhone(ctx, party, "000000"); !errors.Is(err, app.ErrVerificationFailed) {
		t.Fatalf("wrong code: %v", err)
	}
	if err := e.svc.VerifyPhone(ctx, party, "123456"); err != nil {
		t.Fatal(err)
	}
	if p, _ = e.store.GetParty(ctx, party); !p.PhoneVerified() || p.Phone != "+447700900999" {
		t.Fatalf("after proof: %+v", p)
	}
	// Once proved, the code is spent: neither a wrong code nor a repeat of the right one may report
	// success, even though the number is already the account's verified number.
	if err := e.svc.VerifyPhone(ctx, party, "000000"); !errors.Is(err, app.ErrVerificationFailed) {
		t.Fatalf("wrong code on a verified number: %v", err)
	}
	if err := e.svc.VerifyPhone(ctx, party, "123456"); !errors.Is(err, app.ErrVerificationFailed) {
		t.Fatalf("repeat of a spent code: %v", err)
	}
}

// Parallel wrong guesses must all be counted, or lockout can be skipped by racing it.
func TestParallelWrongPasswordsStillLockTheAccount(t *testing.T) {
	e := newEnv(t)
	e.active("ada@example.com")
	var wg sync.WaitGroup
	for i := 0; i < 40; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = e.svc.Login(ctx, "ada@example.com", "wrong password here", "d")
		}()
	}
	wg.Wait()
	if _, err := e.svc.Login(ctx, "ada@example.com", pw, "d"); !errors.Is(err, app.ErrInvalidCredentials) {
		t.Fatalf("40 parallel failures must have locked the account: %v", err)
	}
}

// Logout must win over a refresh that is in flight.
func TestLogoutWinsOverARacingRefresh(t *testing.T) {
	e := newEnv(t)
	e.active("ada@example.com")
	tk := e.login("ada@example.com")
	sess, _ := e.store.SessionByAccess(ctx, hashOf(tk.Access))
	// Simulate the refresh having read the session, then logout landing, then the refresh saving.
	_ = e.store.RevokeSession(ctx, sess.ID, e.clk.Now())
	rotated, _ := sess.Rotate([]byte("a2"), []byte("r2"), e.clk.Now())
	if err := e.store.SaveSession(ctx, sess, rotated); !errors.Is(err, app.ErrConcurrentUpdate) {
		t.Fatalf("a rotation based on a stale read must lose to the revoke: %v", err)
	}
	if err := e.svc.Logout(ctx, tk.Access); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Refresh(ctx, tk.Refresh); !errors.Is(err, app.ErrSessionInvalid) {
		t.Fatalf("%v", err)
	}
}

func TestAPhoneVerifiedElsewhereLooksLikeAnyWrongCode(t *testing.T) {
	e := newEnv(t)
	a, b := e.active("a@example.com"), e.active("b@example.com")
	_ = e.svc.StartPhoneVerification(ctx, a, "+447700900123")
	if err := e.svc.VerifyPhone(ctx, a, "123456"); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.StartPhoneVerification(ctx, b, "+447700900123"); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.VerifyPhone(ctx, b, "123456"); !errors.Is(err, app.ErrVerificationFailed) {
		t.Fatalf("must not reveal that the number belongs to someone else: %v", err)
	}
}

func hashOf(tok string) []byte { h := sha256.Sum256([]byte(tok)); return h[:] }

// Changing the target does not dodge the throttle: one account cannot pump SMS to many numbers.
func TestPhoneCodesAreThrottledPerAccountWhateverTheNumber(t *testing.T) {
	e := newEnv(t)
	party := e.active("ada@example.com")
	if err := e.svc.StartPhoneVerification(ctx, party, "+447700900123"); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"+447700900124", "+447700900125", "+447700900123"} {
		if err := e.svc.StartPhoneVerification(ctx, party, n); !errors.Is(err, app.ErrThrottled) {
			t.Fatalf("%s: %v", n, err)
		}
	}
	sent := 0
	for _, c := range e.out.codes {
		if c.Purpose == domain.PurposePhone {
			sent++
		}
	}
	if sent != 1 {
		t.Fatalf("%d SMS sent inside the interval", sent)
	}
}

// A guess that was already hashing when the account locked must not open a session.
func TestACorrectGuessThatRacesTheLockDoesNotSucceed(t *testing.T) {
	e := newEnv(t)
	e.active("ada@example.com")
	inVerify, release := make(chan struct{}), make(chan struct{})
	e.hash.gate = func(password string) {
		if password == pw {
			close(inVerify)
			<-release
		}
	}
	done := make(chan error, 1)
	go func() { _, err := e.svc.Login(ctx, "ada@example.com", pw, "d"); done <- err }()
	<-inVerify // the correct password is mid-hash, the account is not locked yet
	e.hash.gate = nil
	for i := 0; i < domain.MaxFailedAttempts; i++ {
		_, _ = e.svc.Login(ctx, "ada@example.com", "wrong password here", "d")
	}
	close(release)
	if err := <-done; !errors.Is(err, app.ErrInvalidCredentials) {
		t.Fatalf("a login that finished hashing after the lock must be refused: %v", err)
	}
}

func TestVerifyEmailFailsTheSameWayForEveryKindOfAddress(t *testing.T) {
	e := newEnv(t)
	e.active("verified@example.com")
	_ = e.svc.Register(ctx, "pending@example.com")
	closed := e.active("closed@example.com")
	_ = e.svc.Suspend(ctx, closed)
	cur, _ := e.store.GetParty(ctx, closed)
	cl, _ := cur.Close()
	_ = e.store.SaveParty(ctx, cur, cl)
	for _, addr := range []string{"verified@example.com", "closed@example.com", "nobody@example.com", "pending@example.com"} {
		before := e.hash.verifies.Load()
		if err := e.svc.VerifyEmail(ctx, addr, "000000", pw); !errors.Is(err, app.ErrVerificationFailed) {
			t.Fatalf("%s: %v", addr, err)
		}
		if n := e.hash.verifies.Load() - before; n != 1 {
			t.Fatalf("%s: %d hashes; every failure must cost the same", addr, n)
		}
		if err := e.svc.VerifyEmail(ctx, addr, "000000", "short"); !errors.Is(err, domain.ErrWeakPassword) {
			t.Fatalf("%s: the password policy answer must not depend on the account: %v", addr, err)
		}
	}
	if _, err := e.svc.Login(ctx, "closed@example.com", pw, "d"); !errors.Is(err, app.ErrAccountNotActive) && !errors.Is(err, app.ErrInvalidCredentials) {
		t.Fatalf("%v", err)
	}
}

// A mail outage must not cost the user the code they already had.
func TestAFailedResendKeepsThePreviousCodeUsable(t *testing.T) {
	e := newEnv(t)
	_ = e.svc.Register(ctx, "ada@example.com")
	e.clk.Advance(domain.ResendEvery + time.Second)
	e.out.err = errors.New("smtp down")
	e.sec.code.Store("654321") // the replacement that never gets delivered
	_ = e.svc.ResendEmailCode(ctx, "ada@example.com")
	e.out.err = nil
	if err := e.svc.VerifyEmail(ctx, "ada@example.com", "123456", pw); err != nil {
		t.Fatalf("the original code must still work: %v", err)
	}
}

func TestSuspendCanBeRetriedAndStillRevokesSessions(t *testing.T) {
	e := newEnv(t)
	e.active("ada@example.com")
	tk := e.login("ada@example.com")
	// First attempt got as far as the status change; the revoke did not happen.
	_ = e.store.SaveParty(ctx, mustParty(e, tk.Party), mustSuspended(e, tk.Party))
	if err := e.svc.Suspend(ctx, tk.Party); err != nil {
		t.Fatalf("a retry must succeed: %v", err)
	}
	sess, _ := e.store.SessionByAccess(ctx, hashOf(tk.Access))
	if !sess.Revoked() {
		t.Fatal("the retry must still revoke the sessions")
	}
}

func mustParty(e *env, i id.ID) domain.Party { p, _ := e.store.GetParty(ctx, i); return p }
func mustSuspended(e *env, i id.ID) domain.Party {
	s, _ := mustParty(e, i).Suspend()
	return s
}

// A stolen refresh token is caught however many times the legitimate client has rotated since.
func TestReuseOfAnyEarlierRefreshTokenRevokesTheSession(t *testing.T) {
	e := newEnv(t)
	e.active("ada@example.com")
	first := e.login("ada@example.com")
	cur := first
	for i := 0; i < 3; i++ {
		e.clk.Advance(time.Minute)
		next, err := e.svc.Refresh(ctx, cur.Refresh)
		if err != nil {
			t.Fatal(err)
		}
		cur = next
	}
	if _, err := e.svc.Refresh(ctx, first.Refresh); !errors.Is(err, app.ErrSessionInvalid) {
		t.Fatalf("%v", err)
	}
	if _, err := e.svc.Authenticate(ctx, cur.Access); !errors.Is(err, app.ErrSessionInvalid) {
		t.Fatalf("a token spent three rotations ago must still revoke the whole session: %v", err)
	}
}

func TestPasswordResetIsTheWayBackIntoALockedAccount(t *testing.T) {
	e := newEnv(t)
	e.active("ada@example.com")
	old := e.login("ada@example.com")
	for i := 0; i < domain.MaxFailedAttempts; i++ { // an attacker keeps the account locked
		_, _ = e.svc.Login(ctx, "ada@example.com", "wrong password here", "d")
	}
	if _, err := e.svc.Login(ctx, "ada@example.com", pw, "d"); !errors.Is(err, app.ErrInvalidCredentials) {
		t.Fatalf("locked: %v", err)
	}
	e.clk.Advance(domain.ResendEvery + time.Second)
	if err := e.svc.RequestPasswordReset(ctx, "ada@example.com"); err != nil {
		t.Fatal(err)
	}
	last := e.out.codes[len(e.out.codes)-1]
	if last.Purpose != domain.PurposeReset || last.To != "ada@example.com" {
		t.Fatalf("%+v", last)
	}
	if err := e.svc.ResetPassword(ctx, "ada@example.com", "000000", "a brand new passphrase"); !errors.Is(err, app.ErrVerificationFailed) {
		t.Fatalf("%v", err)
	}
	if err := e.svc.ResetPassword(ctx, "ada@example.com", "123456", "short"); !errors.Is(err, domain.ErrWeakPassword) {
		t.Fatalf("%v", err)
	}
	if err := e.svc.ResetPassword(ctx, "ada@example.com", "123456", "a brand new passphrase"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Authenticate(ctx, old.Access); !errors.Is(err, app.ErrSessionInvalid) {
		t.Fatalf("a reset signs every session out: %v", err)
	}
	if _, err := e.svc.Login(ctx, "ada@example.com", pw, "d"); !errors.Is(err, app.ErrInvalidCredentials) {
		t.Fatalf("the old password is gone: %v", err)
	}
	if _, err := e.svc.Login(ctx, "ada@example.com", "a brand new passphrase", "d"); err != nil {
		t.Fatalf("the reset must clear the lockout: %v", err)
	}
	if err := e.svc.ResetPassword(ctx, "ada@example.com", "123456", "another passphrase!"); !errors.Is(err, app.ErrVerificationFailed) {
		t.Fatalf("a reset code is single use: %v", err)
	}
}

func TestPasswordResetDoesNotRevealWhichAddressesExist(t *testing.T) {
	e := newEnv(t)
	e.active("ada@example.com")
	_ = e.svc.Register(ctx, "pending@example.com")
	n := len(e.out.codes)
	for _, addr := range []string{"nobody@example.com", "pending@example.com"} {
		if err := e.svc.RequestPasswordReset(ctx, addr); err != nil {
			t.Fatalf("%s: %v", addr, err)
		}
	}
	if len(e.out.codes) != n {
		t.Fatal("no reset code for an unknown or unverified address")
	}
	for _, addr := range []string{"nobody@example.com", "pending@example.com"} {
		before := e.hash.verifies.Load()
		if err := e.svc.ResetPassword(ctx, addr, "123456", "a brand new passphrase"); !errors.Is(err, app.ErrVerificationFailed) {
			t.Fatalf("%s: %v", addr, err)
		}
		if e.hash.verifies.Load()-before != 1 {
			t.Fatalf("%s: every failure costs one hash", addr)
		}
	}
}

func TestRequestLimitsApplyBySourceAndTargetWithoutRevealingAccounts(t *testing.T) {
	clk := e0Clock()
	e := newEnvWith(t, ratelimit.New(clk))
	src := func(ip string) context.Context { return ratelimit.WithSource(ctx, ip) }
	// Per target: five registrations an hour for one address, from many sources.
	for i := 0; i < 5; i++ {
		if err := e.svc.Register(src("10.0.0."+string(rune('1'+i))), "ada@example.com"); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.svc.Register(src("10.0.0.9"), "ada@example.com"); !errors.Is(err, app.ErrRateLimited) {
		t.Fatalf("%v", err)
	}
	// Per source: one address cannot probe many accounts.
	var limited error
	for i := 0; i < 15 && limited == nil; i++ {
		limited = e.svc.RequestPasswordReset(src("198.51.100.7"), "user"+string(rune('a'+i))+"@example.com")
	}
	if !errors.Is(limited, app.ErrRateLimited) {
		t.Fatalf("a single source must be limited: %v", limited)
	}
	// A limited source can still be a different person: another source is unaffected.
	if err := e.svc.RequestPasswordReset(src("198.51.100.8"), "usera@example.com"); err != nil {
		t.Fatal(err)
	}
}

func TestWrongCodesAreLimitedPerAddress(t *testing.T) {
	clk := e0Clock()
	e := newEnvWith(t, ratelimit.New(clk))
	_ = e.svc.Register(ctx, "ada@example.com")
	hit := false
	for i := 0; i < 40; i++ {
		if err := e.svc.VerifyEmail(ratelimit.WithSource(ctx, "src"+string(rune('A'+i%26))+string(rune('a'+i/26))), "ada@example.com", "000000", pw); errors.Is(err, app.ErrRateLimited) {
			hit = true
			break
		}
	}
	if !hit {
		t.Fatal("guessing codes for one address from many sources must hit the per-address limit")
	}
}

func e0Clock() *clock.Fixed { return clock.NewFixed(time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)) }

// A send that fails must never bring a spent code back: a reset code works once.
func TestAFailedSendNeverRevivesASpentCode(t *testing.T) {
	e := newEnv(t)
	e.active("ada@example.com")
	if err := e.svc.RequestPasswordReset(ctx, "ada@example.com"); err != nil {
		t.Fatal(err)
	}
	used := e.out.codes[len(e.out.codes)-1].Code
	if err := e.svc.ResetPassword(ctx, "ada@example.com", used, "a brand new password"); err != nil {
		t.Fatal(err)
	}
	e.clk.Advance(domain.ResendEvery + time.Second)
	e.sec.code.Store("654321") // the code that never arrives
	e.out.err = errors.New("mail down")
	_ = e.svc.RequestPasswordReset(ctx, "ada@example.com")
	e.out.err = nil
	if err := e.svc.ResetPassword(ctx, "ada@example.com", used, "yet another password"); !errors.Is(err, app.ErrVerificationFailed) {
		t.Fatalf("a spent reset code worked again: %v", err)
	}
}

func mustPartyByEmail(e *env, email string) id.ID {
	e.t.Helper()
	p, err := e.store.GetPartyByEmail(ctx, email)
	if err != nil {
		e.t.Fatal(err)
	}
	return p.ID
}

// While a code is still usable, a resend keeps its guess count.
func TestAResendKeepsTheGuessesOfAUsableCode(t *testing.T) {
	e := newEnv(t)
	_ = e.svc.Register(ctx, "ada@example.com")
	_ = e.svc.VerifyEmail(ctx, "ada@example.com", "000000", pw)
	_ = e.svc.VerifyEmail(ctx, "ada@example.com", "000001", pw)
	e.clk.Advance(domain.ResendEvery + time.Second)
	if err := e.svc.ResendEmailCode(ctx, "ada@example.com"); err != nil {
		t.Fatal(err)
	}
	if ch, _ := e.store.LiveChallenge(ctx, mustPartyByEmail(e, "ada@example.com"), domain.PurposeEmail); ch.Attempts != 2 {
		t.Fatalf("attempts %d, want 2", ch.Attempts)
	}
}

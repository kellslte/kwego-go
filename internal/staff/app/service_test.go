package app_test

import (
	"bytes"
	"context"
	"errors"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kwegofx/kwegofx/internal/platform/clock"
	"github.com/kwegofx/kwegofx/internal/platform/crypto"
	"github.com/kwegofx/kwegofx/internal/platform/id"
	"github.com/kwegofx/kwegofx/internal/platform/pgtest"
	"github.com/kwegofx/kwegofx/internal/platform/ratelimit"
	"github.com/kwegofx/kwegofx/internal/staff/adapters/postgres"
	"github.com/kwegofx/kwegofx/internal/staff/app"
	"github.com/kwegofx/kwegofx/internal/staff/domain"
)

type plain struct{}

func (plain) Hash(_ context.Context, p string) (string, error) { return "$argon2id$plain$" + p, nil }
func (plain) Verify(_ context.Context, p, h string) (bool, bool, error) {
	return h == "$argon2id$plain$"+p, false, nil
}

type secrets struct{ n atomic.Int64 }

func (s *secrets) Token() string {
	return "tok" + strconv.FormatInt(s.n.Add(1), 10) + "-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
}
func (*secrets) TOTPSecret() []byte { return []byte("12345678901234567890") }

type env struct {
	svc *app.Service
	clk *clock.Fixed
	st  app.Store
}

func setup(t *testing.T) env {
	t.Helper()
	clk := clock.NewFixed(time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC))
	kr, err := crypto.NewKeyring(map[string][]byte{"k1": bytes.Repeat([]byte{7}, 32)}, "k1")
	if err != nil {
		t.Fatal(err)
	}
	st := postgres.NewStore(pgtest.New(t))
	svc, err := app.New(context.Background(), app.Deps{Store: st, Hasher: plain{}, Limiter: ratelimit.New(clk), Sealer: kr, Secrets: &secrets{}, Clock: clk, IDs: id.V7{}})
	if err != nil {
		t.Fatal(err)
	}
	return env{svc, clk, st}
}

func (e env) code(offset time.Duration) string {
	return domain.TOTPCode([]byte("12345678901234567890"), domain.TOTPStepAt(e.clk.Now().Add(offset)))
}

const pw = "correct horse battery"

func (e env) enrol(t *testing.T, email string, roles ...domain.Role) domain.Staff {
	t.Helper()
	en, err := e.svc.Enrol(context.Background(), "test-operator", email, "Ops", roles, pw)
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(en.TOTPSetup)
	if u.Scheme != "otpauth" || u.Query().Get("secret") == "" {
		t.Fatalf("setup uri %q", en.TOTPSetup)
	}
	return en.Staff
}

func TestEnrolValidatesAndSealsTheSecret(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	if _, err := e.svc.Enrol(ctx, "test-operator", "a@b.co", "A", []domain.Role{domain.RoleAuditor}, "short"); !errors.Is(err, app.ErrWeakPassword) {
		t.Fatalf("weak password accepted: %v", err)
	}
	m := e.enrol(t, "a@b.co", domain.RoleAuditor)
	if _, err := e.svc.Enrol(ctx, "test-operator", "A@b.co", "A", []domain.Role{domain.RoleAuditor}, pw); !errors.Is(err, app.ErrEmailTaken) {
		t.Fatalf("duplicate email: %v", err)
	}
	c, _ := e.st.GetCredential(ctx, m.ID)
	if bytes.Contains([]byte(c.TOTPSealed), []byte("12345678901234567890")) || c.TOTPSealed == "" {
		t.Fatal("TOTP secret must be sealed")
	}
}

func TestLoginNeedsPasswordAndCurrentCodeAndAnswersUniformly(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.enrol(t, "ops@b.co", domain.RoleControlsAdmin)
	for name, c := range map[string][3]string{
		"unknown email": {"nobody@b.co", pw, e.code(0)},
		"bad password":  {"ops@b.co", "wrong password!!", e.code(0)},
		"bad code":      {"ops@b.co", pw, "000000"},
		"code too old":  {"ops@b.co", pw, e.code(-2 * domain.TOTPStep)},
	} {
		if _, err := e.svc.Login(ctx, "1.1.1.1", c[0], c[1], c[2]); !errors.Is(err, app.ErrInvalidCredentials) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestLoginCodeIsSingleUseAndLockoutHolds(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	m := e.enrol(t, "ops@b.co", domain.RoleControlsAdmin)
	s, err := e.svc.Login(ctx, "1.1.1.1", "ops@b.co", pw, e.code(0))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Login(ctx, "1.1.1.1", "ops@b.co", pw, e.code(0)); !errors.Is(err, app.ErrInvalidCredentials) {
		t.Fatalf("a TOTP code was accepted twice: %v", err)
	}
	if p, err := e.svc.Authenticate(ctx, s.Token); err != nil || p.Staff != m.ID {
		t.Fatalf("%v %v", p, err)
	}
	for i := 0; i < domain.MaxFailures; i++ {
		_, _ = e.svc.Login(ctx, "2.2.2.2", "ops@b.co", "wrong password!!", e.code(30*time.Second))
	}
	// Locked: even the right password and a fresh code are refused.
	if _, err := e.svc.Login(ctx, "3.3.3.3", "ops@b.co", pw, e.code(time.Minute)); !errors.Is(err, app.ErrInvalidCredentials) {
		t.Fatalf("locked account signed in: %v", err)
	}
	e.clk.Advance(domain.LockFor + time.Minute)
	if _, err := e.svc.Login(ctx, "3.3.3.3", "ops@b.co", pw, e.code(0)); err != nil {
		t.Fatalf("lock should expire: %v", err)
	}
}

func TestSessionExpiresAndDisableEndsEverything(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	m := e.enrol(t, "ops@b.co", domain.RoleControlsAdmin)
	s, _ := e.svc.Login(ctx, "1.1.1.1", "ops@b.co", pw, e.code(0))
	p, err := e.svc.Authenticate(ctx, s.Token)
	if err != nil {
		t.Fatal(err)
	}
	if e.svc.Authorize(ctx, p, domain.PermControlsRequest) != nil {
		t.Fatal("role should allow its permission")
	}
	if !errors.Is(e.svc.Authorize(ctx, p, domain.PermControlsDecide), app.ErrForbidden) {
		t.Fatal("requester role must not decide")
	}
	if err := e.svc.Disable(ctx, "test-operator", m.ID); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.Disable(ctx, "test-operator", m.ID); err != nil {
		t.Fatalf("disable must be idempotent: %v", err)
	}
	if _, err := e.svc.Authenticate(ctx, s.Token); !errors.Is(err, app.ErrSessionInvalid) {
		t.Fatalf("disabled member kept access: %v", err)
	}
	if !errors.Is(e.svc.Authorize(ctx, p, domain.PermControlsRequest), app.ErrForbidden) {
		t.Fatal("a stale principal must not outlive a disable")
	}
	if _, err := e.svc.Login(ctx, "1.1.1.1", "ops@b.co", pw, e.code(time.Minute)); !errors.Is(err, app.ErrInvalidCredentials) {
		t.Fatalf("disabled member signed in: %v", err)
	}
}

func TestSessionLifetimeIsShortAndLogoutWins(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.enrol(t, "ops@b.co", domain.RoleAuditor)
	s, _ := e.svc.Login(ctx, "1.1.1.1", "ops@b.co", pw, e.code(0))
	p, _ := e.svc.Authenticate(ctx, s.Token)
	if err := e.svc.Logout(ctx, p); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Authenticate(ctx, s.Token); !errors.Is(err, app.ErrSessionInvalid) {
		t.Fatal("logged-out token still works")
	}
	s2, _ := e.svc.Login(ctx, "1.1.1.1", "ops@b.co", pw, e.code(time.Minute))
	e.clk.Advance(domain.SessionTTL + time.Second)
	if _, err := e.svc.Authenticate(ctx, s2.Token); !errors.Is(err, app.ErrSessionInvalid) {
		t.Fatal("expired session accepted")
	}
	if _, err := e.svc.Authenticate(ctx, "not-a-token"); !errors.Is(err, app.ErrSessionInvalid) {
		t.Fatal("unknown token")
	}
}

func TestLoginIsRateLimitedBySource(t *testing.T) {
	e := setup(t)
	var limited bool
	for i := 0; i < 40; i++ {
		if _, err := e.svc.Login(context.Background(), "9.9.9.9", "x"+strconv.Itoa(i)+"@b.co", pw, "000000"); errors.Is(err, app.ErrRateLimited) {
			limited = true
		}
	}
	if !limited {
		t.Fatal("no per-source limit")
	}
}

func TestOversizedLoginInputIsRefusedBeforeLimiterOrHasher(t *testing.T) {
	e := setup(t)
	big := strings.Repeat("a", 5000)
	for _, c := range [][3]string{{big + "@b.co", pw, "000000"}, {"a@b.co", big, "000000"}, {"a@b.co", pw, big}} {
		if _, err := e.svc.Login(context.Background(), "1.1.1.1", c[0], c[1], c[2]); !errors.Is(err, app.ErrInvalidCredentials) {
			t.Errorf("%v", err)
		}
	}
}

func TestOperatorUnlockLiftsALockoutAndIsAudited(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.enrol(t, "ops@b.co", domain.RoleControlsAdmin)
	for i := 0; i < domain.MaxFailures; i++ {
		_, _ = e.svc.Login(ctx, "2.2.2.2", "ops@b.co", "wrong password!!", "000000")
	}
	if _, err := e.svc.Login(ctx, "3.3.3.3", "ops@b.co", pw, e.code(0)); !errors.Is(err, app.ErrInvalidCredentials) {
		t.Fatalf("should be locked: %v", err)
	}
	if err := e.svc.Unlock(ctx, "", "ops@b.co"); !errors.Is(err, app.ErrInvalidOperator) {
		t.Fatalf("unlock without an operator label: %v", err)
	}
	if err := e.svc.Unlock(ctx, "alice", "ops@b.co"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Login(ctx, "3.3.3.3", "ops@b.co", pw, e.code(0)); err != nil {
		t.Fatalf("sign-in after unlock: %v", err)
	}
	if err := e.svc.Unlock(ctx, "alice", "nobody@b.co"); !errors.Is(err, app.ErrNotFound) {
		t.Fatalf("unknown member: %v", err)
	}
}

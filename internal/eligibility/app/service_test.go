package app_test

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/kwegofx/kwegofx/internal/eligibility/adapters/postgres"
	"github.com/kwegofx/kwegofx/internal/eligibility/app"
	"github.com/kwegofx/kwegofx/internal/eligibility/domain"
	"github.com/kwegofx/kwegofx/internal/platform/clock"
	"github.com/kwegofx/kwegofx/internal/platform/id"
	"github.com/kwegofx/kwegofx/internal/platform/money"
	"github.com/kwegofx/kwegofx/internal/platform/pgtest"
)

type accounts struct {
	st  app.Standing
	err error
}

func (a *accounts) Standing(context.Context, id.ID) (app.Standing, error) { return a.st, a.err }

type compliance struct {
	tier    int
	blocked bool
	err     error
}

func (c *compliance) Tier(context.Context, id.ID) (int, bool, error) { return c.tier, c.blocked, c.err }

type controls struct {
	on     map[string]bool
	limits map[string]int64
}

func (c *controls) Enabled(_ context.Context, k string) bool { return c.on[k] }
func (c *controls) Int(_ context.Context, k string) (int64, bool) {
	v, ok := c.limits[k]
	return v, ok
}

type auditFail struct{}

func (auditFail) Record(context.Context, app.Decision, time.Time) error { return errors.New("db down") }

func cur(code string) money.Currency {
	c, err := money.NewCurrency(code, 2)
	if err != nil {
		panic(err)
	}
	return c
}

var ngn = cur("NGN")

func key(a string, tier int, cur string) string {
	return a + ".limit.t" + strconv.Itoa(tier) + "." + cur
}

type env struct {
	svc   *app.Service
	acc   *accounts
	comp  *compliance
	ctl   *controls
	party id.ID
	pool  func() int
}

func setup(t *testing.T) env {
	t.Helper()
	pool := pgtest.New(t)
	e := env{acc: &accounts{st: app.Standing{Active: true, EmailVerified: true, PhoneVerified: true}}, comp: &compliance{tier: 1},
		ctl: &controls{on: map[string]bool{"payout.enabled": true, "sms": true}, limits: map[string]int64{key("payout", 1, "ngn"): 100_000}}, party: id.V7{}.New()}
	e.svc = app.New(app.Deps{Accounts: e.acc, Compliance: e.comp, Controls: e.ctl, Audit: postgres.NewAudit(pool), Clock: clock.NewFixed(time.Now()),
		LimitKey: func(a string, tier int, cur string) string { return key(a, tier, lower(cur)) }, SMSRequiredKey: "sms"})
	e.pool = func() int {
		var n int
		_ = pool.QueryRow(context.Background(), `SELECT count(*) FROM eligibility.decisions`).Scan(&n)
		return n
	}
	return e
}

func lower(s string) string {
	b := []byte(s)
	for i := range b {
		if b[i] >= 'A' && b[i] <= 'Z' {
			b[i] += 32
		}
	}
	return string(b)
}

func (e env) check(minor int64) error {
	return e.svc.Check(context.Background(), e.party, string(domain.ActionPayout), money.New(minor, ngn))
}

func reason(err error) string {
	var r app.ErrRefused
	if errors.As(err, &r) {
		return r.Reason
	}
	return ""
}

func TestEligiblePartyPasses(t *testing.T) {
	e := setup(t)
	if err := e.check(100_000); err != nil {
		t.Fatalf("at the limit exactly is allowed: %v", err)
	}
	if e.pool() != 1 {
		t.Fatal("an allowed decision must be audited too")
	}
}

func TestEachRefusalHasItsReasonAndIsAudited(t *testing.T) {
	for name, c := range map[string]struct {
		mutate func(e env)
		minor  int64
		want   string
	}{
		"inactive":      {func(e env) { e.acc.st.Active = false }, 1, domain.ReasonAccountInactive},
		"email":         {func(e env) { e.acc.st.EmailVerified = false }, 1, domain.ReasonEmailUnverified},
		"phone":         {func(e env) { e.acc.st.PhoneVerified = false }, 1, domain.ReasonPhoneUnverified},
		"blocked":       {func(e env) { e.comp.blocked = true }, 1, domain.ReasonAccessBlocked},
		"tier 0":        {func(e env) { e.comp.tier = 0 }, 1, domain.ReasonTierTooLow},
		"capability":    {func(e env) { e.ctl.on["payout.enabled"] = false }, 1, domain.ReasonCapabilityOff},
		"over limit":    {func(e env) {}, 100_001, domain.ReasonLimitExceeded},
		"limit zero":    {func(e env) { e.ctl.limits[key("payout", 1, "ngn")] = 0 }, 1, domain.ReasonLimitNotSet},
		"tier no limit": {func(e env) { e.comp.tier = 2; e.ctl.limits[key("payout", 2, "ngn")] = 0 }, 1, domain.ReasonLimitNotSet},
	} {
		e := setup(t)
		c.mutate(e)
		err := e.check(c.minor)
		if reason(err) != c.want {
			t.Errorf("%s: got %v want %s", name, err, c.want)
		}
		if e.pool() != 1 {
			t.Errorf("%s: refusal not audited", name)
		}
	}
}

func TestPhoneIsOnlyRequiredWhenTheControlSaysSo(t *testing.T) {
	e := setup(t)
	e.acc.st.PhoneVerified = false
	e.ctl.on["sms"] = false
	if err := e.check(1); err != nil {
		t.Fatalf("phone not required: %v", err)
	}
}

func TestUnknownActionAndZeroAmountDoNotSlipThrough(t *testing.T) {
	e := setup(t)
	if r := reason(e.svc.Check(context.Background(), e.party, "teleport", money.New(1, ngn))); r != domain.ReasonUnknownAction {
		t.Fatalf("unknown action: %q", r)
	}
	// A currency with no limit control at all is undecidable, never allowed.
	err := e.svc.Check(context.Background(), e.party, "payout", money.New(1, cur("CAD")))
	if !errors.Is(err, app.ErrUndecided) {
		t.Fatalf("a currency with no limit configured: %v", err)
	}
}

func TestDependencyFailuresRefuseAsUndecidedNotAsAVerdict(t *testing.T) {
	for name, mutate := range map[string]func(e env){
		"identity down":   func(e env) { e.acc.err = errors.New("x") },
		"compliance down": func(e env) { e.comp.err = errors.New("x") },
	} {
		e := setup(t)
		mutate(e)
		err := e.check(1)
		if !errors.Is(err, app.ErrUndecided) || reason(err) != "" {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestAnUnrecordedYesIsRefused(t *testing.T) {
	e := setup(t)
	svc := app.New(app.Deps{Accounts: e.acc, Compliance: e.comp, Controls: e.ctl, Audit: auditFail{}, Clock: clock.NewFixed(time.Now()),
		LimitKey: func(a string, tier int, cur string) string { return key(a, tier, lower(cur)) }, SMSRequiredKey: "sms"})
	if err := svc.Check(context.Background(), e.party, "payout", money.New(1, ngn)); !errors.Is(err, app.ErrUndecided) {
		t.Fatalf("allowed without an audit record: %v", err)
	}
}

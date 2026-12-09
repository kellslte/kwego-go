package httpprovider_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kwegofx/kwegofx/internal/payout/adapters/provider/httpprovider"
	sb "github.com/kwegofx/kwegofx/internal/payout/adapters/provider/httpprovider/sandbox"
	"github.com/kwegofx/kwegofx/internal/payout/app"
	"github.com/kwegofx/kwegofx/internal/payout/providertest"
	"github.com/kwegofx/kwegofx/internal/platform/clock"
	"github.com/kwegofx/kwegofx/internal/platform/money"
)

var (
	secret = []byte("0123456789abcdef-sandbox-secret")
	gbp, _ = money.NewCurrency("GBP", 2)
	now    = time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
)

// sandbox is the shared sandbox server behind a real listener.
type sandbox struct {
	*sb.Server
	URL string
}

func newSandbox(t *testing.T) *sandbox {
	t.Helper()
	inner := sb.New("kwego", secret)
	ts := httptest.NewServer(inner)
	t.Cleanup(ts.Close)
	return &sandbox{Server: inner, URL: ts.URL}
}

func client(t *testing.T, s *sandbox, mut ...func(*httpprovider.Config)) *httpprovider.Client {
	t.Helper()
	cfg := httpprovider.Config{
		Name: "reference", BaseURL: s.URL, AllowInsecure: true, Dialect: httpprovider.Reference{},
		Auth: httpprovider.HMACAuth{KeyID: "kwego", Secret: secret, Clock: clock.NewFixed(now)},
	}
	for _, m := range mut {
		m(&cfg)
	}
	c, err := httpprovider.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func req(account string) app.SubmitRequest {
	return app.SubmitRequest{ClaimKey: "kwego-po-test-" + account, Amount: money.New(1250, gbp),
		Destination: app.Destination{BankCode: "000000", AccountNumber: account, AccountName: "Jane Q Customer", Country: "GB"}}
}

// The shared contract every provider adapter and fake must pass.
func TestReferenceDialectPassesProviderContract(t *testing.T) {
	providertest.Run(t, func(t *testing.T) app.PayoutProvider { return client(t, newSandbox(t)) })
}

func TestSubmitSendsTheClaimKeyAsIdempotencyKeyAndRepeatsPayOnce(t *testing.T) {
	s := newSandbox(t)
	c := client(t, s)
	r := req("12345678")
	first, err := c.Submit(context.Background(), r)
	if err != nil || first.Outcome != app.Accepted || first.Reference != "po_1" {
		t.Fatalf("%+v %v", first, err)
	}
	for i := 0; i < 3; i++ {
		again, err := c.Submit(context.Background(), r)
		if err != nil || again.Reference != first.Reference {
			t.Fatalf("%+v %v", again, err)
		}
	}
	if s.Posts() != 1 {
		t.Fatalf("the provider created %d payouts", s.Posts())
	}
}

func TestLookupMapsProviderStatuses(t *testing.T) {
	s := newSandbox(t)
	c := client(t, s)
	r := req("12345678")
	_, _ = c.Submit(context.Background(), r)
	for status, want := range map[string]app.LookupStatus{"pending": app.LookupPending, "processing": app.LookupPending, "paid": app.LookupSettled, "failed": app.LookupFailed, "mystery": app.LookupUnknown} {
		s.Set(r.ClaimKey, status)
		got, err := c.Lookup(context.Background(), r.ClaimKey)
		if err != nil || got.Status != want {
			t.Errorf("%s: %+v %v", status, got, err)
		}
	}
	s.Set(r.ClaimKey, "failed")
	if got, _ := c.Lookup(context.Background(), r.ClaimKey); got.Code != "bank_rejected" {
		t.Errorf("a clean code survives: %q", got.Code)
	}
}

// Everything that is not a certain answer must be Unknown, and Unknown is never an error the
// service can mistake for a refusal.
func TestUncertainAnswersAreUnknown(t *testing.T) {
	s := newSandbox(t)
	for _, acct := range []string{"SERVER5XX", "GARBAGE", "NOREF", "REDIRECT", "HUGE"} {
		c := client(t, s, func(c *httpprovider.Config) { c.MaxResponse = 1 << 20 })
		res, _ := c.Submit(context.Background(), req(acct))
		if res.Outcome != app.Unknown {
			t.Errorf("%s: outcome %v, want Unknown", acct, res.Outcome)
		}
	}
	if s.Redirected() != 0 {
		t.Error("a redirect was followed")
	}
	// An oversized body is an error, not a parse attempt.
	if _, err := client(t, s).Submit(context.Background(), req("HUGE")); err == nil || !strings.Contains(err.Error(), "too large") {
		t.Errorf("oversized response: %v", err)
	}
	// A slow provider: the caller's deadline ends the call, and the result is Unknown.
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if res, err := client(t, s).Submit(ctx, req("SLOW")); err == nil || res.Outcome != app.Unknown {
		t.Errorf("timeout: %+v %v", res, err)
	}
	// Bad credentials are not a payout decision either.
	bad := client(t, s, func(c *httpprovider.Config) {
		c.Auth = httpprovider.HMACAuth{KeyID: "kwego", Secret: []byte("another-secret-entirely-1"), Clock: clock.NewFixed(now)}
	})
	if res, _ := bad.Submit(context.Background(), req("12345678")); res.Outcome != app.Unknown {
		t.Errorf("401: outcome %v", res.Outcome)
	}
	if s.Posts() != 0 {
		t.Fatalf("an uncertain path created %d payouts", s.Posts())
	}
}

func TestRejectionIsDefinitiveAndItsCodeIsSanitised(t *testing.T) {
	res, err := client(t, newSandbox(t)).Submit(context.Background(), req("REJECT01"))
	if err != nil || res.Outcome != app.Rejected {
		t.Fatalf("%+v %v", res, err)
	}
	if res.Code != "provider_rejected" || strings.Contains(res.Code, "Smith") {
		t.Fatalf("raw provider text leaked: %q", res.Code)
	}
}

func TestErrorsCarryNoPersonalData(t *testing.T) {
	s := newSandbox(t)
	for _, acct := range []string{"SERVER5XX", "SLOW"} {
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		_, err := client(t, s).Submit(ctx, req(acct))
		cancel()
		if err == nil {
			t.Fatalf("%s: expected an error", acct)
		}
		for _, pii := range []string{"Jane", "Customer", acct, "000000", "127.0.0.1", "/v1/payouts"} {
			if strings.Contains(err.Error(), pii) {
				t.Errorf("%s: error %q leaks %q", acct, err, pii)
			}
		}
	}
}

func TestConfigurationFailsClosed(t *testing.T) {
	ok := httpprovider.Config{Name: "p", BaseURL: "https://api.example.com/v1", Dialect: httpprovider.Reference{},
		Auth: httpprovider.HMACAuth{KeyID: "k", Secret: secret, Clock: clock.NewFixed(now)}}
	if _, err := httpprovider.New(ok); err != nil {
		t.Fatal(err)
	}
	mut := map[string]func(c *httpprovider.Config){
		"plain http": func(c *httpprovider.Config) { c.BaseURL = "http://api.example.com" },
		"insecure to a remote host": func(c *httpprovider.Config) {
			c.BaseURL, c.AllowInsecure = "http://10.0.0.5", true // the loopback rule holds at the client, not only in config
		},
		"credentials":      func(c *httpprovider.Config) { c.BaseURL = "https://user:pass@api.example.com" },
		"query string":     func(c *httpprovider.Config) { c.BaseURL = "https://api.example.com?key=1" },
		"no host":          func(c *httpprovider.Config) { c.BaseURL = "https:///x" },
		"no name":          func(c *httpprovider.Config) { c.Name = "" },
		"no dialect":       func(c *httpprovider.Config) { c.Dialect = nil },
		"no authenticator": func(c *httpprovider.Config) { c.Auth = nil },
	}
	for name, m := range mut {
		c := ok
		m(&c)
		if _, err := httpprovider.New(c); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	// A short secret is refused at call time, not silently used.
	weak := ok
	weak.Auth = httpprovider.HMACAuth{KeyID: "k", Secret: []byte("short"), Clock: clock.NewFixed(now)}
	c, _ := httpprovider.New(weak)
	if res, err := c.Submit(context.Background(), req("12345678")); err == nil || res.Outcome != app.Unknown {
		t.Errorf("weak secret: %+v %v", res, err)
	}
}

func TestWebhookVerifier(t *testing.T) {
	body := []byte(`{"reference":"kwego-po-1","status":"paid","id":"po_1"}`)
	v := httpprovider.WebhookVerifier{Secrets: [][]byte{secret, []byte("rotated-secret-0123456789")}, Clock: clock.NewFixed(now)}
	if err := v.Verify(httpprovider.SignWebhook(secret, now, body), body); err != nil {
		t.Fatalf("valid: %v", err)
	}
	if err := v.Verify(httpprovider.SignWebhook([]byte("rotated-secret-0123456789"), now, body), body); err != nil {
		t.Fatalf("a rotated secret must also verify: %v", err)
	}
	cases := map[string]func() (http.Header, []byte){
		"tampered body": func() (http.Header, []byte) {
			return httpprovider.SignWebhook(secret, now, body), []byte(`{"reference":"kwego-po-1","status":"paid","id":"po_2"}`)
		},
		"wrong secret": func() (http.Header, []byte) {
			return httpprovider.SignWebhook([]byte("not-the-secret-at-all-1234"), now, body), body
		},
		"old (replay)": func() (http.Header, []byte) { return httpprovider.SignWebhook(secret, now.Add(-time.Hour), body), body },
		"future":       func() (http.Header, []byte) { return httpprovider.SignWebhook(secret, now.Add(time.Hour), body), body },
		"no headers":   func() (http.Header, []byte) { return http.Header{}, body },
		"garbage signature": func() (http.Header, []byte) {
			h := httpprovider.SignWebhook(secret, now, body)
			h.Set("X-Signature", "v1=zz")
			return h, body
		},
		"wrong scheme": func() (http.Header, []byte) {
			h := httpprovider.SignWebhook(secret, now, body)
			h.Set("X-Signature", strings.Replace(h.Get("X-Signature"), "v1=", "v0=", 1))
			return h, body
		},
	}
	for name, f := range cases {
		h, b := f()
		if err := v.Verify(h, b); !errors.Is(err, httpprovider.ErrBadSignature) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// A secret list with only weak entries verifies nothing.
	weak := httpprovider.WebhookVerifier{Secrets: [][]byte{[]byte("short")}, Clock: clock.NewFixed(now)}
	if err := weak.Verify(httpprovider.SignWebhook([]byte("short"), now, body), body); err == nil {
		t.Error("a short secret verified")
	}
}

func TestReferenceEventParsing(t *testing.T) {
	d := httpprovider.Reference{}
	ev, err := d.ParseEvent([]byte(`{"reference":"kwego-po-1","status":"paid","id":"po_9"}`))
	if err != nil || !ev.Settled || ev.ClaimKey != "kwego-po-1" || ev.Reference != "po_9" || ev.Provider != "" {
		t.Fatalf("%+v %v", ev, err)
	}
	ev, err = d.ParseEvent([]byte(`{"reference":"kwego-po-1","status":"failed","code":"bank_rejected"}`))
	if err != nil || ev.Settled || ev.Code != "bank_rejected" {
		t.Fatalf("%+v %v", ev, err)
	}
	if ev, err := d.ParseEvent([]byte(`{"reference":"x","status":"failed","code":"Insufficient funds for John Doe acct 0123456789"}`)); err != nil || ev.Code != "provider_failed" {
		t.Fatalf("raw provider text must never become a stored code: %q %v", ev.Code, err)
	}
	if _, err := d.ParseEvent([]byte(`{"reference":"x","status":"paid"}`)); !errors.Is(err, httpprovider.ErrBadEvent) {
		t.Fatalf("a settlement without the provider's id is not proof: %v", err)
	}
	if _, err := d.ParseEvent([]byte(`{"reference":"x","status":"processing"}`)); !errors.Is(err, httpprovider.ErrIgnoreEvent) {
		t.Fatalf("%v", err)
	}
	for _, bad := range []string{`{`, `{"status":"paid"}`, `{"reference":"x","status":"refunded"}`} {
		if _, err := d.ParseEvent([]byte(bad)); !errors.Is(err, httpprovider.ErrBadEvent) {
			t.Errorf("%s: %v", bad, err)
		}
	}
}

// sloppy is a badly written dialect: it calls every error status a definitive rejection.
type sloppy struct{ httpprovider.Reference }

func (sloppy) ParseSubmit(status int, _ []byte) app.SubmitResult {
	if status >= 300 {
		return app.SubmitResult{Outcome: app.Rejected, Code: "oops"}
	}
	return app.SubmitResult{Outcome: app.Accepted} // and accepts without naming anything
}

func (sloppy) ParseLookup(status int, _ []byte) app.LookupResult {
	return app.LookupResult{Status: app.LookupFailed, Code: "Raw Text With PII"}
}

// The client is the safety net under every dialect: a provider integration written in a
// hurry must still be unable to turn an outage into a refund.
func TestTheClientOverridesASloppyDialect(t *testing.T) {
	s := newSandbox(t)
	c := client(t, s, func(c *httpprovider.Config) { c.Dialect = sloppy{} })
	for _, acct := range []string{"SERVER5XX", "REDIRECT"} {
		if res, err := c.Submit(context.Background(), req(acct)); res.Outcome != app.Unknown || err == nil {
			t.Errorf("%s: %+v %v", acct, res, err)
		}
	}
	if res, _ := c.Submit(context.Background(), req("12345678")); res.Outcome != app.Unknown {
		t.Errorf("an acceptance with no reference: %+v", res)
	}
	_, _ = client(t, s).Submit(context.Background(), req("12345678"))
	got, _ := c.Lookup(context.Background(), req("12345678").ClaimKey)
	if got.Status != app.LookupFailed || got.Code != "provider_failed" {
		t.Errorf("an unclean lookup code must be replaced: %+v", got)
	}
}

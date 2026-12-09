package bootstrap_test

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kwegofx/kwegofx/internal/bootstrap"
	ledgerpg "github.com/kwegofx/kwegofx/internal/ledger/adapters/postgres"
	ledgerapp "github.com/kwegofx/kwegofx/internal/ledger/app"
	"github.com/kwegofx/kwegofx/internal/payout/adapters/postgres"
	"github.com/kwegofx/kwegofx/internal/payout/adapters/provider/httpprovider"
	"github.com/kwegofx/kwegofx/internal/payout/adapters/provider/httpprovider/sandbox"
	"github.com/kwegofx/kwegofx/internal/payout/app"
	"github.com/kwegofx/kwegofx/internal/payout/domain"
	"github.com/kwegofx/kwegofx/internal/platform/clock"
	"github.com/kwegofx/kwegofx/internal/platform/id"
	"github.com/kwegofx/kwegofx/internal/platform/metrics"
	"github.com/kwegofx/kwegofx/internal/platform/money"
	"github.com/kwegofx/kwegofx/internal/platform/pgtest"
)

type quotes struct{ q app.Quote }

func (s quotes) Get(context.Context, id.ID) (app.Quote, error) { return s.q, nil }

type bens struct{ b app.Beneficiary }

func (s bens) Get(context.Context, id.ID) (app.Beneficiary, error) { return s.b, nil }

type allow struct{}

func (allow) Check(context.Context, id.ID, string, money.Money) error { return nil }

// The whole path, with every real piece except the outside world: config from the
// environment, the real Postgres database and ledger, the real HTTP provider client
// talking to the sandbox, a signed webhook through the real handler, and the audit job.
func TestEndToEndPayoutThroughRealPieces(t *testing.T) {
	var (
		ctx    = context.Background()
		gbp, _ = money.NewCurrency("GBP", 2)
		now    = time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
		clk    = clock.NewFixed(now)
		apiKey = []byte("e2e-api-secret-0123456789")
		hook   = []byte("e2e-webhook-secret-0123456789")
	)
	pool := pgtest.New(t)
	prov := sandbox.New("kwego", apiKey)
	srv := httptest.NewServer(prov)
	t.Cleanup(srv.Close)

	// Ledger accounts and a funded customer.
	lsvc := ledgerapp.NewService(ledgerpg.NewStore(pool), id.V7{})
	party, ids := id.V7{}.New(), id.V7{}
	open := func(p *id.ID, k ledgerapp.AccountKind, label string, floor int64) id.ID {
		a, err := lsvc.OpenAccount(ctx, p, k, gbp, label, floor)
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	wallet := open(&party, ledgerapp.CustomerWallet, "", 0)
	// The platform accounts are NOT opened here: bootstrap provisions them, and refuses readiness until then.
	src := open(nil, ledgerapp.EquityOpening, "", -1<<60)
	if _, _, err := lsvc.PostJournal(ctx, ledgerapp.PostJournal{Key: "seed", Kind: "seed", RefType: "seed", RefID: ids.New(),
		Legs: []ledgerapp.Leg{{Account: src, Amount: money.New(-10_000, gbp)}, {Account: wallet, Amount: money.New(10_000, gbp)}}}); err != nil {
		t.Fatal(err)
	}
	bal := func(a id.ID) int64 {
		m, err := lsvc.Balance(ctx, a)
		if err != nil {
			t.Fatal(err)
		}
		return m.Minor()
	}

	cfg, err := bootstrap.LoadConfig(env(map[string]string{
		"KWEGO_DATABASE_URL": "unused-in-this-test", "KWEGO_PROVIDERS": "reference", "KWEGO_PAYOUT_CURRENCIES": "GBP:2",
		"KWEGO_PROVIDER_REFERENCE_BASE_URL": srv.URL, "KWEGO_PROVIDER_REFERENCE_KEY_ID": "kwego",
		"KWEGO_PROVIDER_REFERENCE_SECRET": string(apiKey), "KWEGO_PROVIDER_REFERENCE_WEBHOOK_SECRETS": string(hook),
		"KWEGO_PROVIDER_REFERENCE_ALLOW_INSECURE": "true",
	}))
	if err != nil {
		t.Fatal(err)
	}
	ben := app.Beneficiary{ID: ids.New(), Party: party, Verified: true,
		Destination: app.Destination{BankCode: "000000", AccountNumber: "12345678", AccountName: "A Person", Country: "GB"}}
	quote := app.Quote{ID: ids.New(), Party: party, Beneficiary: ben.ID, Amount: money.New(2000, gbp), Fee: money.New(75, gbp),
		Provider: "reference", ExpiresAt: now.Add(10 * time.Minute)}
	payout, err := bootstrap.BuildPayout(pool, cfg, bootstrap.Ports{Quotes: quotes{quote}, Beneficiaries: bens{ben}, Eligibility: allow{}},
		slog.New(slog.DiscardHandler), clk)
	if err != nil {
		t.Fatal(err)
	}
	if err := payout.Ready(ctx); err == nil {
		t.Fatal("an enabled provider with no platform accounts must not be ready")
	}
	for i := 0; i < 2; i++ { // idempotent: a second run opens nothing and fails nothing
		if err := payout.Provision(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if err := payout.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	clearing, err := lsvc.FindAccount(ctx, nil, ledgerapp.ProviderClearing, "GBP", "reference")
	if err != nil {
		t.Fatal(err)
	}
	fees, err := lsvc.FindAccount(ctx, nil, ledgerapp.FeeRevenue, "GBP", "")
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	payout.Webhooks.Register(mux)

	// Request and submit: money is reserved first, then the provider is called, once.
	p, err := payout.Service.RequestPayout(ctx, party, quote.ID)
	if err != nil || p.State != domain.Reserved {
		t.Fatalf("%v %s", err, p.State)
	}
	if bal(wallet) != 10_000-2075 {
		t.Fatalf("reserve debited %d", 10_000-bal(wallet))
	}
	if err := payout.Service.SubmitPayout(ctx, p.ID); err != nil {
		t.Fatal(err)
	}
	if prov.Posts() != 1 {
		t.Fatalf("provider created %d payouts", prov.Posts())
	}

	webhook := func(provider string, secret []byte, body string) int {
		r := httptest.NewRequestWithContext(context.Background(), "POST", "/webhooks/payouts/"+provider, strings.NewReader(body))
		for k, v := range httpprovider.SignWebhook(secret, now, []byte(body)) {
			r.Header[k] = v
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		return w.Code
	}
	accepted, err := postgres.NewRepository(pool).Get(ctx, p.ID)
	if err != nil || accepted.ProviderRef == "" {
		t.Fatalf("%v", err)
	}
	paid := `{"reference":"` + p.ClaimKey + `","status":"paid","id":"` + accepted.ProviderRef + `"}`
	// A signed settlement naming a different provider id contradicts the acceptance: held for a human.
	if code := webhook("reference", hook, `{"reference":"`+p.ClaimKey+`","status":"paid","id":"someone-elses"}`); code != 202 {
		t.Fatalf("mismatched reference: %d", code)
	}

	// A forged event changes nothing.
	if code := webhook("reference", []byte("not-the-webhook-secret-123"), paid); code != 401 {
		t.Fatalf("forged webhook: %d", code)
	}
	// The real one settles: provider's share to clearing, the fee to revenue.
	if code := webhook("reference", hook, paid); code != 204 {
		t.Fatalf("webhook: %d", code)
	}
	if code := webhook("reference", hook, paid); code != 204 { // providers retry; a duplicate is a no-op
		t.Fatalf("duplicate webhook: %d", code)
	}
	if bal(clearing) != 2000 || bal(fees) != 75 || bal(wallet) != 10_000-2075 {
		t.Fatalf("clearing=%d fees=%d wallet=%d", bal(clearing), bal(fees), bal(wallet))
	}

	// The audit job reconciles it and exports a clean gauge.
	clk.Advance(time.Hour)
	reg := metrics.New()
	for _, j := range payout.Jobs(cfg, reg, clk) {
		if j.Name == "payout_audit" {
			if err := j.Run(ctx); err != nil {
				t.Fatal(err)
			}
		}
	}
	txt := reg.Text()
	if !strings.Contains(txt, "payout_audit_checked 1") || !strings.Contains(txt, "payout_audit_discrepancies 0") {
		t.Fatalf("audit metrics:\n%s", txt)
	}
}

// With no providers and no ports configured the service starts and fails closed.
func TestAnUnconfiguredBuildFailsClosedButHeals(t *testing.T) {
	pool := pgtest.New(t)
	cfg, _ := bootstrap.LoadConfig(env(map[string]string{"KWEGO_DATABASE_URL": "x"}))
	p, err := bootstrap.BuildPayout(pool, cfg, bootstrap.Ports{}, slog.New(slog.DiscardHandler), clock.System{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Service.RequestPayout(context.Background(), id.V7{}.New(), id.V7{}.New()); err == nil {
		t.Fatal("a payout was requested with nothing wired")
	}
	if r := p.Service.Sweep(context.Background()); r.Errors != 0 {
		t.Fatalf("an empty database sweeps cleanly: %+v", r)
	}
	if code := func() int {
		mux := http.NewServeMux()
		p.Webhooks.Register(mux)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequestWithContext(context.Background(), "POST", "/webhooks/payouts/reference", strings.NewReader("{}")))
		return w.Code
	}(); code != 404 {
		t.Fatalf("an unconfigured provider has no webhook endpoint: %d", code)
	}
}

// A port that is not wired must never look like a customer-level refusal: the sweeper
// resuming an existing payout while quotes are unwired must not reject it as expired.
func TestUnwiredQuotesNeverRejectAnExistingPayout(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.New(t)
	cfg, err := bootstrap.LoadConfig(env(map[string]string{
		"KWEGO_DATABASE_URL": "x", "KWEGO_PROVIDERS": "reference", "KWEGO_PAYOUT_CURRENCIES": "GBP:2",
		"KWEGO_PROVIDER_REFERENCE_BASE_URL": "http://127.0.0.1:1", "KWEGO_PROVIDER_REFERENCE_KEY_ID": "k",
		"KWEGO_PROVIDER_REFERENCE_SECRET": "0123456789abcdef", "KWEGO_PROVIDER_REFERENCE_WEBHOOK_SECRETS": "0123456789abcdef", // gitleaks:allow (dummy test secrets)
		"KWEGO_PROVIDER_REFERENCE_ALLOW_INSECURE": "true",
	}))
	if err != nil {
		t.Fatal(err)
	}
	p, err := bootstrap.BuildPayout(pool, cfg, bootstrap.Ports{}, slog.New(slog.DiscardHandler), clock.System{})
	if err != nil {
		t.Fatal(err)
	}
	gbp, _ := money.NewCurrency("GBP", 2)
	ids := id.V7{}
	row, err := domain.New(ids.New(), ids.New(), ids.New(), ids.New(), money.New(100, gbp), money.New(0, gbp), "reference", time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := postgres.NewRepository(pool).Insert(ctx, row); err != nil {
		t.Fatal(err)
	}
	p.Service.Sweep(ctx)
	got, err := postgres.NewRepository(pool).Get(ctx, row.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State == domain.Rejected {
		t.Fatalf("an unwired quote port rejected a payout: %+v", got)
	}
}

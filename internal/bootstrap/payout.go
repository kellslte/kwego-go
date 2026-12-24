package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5/pgxpool"

	ledgerpg "github.com/kwegofx/kwegofx/internal/ledger/adapters/postgres"
	ledgerschedule "github.com/kwegofx/kwegofx/internal/ledger/adapters/schedule"
	ledgerapp "github.com/kwegofx/kwegofx/internal/ledger/app"
	"github.com/kwegofx/kwegofx/internal/payout/adapters/ledger"
	"github.com/kwegofx/kwegofx/internal/payout/adapters/postgres"
	"github.com/kwegofx/kwegofx/internal/payout/adapters/provider/httpprovider"
	"github.com/kwegofx/kwegofx/internal/payout/adapters/schedule"
	"github.com/kwegofx/kwegofx/internal/payout/adapters/webhook"
	"github.com/kwegofx/kwegofx/internal/payout/app"
	"github.com/kwegofx/kwegofx/internal/platform/clock"
	"github.com/kwegofx/kwegofx/internal/platform/id"
	"github.com/kwegofx/kwegofx/internal/platform/jobs"
	"github.com/kwegofx/kwegofx/internal/platform/metrics"
	"github.com/kwegofx/kwegofx/internal/platform/money"
)

// Ports are the payout context's inputs that belong to contexts which do not exist
// yet (pricing, beneficiaries, eligibility). Any left nil fails closed: nothing new
// is reserved or submitted, while healing of existing payouts carries on.
type Ports struct {
	Quotes        app.QuoteReader
	Beneficiaries app.BeneficiaryReader
	Eligibility   app.Eligibility
}

// Payout is the wired payout context.
type Payout struct {
	Service  *app.Service
	Webhooks *webhook.Handler

	ledger     *ledger.Adapter
	ledgerSvc  *ledgerapp.Service
	log        *slog.Logger
	currencies []money.Currency
	providers  []string
}

// Provision opens the platform ledger accounts the enabled providers and currencies need.
// Idempotent; run it from cmd/provision before enabling a provider.
func (p *Payout) Provision(ctx context.Context) error {
	return p.ledger.Provision(ctx, p.currencies, p.providers)
}

// Ready fails closed when a required platform account is missing: an enabled provider is
// not operationally ready until its accounts exist.
func (p *Payout) Ready(ctx context.Context) error {
	return p.ledger.Check(ctx, p.currencies, p.providers)
}

// errNotWired is deliberately NOT one of the definitive refusals (ErrNotEligible,
// ErrQuoteNotFound, ...): a missing port must never reject or cancel a payout.
var errNotWired = errors.New("payout: this dependency is not wired in this build")

type notWired struct{}

func (notWired) Get(context.Context, id.ID) (app.Quote, error)           { return app.Quote{}, errNotWired }
func (notWired) Check(context.Context, id.ID, string, money.Money) error { return errNotWired }

type notWiredBeneficiaries struct{}

func (notWiredBeneficiaries) Get(context.Context, id.ID) (app.Beneficiary, error) {
	return app.Beneficiary{}, errNotWired
}

// providers resolves configured providers; anything else is unavailable (fails closed).
type providers map[string]app.PayoutProvider

func (p providers) For(name string) (app.PayoutProvider, error) {
	if prov, ok := p[name]; ok && prov != nil {
		return prov, nil
	}
	return nil, app.ErrProviderUnavailable
}

// BuildPayout wires the payout context onto a connection pool.
func BuildPayout(pool *pgxpool.Pool, cfg Config, ports Ports, log *slog.Logger, clk clock.Clock) (*Payout, error) {
	reg, endpoints, names := providers{}, map[string]webhook.Endpoint{}, []string(nil)
	for _, pc := range cfg.Providers {
		entry, ok := catalog[pc.Name]
		if !ok {
			return nil, fmt.Errorf("provider %q is not in this build", pc.Name)
		}
		client, err := httpprovider.New(httpprovider.Config{
			Name: pc.Name, BaseURL: pc.BaseURL, Dialect: entry.Dialect, AllowInsecure: pc.AllowInsecure,
			Auth: httpprovider.HMACAuth{KeyID: pc.KeyID, Secret: pc.Secret, Clock: clk},
		})
		if err != nil {
			return nil, fmt.Errorf("provider %s: %w", pc.Name, err)
		}
		reg[pc.Name] = client
		names = append(names, pc.Name)
		endpoints[pc.Name] = webhook.Endpoint{
			Verifier: httpprovider.WebhookVerifier{Secrets: pc.WebhookSecrets, Clock: clk},
			Dialect:  entry.Events,
		}
	}
	var missing []string
	if ports.Quotes == nil {
		ports.Quotes, missing = notWired{}, append(missing, "quotes")
	}
	if ports.Beneficiaries == nil {
		ports.Beneficiaries, missing = notWiredBeneficiaries{}, append(missing, "beneficiaries")
	}
	if ports.Eligibility == nil {
		ports.Eligibility, missing = notWired{}, append(missing, "eligibility")
	}
	if len(missing) > 0 {
		log.Warn("payout ports not wired: new payouts and submissions fail closed; existing payouts still heal", "ports", missing)
	}
	lsvc := ledgerapp.NewService(ledgerpg.NewStore(pool), id.V7{})
	led := ledger.New(lsvc)
	svc := app.NewService(app.Deps{
		Repo:        postgres.NewRepository(pool),
		Ledger:      led,
		Providers:   reg,
		Resolutions: postgres.NewResolutions(pool),
		Quotes:      ports.Quotes, Beneficiary: ports.Beneficiaries, Eligibility: ports.Eligibility,
		Clock: clk, IDs: id.V7{}, Log: log,
	})
	return &Payout{
		Service:  svc,
		Webhooks: &webhook.Handler{Endpoints: endpoints, Svc: svc, Log: log},
		ledger:   led, ledgerSvc: lsvc, log: log, currencies: cfg.Currencies, providers: names,
	}, nil
}

// Jobs are the payout context's periodic jobs for the worker, plus the ledger's own balance
// check (the payout context is what every worker builds, so the ledger job rides with it).
func (p *Payout) Jobs(cfg Config, m *metrics.Registry, clk clock.Clock) []jobs.Job {
	return []jobs.Job{
		schedule.Sweep(p.Service, m, cfg.SweepEvery),
		schedule.Audit(p.Service, m, clk, cfg.AuditEvery, cfg.AuditWindow),
		ledgerschedule.Verify(p.ledgerSvc, m, p.log, cfg.AuditEvery),
	}
}

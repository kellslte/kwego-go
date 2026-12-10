package bootstrap

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"github.com/jackc/pgx/v5/pgxpool"

	complianceapp "github.com/kwegofx/kwegofx/internal/compliance/app"
	eligapp "github.com/kwegofx/kwegofx/internal/eligibility/app"
	"github.com/kwegofx/kwegofx/internal/funding/adapters/api"
	"github.com/kwegofx/kwegofx/internal/funding/adapters/clearjunction"
	fundingledger "github.com/kwegofx/kwegofx/internal/funding/adapters/ledger"
	fundingpg "github.com/kwegofx/kwegofx/internal/funding/adapters/postgres"
	"github.com/kwegofx/kwegofx/internal/funding/adapters/schedule"
	"github.com/kwegofx/kwegofx/internal/funding/adapters/webhook"
	fundingapp "github.com/kwegofx/kwegofx/internal/funding/app"
	fundingdomain "github.com/kwegofx/kwegofx/internal/funding/domain"
	identityapp "github.com/kwegofx/kwegofx/internal/identity/app"
	ledgerpg "github.com/kwegofx/kwegofx/internal/ledger/adapters/postgres"
	ledgerapp "github.com/kwegofx/kwegofx/internal/ledger/app"
	"github.com/kwegofx/kwegofx/internal/platform/clock"
	"github.com/kwegofx/kwegofx/internal/platform/crypto"
	"github.com/kwegofx/kwegofx/internal/platform/id"
	"github.com/kwegofx/kwegofx/internal/platform/jobs"
	"github.com/kwegofx/kwegofx/internal/platform/money"
)

// Funding is the wired funding context. A nil *Funding means no funding provider is configured:
// every method is then a no-op.
type Funding struct {
	Service *fundingapp.Service
	webhook *webhook.Handler
	api     *api.Handler
	ledger  *fundingledger.Adapter
}

func fundingCurrencies() []money.Currency {
	var out []money.Currency
	for _, code := range fundingdomain.Currencies() {
		c, _ := fundingdomain.Currency(code)
		out = append(out, c)
	}
	return out
}

func fundingLedger(pool *pgxpool.Pool) *fundingledger.Adapter {
	return fundingledger.New(ledgerapp.NewService(ledgerpg.NewStore(pool), id.V7{}))
}

// ProvisionFunding opens the funding clearing accounts. Idempotent.
func ProvisionFunding(ctx context.Context, pool *pgxpool.Pool) error {
	return fundingLedger(pool).Provision(ctx, clearjunction.Name, fundingCurrencies())
}

// BuildFunding wires funding on top of the core. It returns nil when no provider is configured.
func BuildFunding(pool *pgxpool.Pool, cfg Config, core *Core, log *slog.Logger, clk clock.Clock) (*Funding, error) {
	if cfg.Vendors.ClearJunction == nil {
		return nil, nil
	}
	provider, err := clearjunction.New(*cfg.Vendors.ClearJunction, clk)
	if err != nil {
		return nil, err
	}
	keys, err := crypto.NewKeyring(cfg.EncryptionKeys, cfg.CurrentKey)
	if err != nil {
		return nil, err
	}
	if len(cfg.Vendors.FundingIBANKey) != 32 {
		return nil, errors.New("funding: the IBAN index key is required")
	}
	led := fundingLedger(pool)
	svc := fundingapp.NewService(fundingapp.Deps{
		Store: fundingpg.NewStore(pool), Provider: provider, Ledger: led, Sealer: keys,
		Customers:   fundingCustomers{core.Identity, core.Compliance},
		Eligibility: fundingEligibility{core.Eligibility},
		Clock:       clk, IDs: id.V7{}, Log: log, Pilot: cfg.Vendors.FundingPilot, IBANKey: cfg.Vendors.FundingIBANKey,
	})
	return &Funding{
		Service: svc, ledger: led,
		webhook: &webhook.Handler{Verifier: provider, Notes: svc, Log: log},
		api: &api.Handler{Funding: svc, Log: log, Authenticate: func(ctx context.Context, token string) (id.ID, error) {
			p, err := core.Identity.Authenticate(ctx, token)
			if errors.Is(err, identityapp.ErrSessionInvalid) {
				return id.ID{}, api.ErrUnauthenticated
			}
			return p.Party, err
		}},
	}, nil
}

// Register mounts the webhook and the customer endpoints.
func (f *Funding) Register(mux *http.ServeMux) {
	if f == nil {
		return
	}
	f.webhook.Register(mux)
	f.api.Register(mux)
}

// Ready fails closed when a clearing account is missing.
func (f *Funding) Ready(ctx context.Context) error {
	if f == nil {
		return nil
	}
	return f.ledger.Check(ctx, clearjunction.Name, fundingCurrencies())
}

// Jobs are the funding context's periodic jobs.
func (f *Funding) Jobs(cfg Config) []jobs.Job {
	if f == nil {
		return nil
	}
	return schedule.Jobs(f.Service, cfg.SweepEvery, cfg.AuditEvery, cfg.AuditWindow)
}

type fundingCustomers struct {
	ident *identityapp.Service
	comp  *complianceapp.Service
}

func (c fundingCustomers) Customer(ctx context.Context, party id.ID) (fundingapp.Customer, error) {
	who, err := c.comp.VerifiedIdentity(ctx, party, "funding_account")
	if err != nil {
		return fundingapp.Customer{}, err
	}
	email, phone, err := c.ident.Contact(ctx, party)
	if err != nil {
		return fundingapp.Customer{}, err
	}
	return fundingapp.Customer{FullName: who.FullName, DateOfBirth: who.DateOfBirth, DocumentType: who.DocumentType,
		DocumentNumber: who.DocumentNumber, Address: who.Address, Country: who.Country, Email: email, Phone: phone}, nil
}

type fundingEligibility struct{ svc *eligapp.Service }

func (e fundingEligibility) Check(ctx context.Context, party id.ID, action string, amount money.Money) error {
	err := e.svc.Check(ctx, party, action, amount)
	var refused eligapp.ErrRefused
	if errors.As(err, &refused) {
		return fundingdomain.ErrNotEligible
	}
	return err
}

package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	approvalpg "github.com/kwegofx/kwegofx/internal/approval/adapters/postgres"
	approvalapp "github.com/kwegofx/kwegofx/internal/approval/app"
	compliancepg "github.com/kwegofx/kwegofx/internal/compliance/adapters/postgres"
	"github.com/kwegofx/kwegofx/internal/compliance/adapters/unwired"
	complianceapp "github.com/kwegofx/kwegofx/internal/compliance/app"
	controlspg "github.com/kwegofx/kwegofx/internal/controls/adapters/postgres"
	controlsapp "github.com/kwegofx/kwegofx/internal/controls/app"
	controlsdomain "github.com/kwegofx/kwegofx/internal/controls/domain"
	eligpg "github.com/kwegofx/kwegofx/internal/eligibility/adapters/postgres"
	eligapp "github.com/kwegofx/kwegofx/internal/eligibility/app"
	fundingapp "github.com/kwegofx/kwegofx/internal/funding/app"
	fundingdomain "github.com/kwegofx/kwegofx/internal/funding/domain"
	"github.com/kwegofx/kwegofx/internal/identity/adapters/argon2"
	"github.com/kwegofx/kwegofx/internal/identity/adapters/notify"
	identitypg "github.com/kwegofx/kwegofx/internal/identity/adapters/postgres"
	identitysecrets "github.com/kwegofx/kwegofx/internal/identity/adapters/secrets"
	identityapp "github.com/kwegofx/kwegofx/internal/identity/app"
	payoutapp "github.com/kwegofx/kwegofx/internal/payout/app"
	"github.com/kwegofx/kwegofx/internal/platform/clock"
	"github.com/kwegofx/kwegofx/internal/platform/crypto"
	"github.com/kwegofx/kwegofx/internal/platform/id"
	"github.com/kwegofx/kwegofx/internal/platform/jobs"
	"github.com/kwegofx/kwegofx/internal/platform/money"
	"github.com/kwegofx/kwegofx/internal/platform/outbox"
	"github.com/kwegofx/kwegofx/internal/platform/ratelimit"
	staffpg "github.com/kwegofx/kwegofx/internal/staff/adapters/postgres"
	staffsecrets "github.com/kwegofx/kwegofx/internal/staff/adapters/secrets"
	staffapp "github.com/kwegofx/kwegofx/internal/staff/app"
	staffdomain "github.com/kwegofx/kwegofx/internal/staff/domain"
)

// Core is everything that has to exist before money moves: who people are (identity, staff),
// what they may do (controls, eligibility), who has been checked (compliance) and the four-eyes
// workflow that guards changes to all of it.
type Core struct {
	Identity    *identityapp.Service
	Staff       *staffapp.Service
	Approval    *approvalapp.Service
	Controls    *controlsapp.Service
	Compliance  *complianceapp.Service
	Eligibility *eligapp.Service

	relay   notify.Relay
	limiter *ratelimit.Limiter
}

// tiers that carry limits; tier 0 may not move money at all.
var limitedTiers = []int{1, 2}

// ErrNoKeys is returned when the encryption keys are not configured: personal data is never
// stored unsealed, so the core does not start without them.
var ErrNoKeys = errors.New("KWEGO_ENCRYPTION_KEYS and KWEGO_ENCRYPTION_KEY_CURRENT are required")

// CoreProviders are the outside-world adapters. Anything nil is a placeholder that fails every
// call (messages wait in the outbox, KYC cases wait as submitted): nothing is ever approved or
// delivered by a stand-in.
type CoreProviders struct {
	KYC      complianceapp.KYCProvider
	Screener complianceapp.Screener
	Sender   notify.Sender
}

// BuildCore wires the identity, staff, approval, controls, compliance and eligibility contexts.
// Providers that do not exist yet (email/SMS, KYC, screening) are fail-closed placeholders.
func BuildCore(ctx context.Context, pool *pgxpool.Pool, cfg Config, log *slog.Logger, clk clock.Clock, pv CoreProviders) (*Core, error) {
	if len(cfg.EncryptionKeys) == 0 {
		return nil, ErrNoKeys
	}
	keys, err := crypto.NewKeyring(cfg.EncryptionKeys, cfg.CurrentKey)
	if err != nil {
		return nil, fmt.Errorf("encryption keys: %w", err)
	}
	ids := id.V7{}
	hasher := argon2.New(argon2.Default)
	limiter := ratelimit.New(clk)

	ident, err := identityapp.NewService(identityapp.Deps{
		Store: identitypg.NewStore(pool), Hasher: hasher, Limiter: limiter, Secrets: identitysecrets.Rand{},
		Notifier: notify.Outbox{Store: outbox.New(pool), Keys: keys}, Clock: clk, IDs: ids, Log: log,
	})
	if err != nil {
		return nil, err
	}
	staff, err := staffapp.New(ctx, staffapp.Deps{
		Store: staffpg.NewStore(pool), Hasher: staffHasher{hasher}, // Its own limiter: customer traffic must never crowd out a staff sign-in.
		Limiter: ratelimit.New(clk), Sealer: keys,
		Secrets: staffsecrets.Rand{}, Clock: clk, IDs: ids,
	})
	if err != nil {
		return nil, err
	}
	authz := staffAuthorizer{staff}
	// Explicit providers (tests) win; otherwise build what the environment configured.
	cfgd, err := cfg.Vendors.providers()
	if err != nil {
		return nil, fmt.Errorf("vendors: %w", err)
	}
	if pv.KYC == nil {
		pv.KYC = cfgd.KYC
	}
	if pv.Screener == nil {
		pv.Screener = cfgd.Screener
	}
	if pv.Sender == nil {
		pv.Sender = cfgd.Sender
	}
	if pv.KYC == nil {
		pv.KYC = unwired.KYC{}
	}
	if pv.Screener == nil {
		pv.Screener = unwired.Screener{}
	}
	if pv.Sender == nil {
		pv.Sender = notify.Unwired{}
	}

	// Approval needs the owners' appliers; the owners need approval to ask. A small forward
	// reference breaks the cycle: owners get the Requester, which resolves once approval exists.
	req := &requester{}
	reg, err := controlsdomain.NewRegistry(append(controlsdomain.Platform().All(), controlsapp.LimitDefinitions(
		[]string{string(payoutAction)}, limitedTiers, currencyCodes(cfg.Currencies))...)...)
	if err != nil {
		return nil, err
	}
	reg, err = controlsdomain.NewRegistry(append(reg.All(), controlsapp.LimitDefinitions(
		[]string{fundingapp.ActionCredit}, limitedTiers, fundingdomain.Currencies())...)...)
	if err != nil {
		return nil, err
	}
	controls := controlsapp.New(reg, controlspg.NewStore(pool), authz, req, clk)
	compliance := complianceapp.New(complianceapp.Deps{
		Store: compliancepg.NewStore(pool), KYC: pv.KYC, Screen: pv.Screener, Sealer: keys,
		Parties: activeParties{ident}, Auth: authz, Appr: req, Clock: clk, IDs: ids,
	})
	approval, err := approvalapp.New(approvalpg.NewStore(pool), authz, clk, ids,
		approvalapp.Kind{
			Name: controlsapp.ApprovalKind, RequestPerm: string(staffdomain.PermControlsRequest), DecidePerm: string(staffdomain.PermControlsDecide),
			TTL: 24 * time.Hour, Validate: controls.Validate,
			Applier: owner{apply: func(ctx context.Context, r approvalapp.Request) error {
				return controls.ApplyApproved(ctx, r.ID, r.RequestedBy, *r.DecidedBy, r.Payload, r.Reason)
			}, done: controls.AppliedByRequest},
		},
		approvalapp.Kind{
			Name: complianceapp.KindManual, RequestPerm: string(staffdomain.PermKYCManualRequest), DecidePerm: string(staffdomain.PermKYCManualDecide),
			TTL: 72 * time.Hour, Validate: compliance.ValidateManual,
			Applier: owner{apply: func(ctx context.Context, r approvalapp.Request) error {
				return compliance.ApplyManual(ctx, r.ID, *r.DecidedBy, r.Subject, r.Payload)
			}, done: compliance.AppliedByRequest},
		},
		approvalapp.Kind{
			Name: complianceapp.KindUnblock, RequestPerm: string(staffdomain.PermAccessRequest), DecidePerm: string(staffdomain.PermAccessDecide),
			TTL: 24 * time.Hour, Validate: compliance.ValidateUnblock,
			Applier: owner{apply: func(ctx context.Context, r approvalapp.Request) error {
				return compliance.ApplyUnblock(ctx, r.ID, *r.DecidedBy, r.Subject, r.Payload)
			}, done: compliance.AppliedByRequest},
		},
	)
	if err != nil {
		return nil, err
	}
	approval.WithLogger(log)
	req.svc = approval
	if _, unwired := pv.Sender.(notify.Unwired); unwired {
		log.Warn("no email/SMS sender is wired: verification codes are dropped after the retry cap")
	}
	if cfg.Vendors.SMTP != nil && cfg.Vendors.Twilio == nil {
		log.Warn("no SMS sender is wired: phone verification codes will not be delivered")
	}
	if cfg.Vendors.Twilio != nil && cfg.Vendors.SMTP == nil {
		log.Warn("no email sender is wired: email verification codes will not be delivered")
	}
	if cfg.Vendors.Dojah == nil {
		log.Warn("no Nigerian KYC provider is wired: Nigerian cases wait as submitted")
	}
	if cfg.Vendors.Didit == nil {
		log.Warn("no international KYC provider is wired: non-Nigerian cases wait as submitted")
	}

	elig := eligapp.New(eligapp.Deps{
		Accounts: eligAccounts{ident}, Compliance: eligCompliance{compliance}, Controls: controls,
		Audit: eligpg.NewAudit(pool), Clock: clk, LimitKey: controlsapp.LimitKey, SMSRequiredKey: controlsdomain.SMSRequired,
	})
	return &Core{
		Identity: ident, Staff: staff, Approval: approval, Controls: controls, Compliance: compliance, Eligibility: elig,
		limiter: limiter,
		relay:   notify.Relay{Store: outbox.New(pool), Keys: keys, Sender: pv.Sender, Clock: clk, Log: log},
	}, nil
}

// Jobs are the core's periodic jobs for the worker: deliver queued messages, expire and retry
// approvals, retry KYC cases that were waiting on a provider.
func (c *Core) Jobs(cfg Config) []jobs.Job {
	return []jobs.Job{
		c.relay.Job(cfg.RelayEvery),
		{Name: "approval_sweep", Every: time.Minute, Timeout: 5 * time.Minute, Run: c.Approval.Sweep},
		{Name: "kyc_sweep", Every: time.Minute, Timeout: 5 * time.Minute, Run: c.Compliance.Sweep},
	}
}

// PayoutEligibility adapts the policy chain to the payout context's port.
//   - A refusal about the party or this amount is the bare payout.ErrNotEligible. The reason code
//     stays in the audit log: telling a customer "access_blocked" would be tipping-off.
//   - A platform-wide pause (switch closed, limit not opened) and anything undecided stay plain
//     errors, so a payout that already holds a reservation waits instead of being cancelled.
func (c *Core) PayoutEligibility() payoutapp.Eligibility { return payoutEligibility{c.Eligibility} }

type payoutEligibility struct{ svc *eligapp.Service }

var errPaused = errors.New("payout: temporarily unavailable")

func (p payoutEligibility) Check(ctx context.Context, party id.ID, action string, amount money.Money) error {
	err := p.svc.Check(ctx, party, action, amount)
	var refused eligapp.ErrRefused
	if errors.As(err, &refused) {
		if refused.Held() {
			return errPaused
		}
		return payoutapp.ErrNotEligible
	}
	return err
}

const payoutAction = "payout" // the eligibility action name; matches eligibility/domain.ActionPayout and payout.ActionPayout

func currencyCodes(cs []money.Currency) []string {
	out := make([]string, len(cs))
	for i, c := range cs {
		out[i] = c.Code()
	}
	return out
}

// staffHasher lets the staff context reuse the identity Argon2id hasher through its own port.
type staffHasher struct{ h *argon2.Hasher }

func (s staffHasher) Hash(ctx context.Context, pw string) (string, error) { return s.h.Hash(ctx, pw) }
func (s staffHasher) Verify(ctx context.Context, pw, hash string) (bool, bool, error) {
	return s.h.Verify(ctx, pw, hash)
}

// staffAuthorizer answers every context's "may this staff member do X right now" through staff.
type staffAuthorizer struct{ s *staffapp.Service }

func (a staffAuthorizer) Can(ctx context.Context, actor id.ID, perm string) error {
	return a.s.Authorize(ctx, staffapp.Principal{Staff: actor}, staffdomain.Permission(perm))
}

// requester forwards "ask for approval" to the approval service once it exists.
type requester struct{ svc *approvalapp.Service }

func (r *requester) Request(ctx context.Context, actor id.ID, kind, subject string, payload []byte, reason string) (id.ID, error) {
	if r.svc == nil {
		return id.ID{}, errors.New("approval is not ready")
	}
	req, err := r.svc.Request(ctx, actor, kind, subject, payload, reason)
	if err != nil {
		return id.ID{}, err
	}
	return req.ID, nil
}

// owner adapts a context's apply and "already applied?" to the approval Applier.
type owner struct {
	apply func(context.Context, approvalapp.Request) error
	done  func(ctx context.Context, requestID id.ID) (bool, error)
}

func (o owner) Apply(ctx context.Context, r approvalapp.Request) error { return o.apply(ctx, r) }
func (o owner) AlreadyApplied(ctx context.Context, r approvalapp.Request) (bool, error) {
	return o.done(ctx, r.ID)
}

type activeParties struct{ s *identityapp.Service }

func (a activeParties) Active(ctx context.Context, party id.ID) (bool, error) {
	st, err := a.s.Standing(ctx, party)
	return st.Active, err
}

type eligAccounts struct{ s *identityapp.Service }

func (a eligAccounts) Standing(ctx context.Context, party id.ID) (eligapp.Standing, error) {
	st, err := a.s.Standing(ctx, party)
	return eligapp.Standing{Active: st.Active, EmailVerified: st.EmailVerified, PhoneVerified: st.PhoneVerified}, err
}

type eligCompliance struct{ s *complianceapp.Service }

func (c eligCompliance) Tier(ctx context.Context, party id.ID) (int, bool, error) {
	st, err := c.s.Standing(ctx, party)
	return int(st.Tier), st.Blocked, err
}

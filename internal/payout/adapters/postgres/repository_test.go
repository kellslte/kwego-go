package postgres_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	ledgerpg "github.com/kwegofx/kwegogo/internal/ledger/adapters/postgres"
	ledgerapp "github.com/kwegofx/kwegogo/internal/ledger/app"
	payledger "github.com/kwegofx/kwegogo/internal/payout/adapters/ledger"
	"github.com/kwegofx/kwegogo/internal/payout/adapters/postgres"
	"github.com/kwegofx/kwegogo/internal/payout/adapters/provider/fake"
	"github.com/kwegofx/kwegogo/internal/payout/app"
	"github.com/kwegofx/kwegogo/internal/payout/domain"
	"github.com/kwegofx/kwegogo/internal/payout/ledgertest"
	"github.com/kwegofx/kwegogo/internal/payout/repotest"
	"github.com/kwegofx/kwegogo/internal/platform/clock"
	"github.com/kwegofx/kwegogo/internal/platform/id"
	"github.com/kwegofx/kwegogo/internal/platform/money"
	"github.com/kwegofx/kwegogo/internal/platform/pgtest"
)

var (
	gbp, _ = money.NewCurrency("GBP", 2)
	ctx    = context.Background()
)

type staticQuotes struct {
	mu sync.Mutex
	m  map[id.ID]app.Quote
}

func (s *staticQuotes) Get(_ context.Context, i id.ID) (app.Quote, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if q, ok := s.m[i]; ok {
		return q, nil
	}
	return app.Quote{}, app.ErrQuoteNotFound
}

type oneBeneficiary struct{ b app.Beneficiary }

func (o oneBeneficiary) Get(context.Context, id.ID) (app.Beneficiary, error) { return o.b, nil }

type allow struct{}

func (allow) Check(context.Context, id.ID, string) error { return nil }

type env struct {
	t      *testing.T
	pool   *pgxpool.Pool
	svc    *app.Service
	repo   *postgres.Repository
	ledger *ledgerapp.Service
	lstore *ledgerpg.Store
	prov   *fake.Provider
	clk    *clock.Fixed
	qs     *staticQuotes
	party  id.ID
	wallet id.ID
	ids    id.V7
	benID  id.ID
}

func newEnv(t *testing.T, funded int64) *env {
	pool := pgtest.New(t)
	e := &env{t: t, pool: pool, repo: postgres.NewRepository(pool), prov: fake.New(),
		clk: clock.NewFixed(time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)), qs: &staticQuotes{m: map[id.ID]app.Quote{}}}
	e.lstore = ledgerpg.NewStore(pool)
	e.ledger = ledgerapp.NewService(e.lstore, id.V7{})
	e.party = e.ids.New()

	open := func(party *id.ID, kind ledgerapp.AccountKind, label string, floor int64) id.ID {
		a, err := e.ledger.OpenAccount(ctx, party, kind, gbp, label, floor)
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	e.wallet = open(&e.party, ledgerapp.CustomerWallet, "", 0)
	open(nil, ledgerapp.PayoutInFlight, "", 0)
	open(nil, ledgerapp.ProviderClearing, "fake", 0)
	src := open(nil, ledgerapp.EquityOpening, "", -1<<60)
	if funded > 0 {
		if _, _, err := e.ledger.PostJournal(ctx, ledgerapp.PostJournal{Key: "seed", Kind: "seed", RefType: "seed", RefID: e.ids.New(),
			Legs: []ledgerapp.Leg{{Account: src, Amount: money.New(-funded, gbp)}, {Account: e.wallet, Amount: money.New(funded, gbp)}}}); err != nil {
			t.Fatal(err)
		}
	}
	ben := app.Beneficiary{ID: e.ids.New(), Party: e.party, Verified: true,
		Destination: app.Destination{BankCode: "000000", AccountNumber: "12345678", AccountName: "A Person", Country: "GB"}}
	e.svc = app.NewService(app.Deps{
		Repo: e.repo, Ledger: payledger.New(e.ledger), Providers: fake.Registry{"fake": e.prov},
		Quotes: e.qs, Beneficiary: oneBeneficiary{ben}, Eligibility: allow{}, Clock: e.clk, IDs: e.ids,
	})
	e.qs.m = map[id.ID]app.Quote{}
	e.benID = ben.ID
	return e
}

func (e *env) quote(amount int64) id.ID {
	q := app.Quote{ID: e.ids.New(), Party: e.party, Beneficiary: e.benID, Amount: money.New(amount, gbp),
		Provider: "fake", ExpiresAt: e.clk.Now().Add(10 * time.Minute)}
	e.qs.mu.Lock()
	e.qs.m[q.ID] = q
	e.qs.mu.Unlock()
	return q.ID
}

func (e *env) bal(label string) int64 {
	var party *id.ID
	kind := ledgerapp.AccountKind(ledgerapp.CustomerWallet)
	switch label {
	case "wallet":
		party = &e.party
	case "inflight":
		kind, label = ledgerapp.PayoutInFlight, ""
	case "clearing":
		kind, label = ledgerapp.ProviderClearing, "fake"
	}
	if party != nil {
		label = ""
	}
	a, err := e.ledger.FindAccount(ctx, party, kind, "GBP", label)
	if err != nil {
		e.t.Fatal(err)
	}
	m, err := e.ledger.Balance(ctx, a)
	if err != nil {
		e.t.Fatal(err)
	}
	return m.Minor()
}

func (e *env) consistent() {
	e.t.Helper()
	if bad, err := e.lstore.VerifyBalances(ctx); err != nil || len(bad) != 0 {
		e.t.Fatalf("ledger inconsistent: %v %v", bad, err)
	}
}

func TestFullLifecycleOnRealLedgerAndPostgres(t *testing.T) {
	e := newEnv(t, 10_000)
	p, err := e.svc.RequestPayout(ctx, e.party, e.quote(2500))
	if err != nil || p.State != domain.Reserved {
		t.Fatalf("%v %s", err, p.State)
	}
	if w, f := e.bal("wallet"), e.bal("inflight"); w != 7500 || f != 2500 {
		t.Fatalf("after reserve wallet=%d inflight=%d", w, f)
	}
	if err := e.svc.SubmitPayout(ctx, p.ID); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.ApplyProviderEvent(ctx, app.ProviderEvent{ClaimKey: p.ClaimKey, Settled: true}); err != nil {
		t.Fatal(err)
	}
	got, _ := e.repo.Get(ctx, p.ID)
	if got.State != domain.Settled || !got.LedgerDone || got.SubmissionStartedAt == nil {
		t.Fatalf("%+v", got)
	}
	if e.bal("wallet") != 7500 || e.bal("inflight") != 0 || e.bal("clearing") != 2500 {
		t.Fatal("money in the wrong place after settlement")
	}
	e.consistent()
}

func TestFailedPayoutReturnsFundsAndLedgerStaysConsistent(t *testing.T) {
	e := newEnv(t, 10_000)
	e.prov.SetMode(fake.Reject)
	p, _ := e.svc.RequestPayout(ctx, e.party, e.quote(4000))
	if err := e.svc.SubmitPayout(ctx, p.ID); err != nil {
		t.Fatal(err)
	}
	if got, _ := e.repo.Get(ctx, p.ID); got.State != domain.Reversed {
		t.Fatalf("state %s", got.State)
	}
	if e.bal("wallet") != 10_000 || e.bal("inflight") != 0 {
		t.Fatal("funds not returned")
	}
	e.consistent()
}

func TestConcurrentSubmitsHitProviderOnce(t *testing.T) {
	e := newEnv(t, 10_000)
	p, _ := e.svc.RequestPayout(ctx, e.party, e.quote(1000))
	e.prov.Hook = func() { time.Sleep(30 * time.Millisecond) }
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := e.svc.SubmitPayout(ctx, p.ID); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if n := e.prov.Calls(p.ClaimKey); n != 1 {
		t.Fatalf("provider called %d times", n)
	}
	e.consistent()
}

func TestRacingRequestsCannotOverdrawAWallet(t *testing.T) {
	e := newEnv(t, 100)
	quotes := make([]id.ID, 8)
	for i := range quotes {
		quotes[i] = e.quote(60)
	}
	var ok, refused atomic.Int32
	var wg sync.WaitGroup
	for _, q := range quotes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := e.svc.RequestPayout(ctx, e.party, q)
			switch {
			case err == nil:
				ok.Add(1)
			case errors.Is(err, app.ErrInsufficientFunds):
				refused.Add(1)
			default:
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if ok.Load() != 1 || refused.Load() != 7 || e.bal("wallet") != 40 || e.bal("inflight") != 60 {
		t.Fatalf("ok=%d refused=%d wallet=%d inflight=%d", ok.Load(), refused.Load(), e.bal("wallet"), e.bal("inflight"))
	}
	e.consistent()
}

func TestConcurrentRequestsForOneQuoteMakeOnePayout(t *testing.T) {
	e := newEnv(t, 10_000)
	q := e.quote(1000)
	var wg sync.WaitGroup
	ids := make(chan id.ID, 10)
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p, err := e.svc.RequestPayout(ctx, e.party, q)
			if err != nil {
				t.Error(err)
				return
			}
			ids <- p.ID
		}()
	}
	wg.Wait()
	close(ids)
	var first id.ID
	for i := range ids {
		if first == (id.ID{}) {
			first = i
		} else if i != first {
			t.Fatalf("two payouts for one quote: %v %v", first, i)
		}
	}
	if e.bal("wallet") != 9000 || e.bal("inflight") != 1000 {
		t.Fatalf("reserved more than once: wallet=%d inflight=%d", e.bal("wallet"), e.bal("inflight"))
	}
	e.consistent()
}

func TestSaveIsOptimistic(t *testing.T) {
	e := newEnv(t, 10_000)
	p, _ := e.svc.RequestPayout(ctx, e.party, e.quote(100))
	stale, _ := e.repo.Get(ctx, p.ID)
	next, _ := stale.Claim(e.clk.Now())
	if err := e.repo.Save(ctx, stale, next); err != nil {
		t.Fatal(err)
	}
	other, _ := stale.Release(e.clk.Now())
	if err := e.repo.Save(ctx, stale, other); !errors.Is(err, app.ErrConcurrentUpdate) {
		t.Fatalf("a stale write must lose: %v", err)
	}
}

// The database enforces the state machine itself, so a bug above it cannot
// release funds after a submission or rewrite history.
func TestDatabaseRefusesIllegalPayoutWrites(t *testing.T) {
	e := newEnv(t, 10_000)
	p, _ := e.svc.RequestPayout(ctx, e.party, e.quote(100))                                   // reserved, no claim
	_ = e.svc.SubmitPayout(ctx, p.ID)                                                         // submitted, marker set
	r, _ := e.svc.RequestPayout(ctx, e.party, e.quote(100))                                   // a second one, still reserved
	_ = e.svc.ApplyProviderEvent(ctx, app.ProviderEvent{ClaimKey: p.ClaimKey, Settled: true}) // settled

	// A payout still in `requested`, inserted directly (the service never leaves one there).
	fresh, err := domain.New(e.ids.New(), e.party, e.ids.New(), e.ids.New(), money.New(100, gbp), "fake", e.clk.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.repo.Insert(ctx, fresh); err != nil {
		t.Fatal(err)
	}

	bad := map[string]string{
		"release after submission":        `UPDATE payout.payouts SET state='released', submission_started_at=NULL, ledger_done=false WHERE id=$1`,
		"skip claim: reserved -> settled": `UPDATE payout.payouts SET state='settled', ledger_done=false WHERE id=$2`,
		"skip the exclusive reserve":      `UPDATE payout.payouts SET state='reserved' WHERE id=$3`,
		"leave a terminal state":          `UPDATE payout.payouts SET state='submitting' WHERE id=$1`,
		"rewrite the amount":              `UPDATE payout.payouts SET amount=1 WHERE id=$2`,
		"change the claim key":            `UPDATE payout.payouts SET claim_key='x' WHERE id=$2`,
		"clear the submission marker":     `UPDATE payout.payouts SET submission_started_at=NULL WHERE id=$1`,
		"marker without submission":       `UPDATE payout.payouts SET submission_started_at=now() WHERE id=$2`,
		"pending journal while active":    `UPDATE payout.payouts SET ledger_done=false WHERE id=$2`,
		"rewrite the provider reference":  `UPDATE payout.payouts SET provider_reference='other' WHERE id=$1`,
		"reopen a finished journal":       `UPDATE payout.payouts SET ledger_done=false WHERE id=$1`,
		"delete":                          `DELETE FROM payout.payouts WHERE id=$1`,
		"truncate":                        `TRUNCATE payout.payouts`,
		"second payout for a quote": `INSERT INTO payout.payouts (id,party_id,quote_id,beneficiary_id,amount,currency,provider,claim_key,state,created_at,updated_at)
			SELECT gen_random_uuid(),party_id,quote_id,beneficiary_id,amount,currency,provider,'other-claim','requested',now(),now() FROM payout.payouts WHERE id=$2`,
	}
	for name, q := range bad {
		args := []any{p.ID, r.ID, fresh.ID}
		switch {
		case strings.Contains(q, "$3"):
		case strings.Contains(q, "$2"):
			args = args[:2]
		default:
			args = args[:1]
		}
		if _, err := e.pool.Exec(ctx, q, args...); err == nil {
			t.Errorf("%s was allowed", name)
		}
	}
	// Control: the legal move is accepted, so the refusals above are the rules, not a broken harness.
	if _, err := e.pool.Exec(ctx, `UPDATE payout.payouts SET state='submitting', submission_started_at=now() WHERE id=$1`, r.ID); err != nil {
		t.Errorf("legal claim refused: %v", err)
	}
}

func TestListFilters(t *testing.T) {
	e := newEnv(t, 10_000)
	a, _ := e.svc.RequestPayout(ctx, e.party, e.quote(100))
	b, _ := e.svc.RequestPayout(ctx, e.party, e.quote(100))
	_ = e.svc.SubmitPayout(ctx, b.ID)
	got, err := e.repo.List(ctx, app.ListFilter{States: []domain.State{domain.Reserved}})
	if err != nil || len(got) != 1 || got[0].ID != a.ID {
		t.Fatalf("%v %v", got, err)
	}
	old, _ := e.repo.List(ctx, app.ListFilter{UpdatedBefore: e.clk.Now().Add(-time.Hour)})
	if len(old) != 0 {
		t.Fatalf("UpdatedBefore returned %d", len(old))
	}
	pending, _ := e.repo.List(ctx, app.ListFilter{LedgerPending: true})
	if len(pending) != 0 {
		t.Fatalf("nothing owes a journal yet, got %d", len(pending))
	}
}

func TestPostgresRepositoryPassesRepositoryContract(t *testing.T) {
	repotest.Run(t, func(t *testing.T) app.Repository { return postgres.NewRepository(pgtest.New(t)) })
}

// The adapter over the REAL ledger must satisfy the same Ledger contract as the in-memory fake.
func TestLedgerAdapterPassesLedgerContract(t *testing.T) {
	ledgertest.Run(t, func(t *testing.T) ledgertest.Harness {
		e := newEnv(t, 0)
		fund := func(party id.ID, minor int64) {
			w, err := e.ledger.FindAccount(ctx, &party, ledgerapp.CustomerWallet, "GBP", "")
			if errors.Is(err, ledgerapp.ErrAccountNotFound) {
				w, err = e.ledger.OpenAccount(ctx, &party, ledgerapp.CustomerWallet, gbp, "", 0)
			}
			src, serr := e.ledger.FindAccount(ctx, nil, ledgerapp.EquityOpening, "GBP", "")
			if err != nil || serr != nil {
				t.Fatal(err, serr)
			}
			if _, _, err := e.ledger.PostJournal(ctx, ledgerapp.PostJournal{Key: "fund-" + e.ids.New().String(), Kind: "seed",
				RefType: "seed", RefID: e.ids.New(), Legs: []ledgerapp.Leg{
					{Account: src, Amount: money.New(-minor, gbp)}, {Account: w, Amount: money.New(minor, gbp)}}}); err != nil {
				t.Fatal(err)
			}
		}
		bal := func(party *id.ID, kind ledgerapp.AccountKind, label string) int64 {
			a, err := e.ledger.FindAccount(ctx, party, kind, "GBP", label)
			if err != nil {
				t.Fatal(err)
			}
			m, err := e.ledger.Balance(ctx, a)
			if err != nil {
				t.Fatal(err)
			}
			return m.Minor()
		}
		return ledgertest.Harness{
			Ledger: payledger.New(e.ledger),
			Fund:   fund,
			Balances: func(party id.ID) (int64, int64, int64) {
				return bal(&party, ledgerapp.CustomerWallet, ""), bal(nil, ledgerapp.PayoutInFlight, ""), bal(nil, ledgerapp.ProviderClearing, "fake")
			},
		}
	})
}

// Review finding: reserving and returning a customer's money must not depend on
// the provider clearing account, which only settlement uses.
func TestMissingClearingAccountBlocksOnlySettlement(t *testing.T) {
	pool := pgtest.New(t)
	lsvc := ledgerapp.NewService(ledgerpg.NewStore(pool), id.V7{})
	party := id.V7{}.New()
	w, _ := lsvc.OpenAccount(ctx, &party, ledgerapp.CustomerWallet, gbp, "", 0)
	_, _ = lsvc.OpenAccount(ctx, nil, ledgerapp.PayoutInFlight, gbp, "", 0)
	src, _ := lsvc.OpenAccount(ctx, nil, ledgerapp.EquityOpening, gbp, "", -1<<60)
	if _, _, err := lsvc.PostJournal(ctx, ledgerapp.PostJournal{Key: "s", Kind: "seed", RefType: "seed", RefID: id.V7{}.New(),
		Legs: []ledgerapp.Leg{{Account: src, Amount: money.New(-1000, gbp)}, {Account: w, Amount: money.New(1000, gbp)}}}); err != nil {
		t.Fatal(err)
	}
	ad := payledger.New(lsvc)
	r := app.LedgerRef{Payout: id.V7{}.New(), Party: party, Provider: "gone", Amount: money.New(400, gbp)}
	if err := ad.Reserve(ctx, r); err != nil {
		t.Fatalf("reserve needs no clearing account: %v", err)
	}
	if err := ad.Settle(ctx, r); err == nil {
		t.Fatal("settle without a clearing account must fail, not guess")
	}
	if err := ad.Release(ctx, r); err != nil {
		t.Fatalf("returning the customer's money needs no clearing account: %v", err)
	}
	// An unknown customer wallet is a definitive refusal, not a retry.
	stranger := app.LedgerRef{Payout: id.V7{}.New(), Party: id.V7{}.New(), Provider: "gone", Amount: money.New(1, gbp)}
	if err := ad.Reserve(ctx, stranger); !errors.Is(err, app.ErrWalletUnavailable) {
		t.Fatalf("got %v", err)
	}
}

// Review finding: only the CUSTOMER's frozen wallet is a rejection. A frozen
// platform account is a setup problem: retried, never turned into a rejection.
func TestFrozenPlatformAccountIsRetriedNotRejected(t *testing.T) {
	pool := pgtest.New(t)
	lsvc := ledgerapp.NewService(ledgerpg.NewStore(pool), id.V7{})
	party := id.V7{}.New()
	w, _ := lsvc.OpenAccount(ctx, &party, ledgerapp.CustomerWallet, gbp, "", 0)
	f, _ := lsvc.OpenAccount(ctx, nil, ledgerapp.PayoutInFlight, gbp, "", 0)
	src, _ := lsvc.OpenAccount(ctx, nil, ledgerapp.EquityOpening, gbp, "", -1<<60)
	if _, _, err := lsvc.PostJournal(ctx, ledgerapp.PostJournal{Key: "s", Kind: "seed", RefType: "seed", RefID: id.V7{}.New(),
		Legs: []ledgerapp.Leg{{Account: src, Amount: money.New(-1000, gbp)}, {Account: w, Amount: money.New(1000, gbp)}}}); err != nil {
		t.Fatal(err)
	}
	ad := payledger.New(lsvc)
	ref := func() app.LedgerRef {
		return app.LedgerRef{Payout: id.V7{}.New(), Party: party, Provider: "p", Amount: money.New(100, gbp)}
	}
	freeze := func(a id.ID, status string) {
		if _, err := pool.Exec(ctx, `UPDATE ledger.accounts SET status=$2 WHERE id=$1`, a, status); err != nil {
			t.Fatal(err)
		}
	}

	freeze(f, "frozen")
	err := ad.Reserve(ctx, ref())
	if err == nil || errors.Is(err, app.ErrWalletUnavailable) {
		t.Fatalf("a frozen PLATFORM account must be a retryable error, got %v", err)
	}
	freeze(f, "active")
	freeze(w, "frozen")
	if err := ad.Reserve(ctx, ref()); !errors.Is(err, app.ErrWalletUnavailable) {
		t.Fatalf("a frozen CUSTOMER wallet is a definitive refusal, got %v", err)
	}
}

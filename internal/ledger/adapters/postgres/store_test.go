package postgres_test

import (
	"context"
	"errors"
	"math/rand"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kwegofx/kwegofx/internal/ledger/adapters/postgres"
	"github.com/kwegofx/kwegofx/internal/ledger/app"
	"github.com/kwegofx/kwegofx/internal/ledger/domain"
	"github.com/kwegofx/kwegofx/internal/platform/id"
	"github.com/kwegofx/kwegofx/internal/platform/money"
	"github.com/kwegofx/kwegofx/internal/platform/pgtest"
)

var gbp, _ = money.NewCurrency("GBP", 2)

type env struct {
	t     *testing.T
	svc   *app.Service
	store *postgres.Store
	pool  *pgxpool.Pool
	ids   id.V7
}

func setup(t *testing.T) *env {
	pool := pgtest.New(t)
	st := postgres.NewStore(pool)
	return &env{t: t, svc: app.NewService(st, id.V7{}), store: st, pool: pool}
}

func (e *env) wallet() id.ID {
	p := e.ids.New()
	a, err := e.svc.OpenAccount(context.Background(), &p, domain.CustomerWallet, gbp, "", 0)
	if err != nil {
		e.t.Fatal(err)
	}
	return a
}

// source is a provider-clearing account allowed to go deeply negative (money in from outside).
func (e *env) source() id.ID {
	a, err := e.svc.OpenAccount(context.Background(), nil, domain.ProviderClearing, gbp, e.ids.New().String(), -1<<60)
	if err != nil {
		e.t.Fatal(err)
	}
	return a
}

func (e *env) post(key string, legs ...domain.Leg) (id.ID, bool, error) {
	return e.svc.PostJournal(context.Background(), app.PostJournal{
		Key: key, Kind: "test", RefType: "test", RefID: e.ids.New(), Legs: legs,
	})
}

func leg(a id.ID, minor int64) domain.Leg {
	return domain.Leg{Account: a, Amount: money.New(minor, gbp)}
}

func (e *env) balance(a id.ID) int64 {
	m, err := e.svc.Balance(context.Background(), a)
	if err != nil {
		e.t.Fatal(err)
	}
	return m.Minor()
}

func (e *env) mustBeConsistent() {
	e.t.Helper()
	bad, err := e.store.VerifyBalances(context.Background())
	if err != nil || len(bad) != 0 {
		e.t.Fatalf("balances disagree with entries: %v %v", bad, err)
	}
}

func TestPostMovesMoneyAndRefusesOverdraft(t *testing.T) {
	e := setup(t)
	src, w := e.source(), e.wallet()
	if _, _, err := e.post("fund-1", leg(src, -1000), leg(w, 1000)); err != nil {
		t.Fatal(err)
	}
	if got := e.balance(w); got != 1000 {
		t.Fatalf("wallet = %d", got)
	}
	other := e.wallet()
	if _, _, err := e.post("over-1", leg(w, -1001), leg(other, 1001)); !errors.Is(err, app.ErrInsufficientFunds) {
		t.Fatalf("want ErrInsufficientFunds, got %v", err)
	}
	if e.balance(w) != 1000 || e.balance(other) != 0 {
		t.Fatal("a refused posting changed a balance")
	}
	e.mustBeConsistent()
}

func TestIdempotentReplayAndKeyConflict(t *testing.T) {
	e := setup(t)
	src, w := e.source(), e.wallet()
	ref := e.ids.New()
	cmd := app.PostJournal{Key: "k", Kind: "test", RefType: "test", RefID: ref, Legs: []domain.Leg{leg(src, -500), leg(w, 500)}}
	first, replayed, err := e.svc.PostJournal(context.Background(), cmd)
	if err != nil || replayed {
		t.Fatal(err, replayed)
	}
	again, replayed, err := e.svc.PostJournal(context.Background(), cmd)
	if err != nil || !replayed || again != first {
		t.Fatalf("replay: %v %v %v", again, replayed, err)
	}
	if e.balance(w) != 500 {
		t.Fatal("replay posted twice")
	}
	cmd.Legs = []domain.Leg{leg(src, -600), leg(w, 600)}
	if _, _, err := e.svc.PostJournal(context.Background(), cmd); !errors.Is(err, app.ErrKeyConflict) {
		t.Fatalf("want ErrKeyConflict, got %v", err)
	}
}

func TestRefusesUnknownMismatchedAndInactiveAccounts(t *testing.T) {
	e := setup(t)
	src, w := e.source(), e.wallet()
	if _, _, err := e.post("nf", leg(src, -1), leg(e.ids.New(), 1)); !errors.Is(err, app.ErrAccountNotFound) {
		t.Errorf("unknown account: %v", err)
	}
	eur, _ := money.NewCurrency("EUR", 2)
	bad := domain.Leg{Account: w, Amount: money.New(1, eur)}
	badSrc := domain.Leg{Account: src, Amount: money.New(-1, eur)}
	if _, _, err := e.post("cm", badSrc, bad); !errors.Is(err, app.ErrCurrencyMismatch) {
		t.Errorf("currency mismatch: %v", err)
	}
	if _, err := e.pool.Exec(context.Background(), `UPDATE ledger.accounts SET status='frozen' WHERE id=$1`, w); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.post("fr", leg(src, -1), leg(w, 1)); !errors.Is(err, app.ErrAccountNotActive) {
		t.Errorf("frozen account: %v", err)
	}
}

func TestConcurrentDuplicateKeyPostsOnce(t *testing.T) {
	e := setup(t)
	src, w := e.source(), e.wallet()
	ref := e.ids.New()
	var wg sync.WaitGroup
	var replays, firsts atomic.Int32
	ids := make(chan id.ID, 16)
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			jid, replayed, err := e.svc.PostJournal(context.Background(), app.PostJournal{
				Key: "dup", Kind: "t", RefType: "t", RefID: ref, Legs: []domain.Leg{leg(src, -100), leg(w, 100)}})
			if err != nil {
				t.Error(err)
				return
			}
			if replayed {
				replays.Add(1)
			} else {
				firsts.Add(1)
			}
			ids <- jid
		}()
	}
	wg.Wait()
	close(ids)
	var first id.ID
	for jid := range ids {
		if first == (id.ID{}) {
			first = jid
		} else if jid != first {
			t.Fatalf("different journal ids for one key: %v vs %v", first, jid)
		}
	}
	if firsts.Load() != 1 || e.balance(w) != 100 {
		t.Fatalf("firsts=%d balance=%d, want exactly one posting", firsts.Load(), e.balance(w))
	}
	e.mustBeConsistent()
}

func TestTwoPayoutsRaceForOneWalletExactlyOneWins(t *testing.T) {
	e := setup(t)
	src, w, sink := e.source(), e.wallet(), e.wallet()
	if _, _, err := e.post("fund", leg(src, -100), leg(w, 100)); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	var ok, refused atomic.Int32
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, _, err := e.post("race-"+string(rune('a'+i)), leg(w, -60), leg(sink, 60))
			switch {
			case err == nil:
				ok.Add(1)
			case errors.Is(err, app.ErrInsufficientFunds):
				refused.Add(1)
			default:
				t.Error(err)
			}
		}(i)
	}
	wg.Wait()
	if ok.Load() != 1 || refused.Load() != 7 || e.balance(w) != 40 || e.balance(sink) != 60 {
		t.Fatalf("ok=%d refused=%d w=%d sink=%d", ok.Load(), refused.Load(), e.balance(w), e.balance(sink))
	}
	e.mustBeConsistent()
}

// Property: after any mix of random concurrent postings, every balance equals
// the sum of its entries, nothing is below its floor, and the system sums to zero.
func TestRandomPostingsKeepLedgerConsistent(t *testing.T) {
	e := setup(t)
	src := e.source()
	wallets := make([]id.ID, 6)
	for i := range wallets {
		wallets[i] = e.wallet()
	}
	for i, w := range wallets {
		if _, _, err := e.post("seed-"+string(rune('a'+i)), leg(src, -10_000), leg(w, 10_000)); err != nil {
			t.Fatal(err)
		}
	}
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(seed int64) {
			defer wg.Done()
			r := rand.New(rand.NewSource(seed))
			for n := 0; n < 40; n++ {
				a, b, c := wallets[r.Intn(6)], wallets[r.Intn(6)], wallets[r.Intn(6)]
				amt := int64(r.Intn(4000) + 1)
				legs := []domain.Leg{leg(a, -amt), leg(b, amt/2), leg(c, amt-amt/2)}
				if amt/2 == 0 {
					legs = []domain.Leg{leg(a, -amt), leg(b, amt)}
				}
				if _, _, err := e.post(e.ids.New().String(), legs...); err != nil && !errors.Is(err, app.ErrInsufficientFunds) {
					t.Error(err)
				}
			}
		}(int64(g))
	}
	wg.Wait()
	e.mustBeConsistent()
	var total int64
	for _, w := range wallets {
		if b := e.balance(w); b < 0 {
			t.Fatalf("wallet below zero: %d", b)
		} else {
			total += b
		}
	}
	if total+e.balance(src) != 0 {
		t.Fatalf("system does not sum to zero: wallets=%d source=%d", total, e.balance(src))
	}
}

func TestDatabaseItselfRefusesBadWrites(t *testing.T) {
	e := setup(t)
	src, w := e.source(), e.wallet()
	jid, _, err := e.post("imm", leg(src, -5), leg(w, 5))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, q := range []string{
		`UPDATE ledger.entries SET amount = 99`,
		`DELETE FROM ledger.entries`,
		`UPDATE ledger.journals SET kind = 'x'`,
		`DELETE FROM ledger.journals`,
		`TRUNCATE ledger.entries`,
	} {
		if _, err := e.pool.Exec(ctx, q); err == nil {
			t.Errorf("%s was allowed", q)
		}
	}
	// An unbalanced journal written behind the application's back fails at commit.
	if _, err := e.pool.Exec(ctx, `
		WITH j AS (INSERT INTO ledger.journals (id, idempotency_key, request_hash, kind, reference_type, reference_id)
		           VALUES (gen_random_uuid(), 'raw', '\x00', 'x', 'x', gen_random_uuid()) RETURNING id)
		INSERT INTO ledger.entries (journal_id, account_id, currency, amount)
		SELECT j.id, $1::uuid, 'GBP', 7 FROM j`, w); err == nil {
		t.Error("unbalanced journal committed")
	}
	// An entry in the wrong currency for its account is refused by the composite FK.
	if _, err := e.pool.Exec(ctx, `
		WITH j AS (INSERT INTO ledger.journals (id, idempotency_key, request_hash, kind, reference_type, reference_id)
		           VALUES (gen_random_uuid(), 'raw-cur', '\x00', 'x', 'x', gen_random_uuid()) RETURNING id)
		INSERT INTO ledger.entries (journal_id, account_id, currency, amount)
		SELECT j.id, $1::uuid, 'EUR', 7 FROM j`, w); err == nil {
		t.Error("entry in a different currency from its account was accepted")
	}
	// A direct overdraft of a wallet is refused by the CHECK even without the app.
	if _, err := e.pool.Exec(ctx, `UPDATE ledger.balances SET balance = -1 WHERE account_id = $1`, w); err == nil {
		t.Error("negative wallet balance allowed")
	}
	_ = jid
}

func TestFindAccount(t *testing.T) {
	e := setup(t)
	p := e.ids.New()
	w, err := e.svc.OpenAccount(context.Background(), &p, domain.CustomerWallet, gbp, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	got, err := e.svc.FindAccount(context.Background(), &p, app.CustomerWallet, "GBP", "")
	if err != nil || got != w {
		t.Fatalf("got %v %v", got, err)
	}
	if _, err := e.svc.FindAccount(context.Background(), &p, app.CustomerWallet, "EUR", ""); !errors.Is(err, app.ErrAccountNotFound) {
		t.Fatalf("want ErrAccountNotFound, got %v", err)
	}
	if _, err := e.svc.FindAccount(context.Background(), nil, app.CustomerWallet, "GBP", ""); !errors.Is(err, app.ErrAccountNotFound) {
		t.Fatalf("another owner's wallet must not match: %v", err)
	}
}

func TestJournalExists(t *testing.T) {
	e := setup(t)
	src, w := e.source(), e.wallet()
	if ok, err := e.svc.JournalExists(context.Background(), "k-exists"); err != nil || ok {
		t.Fatalf("before posting: %v %v", ok, err)
	}
	if _, _, err := e.post("k-exists", leg(src, -1), leg(w, 1)); err != nil {
		t.Fatal(err)
	}
	if ok, err := e.svc.JournalExists(context.Background(), "k-exists"); err != nil || !ok {
		t.Fatalf("after posting: %v %v", ok, err)
	}
}

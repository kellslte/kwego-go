package bootstrap_test

import (
	"bytes"
	"context"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kwegofx/kwegofx/internal/bootstrap"
	complianceapp "github.com/kwegofx/kwegofx/internal/compliance/app"
	compliancedomain "github.com/kwegofx/kwegofx/internal/compliance/domain"
	controlsapp "github.com/kwegofx/kwegofx/internal/controls/app"
	"github.com/kwegofx/kwegofx/internal/funding/adapters/clearjunction"
	ledgerpg "github.com/kwegofx/kwegofx/internal/ledger/adapters/postgres"
	ledgerapp "github.com/kwegofx/kwegofx/internal/ledger/app"
	"github.com/kwegofx/kwegofx/internal/platform/clock"
	"github.com/kwegofx/kwegofx/internal/platform/id"
	"github.com/kwegofx/kwegofx/internal/platform/pgtest"
	staffdomain "github.com/kwegofx/kwegofx/internal/staff/domain"
)

type tier2KYC struct{}

func (tier2KYC) Verify(context.Context, complianceapp.VerifyRequest) (complianceapp.Result, error) {
	return complianceapp.Result{Outcome: compliancedomain.Verified, Assured: compliancedomain.Tier2}, nil
}

func cjSign(date string, body []byte) string {
	h := func(b string) string { s := sha512.Sum512([]byte(b)); return hex.EncodeToString(s[:]) }
	return h("CJ-KEY" + date + strings.ToUpper(h("cj-password")) + strings.ToUpper(string(body))) // ASCII fixtures only
}

type payin struct{ status, compliance, amount, currency, customer, iban string }

// fakeCJ answers as the Laravel integration shows Clear Junction answering.
type fakeCJ struct {
	t       *testing.T
	mu      sync.Mutex
	orders  map[string]string // clientOrder -> iban
	created int
	fail    int      // creates to fail before the provider records anything
	sent    []string // every clientOrder a create carried
	payins  map[string]payin
	report  string // the transaction report's rows, as JSON
}

func (f *fakeCJ) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	body, _ := io.ReadAll(r.Body)
	if r.Header.Get("Authorization") != "Bearer "+cjSign(r.Header.Get("Date"), body) {
		f.t.Error("unsigned or wrongly signed request")
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	last := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
	switch {
	case strings.Contains(r.URL.Path, "/status/refund/"):
		_, _ = fmt.Fprintf(w, `{"orderReference":%q,"status":"captured"}`, last)
	case r.URL.Path == "/v7/gate/reports/transactionReport":
		_, _ = fmt.Fprintf(w, `{"requestReference":"r","report":[%s]}`, f.report)
	case r.Method == http.MethodPost:
		var in struct {
			ClientOrder string `json:"clientOrder"`
			Registrant  struct {
				ClientCustomerID string         `json:"clientCustomerId"`
				Individual       map[string]any `json:"individual"`
			} `json:"registrant"`
		}
		if err := json.Unmarshal(body, &in); err != nil || in.Registrant.Individual["firstName"] != "Ada" || in.Registrant.Individual["lastName"] != "Lovelace" || in.Registrant.Individual["phone"] != "447700900123" {
			f.t.Errorf("create body: %v", err)
		}
		f.sent = append(f.sent, in.ClientOrder)
		if f.fail > 0 {
			f.fail--
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		f.created++
		f.orders[in.ClientOrder] = ""
		_, _ = fmt.Fprintf(w, `{"clientOrder":%q,"status":"accepted"}`, in.ClientOrder)
	case strings.Contains(r.URL.Path, "/status/iban/"):
		iban, ok := f.orders[last]
		if !ok {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"errors":[{"code":"016","message":"Not found"}]}`))
			return
		}
		status := "pending"
		if iban != "" {
			status = "allocated"
		}
		_, _ = fmt.Fprintf(w, `{"clientOrder":%q,"status":%q,"iban":%q}`, last, status, iban)
	default:
		p, ok := f.payins[last]
		if !ok {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"errors":[{"code":"016","message":"Not found"}]}`))
			return
		}
		_, _ = fmt.Fprintf(w, `{"orderReference":%q,"transactionType":"Payin","status":%q,"currency":%q,"operationCurrency":%q,
		  "amount":%s,"operationAmount":%s,"subStatuses":{"operStatus":%q,"complianceStatus":%q},
		  "payee":{"clientCustomerId":%q},"paymentDetails":{"payeeRequisite":{"iban":%q}}}`,
			last, p.status, p.currency, p.currency, p.amount, p.amount, p.status, p.compliance, p.customer, p.iban)
	}
}

func (f *fakeCJ) set(ref string, p payin) { f.mu.Lock(); defer f.mu.Unlock(); f.payins[ref] = p }

// A staff pilot customer from nothing to money in the wallet, through the real composition root,
// database, ledger and HTTP handlers; only Clear Junction, KYC and messaging are fakes.
func TestFundingFromAccountToWallet(t *testing.T) {
	ctx := context.Background()
	clk := clock.NewFixed(time.Now().UTC())
	pool := pgtest.New(t)
	cj := &fakeCJ{t: t, orders: map[string]string{}, payins: map[string]payin{}}
	cjSrv := httptest.NewServer(cj)
	t.Cleanup(cjSrv.Close)
	cfg := bootstrap.Config{RelayEvery: time.Second, SweepEvery: time.Second, AuditEvery: time.Hour, AuditWindow: 48 * time.Hour,
		EncryptionKeys: map[string][]byte{"k1": bytes.Repeat([]byte{9}, 32)}, CurrentKey: "k1"}
	cfg.Vendors.ClearJunction = &clearjunction.Config{BaseURL: cjSrv.URL, AllowInsecure: true, APIKey: "cj-key", APIPassword: "cj-password",
		WalletUUID: "wallet-1", IBANCountry: "GB", PostbackURL: "https://api.test/webhooks/funding/clearjunction"}
	cfg.Vendors.FundingIBANKey = bytes.Repeat([]byte{3}, 32)
	box := &mailbox{}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	core, err := bootstrap.BuildCore(ctx, pool, cfg, log, clk, bootstrap.CoreProviders{KYC: tier2KYC{}, Screener: clearScreen{}, Sender: box})
	if err != nil {
		t.Fatal(err)
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	deliver := func() { clk.Advance(time.Minute); must(core.Jobs(cfg)[0].Run(ctx)) }

	const email, pw = "ada@example.com", "a long customer password"
	must(core.Identity.Register(ctx, email))
	deliver()
	must(core.Identity.VerifyEmail(ctx, email, box.last[email], pw))
	tok, err := core.Identity.Login(ctx, email, pw, "test")
	must(err)
	party := tok.Party
	must(core.Identity.StartPhoneVerification(ctx, party, "+447700900123"))
	deliver()
	must(core.Identity.VerifyPhone(ctx, party, box.last["+447700900123"]))
	_, err = core.Compliance.Submit(ctx, party, compliancedomain.Tier2, compliancedomain.Submission{FullName: "Ada Lovelace",
		DateOfBirth: "1990-05-17", Country: "GB", DocumentType: "passport", DocumentNumber: "X1234567", Address: compliancedomain.Address{Line1: "12 Analytical Row", City: "London", PostalCode: "N1 7AA", Country: "GB"}})
	must(err)
	// Tokens are measured on the same clock, so sign in again after the advances.
	tok, err = core.Identity.Login(ctx, email, pw, "test")
	must(err)

	cfg.Vendors.FundingPilot = []id.ID{party}
	f, err := bootstrap.BuildFunding(pool, cfg, core, log, clk)
	must(err)
	if f.Ready(ctx) == nil {
		t.Fatal("ready without clearing accounts")
	}
	must(bootstrap.ProvisionFunding(ctx, pool))
	must(bootstrap.ProvisionFunding(ctx, pool)) // repeatable
	must(f.Ready(ctx))
	mux := http.NewServeMux()
	f.Register(mux)
	api := httptest.NewServer(mux)
	t.Cleanup(api.Close)

	call := func(method, path, token, body string, header http.Header) (int, string) {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, method, api.URL+path, strings.NewReader(body))
		must(err)
		for k, v := range header {
			req.Header[k] = v
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		res, err := http.DefaultClient.Do(req)
		must(err)
		defer func() { _ = res.Body.Close() }()
		raw, err := io.ReadAll(res.Body)
		must(err)
		return res.StatusCode, string(raw)
	}
	idem := http.Header{"Idempotency-Key": {"k-1"}}
	const request = `{"birth_place":"London","document_country":"GB","document_expiry":"2031-01-01"}`
	create := func() (int, string) { return call("POST", "/v1/funding/accounts", tok.Access, request, idem) }

	if code, _ := call("POST", "/v1/funding/accounts", "", request, idem); code != http.StatusUnauthorized {
		t.Fatalf("no token: %d", code)
	}
	if code, _ := call("POST", "/v1/funding/accounts", tok.Access, request, nil); code != http.StatusBadRequest {
		t.Fatalf("no idempotency key: %d", code)
	}
	if code, _ := create(); code != http.StatusForbidden || cj.created != 0 {
		t.Fatalf("funding is off until opened: %d, %d calls", code, cj.created)
	}

	// Staff open the switch (two people).
	enrol := func(email string, role staffdomain.Role) staffdomain.Staff {
		en, err := core.Staff.Enrol(ctx, "test-operator", email, "Staff", []staffdomain.Role{role}, "a long staff password")
		must(err)
		return en.Staff
	}
	asker, decider := enrol("asker@example.com", staffdomain.RoleControlsAdmin), enrol("decider@example.com", staffdomain.RoleControlsApprover)
	open := func(key, value string) {
		t.Helper()
		r, err := core.Controls.Set(ctx, asker.ID, key, value, "pilot")
		must(err)
		_, err = core.Approval.Decide(ctx, decider.ID, *r.RequestID, true, "ok")
		must(err)
	}
	open("funding.enabled", "true")
	login := func() {
		t.Helper()
		tok, err = core.Identity.Login(ctx, email, pw, "test")
		must(err)
	}

	// The provider fails the first call: the account stays pending, and nothing is sent again
	// until that call can no longer be running. Then the SAME order is sent.
	cj.fail = 1
	if code, body := create(); code != http.StatusAccepted {
		t.Fatalf("an unknown outcome is pending, not an error: %d %s", code, body)
	}
	if code, _ := create(); code != http.StatusAccepted || len(cj.sent) != 1 {
		t.Fatalf("resent too early: %v", cj.sent)
	}
	clk.Advance(3 * time.Minute)
	login()

	var got struct{ ID, Status, IBAN string }
	// Repeated and concurrent requests make one order.
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// A loser of the claim is told to try again; none of them sends a second order.
			if code, body := create(); code != http.StatusAccepted && code != http.StatusConflict {
				t.Errorf("create: %d %s", code, body)
			}
		}()
	}
	wg.Wait()
	if cj.created != 1 || len(cj.sent) != 2 || cj.sent[0] != cj.sent[1] {
		t.Fatalf("one account, one order reference: %d created, %v", cj.created, cj.sent)
	}
	code, body := create()
	if code != http.StatusAccepted || json.Unmarshal([]byte(body), &got) != nil || got.IBAN != "" {
		t.Fatalf("pending: %d %s", code, body)
	}

	// The provider allocates and says so.
	const iban = "GB33CLJU04130712345678"
	cj.mu.Lock()
	cj.orders[got.ID] = iban
	cj.mu.Unlock()
	hook := func(body string, sign bool) int {
		date := clk.Now().UTC().Format(time.RFC3339)
		sig := cjSign(date, []byte(body))
		if !sign {
			sig = strings.Repeat("0", 128)
		}
		code, text := call("POST", "/webhooks/funding/clearjunction", "", body, http.Header{"X-Api-Key": {"cj-key"}, "Date": {date}, "Authorization": {sig}})
		if code == http.StatusOK && !strings.HasPrefix(body, fmt.Sprintf(`{"orderReference":%q`, text)) {
			t.Errorf("the acknowledgement must be the order reference, got %q", text)
		}
		return code
	}
	jobs := f.Jobs(cfg)
	sweep := func() { t.Helper(); clk.Advance(2 * time.Hour); must(jobs[0].Run(ctx)) }
	if hook(fmt.Sprintf(`{"orderReference":"alloc-1","clientOrder":%q,"status":"allocated","iban":"GB00FAKE"}`, got.ID), true) != http.StatusOK {
		t.Fatal("allocation webhook")
	}
	sweep()
	tok, err = core.Identity.Login(ctx, email, pw, "test") // the access token has aged out
	must(err)
	code, body = call("GET", "/v1/funding/accounts", tok.Access, "", nil)
	if code != http.StatusOK || !strings.Contains(body, iban) || strings.Contains(body, "GB00FAKE") {
		t.Fatalf("the IBAN is the one the provider reports when asked: %d %s", code, body)
	}

	// Money arrives.
	lsvc := ledgerapp.NewService(ledgerpg.NewStore(pool), id.V7{})
	wallet, err := lsvc.FindAccount(ctx, &party, ledgerapp.CustomerWallet, "GBP", "")
	must(err)
	balance := func() int64 {
		t.Helper()
		b, err := lsvc.Balance(ctx, wallet)
		must(err)
		return b.Minor()
	}
	final := payin{status: "captured", compliance: "approved", amount: "250.00", currency: "GBP", customer: party.String(), iban: iban}
	announce := func(ref string) {
		t.Helper()
		if hook(fmt.Sprintf(`{"orderReference":%q,"transactionType":"Payin","amount":999999}`, ref), true) != http.StatusOK {
			t.Fatal("payin webhook")
		}
	}
	state := func(ref string) (s, reason string) {
		t.Helper()
		must(pool.QueryRow(ctx, `SELECT state, reason FROM funding.payins WHERE order_reference=$1`, ref).Scan(&s, &reason))
		return s, reason
	}
	expect := func(ref, s, reason string, want int64) {
		t.Helper()
		gs, gr := state(ref)
		if gs != s || gr != reason || balance() != want {
			t.Fatalf("%s: %s/%q balance %d, want %s/%q %d", ref, gs, gr, balance(), s, reason, want)
		}
	}

	if hook(`{"orderReference":"forged","transactionType":"Payin"}`, false) != http.StatusUnauthorized {
		t.Fatal("a bad signature was accepted")
	}
	cj.set("pay-1", final)
	announce("pay-1")
	sweep()
	expect("pay-1", "received", "not_eligible", 0) // no limit opened yet: held, not lost
	open(controlsapp.LimitKey("fund_credit", 2, "GBP"), "100000")
	// Duplicate announcements and concurrent workers credit once.
	announce("pay-1")
	announce("pay-1")
	clk.Advance(2 * time.Hour)
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := jobs[0].Run(ctx); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	sweep()
	expect("pay-1", "credited", "", 25_000)
	announce("pay-1")
	sweep()
	expect("pay-1", "credited", "", 25_000)

	with := func(change func(*payin)) payin { p := final; change(&p); return p }
	cj.set("pending", with(func(p *payin) { p.status = "pending" }))
	cj.set("refused", with(func(p *payin) { p.compliance = "rejected" }))
	cj.set("stranger", with(func(p *payin) { p.customer = id.V7{}.New().String() }))
	cj.set("elsewhere", with(func(p *payin) { p.iban = "GB33CLJU04130799999999" }))
	cj.set("huge", with(func(p *payin) { p.amount = "1000.01" }))
	for _, ref := range []string{"pending", "refused", "stranger", "elsewhere", "huge", "never-heard-of"} {
		announce(ref)
	}
	sweep()
	expect("pending", "received", "not_final", 25_000)
	expect("refused", "received", "provider_refused", 25_000)
	expect("stranger", "received", "binding_mismatch", 25_000)
	expect("elsewhere", "received", "unknown_account", 25_000)
	expect("huge", "received", "not_eligible", 25_000)
	expect("never-heard-of", "received", "unknown_order", 25_000)

	// The balance of a party changes between events; a later final answer still credits once.
	cj.set("pending", final)
	sweep()
	expect("pending", "credited", "", 50_000)

	// The same IBAN receives euros, into the euro wallet.
	cj.set("euros", with(func(p *payin) { p.currency = "EUR" }))
	open(controlsapp.LimitKey("fund_credit", 2, "EUR"), "100000")
	announce("euros")
	sweep()
	expect("euros", "credited", "", 50_000)
	eur, err := lsvc.FindAccount(ctx, &party, ledgerapp.CustomerWallet, "EUR", "")
	must(err)
	if b, err := lsvc.Balance(ctx, eur); err != nil || b.Minor() != 25_000 {
		t.Fatalf("euro wallet: %v %v", b, err)
	}

	// A confirmed payin that could not be posted is asked about again before it is: the provider
	// returned the money while the wallet was frozen, so nothing is credited.
	freeze := func(status string) {
		t.Helper()
		_, err := pool.Exec(ctx, `UPDATE ledger.accounts SET status=$2 WHERE id=$1`, wallet, status)
		must(err)
	}
	freeze("frozen")
	cj.set("frozen-then-returned", final)
	cj.set("frozen-then-thawed", final)
	announce("frozen-then-returned")
	announce("frozen-then-thawed")
	sweep()
	expect("frozen-then-returned", "confirmed", "wallet_unavailable", 50_000)
	cj.set("frozen-then-returned", with(func(p *payin) { p.status = "returned" }))
	freeze("active")
	sweep()
	expect("frozen-then-returned", "confirmed", "provider_refused", 50_000+25_000)
	expect("frozen-then-thawed", "credited", "", 75_000)

	// A payin notice may carry only its type: it must still be recorded.
	cj.set("typed-only", final)
	if hook(`{"orderReference":"typed-only","type":"payinNotification"}`, true) != http.StatusOK {
		t.Fatal("payin webhook")
	}
	sweep()
	expect("typed-only", "credited", "", 100_000)

	// Another customer sees none of it.
	const other = "bob@example.com"
	must(core.Identity.Register(ctx, other))
	deliver()
	must(core.Identity.VerifyEmail(ctx, other, box.last[other], pw))
	bob, err := core.Identity.Login(ctx, other, pw, "test")
	must(err)
	if code, body := call("GET", "/v1/funding/accounts", bob.Access, "", nil); code != http.StatusOK || strings.Contains(body, iban) {
		t.Fatalf("another customer's view: %d %s", code, body)
	}
	if code, _ := call("POST", "/v1/funding/accounts", bob.Access, request, idem); code != http.StatusForbidden {
		t.Fatalf("not on the pilot list: %d", code)
	}

	// Closing funding stops new accounts but does not strand money already on the way.
	_, err = core.Controls.Set(ctx, asker.ID, "funding.enabled", "false", "incident")
	must(err)
	cj.set("late", final)
	announce("late")
	sweep()
	expect("late", "credited", "", 125_000)

	// A deposit nobody announced is found in the provider's report, proved and credited; the next
	// comparison closes the difference.
	cj.set("unannounced", final)
	cj.mu.Lock()
	cj.report = `{"orderReference":"unannounced","transactionType":"Payin","operStatus":"captured","amount":250.00,"currency":"GBP"}`
	cj.mu.Unlock()
	reconcile := func() {
		t.Helper()
		clk.Advance(time.Hour)
		if jobs[2].Name != "funding_reconcile" {
			t.Fatal(jobs[2].Name)
		}
		must(jobs[2].Run(ctx))
	}
	open2 := func() (n int) {
		t.Helper()
		must(pool.QueryRow(ctx, `SELECT count(*) FROM funding.differences WHERE resolved_at IS NULL AND order_reference='unannounced'`).Scan(&n))
		return n
	}
	// Credited orders the report leaves out are asked about one by one, and stand.
	reconcile()
	if balance() != 125_000 || open2() != 1 {
		t.Fatalf("the report itself must not credit: balance %d, open %d", balance(), open2())
	}
	sweep()
	expect("unannounced", "credited", "", 150_000)
	reconcile()
	if open2() != 0 {
		t.Fatal("the difference stayed open after the credit")
	}

	// A reversal is flagged for a person, never taken back automatically.
	must(jobs[1].Run(ctx))
	cj.set("late", with(func(p *payin) { p.status = "returned" }))
	announce("late")
	sweep()
	expect("late", "credited", "reversal_reported", 150_000)
	if err := jobs[1].Run(ctx); err == nil {
		t.Fatal("the audit must report a reversal")
	}

	// A refund is announced under its own type, naming the original order.
	if hook(`{"orderReference":"refund-1","type":"refundNotification","relatedOrderReference":"typed-only"}`, true) != http.StatusOK {
		t.Fatal("refund webhook")
	}
	sweep()
	expect("typed-only", "credited", "reversal_reported", 150_000)

	// The database itself refuses to change what was credited.
	if _, err := pool.Exec(ctx, `UPDATE funding.payins SET amount=1 WHERE order_reference='pay-1'`); err == nil {
		t.Fatal("a credited payin was rewritten")
	}
}

func TestFundingIsAbsentWithoutAProvider(t *testing.T) {
	f, err := bootstrap.BuildFunding(nil, bootstrap.Config{}, nil, nil, nil)
	if err != nil || f != nil || f.Ready(context.Background()) != nil || f.Jobs(bootstrap.Config{}) != nil {
		t.Fatal("unconfigured funding must be inert")
	}
	f.Register(http.NewServeMux())
}

package clearjunction

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kwegofx/kwegofx/internal/funding/app"
	"github.com/kwegofx/kwegofx/internal/platform/clock"
)

// The vector was computed independently (Python hashlib) from the documented scheme, with
// only a-z upper-cased, as PHP's strtoupper does: the ë must stay as it is.
const vector = "73345d4ac35f7bc223c63e861c0dc0040e6c3e5036e0f56bcf4c98f9526c1395db845b97cf000529691dc734d13f02bccc12740f6a2102a8f4675c4239bfa88f"

func TestSignatureAndVerify(t *testing.T) {
	const date, body = "2026-12-10T09:00:00.000Z", `{"name":"Zoë a"}`
	if got := signature("test-key", "test-password", date, []byte(body)); got != vector {
		t.Fatalf("signature %s", got)
	}
	c, err := New(Config{BaseURL: "https://example.test", APIKey: "test-key", APIPassword: "test-password",
		WalletUUID: "w", IBANCountry: "GB", PostbackURL: "https://api.test/hook"}, clock.System{})
	if err != nil {
		t.Fatal(err)
	}
	header := func(key, d, sig string) http.Header {
		h := http.Header{}
		h.Set("X-API-KEY", key)
		h.Set("Date", d)
		h.Set("Authorization", sig)
		return h
	}
	for _, authorization := range []string{"Bearer " + vector, vector} {
		if err := c.Verify(header("test-key", date, authorization), []byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	for name, h := range map[string]http.Header{
		"no headers": {}, "wrong key": header("other", date, vector), "other date": header("test-key", "2026-12-11T09:00:00.000Z", vector),
		"no date": header("test-key", "", vector), "truncated": header("test-key", date, vector[:127]),
	} {
		if c.Verify(h, []byte(body)) == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if c.Verify(header("test-key", date, vector), []byte(body+" ")) == nil {
		t.Error("a changed body was accepted")
	}
}

// The refusals of the contract: only an invalid request is final, only code 016 means the order
// was never received.
func TestOnlyDocumentedCodesDecideAnything(t *testing.T) {
	var status int
	var code string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
			t.Error("requests carry the Bearer form")
		}
		w.WriteHeader(status)
		_, _ = fmt.Fprintf(w, `{"errors":[{"code":%q,"message":"m"}]}`, code)
	}))
	defer srv.Close()
	c, err := New(Config{BaseURL: srv.URL, AllowInsecure: true, APIKey: "k", APIPassword: "p", PostbackURL: "https://api.test/hook"}, clock.System{})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		status             int
		code               string
		rejected, notFound bool
	}{
		{400, "007", true, false},
		{400, "012", false, false}, // duplicate order: it exists
		{400, "016", false, true},
		{404, "404", false, false}, // wrong path
		{409, "005BR", false, false},
		{401, "20", false, false},
		{500, "007", false, false},
	} {
		status, code = tc.status, tc.code
		_, createErr := c.CreateIBAN(context.Background(), app.IBANRequest{ClientOrder: "o"})
		_, statusErr := c.IBANStatus(context.Background(), "o")
		_, payinErr := c.Payin(context.Background(), "o")
		if createErr == nil || errors.Is(createErr, app.ErrProviderRejected) != tc.rejected ||
			errors.Is(statusErr, app.ErrProviderNotFound) != tc.notFound || errors.Is(payinErr, app.ErrProviderNotFound) != tc.notFound {
			t.Errorf("%d %s: %v / %v / %v", tc.status, tc.code, createErr, statusErr, payinErr)
		}
	}
}

// The report request names the period and our wallet, and an answer without a report is never
// read as "nothing happened".
func TestTransactionReport(t *testing.T) {
	answer := `{"requestReference":"x","report":[{"orderReference":"o","transactionType":"Payin","operStatus":"captured","amount":147,"currency":"EUR"}]}`
	var asked string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		asked = r.Method + " " + r.URL.Path + " " + string(b)
		_, _ = io.WriteString(w, answer)
	}))
	defer srv.Close()
	c, err := New(Config{BaseURL: srv.URL, AllowInsecure: true, APIKey: "k", APIPassword: "p", WalletUUID: "w-1", PostbackURL: "https://api.test/hook"}, clock.System{})
	if err != nil {
		t.Fatal(err)
	}
	from := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	rows, err := c.Report(context.Background(), from, from.Add(24*time.Hour))
	if err != nil || len(rows) != 1 || rows[0].Amount != "147" || rows[0].Status != "captured" {
		t.Fatalf("%+v %v", rows, err)
	}
	want := `POST /v7/gate/reports/transactionReport {"timestampFrom":"2026-12-01T00:00:00Z","timestampTo":"2026-12-02T00:00:00Z","walletUuid":"w-1"}`
	if asked != want {
		t.Fatalf("asked %s", asked)
	}
	for _, bad := range []string{`{}`, `{"report":null}`, `{"report":[{"amount":1}]}`, `not json`} {
		answer = bad
		if _, err := c.Report(context.Background(), from, from.Add(time.Hour)); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}

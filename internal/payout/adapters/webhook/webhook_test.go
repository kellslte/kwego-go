package webhook_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kwegofx/kwegofx/internal/payout/adapters/provider/httpprovider"
	"github.com/kwegofx/kwegofx/internal/payout/adapters/webhook"
	"github.com/kwegofx/kwegofx/internal/payout/app"
	"github.com/kwegofx/kwegofx/internal/platform/clock"
)

var (
	secretA = []byte("provider-a-secret-0123456789")
	secretB = []byte("provider-b-secret-9876543210")
	now     = time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
)

type applier struct {
	events []app.ProviderEvent
	err    error
}

func (a *applier) ApplyProviderEvent(_ context.Context, ev app.ProviderEvent) error {
	a.events = append(a.events, ev)
	return a.err
}

func setup() (*http.ServeMux, *applier) {
	a := &applier{}
	verifier := func(s []byte) webhook.Verifier {
		return httpprovider.WebhookVerifier{Secrets: [][]byte{s}, Clock: clock.NewFixed(now)}
	}
	h := &webhook.Handler{
		Endpoints: map[string]webhook.Endpoint{
			"a": {Verifier: verifier(secretA), Dialect: httpprovider.Reference{}},
			"b": {Verifier: verifier(secretB), Dialect: httpprovider.Reference{}},
		},
		Svc: a, Log: slog.New(slog.DiscardHandler), MaxBody: 1024,
	}
	mux := http.NewServeMux()
	h.Register(mux)
	return mux, a
}

func post(mux *http.ServeMux, provider string, secret []byte, at time.Time, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequestWithContext(context.Background(), "POST", "/webhooks/payouts/"+provider, bytes.NewBufferString(body))
	for k, v := range httpprovider.SignWebhook(secret, at, []byte(body)) {
		r.Header[k] = v
	}
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, r)
	return w
}

const paid = `{"reference":"kwego-po-1","status":"paid","id":"po_1"}`

func TestAVerifiedEventIsAppliedWithTheEndpointsProvider(t *testing.T) {
	mux, a := setup()
	// The body tries to name another provider; it must be ignored.
	body := `{"reference":"kwego-po-1","status":"paid","id":"po_1","provider":"b"}`
	if w := post(mux, "a", secretA, now, body); w.Code != 204 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if len(a.events) != 1 || a.events[0].Provider != "a" || a.events[0].ClaimKey != "kwego-po-1" || !a.events[0].Settled || a.events[0].Reference != "po_1" {
		t.Fatalf("%+v", a.events)
	}
}

func TestNothingIsAppliedWithoutAValidSignatureForThatProvider(t *testing.T) {
	mux, a := setup()
	cases := map[string]*httptest.ResponseRecorder{
		"provider B's secret on A's path": post(mux, "a", secretB, now, paid),
		"a stale (replayed) timestamp":    post(mux, "a", secretA, now.Add(-time.Hour), paid),
		"no signature at all": func() *httptest.ResponseRecorder {
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, httptest.NewRequestWithContext(context.Background(), "POST", "/webhooks/payouts/a", strings.NewReader(paid)))
			return w
		}(),
	}
	for name, w := range cases {
		if w.Code != 401 {
			t.Errorf("%s: %d", name, w.Code)
		}
		var p problem
		if json.Unmarshal(w.Body.Bytes(), &p) != nil || p.Code != "unauthenticated" {
			t.Errorf("%s: %s", name, w.Body)
		}
	}
	if len(a.events) != 0 {
		t.Fatalf("%d events applied without authentication", len(a.events))
	}
}

type problem struct {
	Code   string `json:"code"`
	Detail string `json:"detail"`
}

func TestUnknownProviderLargeBodyAndUnusableBody(t *testing.T) {
	mux, a := setup()
	if w := post(mux, "nope", secretA, now, paid); w.Code != 404 {
		t.Errorf("unknown provider: %d", w.Code)
	}
	if w := post(mux, "a", secretA, now, strings.Repeat("x", 2048)); w.Code != 413 {
		t.Errorf("large body: %d", w.Code)
	}
	if w := post(mux, "a", secretA, now, `{"status":"paid"}`); w.Code != 400 {
		t.Errorf("signed but unusable: %d", w.Code)
	}
	if w := post(mux, "a", secretA, now, `{"reference":"x","status":"processing"}`); w.Code != 204 {
		t.Errorf("an event with no outcome: %d", w.Code)
	}
	if len(a.events) != 0 {
		t.Fatalf("%+v", a.events)
	}
	// Only POST is served.
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequestWithContext(context.Background(), "GET", "/webhooks/payouts/a", nil))
	if w.Code != 405 {
		t.Errorf("GET: %d", w.Code)
	}
}

func TestOutcomesARetryCannotFixAreAcknowledgedAndOthersAreRetried(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want int
	}{
		{nil, 204},
		{app.ErrNotFound, 202},
		{app.ErrProviderMismatch, 202},
		{app.ErrConflictingOutcome, 202},
		{errors.New("database is down: secret detail"), 500},
	} {
		mux, a := setup()
		a.err = tc.err
		w := post(mux, "a", secretA, now, paid)
		if w.Code != tc.want {
			t.Errorf("%v: got %d, want %d", tc.err, w.Code, tc.want)
		}
		if strings.Contains(w.Body.String(), "secret detail") {
			t.Errorf("internal text leaked: %s", w.Body)
		}
	}
}

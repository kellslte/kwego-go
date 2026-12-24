package bootstrap_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kwegofx/kwegofx/internal/bootstrap"
	"github.com/kwegofx/kwegofx/internal/platform/clock"
	"github.com/kwegofx/kwegofx/internal/platform/httpx"
	"github.com/kwegofx/kwegofx/internal/platform/pgtest"
)

// A customer from nothing to a verified identity, over HTTP only, through the real composition
// root and database; messaging and the KYC provider are fakes.
func TestCustomerJourneyOverHTTP(t *testing.T) {
	ctx := context.Background()
	clk := clock.NewFixed(time.Now().UTC())
	cfg := bootstrap.Config{RelayEvery: time.Second, EncryptionKeys: map[string][]byte{"k1": bytes.Repeat([]byte{9}, 32)}, CurrentKey: "k1"}
	box := &mailbox{}
	core, err := bootstrap.BuildCore(ctx, pgtest.New(t), cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), clk,
		bootstrap.CoreProviders{KYC: okKYC{}, Screener: clearScreen{}, Sender: box})
	if err != nil {
		t.Fatal(err)
	}
	deliver := func() {
		t.Helper()
		clk.Advance(time.Minute)
		if err := core.Jobs(cfg)[0].Run(ctx); err != nil {
			t.Fatal(err)
		}
	}
	mux := http.NewServeMux()
	core.RegisterCustomerAPI(mux, slog.New(slog.NewTextHandler(io.Discard, nil)))
	srv := httptest.NewServer(httpx.ClientSource(nil, mux))
	t.Cleanup(srv.Close)

	var access, key string // key: the next request's Idempotency-Key; empty means a fresh one
	sent := 0
	call := func(method, path, body string, out any) (int, http.Header, string) {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, method, srv.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		if method == http.MethodPost {
			sent++
			k := fmt.Sprintf("k-%d", sent)
			if key != "" {
				k = key
			}
			req.Header.Set("Idempotency-Key", k)
		}
		if access != "" {
			req.Header.Set("Authorization", "Bearer "+access)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = res.Body.Close() }()
		raw, _ := io.ReadAll(res.Body)
		if out != nil && res.StatusCode < 300 {
			if err := json.Unmarshal(raw, out); err != nil {
				t.Fatalf("%s %s: %v %s", method, path, err, raw)
			}
		}
		return res.StatusCode, res.Header, string(raw)
	}
	expect := func(want int, method, path, body string, out any) string {
		t.Helper()
		code, _, raw := call(method, path, body, out)
		if code != want {
			t.Fatalf("%s %s: %d, want %d: %s", method, path, code, want, raw)
		}
		return raw
	}

	const email, password = "grace@example.com", "a long customer password"
	// Sign-up answers the same for a new and an existing address.
	expect(http.StatusAccepted, "POST", "/v1/auth/register", `{"email":"`+email+`"}`, nil)
	deliver()
	expect(http.StatusAccepted, "POST", "/v1/auth/register", `{"email":"`+email+`"}`, nil)
	deliver() // a repeat may send a new code, which replaces the first
	expect(http.StatusUnprocessableEntity, "POST", "/v1/auth/verify-email", `{"email":"`+email+`","code":"000000","password":"`+password+`"}`, nil)
	if raw := expect(http.StatusUnprocessableEntity, "POST", "/v1/auth/verify-email", `{"email":"`+email+`","code":"x","password":"short"}`, nil); !strings.Contains(raw, `"/password"`) {
		t.Fatalf("the weak field is named: %s", raw)
	}
	expect(http.StatusNoContent, "POST", "/v1/auth/verify-email", `{"email":"`+email+`","code":"`+box.last[email]+`","password":"`+password+`"}`, nil)

	// Shape and headers are enforced.
	if code, _, _ := call("POST", "/v1/auth/login", `{"email":"`+email+`","password":"`+password+`","extra":1}`, nil); code != http.StatusBadRequest {
		t.Fatalf("an unknown field was accepted: %d", code)
	}
	req, _ := http.NewRequestWithContext(ctx, "POST", srv.URL+"/v1/auth/login", strings.NewReader(`{}`))
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusBadRequest {
		t.Fatalf("no Idempotency-Key: %v", res.StatusCode)
	}
	expect(http.StatusUnauthorized, "POST", "/v1/auth/login", `{"email":"`+email+`","password":"wrong password here"}`, nil)

	type tokens struct {
		TokenType    string `json:"token_type"`
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	}
	var t1 tokens
	expect(http.StatusOK, "POST", "/v1/auth/login", `{"email":"`+email+`","password":"`+password+`","device":"test"}`, &t1)
	if t1.TokenType != "Bearer" || t1.AccessToken == "" || t1.RefreshToken == "" {
		t.Fatalf("tokens: %+v", t1)
	}
	access = t1.AccessToken

	var me struct {
		PartyID string `json:"party_id"`
		Email   string `json:"email"`
		Phone   string `json:"phone"`
	}
	expect(http.StatusOK, "GET", "/v1/me", "", &me)
	if me.Email != email || me.Phone != "" {
		t.Fatalf("me: %+v", me)
	}
	expect(http.StatusUnprocessableEntity, "POST", "/v1/me/phone", `{"phone":"07700 900123"}`, nil)
	expect(http.StatusAccepted, "POST", "/v1/me/phone", `{"phone":"+447700900123"}`, nil)
	deliver()
	expect(http.StatusNoContent, "POST", "/v1/me/phone/verify", `{"code":"`+box.last["+447700900123"]+`"}`, nil)
	expect(http.StatusOK, "GET", "/v1/me", "", &me)
	if me.Phone != "+447700900123" {
		t.Fatalf("verified phone: %+v", me)
	}

	// KYC: nothing yet, then a verification at tier 1, then no second one at the same tier.
	type kyc struct {
		Tier int `json:"tier"`
		Case *struct {
			Status     string `json:"status"`
			TargetTier int    `json:"target_tier"`
		} `json:"case"`
	}
	var k kyc
	expect(http.StatusOK, "GET", "/v1/kyc", "", &k)
	if k.Tier != 0 || k.Case != nil {
		t.Fatalf("before: %+v", k)
	}
	expect(http.StatusUnprocessableEntity, "POST", "/v1/kyc", `{"target_tier":1,"full_name":"Grace Hopper","date_of_birth":"not a date","country":"GB"}`, nil)
	key = "kyc-1"
	_, h, first := call("POST", "/v1/kyc", `{"target_tier":1,"full_name":"Grace Hopper","date_of_birth":"1990-12-09","country":"GB"}`, nil)
	if h.Get("Location") != "/v1/kyc" || !strings.Contains(first, `"status":"approved"`) || strings.Contains(first, "reason") {
		t.Fatalf("submit: %s", first)
	}
	// A retry with the same key gets the same case back, not a second verification.
	if _, _, again := call("POST", "/v1/kyc", `{"target_tier":1,"full_name":"Grace Hopper","date_of_birth":"1990-12-09","country":"GB"}`, nil); again != first {
		t.Fatalf("replay: %s, first %s", again, first)
	}
	expect(http.StatusUnprocessableEntity, "POST", "/v1/kyc", `{"target_tier":2,"full_name":"Grace Hopper","date_of_birth":"1990-12-09","country":"GB"}`, nil)
	key = ""
	expect(http.StatusOK, "GET", "/v1/kyc", "", &k)
	if k.Tier != 1 || k.Case == nil || k.Case.Status != "approved" {
		t.Fatalf("after: %+v", k)
	}
	expect(http.StatusConflict, "POST", "/v1/kyc", `{"target_tier":1,"full_name":"Grace Hopper","date_of_birth":"1990-12-09","country":"GB"}`, nil)

	// Refresh rotates; the old refresh token then ends the session.
	var t2 tokens
	expect(http.StatusOK, "POST", "/v1/auth/refresh", `{"refresh_token":"`+t1.RefreshToken+`"}`, &t2)
	expect(http.StatusUnauthorized, "POST", "/v1/auth/refresh", `{"refresh_token":"`+t1.RefreshToken+`"}`, nil)
	expect(http.StatusUnauthorized, "GET", "/v1/me", "", nil)

	// Logout ends a session; its token no longer works.
	access = ""
	var t3 tokens
	expect(http.StatusOK, "POST", "/v1/auth/login", `{"email":"`+email+`","password":"`+password+`"}`, &t3)
	access = t3.AccessToken
	expect(http.StatusNoContent, "POST", "/v1/auth/logout", "", nil)
	expect(http.StatusUnauthorized, "GET", "/v1/kyc", "", nil)

	// Password reset answers the same for an unknown address, and works for a known one.
	access = ""
	expect(http.StatusAccepted, "POST", "/v1/auth/password-reset", `{"email":"nobody@example.com"}`, nil)
	expect(http.StatusAccepted, "POST", "/v1/auth/password-reset", `{"email":"`+email+`"}`, nil)
	deliver()
	expect(http.StatusNoContent, "POST", "/v1/auth/password-reset/confirm", `{"email":"`+email+`","code":"`+box.last[email]+`","password":"another long password"}`, nil)
	expect(http.StatusUnauthorized, "POST", "/v1/auth/login", `{"email":"`+email+`","password":"`+password+`"}`, nil)
	expect(http.StatusOK, "POST", "/v1/auth/login", `{"email":"`+email+`","password":"another long password"}`, nil)

	// Repeated failures from one address are limited, and say when to come back.
	for range 40 {
		if code, h, _ := call("POST", "/v1/auth/login", `{"email":"`+email+`","password":"wrong password here"}`, nil); code == http.StatusTooManyRequests {
			if h.Get("Retry-After") == "" {
				t.Fatal("429 without Retry-After")
			}
			return
		}
	}
	t.Fatal("never rate limited")
}

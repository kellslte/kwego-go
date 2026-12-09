package dojah_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kwegofx/kwegofx/internal/compliance/adapters/dojah"
	"github.com/kwegofx/kwegofx/internal/compliance/app"
	"github.com/kwegofx/kwegofx/internal/compliance/domain"
)

const nin = "12345678901"

func req() app.VerifyRequest {
	return app.VerifyRequest{Ref: "case-1", Target: domain.Tier1, Sub: domain.Submission{
		FullName: "Ada Byron Lovelace", DateOfBirth: "1990-01-02", Country: "NG", NationalID: nin}}
}

func serve(t *testing.T, status int, body string) (*dojah.Provider, *http.Request) {
	t.Helper()
	var got http.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = *r.Clone(r.Context())
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	p, err := dojah.New(dojah.Config{AppID: "app", SecretKey: "sek", BaseURL: srv.URL, AllowInsecure: true})
	if err != nil {
		t.Fatal(err)
	}
	return p, &got
}

const good = `{"entity":{"firstname":"ADA","middlename":"AUGUSTA","surname":"LOVELACE","birthdate":"1990-01-02"}}`

func TestVerifiedSendsCredentialsAndNIN(t *testing.T) {
	p, got := serve(t, 200, good)
	res, err := p.Verify(context.Background(), req())
	if err != nil || res.Outcome != domain.Verified {
		t.Fatalf("got %+v %v", res, err)
	}
	if got.URL.Path != "/api/v1/kyc/nin/advance" || got.URL.Query().Get("nin") != nin ||
		got.Header.Get("AppId") != "app" || got.Header.Get("Authorization") != "sek" {
		t.Fatalf("bad request %v", got.URL)
	}
}

func TestMismatchesGoToAPerson(t *testing.T) {
	for name, body := range map[string]string{
		"dob":   `{"entity":{"firstname":"ADA","surname":"LOVELACE","birthdate":"1990-01-03"}}`,
		"first": `{"entity":{"firstname":"EVE","surname":"LOVELACE","birthdate":"1990-01-02"}}`,
		"last":  `{"entity":{"firstname":"ADA","surname":"SMITH","birthdate":"1990-01-02"}}`,
	} {
		p, _ := serve(t, 200, body)
		res, err := p.Verify(context.Background(), req())
		if err != nil || res.Outcome != domain.Review || res.Reason != "identity_mismatch" {
			t.Fatalf("%s: %+v %v", name, res, err)
		}
	}
}

func TestStatusMapping(t *testing.T) {
	for _, s := range []int{400, 404, 422} { // may be our credentials, path or request: a person, not a rejection
		p, _ := serve(t, s, `{}`)
		if res, err := p.Verify(context.Background(), req()); err != nil || res.Outcome != domain.Review || res.Reason != "provider_rejected" {
			t.Fatalf("%d: %+v %v", s, res, err)
		}
	}
	for _, s := range []int{401, 402, 403, 408, 424, 429, 500, 503} {
		p, _ := serve(t, s, `{}`)
		if res, err := p.Verify(context.Background(), req()); err == nil || res.Outcome != "" {
			t.Fatalf("%d must be an unknown outcome, got %+v", s, res)
		}
	}
}

func TestUnreadableDateOfBirthGoesToAPersonNotARetryLoop(t *testing.T) {
	p, _ := serve(t, 200, `{"entity":{"firstname":"ADA","surname":"L","birthdate":"soon"}}`)
	if res, err := p.Verify(context.Background(), req()); err != nil || res.Outcome != domain.Review {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestGarbageAndMissingFieldsAreUnknownNotRejected(t *testing.T) {
	for _, body := range []string{`not json`, `{}`} {
		p, _ := serve(t, 200, body)
		if _, err := p.Verify(context.Background(), req()); err == nil {
			t.Fatalf("%q must error", body)
		}
	}
}

func TestErrorsNeverCarryTheNIN(t *testing.T) {
	p, err := dojah.New(dojah.Config{AppID: "a", SecretKey: "s", BaseURL: "http://127.0.0.1:1", AllowInsecure: true})
	if err != nil {
		t.Fatal(err)
	}
	_, err = p.Verify(context.Background(), req())
	if err == nil || strings.Contains(err.Error(), nin) {
		t.Fatalf("err %v", err)
	}
}

func TestConfigRefusals(t *testing.T) {
	for _, c := range []dojah.Config{
		{},
		{AppID: "a"},
		{AppID: "a", SecretKey: "s", BaseURL: "http://api.dojah.io"},      // plain http
		{AppID: "a", SecretKey: "s", BaseURL: "http://127.0.0.1:1"},       // loopback needs explicit opt-in
		{AppID: "a", SecretKey: "s\nx"},                                   // header injection
		{AppID: "a", SecretKey: "s", BaseURL: "https://u:p@api.dojah.io"}, // userinfo
	} {
		if _, err := dojah.New(c); err == nil {
			t.Errorf("%+v accepted", c)
		}
	}
	if _, err := dojah.New(dojah.Config{AppID: "a", SecretKey: "s", Sandbox: true}); err != nil {
		t.Fatal(err)
	}
}

func TestMalformedNINNeverReachesTheProvider(t *testing.T) {
	p, got := serve(t, 200, good)
	r := req()
	r.Sub.NationalID = ""
	res, err := p.Verify(context.Background(), r)
	if err != nil || res.Outcome != domain.Review || res.Reason != "invalid_nin" || got.URL != nil {
		t.Fatalf("%+v %v", res, err)
	}
}

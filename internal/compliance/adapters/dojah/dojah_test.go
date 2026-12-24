package dojah_test

import (
	"context"
	"encoding/json"
	"fmt"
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

// The documented NIN advance shape (docs.dojah.io, advanced-nin).
const good = `{"entity":{"nin":"12345678901","first_name":"ADA","middle_name":"AUGUSTA","last_name":"LOVELACE","date_of_birth":"1990-01-02","gender":"Female"}}`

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
		"dob":   `{"entity":{"first_name":"ADA","last_name":"LOVELACE","date_of_birth":"1990-01-03"}}`,
		"first": `{"entity":{"first_name":"EVE","last_name":"LOVELACE","date_of_birth":"1990-01-02"}}`,
		"last":  `{"entity":{"first_name":"ADA","last_name":"SMITH","date_of_birth":"1990-01-02"}}`,
	} {
		p, _ := serve(t, 200, body)
		res, err := p.Verify(context.Background(), req())
		if err != nil || res.Outcome != domain.Review || res.Reason != "identity_mismatch" {
			t.Fatalf("%s: %+v %v", name, res, err)
		}
	}
}

func TestStatusMapping(t *testing.T) {
	for _, s := range []int{400, 404} { // may be our credentials, path or request: a person, not a rejection
		p, _ := serve(t, s, `{}`)
		if res, err := p.Verify(context.Background(), req()); err != nil || res.Outcome != domain.Review || res.Reason != "provider_rejected" {
			t.Fatalf("%d: %+v %v", s, res, err)
		}
	}
	for _, s := range []int{401, 402, 403, 408, 422, 424, 429, 500, 503} {
		p, _ := serve(t, s, `{}`)
		if res, err := p.Verify(context.Background(), req()); err == nil || res.Outcome != "" {
			t.Fatalf("%d must be an unknown outcome, got %+v", s, res)
		}
	}
}

func TestUnreadableDateOfBirthGoesToAPersonNotARetryLoop(t *testing.T) {
	p, _ := serve(t, 200, `{"entity":{"first_name":"ADA","last_name":"L","date_of_birth":"soon"}}`)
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

type vendor struct {
	nin, initiate, result, aml string
	posted                     map[string]map[string]any
}

func (v *vendor) provider(t *testing.T, widget string) *dojah.Provider {
	t.Helper()
	v.posted = map[string]map[string]any{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			var m map[string]any
			_ = json.NewDecoder(r.Body).Decode(&m)
			v.posted[r.URL.Path] = m
		}
		body := map[string]string{
			"GET /api/v1/kyc/nin/advance":            v.nin,
			"POST /api/v1/kyc/verification/initiate": v.initiate,
			"GET /api/v1/kyc/verification":           v.result,
			"POST /api/v2/aml/screening":             v.aml,
		}[r.Method+" "+r.URL.Path]
		if body == "" {
			w.WriteHeader(500)
		}
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	p, err := dojah.New(dojah.Config{AppID: "app", SecretKey: "sek", BaseURL: srv.URL, AllowInsecure: true, WidgetID: widget})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func tier2(session string) app.VerifyRequest {
	r := req()
	r.Target, r.Session = domain.Tier2, session
	r.Sub.DocumentType, r.Sub.DocumentNumber, r.Sub.Address = "passport", "A 123-456", domain.Address{Line1: "1 Example Street", City: "Akure", Country: "NG"}
	return r
}

// The documented flow result shape (docs.dojah.io, webhook sample for kyc_widget).
func result(state, ref string, idOK, selfie, address bool, first, number string, over ...string) string {
	dob, nin, where := "1990-01-02", "12345678901", "1 Example Street, Akure, Nigeria"
	for i, o := range over {
		switch {
		case i == 0 && o != "":
			dob = o
		case i == 1 && o != "":
			nin = o
		case i == 2 && o != "":
			where = o
		}
	}
	return fmt.Sprintf(`{"status":true,"reference_id":%q,"verification_status":%q,"data":{"id":{"status":%t,"data":{"id_data":{"first_name":%q,"middle_name":"","last_name":"Lovelace","date_of_birth":%q,"document_number":%q}}},"selfie":{"status":%t},"government_data":{"data":{"nin":{"entity":{"nin":%q}}}},"address":{"status":%t,"data":{"location":{"address_location":{"name":%q}}}},"additional_document":[{"document_type":"image"}]}}`,
		ref, state, idOK, first, dob, number, selfie, nin, address, where)
}

func TestTierTwoOpensTheHostedFlowOnlyAfterTheNINPasses(t *testing.T) {
	v := &vendor{nin: good, initiate: `{"entity":{"ucode":"WPE74Q","reference_id":"DJ-1","existing_verification":false}}`}
	res, err := v.provider(t, "widget-2").Verify(context.Background(), tier2(""))
	if err != nil || res.Outcome != domain.Pending || res.Session != "DJ-1" || res.ActionURL != "https://identity.dojah.io/verify/WPE74Q" {
		t.Fatalf("%+v %v", res, err)
	}
	sent := v.posted["/api/v1/kyc/verification/initiate"]
	if sent["widget_id"] != "widget-2" || sent["reference_id"] != "case-1" {
		t.Fatalf("%v", sent)
	}
	bad := &vendor{nin: `{"entity":{"first_name":"EVE","last_name":"X","date_of_birth":"1990-01-02"}}`}
	res, err = bad.provider(t, "widget-2").Verify(context.Background(), tier2(""))
	if err != nil || res.Outcome != domain.Review || len(bad.posted) != 0 {
		t.Fatalf("a failed NIN check must not open a flow: %+v %v %v", res, err, bad.posted)
	}
	// No flow configured: the NIN check stands, but only for Tier 1.
	res, err = (&vendor{nin: good}).provider(t, "").Verify(context.Background(), tier2(""))
	if err != nil || res.Outcome != domain.Verified || res.Assured != domain.Tier1 {
		t.Fatalf("%+v %v", res, err)
	}
	// A code that could rewrite the link is refused.
	evil := &vendor{nin: good, initiate: `{"entity":{"ucode":"../../x?y=1","reference_id":"DJ-1"}}`}
	res, err = evil.provider(t, "w").Verify(context.Background(), tier2(""))
	if err != nil || res.ActionURL != "" || res.Session != "" || res.Assured != domain.Tier1 {
		t.Fatalf("bad ucode used: %+v %v", res, err)
	}
}

func TestHostedFlowResults(t *testing.T) {
	for _, c := range []struct {
		name, body string
		out        domain.Outcome
		reason     string
	}{
		{"all checks", result("Completed", "DJ-1", true, true, true, "Ada", "a123456"), domain.Verified, ""},
		{"ongoing", result("Ongoing", "DJ-1", false, false, false, "", ""), domain.Pending, ""},
		{"pending", result("Pending", "DJ-1", false, false, false, "", ""), domain.Pending, ""},
		{"abandoned", result("Abandoned", "DJ-1", false, false, false, "", ""), domain.Failed, "session_expired"},
		{"failed", result("Failed", "DJ-1", false, false, false, "", ""), domain.Review, "provider_declined"},
		{"new status", result("Teleported", "DJ-1", true, true, true, "Ada", "A123456"), domain.Review, "unrecognised_provider_status"},
		{"other session", result("Completed", "DJ-2", true, true, true, "Ada", "A123456"), domain.Review, "binding_mismatch"},
		{"no liveness", result("Completed", "DJ-1", true, false, true, "Ada", "A123456"), domain.Review, "checks_incomplete"},
		{"no address proof", result("Completed", "DJ-1", true, true, false, "Ada", "A123456"), domain.Review, "checks_incomplete"},
		{"id check failed", result("Completed", "DJ-1", false, true, true, "Ada", "A123456"), domain.Review, "checks_incomplete"},
		{"another person", result("Completed", "DJ-1", true, true, true, "Eve", "A123456"), domain.Review, "identity_mismatch"},
		{"another document", result("Completed", "DJ-1", true, true, true, "Ada", "B999999"), domain.Review, "identity_mismatch"},
		{"namesake's ID", result("Completed", "DJ-1", true, true, true, "Ada", "A123456", "1985-05-05"), domain.Review, "identity_mismatch"},
		{"another NIN", result("Completed", "DJ-1", true, true, true, "Ada", "A123456", "", "99999999999"), domain.Review, "identity_mismatch"},
		{"another address", result("Completed", "DJ-1", true, true, true, "Ada", "A123456", "", "", "12 Example Close, Akure"), domain.Review, "address_unverified"},
		{"the street, in another city", result("Completed", "DJ-1", true, true, true, "Ada", "A123456", "", "", "1 Example Street, Ibadan, Nigeria"), domain.Review, "address_unverified"},
	} {
		res, err := (&vendor{result: c.body}).provider(t, "w").Verify(context.Background(), tier2("DJ-1"))
		if err != nil || res.Outcome != c.out || res.Reason != c.reason {
			t.Errorf("%s: %+v %v", c.name, res, err)
		}
		if c.out == domain.Verified && res.Assured != domain.Tier2 {
			t.Errorf("%s: assured %v", c.name, res.Assured)
		}
	}
}

func TestScreeningIsClearOnlyOnAnExplicitNoMatch(t *testing.T) {
	sub := req().Sub
	for _, c := range []struct {
		body  string
		clear bool
		fails bool
	}{
		{`{"entity":{"entity_id":"case-1","match_status":"No Match"}}`, true, false},
		{`{"entity":{"entity_id":"case-1","match_status":"Partially Matched"}}`, false, false},
		{`{"entity":{"entity_id":"case-1","match_status":"Potential Match"}}`, false, false},
		{`{"entity":{"entity_id":"case-1","match_status":"Confirmed Match"}}`, false, false},
		{`{"entity":{"entity_id":"someone-else","match_status":"No Match"}}`, false, true},
		{`{"entity":{}}`, false, true},
		{``, false, true}, // outage
	} {
		v := &vendor{aml: c.body}
		clear, err := v.provider(t, "").Screen(context.Background(), "case-1", sub)
		if clear != c.clear || (err != nil) != c.fails {
			t.Errorf("%q: %v %v", c.body, clear, err)
		}
		if p := v.posted["/api/v2/aml/screening"]; p["schema"] != "individual" || p["unique_reference"] != "case-1" {
			t.Errorf("posted %v", p)
		}
	}
}

func TestAFlowThatCannotBeOpenedKeepsTheTierOneAnswer(t *testing.T) {
	// The fake answers 500 for anything not set, so use a dedicated server for the 4xx case.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			w.WriteHeader(402)
			return
		}
		_, _ = w.Write([]byte(good))
	}))
	defer srv.Close()
	p, err := dojah.New(dojah.Config{AppID: "a", SecretKey: "s", BaseURL: srv.URL, AllowInsecure: true, WidgetID: "w"})
	if err != nil {
		t.Fatal(err)
	}
	res, err := p.Verify(context.Background(), tier2(""))
	if err != nil || res.Outcome != domain.Verified || res.Assured != domain.Tier1 {
		t.Fatalf("%+v %v", res, err)
	}
	// An outage must not buy the NIN lookup again on every sweep.
	res, err = (&vendor{nin: good}).provider(t, "w").Verify(context.Background(), tier2(""))
	if err != nil || res.Assured != domain.Tier1 {
		t.Fatalf("500 from initiate: %+v %v", res, err)
	}
}

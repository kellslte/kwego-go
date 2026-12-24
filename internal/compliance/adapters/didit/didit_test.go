package didit_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/kwegofx/kwegofx/internal/compliance/adapters/didit"
	"github.com/kwegofx/kwegofx/internal/compliance/app"
	"github.com/kwegofx/kwegofx/internal/compliance/domain"
)

const (
	wf  = "wf-1"
	ref = "case-1"
	sid = "sess-9"
)

func req(session string) app.VerifyRequest {
	return app.VerifyRequest{Ref: ref, Target: domain.Tier1, Session: session, Sub: domain.Submission{
		FullName: "Ada Lovelace", DateOfBirth: "1990-01-02", Country: "GB"}}
}

type fake struct {
	created  atomic.Int32
	create   string // response body override for POST
	decision string
	code     int
	gotBody  map[string]any
	gotKey   string
	gotPath  string
}

func (f *fake) run(t *testing.T) *didit.Provider {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.gotKey, f.gotPath = r.Header.Get("x-api-key"), r.URL.Path
		if r.Method == http.MethodPost {
			f.created.Add(1)
			b, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(b, &f.gotBody)
			_, _ = w.Write([]byte(f.create))
			return
		}
		if f.code != 0 {
			w.WriteHeader(f.code)
		}
		_, _ = w.Write([]byte(f.decision))
	}))
	t.Cleanup(srv.Close)
	p, err := didit.New(didit.Config{APIKey: "key", WorkflowID: wf, BaseURL: srv.URL, AllowInsecure: true})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func session(status string) string {
	return fmt.Sprintf(`{"session_id":%q,"url":"https://verify.didit.me/s/abc","status":%q,"workflow_id":%q,"vendor_data":%q}`, sid, status, wf, ref)
}

func dec(status, env string, docs, aml string) string {
	return fmt.Sprintf(`{"session_id":%q,"workflow_id":%q,"vendor_data":%q,"environment":%q,"status":%q,"id_verifications":%s,"aml_screenings":%s}`,
		sid, wf, ref, env, status, docs, aml)
}

const goodDoc = `[{"status":"Approved","first_name":"Ada","last_name":"Lovelace","date_of_birth":"1990-01-02"}]`

func TestOpensSessionBoundToTheCaseAndReturnsLink(t *testing.T) {
	f := &fake{create: session("Not Started")}
	res, err := f.run(t).Verify(context.Background(), req(""))
	if err != nil || res.Outcome != domain.Pending || res.Session != sid || res.ActionURL != "https://verify.didit.me/s/abc" {
		t.Fatalf("%+v %v", res, err)
	}
	if f.gotBody["vendor_data"] != ref || f.gotBody["workflow_id"] != wf || f.gotKey != "key" || f.gotPath != "/v3/session/" {
		t.Fatalf("bad create %v %s %s", f.gotBody, f.gotKey, f.gotPath)
	}
}

func TestRejectsUntrustedSessionResponses(t *testing.T) {
	for name, body := range map[string]string{
		"offsite url":   `{"session_id":"s","url":"https://evil.example/x","status":"Not Started","workflow_id":"wf-1","vendor_data":"case-1"}`,
		"http url":      `{"session_id":"s","url":"http://verify.didit.me/x","status":"Not Started","workflow_id":"wf-1","vendor_data":"case-1"}`,
		"lookalike":     `{"session_id":"s","url":"https://evildidit.me/x","status":"Not Started","workflow_id":"wf-1","vendor_data":"case-1"}`,
		"other case":    `{"session_id":"s","url":"https://v.didit.me/x","status":"Not Started","workflow_id":"wf-1","vendor_data":"case-2"}`,
		"other flow":    `{"session_id":"s","url":"https://v.didit.me/x","status":"Not Started","workflow_id":"zzz","vendor_data":"case-1"}`,
		"decided early": `{"session_id":"s","url":"https://v.didit.me/x","status":"Approved","workflow_id":"wf-1","vendor_data":"case-1"}`,
		"bad id":        `{"session_id":"a/b","url":"https://v.didit.me/x","status":"Not Started","workflow_id":"wf-1","vendor_data":"case-1"}`,
		"junk":          `nope`,
	} {
		fk := &fake{create: body}
		if _, err := fk.run(t).Verify(context.Background(), req("")); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestResumeNeverOpensASecondSession(t *testing.T) {
	fk := &fake{decision: dec("In Progress", "sandbox", `[]`, `[]`)}
	res, err := fk.run(t).Verify(context.Background(), req(sid))
	if err != nil || res.Outcome != domain.Pending || res.Session != "" || res.ActionURL != "" {
		t.Fatalf("%+v %v", res, err)
	}
	if fk.created.Load() != 0 || fk.gotPath != "/v3/session/"+sid+"/decision/" {
		t.Fatalf("created=%d path=%s", fk.created.Load(), fk.gotPath)
	}
}

func TestDecisionMapping(t *testing.T) {
	for _, c := range []struct {
		name, body string
		out        domain.Outcome
		reason     string
	}{
		{"approved", dec("Approved", "sandbox", goodDoc, `[]`), domain.Verified, ""},
		{"approved+clear aml", dec("Approved", "test", goodDoc, `[{"status":"Approved"}]`), domain.Verified, ""},
		{"aml hit", dec("Approved", "sandbox", goodDoc, `[{"status":"In Review"}]`), domain.Review, "screening_hit"},
		{"dob differs", dec("Approved", "sandbox", `[{"status":"Approved","first_name":"Ada","last_name":"Lovelace","date_of_birth":"1990-01-03"}]`, `[]`), domain.Review, "identity_mismatch"},
		{"name differs", dec("Approved", "sandbox", `[{"status":"Approved","first_name":"Eve","last_name":"Lovelace","date_of_birth":"1990-01-02"}]`, `[]`), domain.Review, "identity_mismatch"},
		{"no document", dec("Approved", "sandbox", `[]`, `[]`), domain.Review, "no_verified_document"},
		{"unapproved document", dec("Approved", "sandbox", `[{"status":"Declined"}]`, `[]`), domain.Review, "no_verified_document"},
		{"declined", dec("Declined", "sandbox", `[]`, `[]`), domain.Failed, "provider_declined"},
		{"in review", dec("In Review", "sandbox", `[]`, `[]`), domain.Review, "provider_review"},
		{"expired", dec("Expired", "sandbox", `[]`, `[]`), domain.Failed, "session_expired"},
		{"abandoned", dec("Abandoned", "sandbox", `[]`, `[]`), domain.Failed, "session_expired"},
		{"unknown status", dec("Teleported", "sandbox", `[]`, `[]`), domain.Review, "unrecognised_provider_status"},
		{"production decision in sandbox mode", dec("Approved", "production", goodDoc, `[]`), domain.Review, "binding_mismatch"},
		{"no environment", dec("Approved", "", goodDoc, `[]`), domain.Review, "binding_mismatch"},
		{"other case", `{"session_id":"sess-9","workflow_id":"wf-1","vendor_data":"case-2","environment":"sandbox","status":"Approved","id_verifications":` + goodDoc + `}`, domain.Review, "binding_mismatch"},
		{"other session", `{"session_id":"sess-x","workflow_id":"wf-1","vendor_data":"case-1","environment":"sandbox","status":"Approved","id_verifications":` + goodDoc + `}`, domain.Review, "binding_mismatch"},
		{"other workflow", `{"session_id":"sess-9","workflow_id":"zz","vendor_data":"case-1","environment":"sandbox","status":"Approved","id_verifications":` + goodDoc + `}`, domain.Review, "binding_mismatch"},
	} {
		fk := &fake{decision: c.body}
		res, err := fk.run(t).Verify(context.Background(), req(sid))
		if err != nil || res.Outcome != c.out || res.Reason != c.reason {
			t.Errorf("%s: %+v %v", c.name, res, err)
		}
	}
}

func TestTransportAndGarbageAreUnknownOutcomes(t *testing.T) {
	for _, c := range []*fake{{code: 500, decision: `{}`}, {code: 404, decision: `{}`}, {code: 429, decision: `{}`}, {decision: `nope`}} {
		if res, err := c.run(t).Verify(context.Background(), req(sid)); err == nil {
			t.Errorf("%+v accepted", res)
		}
	}
	fk := &fake{}
	p := fk.run(t)
	if res, _ := p.Verify(context.Background(), req("bad/id")); res.Outcome != domain.Review {
		t.Fatalf("a malformed stored session must go to a person, got %+v", res)
	}
}

func TestConfigRefusals(t *testing.T) {
	for _, c := range []didit.Config{
		{}, {APIKey: "k"}, {WorkflowID: "w"},
		{APIKey: "k\n", WorkflowID: "w"},
		{APIKey: "k", WorkflowID: "w", BaseURL: "http://verification.didit.me"},
		{APIKey: "k", WorkflowID: "w", CallbackURL: "http://app.example/cb"},
	} {
		if _, err := didit.New(c); err == nil {
			t.Errorf("%+v accepted", c)
		}
	}
	if _, err := didit.New(didit.Config{APIKey: "k", WorkflowID: "w", CallbackURL: "https://app.example/cb"}); err != nil {
		t.Fatal(err)
	}
}

func TestRequireAMLSendsAnApprovalWithoutAScreeningStepToAPerson(t *testing.T) {
	fk := &fake{decision: dec("Approved", "sandbox", goodDoc, `[]`)}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(fk.decision)) }))
	defer srv.Close()
	p, err := didit.New(didit.Config{APIKey: "k", WorkflowID: wf, BaseURL: srv.URL, AllowInsecure: true, RequireAML: true})
	if err != nil {
		t.Fatal(err)
	}
	if res, _ := p.Verify(context.Background(), req(sid)); res.Outcome != domain.Review || res.Reason != "aml_missing" {
		t.Fatalf("%+v", res)
	}
	fk.decision = dec("Approved", "sandbox", goodDoc, `[{"status":"Approved"}]`)
	if res, _ := p.Verify(context.Background(), req(sid)); res.Outcome != domain.Verified {
		t.Fatalf("%+v", res)
	}
}

func TestTierTwoUsesItsOwnWorkflowAndNeedsDocumentAndAddress(t *testing.T) {
	doc := `[{"status":"Approved","first_name":"Ada","last_name":"Lovelace","date_of_birth":"1990-01-02","document_number":"X-123"}]`
	body := func(wfID, docs, poa string) string {
		return fmt.Sprintf(`{"session_id":%q,"workflow_id":%q,"vendor_data":%q,"environment":"sandbox","status":"Approved","id_verifications":%s,"aml_screenings":[{"status":"Approved"}],"poa_verifications":%s}`, sid, wfID, ref, docs, poa)
	}
	r := req(sid)
	r.Target, r.Sub.DocumentNumber = domain.Tier2, "x123"
	var answer string
	var created map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, hr *http.Request) {
		if hr.Method == http.MethodPost {
			_ = json.NewDecoder(hr.Body).Decode(&created)
			_, _ = fmt.Fprintf(w, `{"session_id":%q,"url":"https://verify.didit.me/s/a","status":"Not Started","workflow_id":"wf-2","vendor_data":%q}`, sid, ref)
			return
		}
		_, _ = w.Write([]byte(answer))
	}))
	defer srv.Close()
	p, err := didit.New(didit.Config{APIKey: "k", WorkflowID: wf, Tier2WorkflowID: "wf-2", BaseURL: srv.URL, AllowInsecure: true})
	if err != nil {
		t.Fatal(err)
	}
	open := r
	open.Session, open.Sub.Address = "", domain.Address{Line1: "1 High Street", City: "London", Country: "GB"}
	if res, err := p.Verify(context.Background(), open); err != nil || res.Outcome != domain.Pending || created["workflow_id"] != "wf-2" ||
		fmt.Sprint(created["expected_details"]) != "map[address:1 High Street, London, GB country:GBR]" {
		t.Fatalf("%+v %v %v", res, err, created)
	}
	// A session opened on the Tier 1 flow still counts, but only for Tier 1.
	answer = body(wf, doc, `[]`)
	if res, err := p.Verify(context.Background(), r); err != nil || res.Outcome != domain.Verified || res.Assured != domain.Tier1 {
		t.Fatalf("%+v %v", res, err)
	}
	for _, c := range []struct {
		name, body string
		out        domain.Outcome
		reason     string
	}{
		{"document and address", body("wf-2", doc, `[{"status":"Approved","expected_details_address":"1 High Street"}]`), domain.Verified, ""},
		{"no address", body("wf-2", doc, `[]`), domain.Review, "address_unverified"},
		{"address mismatch warning", body("wf-2", doc, `[{"status":"Approved","expected_details_address":"x","warnings":[{"risk":"ADDRESS_MISMATCH_WITH_PROVIDED"}]}]`), domain.Review, "address_unverified"},
		{"address never compared", body("wf-2", doc, `[{"status":"Approved"}]`), domain.Review, "address_unverified"},
		{"address in review", body("wf-2", doc, `[{"status":"Approved","expected_details_address":"x"},{"status":"In Review"}]`), domain.Review, "address_unverified"},
		{"other document", body("wf-2", `[{"status":"Approved","first_name":"Ada","last_name":"Lovelace","date_of_birth":"1990-01-02","document_number":"Z9"}]`, `[{"status":"Approved","expected_details_address":"1 High Street"}]`), domain.Review, "identity_mismatch"},
		{"unknown workflow", body("wf-9", doc, `[{"status":"Approved","expected_details_address":"1 High Street"}]`), domain.Review, "binding_mismatch"},
	} {
		answer = c.body
		res, err := p.Verify(context.Background(), r)
		if err != nil || res.Outcome != c.out || res.Reason != c.reason || (c.out == domain.Verified && res.Assured != domain.Tier2) {
			t.Errorf("%s: %+v %v", c.name, res, err)
		}
	}
}

func TestExpiredDocumentFails(t *testing.T) {
	fk := &fake{decision: dec("Kyc Expired", "sandbox", `[]`, `[]`)}
	if res, _ := fk.run(t).Verify(context.Background(), req(sid)); res.Outcome != domain.Failed || res.Reason != "document_expired" {
		t.Fatalf("%+v", res)
	}
}

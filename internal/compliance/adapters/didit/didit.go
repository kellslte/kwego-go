// Package didit verifies identities abroad through Didit v3 hosted sessions. The customer
// completes the check on Didit's page, so Verify is two-phase: the first call opens a session and
// returns Pending with the hosted link; later calls (the sweep) fetch the decision. Nothing is
// trusted unless the decision is bound to OUR session, workflow, case reference and environment.
package didit

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"golang.org/x/text/language"

	"github.com/kwegofx/kwegofx/internal/compliance/adapters"
	"github.com/kwegofx/kwegofx/internal/compliance/app"
	"github.com/kwegofx/kwegofx/internal/compliance/domain"
	"github.com/kwegofx/kwegofx/internal/platform/httpx"
)

const DefaultBase = "https://verification.didit.me"

var sessionRe = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,255}$`)

type Config struct {
	APIKey     string
	WorkflowID string // Tier 1: ID verification, liveness, AML
	// Tier2WorkflowID adds proof of address. Empty means Tier 2 runs the Tier 1 workflow and a
	// person checks the document and address.
	Tier2WorkflowID string
	// CallbackURL is where Didit sends the customer afterwards (optional, https). The decision is
	// still read by polling, never from the redirect.
	CallbackURL string
	// Production selects which Didit environment's decisions are trusted: "production"/"live"
	// when true, "sandbox"/"test" otherwise.
	Production bool
	// RequireAML makes an approval need an AML screening entry in the decision. An approval from a
	// workflow that has no such step is sent to a person instead. The platform always sets it.
	RequireAML    bool
	BaseURL       string // override for tests; https unless AllowInsecure and loopback
	AllowInsecure bool
	Timeout       time.Duration
}

type Provider struct {
	cfg  Config
	base *url.URL
	http *http.Client
}

func New(cfg Config) (*Provider, error) {
	if strings.TrimSpace(cfg.APIKey) == "" || strings.TrimSpace(cfg.WorkflowID) == "" {
		return nil, errors.New("didit: api key and workflow id are required")
	}
	if strings.ContainsAny(cfg.APIKey, "\r\n") {
		return nil, errors.New("didit: api key contains control characters")
	}
	if cfg.CallbackURL != "" {
		if _, err := httpx.ValidateBase(cfg.CallbackURL, false); err != nil {
			return nil, errors.New("didit: callback URL must be a plain https URL")
		}
	}
	raw := cfg.BaseURL
	if raw == "" {
		raw = DefaultBase
	}
	base, err := httpx.ValidateBase(raw, cfg.AllowInsecure)
	if err != nil {
		return nil, fmt.Errorf("didit: %w", err)
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 30 * time.Second
	}
	return &Provider{cfg: cfg, base: base, http: httpx.NewClient(cfg.Timeout)}, nil
}

func (p *Provider) Verify(ctx context.Context, req app.VerifyRequest) (app.Result, error) {
	if req.Session == "" {
		return p.open(ctx, req)
	}
	return p.decide(ctx, req)
}

// workflow is the Didit flow for the tier asked, and the tier its approval covers.
func (p *Provider) workflow(target domain.Tier) (string, domain.Tier) {
	if target >= domain.Tier2 && p.cfg.Tier2WorkflowID != "" {
		return p.cfg.Tier2WorkflowID, domain.Tier2
	}
	return p.cfg.WorkflowID, domain.Tier1
}

func (p *Provider) endpoint(parts ...string) string {
	u := *p.base
	u.Path = strings.TrimRight(u.Path, "/") + "/" + strings.Join(parts, "/") + "/"
	return u.String()
}

func (p *Provider) do(ctx context.Context, method, target string, body []byte) (int, []byte, error) {
	var rd *bytes.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	var hr *http.Request
	var err error
	if rd != nil {
		hr, err = http.NewRequestWithContext(ctx, method, target, rd)
	} else {
		hr, err = http.NewRequestWithContext(ctx, method, target, nil)
	}
	if err != nil {
		return 0, nil, errors.New("didit: bad request")
	}
	hr.Header.Set("x-api-key", p.cfg.APIKey)
	hr.Header.Set("Accept", "application/json")
	if body != nil {
		hr.Header.Set("Content-Type", "application/json")
	}
	resp, err := p.http.Do(hr)
	if err != nil {
		return 0, nil, errors.New("didit: request failed")
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := httpx.ReadBody(resp.Body)
	if err != nil {
		return 0, nil, errors.New("didit: unreadable response")
	}
	return resp.StatusCode, b, nil
}

// reusable are the statuses a freshly created (or resumed) session may legitimately have.
var reusable = map[string]bool{"not started": true, "in progress": true, "awaiting user": true, "resubmitted": true}

func (p *Provider) open(ctx context.Context, req app.VerifyRequest) (app.Result, error) {
	// Didit returns the existing unfinished session for the same (workflow, vendor_data), so a
	// repeat of this call for one case does not open a second one.
	wf, _ := p.workflow(req.Target)
	payload := map[string]any{
		"workflow_id": wf,
		"vendor_data": req.Ref,
		"language":    "en",
	}
	if p.cfg.CallbackURL != "" {
		payload["callback"] = p.cfg.CallbackURL
	}
	if _, covers := p.workflow(req.Target); covers >= domain.Tier2 {
		// Didit compares the proof of address with what the customer typed; it needs the country
		// as ISO 3166-1 alpha-3.
		region, err := language.ParseRegion(req.Sub.Country)
		if err != nil {
			return app.Result{Outcome: domain.Review, Reason: "unsupported_country"}, nil
		}
		payload["expected_details"] = map[string]string{"address": req.Sub.Address.String(), "country": region.ISO3()}
	}
	b, err := json.Marshal(payload)
	if err != nil {
		return app.Result{}, errors.New("didit: bad request")
	}
	status, body, err := p.do(ctx, http.MethodPost, p.endpoint("v3", "session"), b)
	if err != nil {
		return app.Result{}, err
	}
	if status < 200 || status > 299 {
		return app.Result{}, fmt.Errorf("didit: session status %d", status)
	}
	var out struct {
		SessionID  string `json:"session_id"`
		URL        string `json:"url"`
		Status     string `json:"status"`
		WorkflowID string `json:"workflow_id"`
		VendorData string `json:"vendor_data"`
	}
	if json.Unmarshal(body, &out) != nil || !sessionRe.MatchString(out.SessionID) ||
		out.WorkflowID != wf || out.VendorData != req.Ref ||
		!reusable[strings.ToLower(strings.TrimSpace(out.Status))] || !p.hostedURL(out.URL) {
		return app.Result{}, errors.New("didit: unrecognised session response")
	}
	return app.Result{Outcome: domain.Pending, Session: out.SessionID, ActionURL: out.URL}, nil
}

// hostedURL accepts only an https link on didit.me (or a loopback host in tests): the customer is
// sent there, so a tampered response must not redirect them elsewhere.
func (p *Provider) hostedURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || len(raw) > 2048 || u.User != nil || u.Host == "" {
		return false
	}
	h := u.Hostname()
	if u.Scheme == "https" && (h == "didit.me" || strings.HasSuffix(h, ".didit.me")) {
		return true
	}
	return p.cfg.AllowInsecure && httpx.IsLoopbackHost(h)
}

type document struct {
	Status         string `json:"status"`
	DocumentNumber string `json:"document_number"`
	FirstName      string `json:"first_name"`
	LastName       string `json:"last_name"`
	FullName       string `json:"full_name"`
	DateOfBirth    string `json:"date_of_birth"`
}

type decision struct {
	SessionID      string     `json:"session_id"`
	WorkflowID     string     `json:"workflow_id"`
	VendorData     string     `json:"vendor_data"`
	Environment    string     `json:"environment"`
	Status         string     `json:"status"`
	IDVerification []document `json:"id_verifications"`
	AML            []struct {
		Status string `json:"status"`
	} `json:"aml_screenings"`
	Address []struct {
		Status   string `json:"status"`
		Expected string `json:"expected_details_address"`
		Warnings []struct {
			Risk string `json:"risk"`
		} `json:"warnings"`
	} `json:"poa_verifications"`
}

func (p *Provider) envOK(env string) bool {
	env = strings.ToLower(strings.TrimSpace(env))
	if p.cfg.Production {
		return env == "production" || env == "live"
	}
	return env == "sandbox" || env == "test" || env == "testing"
}

func (p *Provider) decide(ctx context.Context, req app.VerifyRequest) (app.Result, error) {
	if !sessionRe.MatchString(req.Session) {
		return app.Result{Outcome: domain.Review, Reason: "invalid_session"}, nil
	}
	status, body, err := p.do(ctx, http.MethodGet, p.endpoint("v3", "session", url.PathEscape(req.Session), "decision"), nil)
	if err != nil {
		return app.Result{}, err
	}
	if status < 200 || status > 299 {
		return app.Result{}, fmt.Errorf("didit: decision status %d", status)
	}
	wf, _ := p.workflow(req.Target)
	var d decision
	if json.Unmarshal(body, &d) != nil {
		return app.Result{}, errors.New("didit: unrecognised decision response")
	}
	// Bound to us, or it is not about this case. A person looks at it; nothing is approved.
	if d.SessionID != req.Session || d.WorkflowID != wf && d.WorkflowID != p.cfg.WorkflowID || d.VendorData != req.Ref || !p.envOK(d.Environment) {
		return app.Result{Outcome: domain.Review, Reason: "binding_mismatch"}, nil
	}
	switch strings.ToLower(strings.TrimSpace(d.Status)) {
	case "approved":
		return p.approved(req, d), nil
	case "declined":
		return app.Result{Outcome: domain.Failed, Reason: "provider_declined"}, nil
	case "in review":
		return app.Result{Outcome: domain.Review, Reason: "provider_review"}, nil
	case "kyc expired":
		return app.Result{Outcome: domain.Failed, Reason: "document_expired"}, nil
	case "expired", "abandoned":
		return app.Result{Outcome: domain.Failed, Reason: "session_expired"}, nil
	case "not started", "in progress", "awaiting user", "resubmitted":
		return app.Result{Outcome: domain.Pending}, nil // session and link stay as stored
	}
	return app.Result{Outcome: domain.Review, Reason: "unrecognised_provider_status"}, nil
}

// approved double-checks an "Approved" decision against what the customer submitted: an approved
// document whose date of birth and names match. Anything short of that goes to a person.
func (p *Provider) approved(req app.VerifyRequest, d decision) app.Result {
	for _, a := range d.AML {
		if s := strings.ToLower(strings.TrimSpace(a.Status)); s != "approved" && s != "clear" {
			return app.Result{Outcome: domain.Review, Reason: "screening_hit"}
		}
	}
	if p.cfg.RequireAML && len(d.AML) == 0 {
		return app.Result{Outcome: domain.Review, Reason: "aml_missing"}
	}
	for _, doc := range d.IDVerification {
		if s := strings.ToLower(strings.TrimSpace(doc.Status)); s != "approved" && s != "verified" {
			continue
		}
		if strings.TrimSpace(doc.DateOfBirth) == req.Sub.DateOfBirth &&
			adapters.NamesMatch(req.Sub.FullName, []string{doc.FirstName, doc.LastName, doc.FullName}) {
			return p.assure(req, d, doc)
		}
		return app.Result{Outcome: domain.Review, Reason: "identity_mismatch"}
	}
	return app.Result{Outcome: domain.Review, Reason: "no_verified_document"}
}

// assure says which tier the approval covers. Tier 2 additionally needs the typed document number
// to be the verified one and an approved proof of address.
func (p *Provider) assure(req app.VerifyRequest, d decision, doc document) app.Result {
	// A session opened on the Tier 1 workflow (set up before Tier 2 was configured) covers Tier 1 only.
	if wf, covers := p.workflow(req.Target); covers < domain.Tier2 || d.WorkflowID != wf {
		return app.Result{Outcome: domain.Verified, Assured: domain.Tier1}
	}
	// The document's own number only: what was typed is passed on as the verified number, and a
	// personal number printed on the document is not that.
	if !adapters.SameDocument(req.Sub.DocumentNumber, doc.DocumentNumber) {
		return app.Result{Outcome: domain.Review, Reason: "identity_mismatch"}
	}
	for _, a := range d.Address {
		// Approved, compared with the typed address (Didit echoes it), and no mismatch warning: the
		// workflow's action for a mismatch is configurable, so the warning is checked too.
		bad := !strings.EqualFold(strings.TrimSpace(a.Status), "approved") || a.Expected == ""
		for _, w := range a.Warnings {
			bad = bad || strings.Contains(w.Risk, "MISMATCH")
		}
		if bad {
			return app.Result{Outcome: domain.Review, Reason: "address_unverified"}
		}
	}
	if len(d.Address) == 0 {
		return app.Result{Outcome: domain.Review, Reason: "address_unverified"}
	}
	return app.Result{Outcome: domain.Verified, Assured: domain.Tier2}
}

var _ app.KYCProvider = (*Provider)(nil)

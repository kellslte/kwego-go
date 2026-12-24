// Package dojah verifies Nigerian identities with Dojah.
//
// Tier 1 is the NIN advance lookup (synchronous): Verified only when the registry's date of birth
// matches and the submitted first and last names each equal a registry name exactly. Tier 2 adds a
// hosted EasyOnboard flow (document capture, liveness, proof of address) on Dojah's own page, so no
// document image passes through us. The package also screens a person against PEP, sanctions and
// watch lists. The NIN and names are never logged and never appear in returned errors.
package dojah

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/kwegofx/kwegofx/internal/compliance/adapters"
	"github.com/kwegofx/kwegofx/internal/compliance/app"
	"github.com/kwegofx/kwegofx/internal/compliance/domain"
	"github.com/kwegofx/kwegofx/internal/platform/httpx"
)

var ninRe = regexp.MustCompile(`^[0-9]{11}$`)

const (
	ProdBase    = "https://api.dojah.io"
	SandboxBase = "https://sandbox.dojah.io"
	hostedBase  = "https://identity.dojah.io/verify/"
)

var (
	ucodeRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	refRe   = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,255}$`)
)

type Config struct {
	AppID     string
	SecretKey string
	Sandbox   bool
	// WidgetID is the published EasyOnboard flow used for Tier 2. Empty means Tier 2 stops at the
	// NIN check and a person does the rest.
	WidgetID string
	// BaseURL overrides the vendor host (tests). Anything but loopback must still be https.
	BaseURL       string
	AllowInsecure bool
	Timeout       time.Duration
}

type Provider struct {
	cfg  Config
	base *url.URL
	http *http.Client
}

func New(cfg Config) (*Provider, error) {
	if strings.TrimSpace(cfg.AppID) == "" || strings.TrimSpace(cfg.SecretKey) == "" {
		return nil, errors.New("dojah: app id and secret key are required")
	}
	if strings.ContainsAny(cfg.AppID+cfg.SecretKey, "\r\n") {
		return nil, errors.New("dojah: credentials contain control characters")
	}
	raw := cfg.BaseURL
	if raw == "" {
		raw = ProdBase
		if cfg.Sandbox {
			raw = SandboxBase
		}
	}
	base, err := httpx.ValidateBase(raw, cfg.AllowInsecure)
	if err != nil {
		return nil, fmt.Errorf("dojah: %w", err)
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 15 * time.Second
	}
	return &Provider{cfg: cfg, base: base, http: httpx.NewClient(cfg.Timeout)}, nil
}

type entity struct {
	FirstName   string `json:"first_name"`
	MiddleName  string `json:"middle_name"`
	LastName    string `json:"last_name"`
	DateOfBirth string `json:"date_of_birth"`
}

// call sends one authenticated request. Errors never carry the URL, which can hold the NIN.
func (p *Provider) call(ctx context.Context, method, path string, q url.Values, body any) (int, []byte, error) {
	u := *p.base
	u.Path = strings.TrimRight(u.Path, "/") + path
	u.RawQuery = q.Encode()
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, nil, errors.New("dojah: bad request")
		}
		rd = bytes.NewReader(b)
	}
	hr, err := http.NewRequestWithContext(ctx, method, u.String(), rd)
	if err != nil {
		return 0, nil, errors.New("dojah: bad request")
	}
	hr.Header.Set("AppId", p.cfg.AppID)
	hr.Header.Set("Authorization", p.cfg.SecretKey) // sent raw, not as Bearer
	hr.Header.Set("Accept", "application/json")
	if body != nil {
		hr.Header.Set("Content-Type", "application/json")
	}
	resp, err := p.http.Do(hr)
	if err != nil {
		return 0, nil, errors.New("dojah: request failed")
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := httpx.ReadBody(resp.Body)
	if err != nil {
		return 0, nil, errors.New("dojah: unreadable response")
	}
	return resp.StatusCode, b, nil
}

// Verify answers at once for Tier 1. For Tier 2 with a configured flow it returns Pending with the
// hosted link once the NIN check passes, and the verdict on later calls. Transport failures,
// throttling, provider outages and unexpected statuses of a lookup are errors (unknown outcome,
// retried); a flow that cannot be started is not, see below.
func (p *Provider) Verify(ctx context.Context, req app.VerifyRequest) (app.Result, error) {
	if req.Session != "" {
		return p.flowResult(ctx, req)
	}
	res, err := p.lookupNIN(ctx, req)
	if err != nil || res.Outcome != domain.Verified || req.Target < domain.Tier2 || p.cfg.WidgetID == "" {
		return res, err
	}
	flow, err := p.startFlow(ctx, req)
	if err != nil {
		// The NIN lookup is billed and has answered. Retrying the whole call would buy it again on
		// every sweep, so keep the Tier 1 answer: a person finishes Tier 2, told why.
		res.Reason = "tier_two_flow_unavailable"
		return res, nil
	}
	return flow, nil
}

func (p *Provider) lookupNIN(ctx context.Context, req app.VerifyRequest) (app.Result, error) {
	if !ninRe.MatchString(req.Sub.NationalID) {
		// Never send a malformed NIN (a case sealed before the NIN was required has none): a person
		// decides, the customer is not rejected for our gap.
		return app.Result{Outcome: domain.Review, Reason: "invalid_nin"}, nil
	}
	status, body, err := p.call(ctx, http.MethodGet, "/api/v1/kyc/nin/advance", url.Values{"nin": {req.Sub.NationalID}}, nil)
	if err != nil {
		return app.Result{}, err
	}
	switch {
	case status == http.StatusNotFound, status == http.StatusBadRequest:
		// Dojah documents 404 as "no record" but also as a wrong URL, and 400 as a malformed
		// request: a rejection is terminal, so a person looks.
		return app.Result{Outcome: domain.Review, Reason: "provider_rejected"}, nil
	case status < 200 || status > 299:
		// 401, 402 (wallet empty), 424 (registry unavailable), 429, 5xx: not an answer about the person.
		return app.Result{}, fmt.Errorf("dojah: status %d", status)
	}
	var out struct {
		Entity *entity `json:"entity"`
	}
	if err := json.Unmarshal(body, &out); err != nil || out.Entity == nil {
		return app.Result{}, errors.New("dojah: unrecognised response")
	}
	e := out.Entity
	dob, err := time.Parse("2006-01-02", strings.TrimSpace(e.DateOfBirth))
	if err != nil || e.LastName == "" && e.FirstName == "" {
		// A well-formed answer with fields we cannot read: a person decides, and the paid lookup
		// is not repeated every sweep.
		return app.Result{Outcome: domain.Review, Reason: "unrecognised_provider_status"}, nil
	}
	if dob.Format("2006-01-02") != req.Sub.DateOfBirth ||
		!adapters.NamesMatch(req.Sub.FullName, []string{e.FirstName, e.MiddleName, e.LastName}) {
		// A registry spelling or ordering difference is not proof of fraud: a person decides.
		return app.Result{Outcome: domain.Review, Reason: "identity_mismatch"}, nil
	}
	return app.Result{Outcome: domain.Verified, Assured: domain.Tier1}, nil
}

func (p *Provider) startFlow(ctx context.Context, req app.VerifyRequest) (app.Result, error) {
	status, body, err := p.call(ctx, http.MethodPost, "/api/v1/kyc/verification/initiate", nil, map[string]any{
		"widget_id": p.cfg.WidgetID, "reference_id": req.Ref,
	})
	if err != nil {
		return app.Result{}, err
	}
	if status < 200 || status > 299 {
		return app.Result{}, fmt.Errorf("dojah: initiate status %d", status)
	}
	var out struct {
		Entity struct {
			UCode     string `json:"ucode"`
			Reference string `json:"reference_id"`
		} `json:"entity"`
	}
	if json.Unmarshal(body, &out) != nil || !ucodeRe.MatchString(out.Entity.UCode) || !refRe.MatchString(out.Entity.Reference) {
		return app.Result{}, errors.New("dojah: unrecognised initiate response")
	}
	// The link is built here from a validated code, never taken from the response.
	return app.Result{Outcome: domain.Pending, Session: out.Entity.Reference, ActionURL: hostedBase + out.Entity.UCode}, nil
}

type check struct {
	Status bool `json:"status"`
}

type flow struct {
	Reference string `json:"reference_id"`
	Status    bool   `json:"status"`
	State     string `json:"verification_status"`
	Data      struct {
		ID struct {
			Status bool `json:"status"`
			Data   struct {
				IDData struct {
					FirstName      string `json:"first_name"`
					MiddleName     string `json:"middle_name"`
					LastName       string `json:"last_name"`
					DateOfBirth    string `json:"date_of_birth"`
					DocumentNumber string `json:"document_number"`
				} `json:"id_data"`
			} `json:"data"`
		} `json:"id"`
		Selfie     check `json:"selfie"`
		Government struct {
			Data struct {
				NIN struct {
					Entity struct {
						NIN string `json:"nin"`
					} `json:"entity"`
				} `json:"nin"`
			} `json:"data"`
		} `json:"government_data"`
		Address struct {
			Status bool `json:"status"`
			Data   struct {
				Location struct {
					Address struct {
						Name string `json:"name"`
					} `json:"address_location"`
				} `json:"location"`
			} `json:"data"`
		} `json:"address"`
	} `json:"data"`
}

// flowResult reads the hosted flow. The session exists only because the NIN check passed.
func (p *Provider) flowResult(ctx context.Context, req app.VerifyRequest) (app.Result, error) {
	if !refRe.MatchString(req.Session) {
		return app.Result{Outcome: domain.Review, Reason: "invalid_session"}, nil
	}
	status, body, err := p.call(ctx, http.MethodGet, "/api/v1/kyc/verification", url.Values{"reference_id": {req.Session}}, nil)
	if err != nil {
		return app.Result{}, err
	}
	if status < 200 || status > 299 {
		return app.Result{}, fmt.Errorf("dojah: verification status %d", status)
	}
	var f flow
	if json.Unmarshal(body, &f) != nil {
		return app.Result{}, errors.New("dojah: unrecognised verification response")
	}
	if f.Reference != req.Session {
		return app.Result{Outcome: domain.Review, Reason: "binding_mismatch"}, nil
	}
	switch strings.ToLower(strings.TrimSpace(f.State)) {
	case "ongoing", "pending":
		return app.Result{Outcome: domain.Pending}, nil
	case "abandoned":
		return app.Result{Outcome: domain.Failed, Reason: "session_expired"}, nil
	case "failed":
		return app.Result{Outcome: domain.Review, Reason: "provider_declined"}, nil
	case "completed":
	default:
		return app.Result{Outcome: domain.Review, Reason: "unrecognised_provider_status"}, nil
	}
	if !f.Status || !f.Data.ID.Status || !f.Data.Selfie.Status || !f.Data.Address.Status {
		return app.Result{Outcome: domain.Review, Reason: "checks_incomplete"}, nil
	}
	d := f.Data.ID.Data.IDData
	// The ID shown in the flow must be the NIN holder's: same date of birth and name, the typed
	// document, and (when the flow ran its own NIN step) the same NIN.
	nin := f.Data.Government.Data.NIN.Entity.NIN
	if !adapters.NamesMatch(req.Sub.FullName, []string{d.FirstName, d.MiddleName, d.LastName}) ||
		strings.TrimSpace(d.DateOfBirth) != req.Sub.DateOfBirth ||
		!adapters.SameDocument(req.Sub.DocumentNumber, d.DocumentNumber) ||
		nin != "" && nin != req.Sub.NationalID {
		return app.Result{Outcome: domain.Review, Reason: "identity_mismatch"}, nil
	}
	// Every part the customer gave must be in the address Dojah verified, not only the street:
	// the parts are what a payment provider is later sent.
	verified, a := f.Data.Address.Data.Location.Address.Name, req.Sub.Address
	if !adapters.NigerianAddressMatches(a.Line1, a.Line2, a.City, a.State, a.PostalCode, verified) {
		return app.Result{Outcome: domain.Review, Reason: "address_unverified"}, nil
	}
	return app.Result{Outcome: domain.Verified, Assured: domain.Tier2}, nil
}

// Screen checks PEP, sanctions, warning and adverse-media lists. Only an explicit "No Match" is
// clear. The date of birth is left out on purpose: the documented format is ambiguous
// (12-10-2000), and a wrong date would narrow matches away.
func (p *Provider) Screen(ctx context.Context, ref string, sub domain.Submission) (bool, error) {
	status, body, err := p.call(ctx, http.MethodPost, "/api/v2/aml/screening", nil, map[string]any{
		"schema":            "individual",
		"unique_reference":  ref,
		"properties":        map[string]any{"names": sub.FullName, "id_number": ""},
		"screening_options": map[string]any{"pep_check": true, "sanction": true, "adverse_media_check": true},
	})
	if err != nil {
		return false, err
	}
	if status < 200 || status > 299 {
		return false, fmt.Errorf("dojah: screening status %d", status)
	}
	var out struct {
		Entity struct {
			EntityID    string `json:"entity_id"`
			MatchStatus string `json:"match_status"`
		} `json:"entity"`
	}
	if json.Unmarshal(body, &out) != nil || out.Entity.MatchStatus == "" ||
		out.Entity.EntityID != "" && out.Entity.EntityID != ref {
		return false, errors.New("dojah: unrecognised screening response")
	}
	return strings.EqualFold(out.Entity.MatchStatus, "No Match"), nil
}

var (
	_ app.KYCProvider = (*Provider)(nil)
	_ app.Screener    = (*Provider)(nil)
)

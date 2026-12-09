// Package dojah verifies Nigerian identities through Dojah's NIN advance lookup (synchronous).
// The submitted NIN is looked up; the answer is Verified only when the registry's date of birth
// matches and the submitted first and last names each equal a registry name component exactly.
// The NIN and names are never logged and never appear in returned errors.
package dojah

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
)

type Config struct {
	AppID     string
	SecretKey string
	Sandbox   bool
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
	FirstName  string `json:"firstname"`
	MiddleName string `json:"middlename"`
	Surname    string `json:"surname"`
	BirthDate  string `json:"birthdate"`
}

// Verify is synchronous: it never returns Pending. Transport failures, throttling, provider
// outages and unexpected statuses are errors (unknown outcome, retried); only an explicit
// "no such record / bad input" answer or a mismatch fails the case.
func (p *Provider) Verify(ctx context.Context, req app.VerifyRequest) (app.Result, error) {
	if !ninRe.MatchString(req.Sub.NationalID) {
		// Never send a malformed NIN (a case sealed before the NIN was required has none): a person
		// decides, the customer is not rejected for our gap.
		return app.Result{Outcome: domain.Review, Reason: "invalid_nin"}, nil
	}
	q := url.Values{"nin": {req.Sub.NationalID}}
	u := *p.base
	u.Path = strings.TrimRight(u.Path, "/") + "/api/v1/kyc/nin/advance"
	u.RawQuery = q.Encode()
	hr, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return app.Result{}, errors.New("dojah: bad request")
	}
	hr.Header.Set("AppId", p.cfg.AppID)
	hr.Header.Set("Authorization", p.cfg.SecretKey)
	hr.Header.Set("Accept", "application/json")
	resp, err := p.http.Do(hr)
	if err != nil {
		// err embeds the URL (with the NIN): report only that the call failed.
		return app.Result{}, errors.New("dojah: request failed")
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := httpx.ReadBody(resp.Body)
	if err != nil {
		return app.Result{}, errors.New("dojah: unreadable response")
	}
	switch {
	case resp.StatusCode == http.StatusNotFound, resp.StatusCode == http.StatusBadRequest, resp.StatusCode == http.StatusUnprocessableEntity:
		// "No such NIN" or a problem with our request, path or account: indistinguishable without
		// the vendor's sandbox, and a rejection is terminal, so a person looks.
		// ponytail: once the sandbox confirms Dojah's exact "no record" payload, reject only that.
		return app.Result{Outcome: domain.Review, Reason: "provider_rejected"}, nil
	case resp.StatusCode < 200 || resp.StatusCode > 299:
		// 402 (out of credit), 408, 424, 429, 5xx and anything else: not an answer about the person.
		return app.Result{}, fmt.Errorf("dojah: status %d", resp.StatusCode)
	}
	var out struct {
		Entity *entity `json:"entity"`
	}
	if err := json.Unmarshal(body, &out); err != nil || out.Entity == nil {
		return app.Result{}, errors.New("dojah: unrecognised response")
	}
	e := out.Entity
	dob, err := time.Parse("2006-01-02", strings.TrimSpace(e.BirthDate))
	if err != nil || e.Surname == "" && e.FirstName == "" {
		// A well-formed answer with fields we cannot read: a person decides, and the paid lookup
		// is not repeated every sweep.
		return app.Result{Outcome: domain.Review, Reason: "unrecognised_provider_status"}, nil
	}
	if dob.Format("2006-01-02") != req.Sub.DateOfBirth ||
		!adapters.NamesMatch(req.Sub.FullName, []string{e.FirstName, e.MiddleName, e.Surname}) {
		// A registry spelling or ordering difference is not proof of fraud: a person decides.
		return app.Result{Outcome: domain.Review, Reason: "identity_mismatch"}, nil
	}
	return app.Result{Outcome: domain.Verified}, nil
}

var _ app.KYCProvider = (*Provider)(nil)

// Package httpprovider is the reusable HTTP client behind every payout provider
// integration. A new provider is a Dialect (how to ask, how to read the answer)
// plus an Authenticator; everything that is easy to get wrong lives here, once:
//
//   - the claim key is sent as the idempotency key on every submission
//   - TLS only (unless explicitly allowed for a local sandbox), no redirects,
//     bounded response size, bounded time (the caller's context)
//   - anything not certain is Unknown: transport errors, timeouts, 5xx, 429,
//     redirects, malformed bodies, an "accepted" with no reference
//   - reason codes are sanitised, so raw provider text never reaches the domain
//   - errors carry no URL query, no request body and no destination details
package httpprovider

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/kwegofx/kwegofx/internal/payout/app"
)

// Call is one request a dialect wants made. Path is escaped by the dialect
// (url.PathEscape for every dynamic segment) and never carries credentials.
type Call struct {
	Method string
	Path   string
	Body   []byte // JSON, or nil
}

// Dialect is everything provider-specific. It must be a pure mapping: no I/O,
// no clock, no logging, no state. Parse methods must fail closed: anything they
// do not positively recognise is Unknown.
type Dialect interface {
	SubmitCall(app.SubmitRequest) (Call, error)
	ParseSubmit(status int, body []byte) app.SubmitResult
	LookupCall(claimKey string) (Call, error)
	ParseLookup(status int, body []byte) app.LookupResult
}

// Authenticator signs or authorises an outgoing request (headers only).
type Authenticator interface {
	Authenticate(r *http.Request, body []byte) error
}

// Config configures one provider connection.
type Config struct {
	Name    string // the provider's name as payouts carry it, e.g. "reference"
	BaseURL string // https://host[/prefix]; no credentials in the URL
	Dialect Dialect
	Auth    Authenticator
	// AllowInsecure permits http:// for a local sandbox or test server. Never set in production.
	AllowInsecure bool
	HTTP          *http.Client // optional; the default has no redirects and a 60s ceiling
	MaxResponse   int64        // bytes; default 1 MiB
}

// Client implements app.PayoutProvider over HTTP.
type Client struct {
	cfg  Config
	base *url.URL
	http *http.Client
}

var _ app.PayoutProvider = (*Client)(nil)

// New validates the configuration. It does not contact the provider.
func New(cfg Config) (*Client, error) {
	if cfg.Name == "" || cfg.Dialect == nil || cfg.Auth == nil {
		return nil, errors.New("httpprovider: name, dialect and authenticator are required")
	}
	u, err := url.Parse(cfg.BaseURL)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("httpprovider: base URL must be scheme://host[/prefix] with no credentials, query or fragment")
	}
	if u.Scheme != "https" && (!cfg.AllowInsecure || u.Scheme != "http") {
		return nil, errors.New("httpprovider: base URL must be https")
	}
	if u.Scheme == "http" && !IsLoopbackHost(u.Hostname()) {
		return nil, errors.New("httpprovider: plain http is only allowed to a loopback address") // holds here too, not just in config
	}
	if cfg.MaxResponse <= 0 {
		cfg.MaxResponse = 1 << 20
	}
	h := cfg.HTTP
	if h == nil {
		h = &http.Client{Timeout: 60 * time.Second}
	}
	hc := *h
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse } // never follow: a redirect is a surprise
	return &Client{cfg: cfg, base: u, http: &hc}, nil
}

// Submit is idempotent at the provider because the claim key is the idempotency
// key. It never retries: the caller (the payout service) owns retry policy.
func (c *Client) Submit(ctx context.Context, req app.SubmitRequest) (app.SubmitResult, error) {
	call, err := c.cfg.Dialect.SubmitCall(req)
	if err != nil {
		return app.SubmitResult{}, fmt.Errorf("%s: cannot build submission: %w", c.cfg.Name, err)
	}
	status, body, err := c.do(ctx, call, req.ClaimKey)
	if err != nil {
		return app.SubmitResult{}, fmt.Errorf("%s: submit: %w", c.cfg.Name, err)
	}
	if uncertainStatus(status) {
		return app.SubmitResult{}, fmt.Errorf("%s: submit: provider answered %d", c.cfg.Name, status)
	}
	res := c.cfg.Dialect.ParseSubmit(status, body)
	switch res.Outcome {
	case app.Accepted:
		if res.Reference == "" {
			return app.SubmitResult{}, fmt.Errorf("%s: submit: accepted without a reference", c.cfg.Name)
		}
		res.Code = ""
	case app.Rejected:
		res.Code, res.Reference = cleanCode(res.Code, "provider_rejected"), ""
	default:
		return app.SubmitResult{}, nil
	}
	return res, nil
}

// Lookup is read-only. A failed lookup is an error, never a status.
func (c *Client) Lookup(ctx context.Context, claimKey string) (app.LookupResult, error) {
	call, err := c.cfg.Dialect.LookupCall(claimKey)
	if err != nil {
		return app.LookupResult{}, fmt.Errorf("%s: cannot build lookup: %w", c.cfg.Name, err)
	}
	status, body, err := c.do(ctx, call, "")
	if err != nil {
		return app.LookupResult{}, fmt.Errorf("%s: lookup: %w", c.cfg.Name, err)
	}
	if uncertainStatus(status) {
		return app.LookupResult{}, fmt.Errorf("%s: lookup: provider answered %d", c.cfg.Name, status)
	}
	res := c.cfg.Dialect.ParseLookup(status, body)
	if res.Status == app.LookupFailed {
		res.Code = cleanCode(res.Code, "provider_failed")
	} else {
		res.Code = ""
	}
	return res, nil
}

// uncertainStatus: whatever the dialect thinks, these say "we do not know".
func uncertainStatus(s int) bool { return s >= 500 || s == 429 || s == 408 || (s >= 300 && s < 400) }

var codeRe = regexp.MustCompile(`^[a-z0-9_]{1,64}$`)

// cleanCode keeps provider-neutral reason codes and drops anything else, so raw
// provider text (which may echo personal data) never reaches the domain or a log.
func cleanCode(code, fallback string) string {
	code = strings.ToLower(strings.TrimSpace(code))
	if codeRe.MatchString(code) {
		return code
	}
	return fallback
}

func (c *Client) do(ctx context.Context, call Call, idempotencyKey string) (int, []byte, error) {
	if call.Method == "" || !strings.HasPrefix(call.Path, "/") || strings.ContainsAny(call.Path, "?#") {
		return 0, nil, errors.New("dialect produced an invalid call")
	}
	u := *c.base
	u.Path = strings.TrimRight(u.Path, "/") + call.Path
	u.RawPath = ""
	req, err := http.NewRequestWithContext(ctx, call.Method, u.String(), bytes.NewReader(call.Body))
	if err != nil {
		return 0, nil, errors.New("invalid request")
	}
	req.Header.Set("Accept", "application/json")
	if call.Body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if idempotencyKey != "" {
		req.Header.Set("Idempotency-Key", idempotencyKey)
	}
	if err := c.cfg.Auth.Authenticate(req, call.Body); err != nil {
		return 0, nil, errors.New("could not authenticate request")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err // drop the URL: it is noise at best
		}
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, c.cfg.MaxResponse+1))
	if err != nil {
		return 0, nil, errors.New("reading response failed")
	}
	if int64(len(body)) > c.cfg.MaxResponse {
		return 0, nil, errors.New("response too large")
	}
	return resp.StatusCode, body, nil
}

// IsLoopbackHost reports whether host is a loopback IP. A name such as "localhost" is not
// trusted: it could resolve anywhere.
func IsLoopbackHost(host string) bool {
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

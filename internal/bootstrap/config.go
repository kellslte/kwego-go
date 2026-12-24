// Package bootstrap is the composition root: the one place that knows every
// concrete type and wires them together. cmd/api and cmd/worker call it; nothing
// else may import adapters across contexts.
package bootstrap

import (
	"encoding/base64"
	"errors"
	"fmt"
	"github.com/kwegofx/kwegofx/internal/platform/money"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/kwegofx/kwegofx/internal/payout/adapters/provider/httpprovider"
	"github.com/kwegofx/kwegofx/internal/platform/httpx"
)

// catalog lists the provider integrations this build contains. ADDING A PROVIDER
// is one entry here plus its dialect package (see README, "Add a provider").
var catalog = map[string]struct {
	Dialect httpprovider.Dialect
	Events  httpprovider.EventDialect
}{
	"reference": {httpprovider.Reference{}, httpprovider.Reference{}},
}

// ProviderConfig is one enabled provider's connection details.
type ProviderConfig struct {
	Name           string
	BaseURL        string
	KeyID          string
	Secret         []byte
	WebhookSecrets [][]byte
	AllowInsecure  bool // local sandbox only
}

// Config is everything the processes read from the environment.
type Config struct {
	DatabaseURL string
	APIAddr     string
	MetricsAddr string
	Providers   []ProviderConfig
	Currencies  []money.Currency // currencies payouts run in; their platform accounts are provisioned and checked
	SweepEvery  time.Duration
	AuditEvery  time.Duration
	AuditWindow time.Duration
	RelayEvery  time.Duration

	// TrustedProxies are the proxies whose X-Forwarded-For is believed for a caller's address.
	TrustedProxies []netip.Prefix

	// ShutdownDrain is how long the api keeps serving, with /readyz failing, after a stop signal,
	// so a load balancer stops routing to it first. ShutdownGrace then bounds how long in-flight
	// requests (api) or job runs (worker) may take to finish before they are cut.
	ShutdownDrain time.Duration
	ShutdownGrace time.Duration

	// EncryptionKeys seal personal data and queued messages at rest. CurrentKey seals new data;
	// the others only open old data (rotation). Required to run the identity-side contexts.
	EncryptionKeys map[string][]byte
	CurrentKey     string

	// Vendors are the email, SMS and KYC services; unset ones stay fail-closed placeholders.
	Vendors Vendors
}

const minSecret = 16

// LoadConfig reads and validates the environment. It never echoes a secret in an error.
//
//	KWEGO_DATABASE_URL            required
//	KWEGO_ADDR                    api listen address            (default 127.0.0.1:8080)
//	KWEGO_METRICS_ADDR            worker metrics address        (default 127.0.0.1:9100)
//	KWEGO_SWEEP_EVERY             payout sweep period           (default 15s, minimum 1s)
//	KWEGO_AUDIT_EVERY             ledger audit period           (default 1h, minimum 1m)
//	KWEGO_AUDIT_WINDOW            how far back an audit looks   (default 48h)
//	KWEGO_RELAY_EVERY             message relay period          (default 10s, minimum 1s)
//	KWEGO_SHUTDOWN_DRAIN          api: keep serving, not ready, after a stop signal (default 0s)
//	KWEGO_SHUTDOWN_GRACE          time in-flight requests / job runs get to finish  (default 30s)
//	KWEGO_LOG_*                   see internal/platform/logging
//	KWEGO_TRUSTED_PROXIES         comma list of proxy CIDRs whose X-Forwarded-For is believed (default none)
//	KWEGO_ENCRYPTION_KEYS         ID:BASE64 list of 32-byte keys, e.g. k1:...,k2:...  (never logged)
//	KWEGO_ENCRYPTION_KEY_CURRENT  the ID in that list that seals new data
//	KWEGO_PAYOUT_CURRENCIES       CODE:EXPONENT list, e.g. GBP:2,NGN:2 (required with a provider)
//	KWEGO_SMTP_HOST, _FROM_ADDRESS (required together), _PORT, _USERNAME, _PASSWORD, _ENCRYPTION (starttls|ssl|none), _FROM_NAME
//	KWEGO_TWILIO_ACCOUNT_SID, _AUTH_TOKEN, _FROM          SMS for phone codes (all three or none)
//	KWEGO_DOJAH_APP_ID, _SECRET_KEY, _MODE (production|sandbox)   Nigerian NIN check
//	KWEGO_DIDIT_API_KEY, _WORKFLOW_ID, _ENVIRONMENT (production|sandbox), optional _CALLBACK_URL   other countries
//	KWEGO_SCREENING               empty (fail closed) or provider_embedded (needs Didit; Nigeria uses Dojah AML if configured, else manual)
//	KWEGO_CLEARJUNCTION_BASE_URL, _API_KEY, _API_PASSWORD, _POSTBACK_URL, KWEGO_FUNDING_IBAN_KEY (all or none), optional _WALLET_UUID, _IBAN_COUNTRY (GB)
//	KWEGO_FUNDING_PILOT_PARTIES   comma list of party ids that may open a GBP/EUR account
//	KWEGO_PROVIDERS               comma list of enabled providers, from the catalog
//	KWEGO_PROVIDER_<NAME>_BASE_URL, _KEY_ID, _SECRET, _WEBHOOK_SECRETS (comma list), _ALLOW_INSECURE
func LoadConfig(env func(string) string) (Config, error) {
	c := Config{
		DatabaseURL: env("KWEGO_DATABASE_URL"),
		APIAddr:     or(env("KWEGO_ADDR"), "127.0.0.1:8080"),
		MetricsAddr: or(env("KWEGO_METRICS_ADDR"), "127.0.0.1:9100"),
	}
	if host, _, err := net.SplitHostPort(c.MetricsAddr); err != nil || (!httpprovider.IsLoopbackHost(host) && env("KWEGO_METRICS_PUBLIC") != "true") {
		return Config{}, errors.New("KWEGO_METRICS_ADDR must be a loopback host:port (unauthenticated); set KWEGO_METRICS_PUBLIC=true only behind a trusted network or proxy")
	}
	if c.DatabaseURL == "" {
		return Config{}, errors.New("KWEGO_DATABASE_URL is required")
	}
	var err error
	if c.SweepEvery, err = duration(env, "KWEGO_SWEEP_EVERY", 15*time.Second, time.Second); err != nil {
		return Config{}, err
	}
	if c.AuditEvery, err = duration(env, "KWEGO_AUDIT_EVERY", time.Hour, time.Minute); err != nil {
		return Config{}, err
	}
	if c.AuditWindow, err = duration(env, "KWEGO_AUDIT_WINDOW", 48*time.Hour, time.Hour); err != nil {
		return Config{}, err
	}
	if c.RelayEvery, err = duration(env, "KWEGO_RELAY_EVERY", 10*time.Second, time.Second); err != nil {
		return Config{}, err
	}
	if c.TrustedProxies, err = httpx.ParsePrefixes(split(env("KWEGO_TRUSTED_PROXIES"))); err != nil {
		return Config{}, fmt.Errorf("KWEGO_TRUSTED_PROXIES: %w", err)
	}
	if c.ShutdownDrain, err = duration(env, "KWEGO_SHUTDOWN_DRAIN", 0, 0); err != nil {
		return Config{}, err
	}
	if c.ShutdownGrace, err = duration(env, "KWEGO_SHUTDOWN_GRACE", 30*time.Second, time.Second); err != nil {
		return Config{}, err
	}
	if raw := env("KWEGO_ENCRYPTION_KEYS"); raw != "" {
		c.EncryptionKeys = map[string][]byte{}
		for _, spec := range split(raw) {
			kid, b64, ok := strings.Cut(spec, ":")
			key, derr := base64.StdEncoding.DecodeString(b64)
			if !ok || kid == "" || derr != nil || len(key) != 32 {
				return Config{}, errors.New("KWEGO_ENCRYPTION_KEYS: use ID:BASE64 pairs, each key exactly 32 bytes")
			}
			if _, dup := c.EncryptionKeys[kid]; dup {
				return Config{}, errors.New("KWEGO_ENCRYPTION_KEYS: a key id appears twice")
			}
			c.EncryptionKeys[kid] = key
		}
		c.CurrentKey = env("KWEGO_ENCRYPTION_KEY_CURRENT")
		if _, ok := c.EncryptionKeys[c.CurrentKey]; !ok {
			return Config{}, errors.New("KWEGO_ENCRYPTION_KEY_CURRENT must name a key in KWEGO_ENCRYPTION_KEYS")
		}
	}
	if c.Vendors, err = loadVendors(env); err != nil {
		return Config{}, err
	}
	if c.Vendors.ClearJunction != nil && len(c.EncryptionKeys) == 0 {
		return Config{}, errors.New("KWEGO_CLEARJUNCTION_* needs KWEGO_ENCRYPTION_KEYS: funding would otherwise be silently off")
	}
	for _, spec := range split(env("KWEGO_PAYOUT_CURRENCIES")) {
		code, exp, ok := strings.Cut(spec, ":")
		e, perr := strconv.ParseUint(exp, 10, 8)
		if !ok || perr != nil {
			return Config{}, errors.New("KWEGO_PAYOUT_CURRENCIES: use CODE:EXPONENT pairs, for example GBP:2,NGN:2")
		}
		cur, cerr := money.NewCurrency(strings.ToUpper(code), uint8(e))
		if cerr != nil {
			return Config{}, fmt.Errorf("KWEGO_PAYOUT_CURRENCIES: %w", cerr)
		}
		c.Currencies = append(c.Currencies, cur)
	}
	for _, name := range split(env("KWEGO_PROVIDERS")) {
		if _, ok := catalog[name]; !ok {
			return Config{}, fmt.Errorf("KWEGO_PROVIDERS: %q is not a provider in this build", name)
		}
		pre := "KWEGO_PROVIDER_" + strings.ToUpper(name) + "_"
		p := ProviderConfig{
			Name: name, BaseURL: env(pre + "BASE_URL"), KeyID: env(pre + "KEY_ID"),
			Secret: []byte(env(pre + "SECRET")), AllowInsecure: env(pre+"ALLOW_INSECURE") == "true",
		}
		for _, s := range split(env(pre + "WEBHOOK_SECRETS")) {
			p.WebhookSecrets = append(p.WebhookSecrets, []byte(s))
		}
		switch {
		case p.BaseURL == "" || p.KeyID == "":
			return Config{}, fmt.Errorf("provider %s: %sBASE_URL and %sKEY_ID are required", name, pre, pre)
		case len(p.Secret) < minSecret:
			return Config{}, fmt.Errorf("provider %s: %sSECRET must be at least %d characters", name, pre, minSecret)
		case p.AllowInsecure && !loopback(p.BaseURL):
			return Config{}, fmt.Errorf("provider %s: %sALLOW_INSECURE is only honoured for a loopback BASE_URL", name, pre)
		case len(p.WebhookSecrets) == 0:
			return Config{}, fmt.Errorf("provider %s: %sWEBHOOK_SECRETS is required (a provider that cannot be verified is not enabled)", name, pre)
		}
		for _, s := range p.WebhookSecrets {
			if len(s) < minSecret {
				return Config{}, fmt.Errorf("provider %s: every webhook secret must be at least %d characters", name, minSecret)
			}
		}
		c.Providers = append(c.Providers, p)
	}
	if len(c.Providers) > 0 && len(c.Currencies) == 0 {
		return Config{}, errors.New("KWEGO_PAYOUT_CURRENCIES is required when a provider is enabled (its platform accounts are checked at start)")
	}
	return c, nil
}

func or(v, d string) string {
	if v == "" {
		return d
	}
	return v
}

func split(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func duration(env func(string) string, key string, def, min time.Duration) (time.Duration, error) {
	v := env(key)
	if v == "" {
		return def, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil || d < min {
		return 0, fmt.Errorf("%s must be a duration of at least %s", key, min)
	}
	return d, nil
}

// loopback reports whether the URL points at this machine; plain http is only ever allowed there.
func loopback(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && httpprovider.IsLoopbackHost(u.Hostname())
}

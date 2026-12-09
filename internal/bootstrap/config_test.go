package bootstrap_test

import (
	"bytes"
	"encoding/base64"
	"strings"
	"testing"
	"time"

	"github.com/kwegofx/kwegofx/internal/bootstrap"
)

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

var good = map[string]string{
	"KWEGO_DATABASE_URL": "postgres://x", "KWEGO_PROVIDERS": "reference", "KWEGO_PAYOUT_CURRENCIES": "GBP:2, ngn:2",
	"KWEGO_PROVIDER_REFERENCE_BASE_URL": "https://api.example.com", "KWEGO_PROVIDER_REFERENCE_KEY_ID": "k",
	"KWEGO_PROVIDER_REFERENCE_SECRET":          "0123456789abcdef",
	"KWEGO_PROVIDER_REFERENCE_WEBHOOK_SECRETS": "0123456789abcdef, fedcba9876543210",
}

func with(over map[string]string) map[string]string {
	m := map[string]string{}
	for k, v := range good {
		m[k] = v
	}
	for k, v := range over {
		if v == "-" {
			delete(m, k)
		} else {
			m[k] = v
		}
	}
	return m
}

func TestLoadConfigDefaultsAndProviders(t *testing.T) {
	c, err := bootstrap.LoadConfig(env(good))
	if err != nil {
		t.Fatal(err)
	}
	if c.SweepEvery != 15*time.Second || c.AuditEvery != time.Hour || c.AuditWindow != 48*time.Hour ||
		c.APIAddr != "127.0.0.1:8080" || c.MetricsAddr != "127.0.0.1:9100" {
		t.Fatalf("defaults: %+v", c)
	}
	if len(c.Providers) != 1 || c.Providers[0].Name != "reference" || len(c.Providers[0].WebhookSecrets) != 2 || c.Providers[0].AllowInsecure {
		t.Fatalf("%+v", c.Providers)
	}
	// No providers is a valid configuration: nothing can be submitted, everything fails closed.
	if c, err := bootstrap.LoadConfig(env(map[string]string{"KWEGO_DATABASE_URL": "x"})); err != nil || len(c.Providers) != 0 {
		t.Fatalf("%+v %v", c, err)
	}
}

func TestLoadConfigRefusesBadConfigurationWithoutEchoingSecrets(t *testing.T) {
	bad := map[string]map[string]string{
		"no database":            with(map[string]string{"KWEGO_DATABASE_URL": "-"}),
		"unknown provider":       with(map[string]string{"KWEGO_PROVIDERS": "reference,mystery"}),
		"no base url":            with(map[string]string{"KWEGO_PROVIDER_REFERENCE_BASE_URL": "-"}),
		"no key id":              with(map[string]string{"KWEGO_PROVIDER_REFERENCE_KEY_ID": "-"}),
		"short secret":           with(map[string]string{"KWEGO_PROVIDER_REFERENCE_SECRET": "short-sekret"}),
		"no webhook secret":      with(map[string]string{"KWEGO_PROVIDER_REFERENCE_WEBHOOK_SECRETS": "-"}),
		"short webhook secret":   with(map[string]string{"KWEGO_PROVIDER_REFERENCE_WEBHOOK_SECRETS": "0123456789abcdef,tiny-hook"}),
		"sweep too fast":         with(map[string]string{"KWEGO_SWEEP_EVERY": "10ms"}),
		"sweep not a duration":   with(map[string]string{"KWEGO_SWEEP_EVERY": "often"}),
		"audit too frequent":     with(map[string]string{"KWEGO_AUDIT_EVERY": "5s"}),
		"audit window too small": with(map[string]string{"KWEGO_AUDIT_WINDOW": "1m"}),
	}
	for name, m := range bad {
		_, err := bootstrap.LoadConfig(env(m))
		if err == nil {
			t.Errorf("%s: accepted", name)
			continue
		}
		for _, secret := range []string{"short-sekret", "tiny-hook", "0123456789abcdef"} {
			if strings.Contains(err.Error(), secret) {
				t.Errorf("%s: error echoes a secret: %v", name, err)
			}
		}
	}
}

func TestInsecureTransportOnlyForLoopback(t *testing.T) {
	if _, err := bootstrap.LoadConfig(env(with(map[string]string{"KWEGO_PROVIDER_REFERENCE_ALLOW_INSECURE": "true"}))); err == nil {
		t.Fatal("ALLOW_INSECURE must be refused for a non-loopback provider")
	}
	ok := with(map[string]string{"KWEGO_PROVIDER_REFERENCE_ALLOW_INSECURE": "true", "KWEGO_PROVIDER_REFERENCE_BASE_URL": "http://127.0.0.1:9090"})
	if c, err := bootstrap.LoadConfig(env(ok)); err != nil || !c.Providers[0].AllowInsecure {
		t.Fatalf("%v", err)
	}
}

func TestMetricsAddressMustBeLoopbackUnlessOptedIn(t *testing.T) {
	for _, addr := range []string{":9100", "0.0.0.0:9100", "metrics.internal:9100", "9100"} {
		if _, err := bootstrap.LoadConfig(env(with(map[string]string{"KWEGO_METRICS_ADDR": addr}))); err == nil {
			t.Errorf("%q must be refused", addr)
		}
	}
	if _, err := bootstrap.LoadConfig(env(with(map[string]string{"KWEGO_METRICS_ADDR": ":9100", "KWEGO_METRICS_PUBLIC": "true"}))); err != nil {
		t.Fatal(err)
	}
}

func TestPayoutCurrenciesAreParsedAndRequiredWithAProvider(t *testing.T) {
	c, err := bootstrap.LoadConfig(env(good))
	if err != nil || len(c.Currencies) != 2 || c.Currencies[1].Code() != "NGN" {
		t.Fatalf("%v %+v", err, c.Currencies)
	}
	for _, bad := range []string{"-", "GBP", "GBP:x", "GB:2", "GBP:999"} {
		if _, err := bootstrap.LoadConfig(env(with(map[string]string{"KWEGO_PAYOUT_CURRENCIES": bad}))); err == nil {
			t.Errorf("%q must be refused", bad)
		}
	}
}

func TestEncryptionKeysAreValidatedAndNeverEchoed(t *testing.T) {
	k := func(b byte) string { return base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{b}, 32)) }
	ok := with(map[string]string{"KWEGO_ENCRYPTION_KEYS": "k1:" + k(1) + ",k2:" + k(2), "KWEGO_ENCRYPTION_KEY_CURRENT": "k2"})
	c, err := bootstrap.LoadConfig(env(ok))
	if err != nil || len(c.EncryptionKeys) != 2 || c.CurrentKey != "k2" {
		t.Fatalf("%v", err)
	}
	for name, over := range map[string]map[string]string{
		"duplicate id":    {"KWEGO_ENCRYPTION_KEYS": "k1:" + k(1) + ",k1:" + k(2), "KWEGO_ENCRYPTION_KEY_CURRENT": "k1"},
		"short key":       {"KWEGO_ENCRYPTION_KEYS": "k1:" + base64.StdEncoding.EncodeToString([]byte("short")), "KWEGO_ENCRYPTION_KEY_CURRENT": "k1"},
		"unknown current": {"KWEGO_ENCRYPTION_KEYS": "k1:" + k(1), "KWEGO_ENCRYPTION_KEY_CURRENT": "k9"},
		"not base64":      {"KWEGO_ENCRYPTION_KEYS": "k1:!!!", "KWEGO_ENCRYPTION_KEY_CURRENT": "k1"},
	} {
		_, err := bootstrap.LoadConfig(env(with(over)))
		if err == nil {
			t.Errorf("%s accepted", name)
		} else if strings.Contains(err.Error(), k(1)) || strings.Contains(err.Error(), "!!!") {
			t.Errorf("%s: error echoes key material", name)
		}
	}
}

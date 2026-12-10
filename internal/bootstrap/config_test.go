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

func TestVendorConfigGroupsAreAllOrNothingAndNeverEchoSecrets(t *testing.T) {
	full := map[string]string{
		"KWEGO_SMTP_HOST": "smtp.example.com", "KWEGO_SMTP_FROM_ADDRESS": "no-reply@example.com",
		"KWEGO_SMTP_USERNAME": "u", "KWEGO_SMTP_PASSWORD": "smtp-secret-value",
		"KWEGO_TWILIO_ACCOUNT_SID": "ACaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "KWEGO_TWILIO_AUTH_TOKEN": "twilio-secret-value", "KWEGO_TWILIO_FROM": "+14155550100",
		"KWEGO_DOJAH_APP_ID": "app", "KWEGO_DOJAH_SECRET_KEY": "dojah-secret-value", "KWEGO_DOJAH_MODE": "sandbox", "KWEGO_DOJAH_TIER2_WIDGET_ID": "w2", "KWEGO_DIDIT_TIER2_WORKFLOW_ID": "wf2",
		"KWEGO_DIDIT_API_KEY": "didit-secret-value", "KWEGO_DIDIT_WORKFLOW_ID": "wf", "KWEGO_DIDIT_ENVIRONMENT": "sandbox",
		"KWEGO_SCREENING": "provider_embedded",
	}
	c, err := bootstrap.LoadConfig(env(with(full)))
	if err != nil {
		t.Fatal(err)
	}
	v := c.Vendors
	if v.SMTP == nil || v.SMTP.Port != "587" || v.Twilio == nil || v.Dojah == nil || !v.Dojah.Sandbox || v.Didit == nil || v.Didit.Production || v.Screening != "provider_embedded" {
		t.Fatalf("%+v", v)
	}
	if v.Dojah.WidgetID != "w2" || v.Didit.Tier2WorkflowID != "wf2" {
		t.Fatalf("tier 2 flows not read: %+v %+v", v.Dojah, v.Didit)
	}
	// None configured is fine: placeholders stay.
	if c, err = bootstrap.LoadConfig(env(good)); err != nil || c.Vendors.SMTP != nil || c.Vendors.Didit != nil {
		t.Fatalf("%+v %v", c.Vendors, err)
	}
	for name, over := range map[string]map[string]string{
		"smtp half":             {"KWEGO_SMTP_FROM_ADDRESS": "-"},
		"twilio half":           {"KWEGO_TWILIO_FROM": "-"},
		"dojah no mode":         {"KWEGO_DOJAH_MODE": "-"},
		"dojah bad mode":        {"KWEGO_DOJAH_MODE": "live"},
		"didit no env":          {"KWEGO_DIDIT_ENVIRONMENT": "-"},
		"didit bad env":         {"KWEGO_DIDIT_ENVIRONMENT": "prod"},
		"bad screening":         {"KWEGO_SCREENING": "yes"},
		"screening no didit":    {"KWEGO_DIDIT_API_KEY": "-", "KWEGO_DIDIT_WORKFLOW_ID": "-", "KWEGO_DIDIT_ENVIRONMENT": "-"},
		"smtp user no password": {"KWEGO_SMTP_PASSWORD": "-"},
		"smtp bad port":         {"KWEGO_SMTP_PORT": "99999"},
		"smtp creds clear":      {"KWEGO_SMTP_ENCRYPTION": "none"},
		"smtp bad from":         {"KWEGO_SMTP_FROM_ADDRESS": "not an address"},
	} {
		m := with(full)
		for k, val := range over {
			if val == "-" {
				delete(m, k)
			} else {
				m[k] = val
			}
		}
		_, err := bootstrap.LoadConfig(env(m))
		if err == nil {
			t.Errorf("%s accepted", name)
			continue
		}
		for _, secret := range []string{"smtp-secret-value", "twilio-secret-value", "dojah-secret-value", "didit-secret-value"} {
			if strings.Contains(err.Error(), secret) {
				t.Errorf("%s: error leaks a secret: %v", name, err)
			}
		}
	}
}

func TestShutdownTimingDefaultsAndBounds(t *testing.T) {
	c, err := bootstrap.LoadConfig(env(map[string]string{"KWEGO_DATABASE_URL": "x"}))
	if err != nil || c.ShutdownDrain != 0 || c.ShutdownGrace != 30*time.Second {
		t.Fatalf("%v %v %v", c.ShutdownDrain, c.ShutdownGrace, err)
	}
	for k, v := range map[string]string{"KWEGO_SHUTDOWN_GRACE": "500ms", "KWEGO_SHUTDOWN_DRAIN": "-1s"} {
		if _, err := bootstrap.LoadConfig(env(map[string]string{"KWEGO_DATABASE_URL": "x", k: v})); err == nil {
			t.Fatalf("%s=%s accepted", k, v)
		}
	}
}

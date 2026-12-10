package bootstrap

import (
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"

	"github.com/kwegofx/kwegofx/internal/compliance/adapters/didit"
	"github.com/kwegofx/kwegofx/internal/compliance/adapters/dojah"
	"github.com/kwegofx/kwegofx/internal/compliance/adapters/kycrouter"
	"github.com/kwegofx/kwegofx/internal/compliance/adapters/screening"
	"github.com/kwegofx/kwegofx/internal/compliance/adapters/unwired"
	"github.com/kwegofx/kwegofx/internal/funding/adapters/clearjunction"
	"github.com/kwegofx/kwegofx/internal/identity/adapters/mail"
	"github.com/kwegofx/kwegofx/internal/identity/adapters/notify"
	"github.com/kwegofx/kwegofx/internal/identity/adapters/sms"
	"github.com/kwegofx/kwegofx/internal/platform/clock"
	"github.com/kwegofx/kwegofx/internal/platform/id"
)

// Vendors are the outside-world services for messages and KYC. A nil entry means "not
// configured": that channel stays a fail-closed placeholder.
type Vendors struct {
	SMTP      *mail.Config
	Twilio    *sms.Config
	Dojah     *dojah.Config
	Didit     *didit.Config
	Screening string // "" (fail closed) or "provider_embedded"

	// ClearJunction receives GBP/EUR; nil means funding is off.
	ClearJunction *clearjunction.Config
	// FundingIBANKey keys the IBAN lookup index. It must not change once accounts exist.
	FundingIBANKey []byte
	// FundingPilot is who may open a receiving account; empty means nobody.
	FundingPilot []id.ID
}

// group reads a set of variables that must be given all together or not at all. It returns
// nil when none are set; a half-configured vendor is an error, so a typo never silently disables
// a channel. Names only appear in errors, never values.
func group(env func(string) string, required []string, optional ...string) (map[string]string, error) {
	vals := map[string]string{}
	set := 0
	for _, k := range append(append([]string{}, required...), optional...) {
		if v := env(k); v != "" {
			vals[k] = v
			set++
		}
	}
	if set == 0 {
		return nil, nil
	}
	for _, k := range required {
		if vals[k] == "" {
			return nil, fmt.Errorf("%s is required when any of its sibling variables is set", k)
		}
	}
	return vals, nil
}

func loadVendors(env func(string) string) (Vendors, error) {
	var v Vendors

	if g, err := group(env, []string{"KWEGO_SMTP_HOST", "KWEGO_SMTP_FROM_ADDRESS"},
		"KWEGO_SMTP_PORT", "KWEGO_SMTP_USERNAME", "KWEGO_SMTP_PASSWORD", "KWEGO_SMTP_ENCRYPTION", "KWEGO_SMTP_FROM_NAME"); err != nil {
		return v, err
	} else if g != nil {
		if (g["KWEGO_SMTP_USERNAME"] == "") != (g["KWEGO_SMTP_PASSWORD"] == "") {
			return v, errors.New("KWEGO_SMTP_USERNAME and KWEGO_SMTP_PASSWORD must be set together")
		}
		enc := mail.Encryption(or(g["KWEGO_SMTP_ENCRYPTION"], "starttls"))
		port := g["KWEGO_SMTP_PORT"]
		if port == "" {
			port = map[mail.Encryption]string{mail.StartTLS: "587", mail.Implicit: "465", mail.None: "25"}[enc]
		}
		if n, perr := strconv.Atoi(port); perr != nil || n < 1 || n > 65535 {
			return v, errors.New("KWEGO_SMTP_PORT must be a port number")
		}
		cfg := mail.Config{Host: g["KWEGO_SMTP_HOST"], Port: port, Username: g["KWEGO_SMTP_USERNAME"], Password: g["KWEGO_SMTP_PASSWORD"],
			Encryption: enc, FromEmail: g["KWEGO_SMTP_FROM_ADDRESS"], FromName: g["KWEGO_SMTP_FROM_NAME"], Clock: clock.System{}}
		if _, err := mail.NewSMTP(cfg); err != nil {
			return v, fmt.Errorf("KWEGO_SMTP_*: %w", err)
		}
		v.SMTP = &cfg
	}

	if g, err := group(env, []string{"KWEGO_TWILIO_ACCOUNT_SID", "KWEGO_TWILIO_AUTH_TOKEN", "KWEGO_TWILIO_FROM"}); err != nil {
		return v, err
	} else if g != nil {
		cfg := sms.Config{AccountSID: g["KWEGO_TWILIO_ACCOUNT_SID"], AuthToken: g["KWEGO_TWILIO_AUTH_TOKEN"], From: g["KWEGO_TWILIO_FROM"]}
		if _, err := sms.NewTwilio(cfg); err != nil {
			return v, fmt.Errorf("KWEGO_TWILIO_*: %w", err)
		}
		v.Twilio = &cfg
	}

	if g, err := group(env, []string{"KWEGO_DOJAH_APP_ID", "KWEGO_DOJAH_SECRET_KEY", "KWEGO_DOJAH_MODE"}, "KWEGO_DOJAH_TIER2_WIDGET_ID"); err != nil {
		return v, err
	} else if g != nil {
		mode := g["KWEGO_DOJAH_MODE"]
		if mode != "production" && mode != "sandbox" {
			return v, errors.New("KWEGO_DOJAH_MODE must be production or sandbox")
		}
		cfg := dojah.Config{AppID: g["KWEGO_DOJAH_APP_ID"], SecretKey: g["KWEGO_DOJAH_SECRET_KEY"], Sandbox: mode == "sandbox", WidgetID: g["KWEGO_DOJAH_TIER2_WIDGET_ID"]}
		if _, err := dojah.New(cfg); err != nil {
			return v, fmt.Errorf("KWEGO_DOJAH_*: %w", err)
		}
		v.Dojah = &cfg
	}

	if g, err := group(env, []string{"KWEGO_DIDIT_API_KEY", "KWEGO_DIDIT_WORKFLOW_ID", "KWEGO_DIDIT_ENVIRONMENT"}, "KWEGO_DIDIT_CALLBACK_URL", "KWEGO_DIDIT_TIER2_WORKFLOW_ID"); err != nil {
		return v, err
	} else if g != nil {
		e := g["KWEGO_DIDIT_ENVIRONMENT"]
		if e != "production" && e != "sandbox" {
			return v, errors.New("KWEGO_DIDIT_ENVIRONMENT must be production or sandbox")
		}
		cfg := didit.Config{APIKey: g["KWEGO_DIDIT_API_KEY"], WorkflowID: g["KWEGO_DIDIT_WORKFLOW_ID"],
			CallbackURL: g["KWEGO_DIDIT_CALLBACK_URL"], Tier2WorkflowID: g["KWEGO_DIDIT_TIER2_WORKFLOW_ID"], Production: e == "production",
			// Always: an identity answer is cached while screening is unavailable, so one given
			// without an AML check must never be the one a later screening setting approves.
			RequireAML: true}
		if _, err := didit.New(cfg); err != nil {
			return v, fmt.Errorf("KWEGO_DIDIT_*: %w", err)
		}
		v.Didit = &cfg
	}

	if g, err := group(env, []string{"KWEGO_CLEARJUNCTION_BASE_URL", "KWEGO_CLEARJUNCTION_API_KEY", "KWEGO_CLEARJUNCTION_API_PASSWORD",
		"KWEGO_CLEARJUNCTION_POSTBACK_URL", "KWEGO_FUNDING_IBAN_KEY"},
		"KWEGO_CLEARJUNCTION_WALLET_UUID", "KWEGO_CLEARJUNCTION_IBAN_COUNTRY", "KWEGO_CLEARJUNCTION_ALLOW_INSECURE"); err != nil {
		return v, err
	} else if g != nil {
		cfg := clearjunction.Config{BaseURL: g["KWEGO_CLEARJUNCTION_BASE_URL"], APIKey: g["KWEGO_CLEARJUNCTION_API_KEY"],
			APIPassword: g["KWEGO_CLEARJUNCTION_API_PASSWORD"], WalletUUID: g["KWEGO_CLEARJUNCTION_WALLET_UUID"],
			IBANCountry: g["KWEGO_CLEARJUNCTION_IBAN_COUNTRY"], PostbackURL: g["KWEGO_CLEARJUNCTION_POSTBACK_URL"],
			AllowInsecure: g["KWEGO_CLEARJUNCTION_ALLOW_INSECURE"] == "true"}
		if _, err := clearjunction.New(cfg, clock.System{}); err != nil {
			return v, fmt.Errorf("KWEGO_CLEARJUNCTION_*: %w", err)
		}
		v.ClearJunction = &cfg
		key, err := base64.StdEncoding.DecodeString(g["KWEGO_FUNDING_IBAN_KEY"])
		if err != nil || len(key) != 32 {
			return v, errors.New("KWEGO_FUNDING_IBAN_KEY must be 32 bytes in base64")
		}
		v.FundingIBANKey = key
	}
	for _, raw := range split(env("KWEGO_FUNDING_PILOT_PARTIES")) {
		party, err := id.Parse(raw)
		if err != nil {
			return v, errors.New("KWEGO_FUNDING_PILOT_PARTIES must be a comma list of party ids")
		}
		v.FundingPilot = append(v.FundingPilot, party)
	}

	switch s := env("KWEGO_SCREENING"); s {
	case "":
	case "provider_embedded":
		if v.Didit == nil {
			return v, errors.New("KWEGO_SCREENING=provider_embedded relies on the Didit workflow's AML step: configure KWEGO_DIDIT_* too")
		}
		v.Screening = s
	default:
		return v, errors.New("KWEGO_SCREENING must be empty or provider_embedded")
	}
	return v, nil
}

// providers builds the adapters for what is configured; everything else stays nil so BuildCore
// leaves its fail-closed placeholder.
func (v Vendors) providers() (CoreProviders, error) {
	var pv CoreProviders
	if v.SMTP != nil || v.Twilio != nil {
		r := notify.Router{Brand: "KwegoFx"}
		if v.SMTP != nil {
			m, err := mail.NewSMTP(*v.SMTP)
			if err != nil {
				return pv, err
			}
			r.Email = m
		}
		if v.Twilio != nil {
			t, err := sms.NewTwilio(*v.Twilio)
			if err != nil {
				return pv, err
			}
			r.SMS = t
		}
		pv.Sender = r
	}
	if v.Dojah != nil || v.Didit != nil {
		kyc := kycrouter.Router{Domestic: unwired.KYC{}, Foreign: unwired.KYC{}}
		if v.Dojah != nil {
			d, err := dojah.New(*v.Dojah)
			if err != nil {
				return pv, err
			}
			kyc.Domestic = d
		}
		if v.Didit != nil {
			d, err := didit.New(*v.Didit)
			if err != nil {
				return pv, err
			}
			kyc.Foreign = d
		}
		pv.KYC = kyc
	}
	if v.Screening == "provider_embedded" {
		s := screening.ProviderEmbedded{}
		if v.Dojah != nil {
			d, err := dojah.New(*v.Dojah)
			if err != nil {
				return pv, err
			}
			s.Domestic = d
		}
		pv.Screener = s
	}
	return pv, nil
}

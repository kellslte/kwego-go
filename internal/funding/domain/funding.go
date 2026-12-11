// Package domain is money coming in: receiving accounts, payins and the rule for when a payin
// may be credited. No I/O.
package domain

import (
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/kwegofx/kwegofx/internal/platform/id"
	"github.com/kwegofx/kwegofx/internal/platform/money"
)

var (
	ErrInvalid     = errors.New("funding: request is not valid")
	ErrNotEligible = errors.New("funding: not eligible")
	ErrNotFound    = errors.New("funding: not found")
	ErrConcurrent  = errors.New("funding: the record changed underneath us")
	ErrExists      = errors.New("funding: a live account already exists")
)

// Currencies this context can receive.
var currencies = []string{"EUR", "GBP"}

// Currency returns a supported funding currency by code.
func Currency(code string) (money.Currency, bool) {
	if !slices.Contains(currencies, code) {
		return money.Currency{}, false
	}
	c, err := money.NewCurrency(code, 2)
	return c, err == nil
}

// Currencies lists the supported codes.
func Currencies() []string { return slices.Clone(currencies) }

type AccountStatus string

const (
	AccountPending AccountStatus = "pending"
	AccountActive  AccountStatus = "active"
	AccountFailed  AccountStatus = "failed"
)

// Account is a receiving account (virtual IBAN) for every funding currency. Its id is the reference we give the provider,
// so a retried creation is the same order and not a second account.
type Account struct {
	ID          id.ID
	Party       id.ID
	Provider    string
	Status      AccountStatus
	SealedIBAN  string
	IBANHash    []byte
	LocalHash   []byte // GB only: the same account by sort code and account number
	SubmittedAt time.Time
	CreatedAt   time.Time
	Attempts    int
	Version     int64
}

type PayinState string

const (
	Received  PayinState = "received"  // only the order reference is known
	Confirmed PayinState = "confirmed" // proven final and bound; the journal is owed
	Credited  PayinState = "credited"
)

// Why a payin is not credited yet (or needs a person). Codes, never provider text.
const (
	ReasonNone            = ""
	ReasonNotFinal        = "not_final"
	ReasonRefused         = "provider_refused"
	ReasonUnknownOrder    = "unknown_order"
	ReasonBadEvidence     = "bad_evidence"
	ReasonUnknownAccount  = "unknown_account"
	ReasonBindingMismatch = "binding_mismatch"
	ReasonNotEligible     = "not_eligible"
	ReasonWallet          = "wallet_unavailable"
	ReasonReversal        = "reversal_reported"
	ReasonRefunded        = "refund_announced"
)

type Payin struct {
	ID             id.ID
	Provider       string
	OrderReference string
	State          PayinState
	Reason         string
	Party          id.ID
	AccountID      id.ID
	Amount         money.Money // set from Confirmed on
	CreatedAt      time.Time
	// Refunds are the references of the refunds announced for this order.
	Refunds  []string
	Attempts int
	Version  int64
}

// Evidence is what the provider says about one order when WE ask it. A webhook is never evidence.
type Evidence struct {
	OrderReference    string
	TransactionType   string
	Status            string
	OperStatus        string
	ComplianceStatus  string
	Currency          string
	OperationCurrency string
	Amount            string // net, to be credited
	OperationAmount   string // gross, before the provider's fee
	CustomerID        string // the party id we registered the account under
	IBAN              string // the receiving account; optional for UK schemes
	LocalAccount      string // sort code and account number, digits only
	Returned          bool
}

// refused are the statuses under which the money did not, or no longer, reach us. Judge and the
// reconciliation read the same list.
var refused = []string{"rejected", "declined", "failed", "cancelled", "canceled", "returned", "expired", "blocked"}

// Judge returns the amount to credit and ReasonNone only for a final, clean, self-consistent
// payin. Anything unrecognised is not final: it never credits.
func Judge(e Evidence) (money.Money, string) {
	none := money.Money{}
	status, oper, comp := strings.ToLower(e.Status), strings.ToLower(e.OperStatus), strings.ToLower(e.ComplianceStatus)
	switch {
	case e.TransactionType != "Payin":
		return none, ReasonBadEvidence
	case e.Returned || slices.Contains(refused, status) || slices.Contains(refused, oper) || slices.Contains(refused, comp):
		return none, ReasonRefused
	case status != "captured" || oper != "captured" || (comp != "clean" && comp != "approved"):
		return none, ReasonNotFinal
	}
	cur, ok := Currency(e.Currency)
	if !ok || e.OperationCurrency != e.Currency {
		return none, ReasonBadEvidence
	}
	net, err1 := parse(e.Amount, cur)
	gross, err2 := parse(e.OperationAmount, cur)
	if err1 != nil || err2 != nil || net.Minor() <= 0 || gross.Minor() < net.Minor() {
		return none, ReasonBadEvidence
	}
	return net, ReasonNone
}

// Disputes reports whether the provider's answer no longer supports a payin already credited
// with this amount. Moving on to "settled" does not.
func Disputes(e Evidence, credited money.Money) bool {
	if strings.EqualFold(e.Status, "settled") {
		e.Status = "captured"
	}
	if strings.EqualFold(e.OperStatus, "settled") {
		e.OperStatus = "captured"
	}
	amount, reason := Judge(e)
	return reason != ReasonNone || amount != credited
}

// parse accepts trailing zeros beyond the currency's places, never a lost digit.
func parse(s string, c money.Currency) (money.Money, error) {
	if whole, frac, ok := strings.Cut(s, "."); ok {
		frac = strings.TrimRight(frac, "0")
		if s = whole; frac != "" {
			s += "." + frac
		}
	}
	return money.Parse(s, c)
}

// NormaliseIBAN strips spaces and upper-cases, so one account has one hash.
func NormaliseIBAN(s string) string {
	return strings.ToUpper(strings.Join(strings.Fields(s), ""))
}

// LocalAccount is the sort code and account number inside a GB IBAN, as 14 digits.
func LocalAccount(iban string) (string, bool) {
	if len(iban) != 22 || !strings.HasPrefix(iban, "GB") {
		return "", false
	}
	return iban[8:], true
}

// SubUnit reports whether a number following this word names a part of a building.
func SubUnit(word string) bool {
	return slices.Contains([]string{"flat", "unit", "apartment", "apt", "suite", "block", "shop", "room", "office"}, word)
}

// DocumentType is the provider's name for a verified document.
func DocumentType(s string) (string, bool) {
	switch strings.NewReplacer("-", "_", " ", "_").Replace(strings.ToLower(strings.TrimSpace(s))) {
	case "passport", "international_passport", "travel_passport":
		return "passport", true
	case "driver_license", "driver_licence", "drivers_license", "drivers_licence", "driving_license", "driving_licence":
		return "driverLicense", true
	case "id_card", "idcard", "national_id", "national_identity", "nin":
		return "idCard", true
	case "":
		return "", false
	}
	return "other", true
}

// The characters the provider accepts. Anything else is refused here: sent, it would only come
// back as a rejected order.
var (
	nameRe        = regexp.MustCompile(`^[A-Za-z .'-]+$`)
	placeRe       = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 ./,()'#-]*$`)
	houseNumberRe = regexp.MustCompile(`^[0-9]+[a-z]?$`) // matched against lower-cased words
)

// ValidName reports whether the provider accepts a part of a person's name.
func ValidName(s string) bool { return nameRe.MatchString(s) }

// Details are the account-holder facts the provider needs beyond what KYC verified.
type Details struct {
	BirthPlace      string // optional
	Street          string
	City            string
	PostCode        string
	State           string // optional
	Country         string // ISO 3166-1 alpha-2
	DocumentCountry string // ISO 3166-1 alpha-2
	DocumentExpiry  string // YYYY-MM-DD
}

// Validate checks shape, and that the address is the VERIFIED one: same country; the street a
// whole run of the verified words with its house number; city and state each a whole run after
// it, and the post code too, however it is spaced. The customer may structure their address but not rearrange or replace it.
//
// ponytail: KYC holds the address as one line, so an address verified without a city or post
// code cannot be used. Capture the parts in KYC to lift that and to make this exact.
func (d Details) Validate(verifiedAddress, verifiedCountry string, now time.Time) error {
	for _, f := range []string{d.Street, d.City, d.PostCode} {
		if len(f) > 120 || !placeRe.MatchString(f) {
			return ErrInvalid
		}
	}
	if len(d.BirthPlace) > 120 || len(d.State) > 120 || (d.State != "" && !placeRe.MatchString(d.State)) || (d.BirthPlace != "" && !placeRe.MatchString(d.BirthPlace)) || d.Country != verifiedCountry || !alpha2(d.Country) || !alpha2(d.DocumentCountry) {
		return ErrInvalid
	}
	// Required by the provider, and at least a month ahead.
	if t, err := time.Parse("2006-01-02", d.DocumentExpiry); err != nil || t.Before(now.AddDate(0, 1, 0)) {
		return ErrInvalid
	}
	known, street := words(verifiedAddress), words(d.Street)
	at := run(known, street)
	// A street is more than one word, and a number just before the match is its house number.
	// A street that states its own number may follow a flat number.
	if len(street) < 2 || at < 0 || (at > 0 && (SubUnit(known[at-1]) || (hasDigit(known[at-1]) && !houseNumberRe.MatchString(street[0])))) {
		return ErrInvalid
	}
	rest := known[at+len(street):]
	if p := words(d.City); len(p) == 0 || run(rest, p) < 0 {
		return ErrInvalid
	}
	if !spelled(rest, strings.Join(words(d.PostCode), "")) {
		return ErrInvalid
	}
	if p := words(d.State); len(p) > 0 && run(rest, p) < 0 {
		return ErrInvalid
	}
	return nil
}

// spelled reports whether consecutive whole words of have join to want.
func spelled(have []string, want string) bool {
	for i := range have {
		for joined, j := "", i; want != "" && j < len(have) && len(joined) < len(want); j++ {
			if joined += have[j]; joined == want {
				return true
			}
		}
	}
	return false
}

// run is where want first appears in have as consecutive words, or -1.
func run(have, want []string) int {
	for i := 0; len(want) > 0 && i+len(want) <= len(have); i++ {
		if slices.Equal(have[i:i+len(want)], want) {
			return i
		}
	}
	return -1
}

func hasDigit(s string) bool { return strings.IndexFunc(s, unicode.IsDigit) >= 0 }

func words(s string) []string {
	return strings.FieldsFunc(strings.ToLower(s), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
}

func alpha2(s string) bool {
	return len(s) == 2 && s[0] >= 'A' && s[0] <= 'Z' && s[1] >= 'A' && s[1] <= 'Z'
}

// Package money is the only money type in the system: an exact amount in the
// smallest unit of a currency. There is no floating point anywhere.
package money

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
)

var (
	ErrCurrencyMismatch = errors.New("money: currency mismatch")
	ErrOverflow         = errors.New("money: overflow")
	ErrInvalidCurrency  = errors.New("money: invalid currency")
	ErrInvalidAmount    = errors.New("money: invalid amount")
)

// Currency is an ISO 4217 code and its number of decimal places.
type Currency struct {
	code     string
	exponent uint8
}

// NewCurrency validates and builds a Currency.
func NewCurrency(code string, exponent uint8) (Currency, error) {
	if len(code) != 3 || strings.ToUpper(code) != code {
		return Currency{}, fmt.Errorf("%w: code %q", ErrInvalidCurrency, code)
	}
	for _, r := range code {
		if r < 'A' || r > 'Z' {
			return Currency{}, fmt.Errorf("%w: code %q", ErrInvalidCurrency, code)
		}
	}
	if exponent > 4 {
		return Currency{}, fmt.Errorf("%w: exponent %d", ErrInvalidCurrency, exponent)
	}
	return Currency{code: code, exponent: exponent}, nil
}

func (c Currency) Code() string    { return c.code }
func (c Currency) Exponent() uint8 { return c.exponent }

// Money is an amount in minor units (pence, kobo, cents). It may be negative:
// ledger legs are signed. The zero value has no currency and is not usable.
type Money struct {
	minor int64
	cur   Currency
}

func New(minor int64, c Currency) Money { return Money{minor: minor, cur: c} }

func (m Money) Minor() int64       { return m.minor }
func (m Money) Currency() Currency { return m.cur }
func (m Money) IsZero() bool       { return m.minor == 0 }

// Add returns m+o, or an error on currency mismatch or int64 overflow.
func (m Money) Add(o Money) (Money, error) {
	if m.cur != o.cur {
		return Money{}, ErrCurrencyMismatch
	}
	s, ok := AddInt64(m.minor, o.minor)
	if !ok {
		return Money{}, ErrOverflow
	}
	return Money{minor: s, cur: m.cur}, nil
}

// Neg returns -m. It fails only for math.MinInt64.
func (m Money) Neg() (Money, error) {
	if m.minor == math.MinInt64 {
		return Money{}, ErrOverflow
	}
	return Money{minor: -m.minor, cur: m.cur}, nil
}

// AddInt64 adds two int64 values and reports whether the result is exact.
func AddInt64(a, b int64) (int64, bool) {
	s := a + b
	if (b > 0 && s < a) || (b < 0 && s > a) {
		return 0, false
	}
	return s, true
}

// String formats as a decimal with exactly the currency's places, e.g. "-12.30".
func (m Money) String() string {
	neg := m.minor < 0
	u := uint64(m.minor) //nolint:gosec // reinterpretation is intended: negation below is exact for MinInt64
	if neg {
		u = -u // two's complement: correct for MinInt64 as well
	}
	s := strconv.FormatUint(u, 10)
	if e := int(m.cur.exponent); e > 0 {
		if len(s) <= e {
			s = strings.Repeat("0", e-len(s)+1) + s
		}
		s = s[:len(s)-e] + "." + s[len(s)-e:]
	}
	if neg {
		s = "-" + s
	}
	return s
}

// Wire is the only JSON shape for money: a decimal string and an ISO 4217 code.
// Never a JSON number: JSON numbers are IEEE 754 binary64 in most clients
// (RFC 7493 §2.2), which cannot represent decimal amounts exactly.
type Wire struct {
	Amount   string `json:"amount"`
	Currency string `json:"currency"`
}

func (m Money) Wire() Wire { return Wire{Amount: m.String(), Currency: m.cur.code} }

// Parse reads a decimal string such as "12.34" or "-0.5" in currency c.
// More decimal places than the currency allows is an error, never a rounding.
// No exponent notation, no "+" sign, no surrounding whitespace.
func Parse(s string, c Currency) (Money, error) {
	bad := func() (Money, error) { return Money{}, fmt.Errorf("%w: %q", ErrInvalidAmount, s) }
	neg := strings.HasPrefix(s, "-")
	body := strings.TrimPrefix(s, "-")
	whole, frac, hasDot := strings.Cut(body, ".")
	if whole == "" || !digits(whole) || (hasDot && (frac == "" || !digits(frac))) {
		return bad()
	}
	if len(frac) > int(c.exponent) {
		return bad()
	}
	frac += strings.Repeat("0", int(c.exponent)-len(frac))
	n := whole + frac
	if neg {
		n = "-" + n
	}
	v, err := strconv.ParseInt(n, 10, 64)
	if err != nil {
		return Money{}, fmt.Errorf("%w: %q", ErrOverflow, s)
	}
	return Money{minor: v, cur: c}, nil
}

func digits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return s != ""
}

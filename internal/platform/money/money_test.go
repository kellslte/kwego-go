package money

import (
	"encoding/json"
	"errors"
	"math"
	"testing"
)

func cur(t *testing.T, code string, exp uint8) Currency {
	t.Helper()
	c, err := NewCurrency(code, exp)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestNewCurrencyRejectsBadCodes(t *testing.T) {
	for _, code := range []string{"", "gbp", "GB", "GBPX", "G1P", "GB "} {
		if _, err := NewCurrency(code, 2); !errors.Is(err, ErrInvalidCurrency) {
			t.Errorf("%q: want ErrInvalidCurrency, got %v", code, err)
		}
	}
	if _, err := NewCurrency("GBP", 5); !errors.Is(err, ErrInvalidCurrency) {
		t.Errorf("exponent 5 accepted")
	}
}

func TestParseAndStringRoundTrip(t *testing.T) {
	gbp, jpy := cur(t, "GBP", 2), cur(t, "JPY", 0)
	cases := []struct {
		in    string
		c     Currency
		minor int64
		out   string
	}{
		{"12.34", gbp, 1234, "12.34"},
		{"12.3", gbp, 1230, "12.30"},
		{"12", gbp, 1200, "12.00"},
		{"0.05", gbp, 5, "0.05"},
		{"-0.5", gbp, -50, "-0.50"},
		{"500", jpy, 500, "500"},
		{"92233720368547758.07", gbp, math.MaxInt64, "92233720368547758.07"},
		{"-92233720368547758.08", gbp, math.MinInt64, "-92233720368547758.08"},
	}
	for _, tc := range cases {
		m, err := Parse(tc.in, tc.c)
		if err != nil {
			t.Fatalf("%s: %v", tc.in, err)
		}
		if m.Minor() != tc.minor || m.String() != tc.out {
			t.Errorf("%s: got %d / %s, want %d / %s", tc.in, m.Minor(), m.String(), tc.minor, tc.out)
		}
	}
}

func TestParseRejects(t *testing.T) {
	gbp := cur(t, "GBP", 2)
	for _, in := range []string{"", ".5", "5.", "1.234", "1e3", "+1", " 1", "1 ", "1,000", "--1", "abc", "-"} {
		if _, err := Parse(in, gbp); !errors.Is(err, ErrInvalidAmount) {
			t.Errorf("%q: want ErrInvalidAmount, got %v", in, err)
		}
	}
	if _, err := Parse("92233720368547758.08", gbp); !errors.Is(err, ErrOverflow) {
		t.Errorf("overflow not detected")
	}
}

func TestAdd(t *testing.T) {
	gbp, eur := cur(t, "GBP", 2), cur(t, "EUR", 2)
	if _, err := New(1, gbp).Add(New(1, eur)); !errors.Is(err, ErrCurrencyMismatch) {
		t.Errorf("want ErrCurrencyMismatch, got %v", err)
	}
	if _, err := New(math.MaxInt64, gbp).Add(New(1, gbp)); !errors.Is(err, ErrOverflow) {
		t.Errorf("want ErrOverflow, got %v", err)
	}
	if _, err := New(math.MinInt64, gbp).Add(New(-1, gbp)); !errors.Is(err, ErrOverflow) {
		t.Errorf("want ErrOverflow on underflow, got %v", err)
	}
	if s, err := New(5, gbp).Add(New(-7, gbp)); err != nil || s.Minor() != -2 {
		t.Errorf("got %v %v", s, err)
	}
	if _, err := New(math.MinInt64, gbp).Neg(); !errors.Is(err, ErrOverflow) {
		t.Errorf("Neg(MinInt64) must overflow")
	}
}

func TestWireIsStringAmountAndCode(t *testing.T) {
	b, err := json.Marshal(New(-1230, cur(t, "GBP", 2)).Wire())
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != `{"amount":"-12.30","currency":"GBP"}` {
		t.Fatalf("got %s", b)
	}
}

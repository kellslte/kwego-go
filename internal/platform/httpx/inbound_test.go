package httpx

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"

	"github.com/kwegofx/kwegofx/internal/platform/ratelimit"
)

func TestClientSourceBelievesOnlyTrustedProxies(t *testing.T) {
	trusted, err := ParsePrefixes([]string{"10.0.0.0/8", "192.168.1.1"})
	if err != nil {
		t.Fatal(err)
	}
	var got string
	h := ClientSource(trusted, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { got = ratelimit.Source(r.Context()) }))
	for _, c := range []struct{ peer, xff, want string }{
		{"203.0.113.9:1234", "", "203.0.113.9"},
		{"203.0.113.9:1234", "1.2.3.4", "203.0.113.9"},               // not from a proxy: the header is the caller's
		{"10.1.2.3:443", "1.2.3.4", "1.2.3.4"},                       // one proxy
		{"10.1.2.3:443", "6.6.6.6, 1.2.3.4, 192.168.1.1", "1.2.3.4"}, // a spoofed first hop is ignored
		{"10.1.2.3:443", "garbage, 1.2.3.4", "1.2.3.4"},              // nearest untrusted hop wins
		{"10.1.2.3:443", "10.9.9.9", "10.9.9.9"},                     // only proxies: the last one
		{"[::ffff:10.1.2.3]:443", "2001:db8::1", "2001:db8::/64"},    // mapped proxy; IPv6 callers by /64
		{"[2001:db8::1]:443", "", "2001:db8::/64"},
		{"[2001:db8::ffff]:443", "", "2001:db8::/64"},               // the same /64 is one caller
		{"10.1.2.3:443", "203.0.113.7:51234", "203.0.113.7"},        // a hop with a port
		{"10.1.2.3:443", "[2001:db8:1::5]:8080", "2001:db8:1::/64"}, // bracketed, with a port
		{"not an address", "1.2.3.4", "unknown"},
	} {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil)
		r.RemoteAddr = c.peer
		if c.xff != "" {
			r.Header.Set("X-Forwarded-For", c.xff)
		}
		h.ServeHTTP(httptest.NewRecorder(), r)
		if got != c.want {
			t.Errorf("%s / %q: %s, want %s", c.peer, c.xff, got, c.want)
		}
	}
	if _, err := ParsePrefixes([]string{"nonsense"}); err == nil {
		t.Error("nonsense accepted")
	}
	if p, _ := ParsePrefixes([]string{"::ffff:10.0.0.0/104"}); p[0] != netip.MustParsePrefix("10.0.0.0/8") {
		t.Errorf("mapped prefix: %v", p)
	}
	if p, _ := ParsePrefixes([]string{"192.168.1.1"}); p[0] != netip.MustParsePrefix("192.168.1.1/32") {
		t.Errorf("single address: %v", p)
	}
}

func TestReadJSONRefusesWhatIsNotTheShape(t *testing.T) {
	var dst struct {
		A string `json:"a"`
	}
	for body, want := range map[string]int{
		`{"a":"x"}`: 0, `{"a":"x","b":1}`: 400, `{"a":"x"} {"a":"y"}`: 400, `not json`: 400,
		`{"a":"` + strings.Repeat("x", MaxRequest) + `"}`: 413,
		// A valid object that fits, followed by more than the limit, is too large, not malformed.
		`{"a":"x"}` + strings.Repeat(" ", MaxRequest):               413,
		`{"a":"x"} {"a":"` + strings.Repeat("x", MaxRequest) + `"}`: 413,
	} {
		w := httptest.NewRecorder()
		ok := ReadJSON(w, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", strings.NewReader(body)), &dst)
		if (want == 0) != ok || (want != 0 && w.Code != want) {
			t.Errorf("%.20s: ok=%v code=%d, want %d", body, ok, w.Code, want)
		}
	}
}

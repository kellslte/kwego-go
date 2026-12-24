package httpx

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"github.com/kwegofx/kwegofx/internal/platform/problem"
	"github.com/kwegofx/kwegofx/internal/platform/ratelimit"
)

// ClientSource records who is calling, for the per-source rate limits. Behind a trusted proxy the
// client is the nearest X-Forwarded-For address that is not itself a trusted proxy; the header is
// ignored from anyone else, so a caller cannot choose its own bucket.
func ClientSource(trusted []netip.Prefix, next http.Handler) http.Handler {
	isTrusted := func(a netip.Addr) bool {
		for _, p := range trusted {
			if p.Contains(a.Unmap()) {
				return true
			}
		}
		return false
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		client, err := netip.ParseAddrPort(r.RemoteAddr)
		source := "unknown" // shares one bucket: fails safe
		if err == nil {
			addr := client.Addr().Unmap()
			if isTrusted(addr) {
				hops := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
				for i := len(hops) - 1; i >= 0; i-- {
					hop, ok := parseHop(hops[i])
					if !ok {
						break // an unreadable hop ends what can be believed
					}
					if addr = hop.Unmap(); !isTrusted(addr) {
						break
					}
				}
			}
			source = bucket(addr)
		}
		next.ServeHTTP(w, r.WithContext(ratelimit.WithSource(r.Context(), source)))
	})
}

// parseHop reads one X-Forwarded-For entry: an address, optionally with a port or in brackets, as
// some proxies write them.
func parseHop(s string) (netip.Addr, bool) {
	s = strings.TrimSpace(s)
	if ap, err := netip.ParseAddrPort(s); err == nil {
		return ap.Addr(), true
	}
	a, err := netip.ParseAddr(strings.TrimSuffix(strings.TrimPrefix(s, "["), "]"))
	return a, err == nil
}

// bucket is the rate-limit identity of an address. An IPv6 caller usually holds a whole /64, so
// it is limited as one; otherwise it could take a fresh bucket for every request.
func bucket(a netip.Addr) string {
	if a.Is6() {
		p, _ := a.Prefix(64)
		return p.String()
	}
	return a.String()
}

// ParsePrefixes reads a comma list of CIDR blocks or single addresses.
func ParsePrefixes(list []string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, s := range list {
		if p, err := netip.ParsePrefix(s); err == nil {
			if p.Addr().Is4In6() && p.Bits() >= 96 { // written IPv4-mapped: compare as IPv4
				p = netip.PrefixFrom(p.Addr().Unmap(), p.Bits()-96)
			}
			out = append(out, p.Masked())
			continue
		}
		a, err := netip.ParseAddr(s)
		if err != nil {
			return nil, errors.New("not an address or CIDR block: " + s)
		}
		out = append(out, netip.PrefixFrom(a.Unmap(), a.Unmap().BitLen()))
	}
	return out, nil
}

// MaxRequest bounds a JSON request body.
const MaxRequest = 16 << 10

// ReadJSON decodes one JSON object into dst, refusing unknown fields and anything after it. On
// failure it has already written the problem and returns false.
func ReadJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxRequest))
	dec.DisallowUnknownFields()
	err := dec.Decode(dst)
	if err == nil {
		// Keep the trailing read's own error: past the size limit it is a MaxBytesError (413), not
		// just "trailing data" (400).
		if err = dec.Decode(&struct{}{}); err == nil {
			err = errors.New("trailing data")
		} else if err == io.EOF {
			err = nil
		}
	}
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			problem.Write(w, problem.TooLarge)
		} else {
			problem.Write(w, problem.Malformed)
		}
		return false
	}
	return true
}

// WriteJSON sends v with the given status. Responses here carry tokens or personal data, so none
// is cached.
func WriteJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// Bearer is the access token of an Authorization: Bearer header.
func Bearer(r *http.Request) (string, bool) {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	return token, ok && token != "" && !strings.ContainsAny(token, " \t")
}

// RequireIdempotencyKey writes the problem and returns false when a state-changing request has no
// Idempotency-Key of printable ASCII. Whether it is stored is the endpoint's business.
func RequireIdempotencyKey(w http.ResponseWriter, r *http.Request) bool {
	if k := r.Header.Get("Idempotency-Key"); k == "" || len(k) > 255 || strings.IndexFunc(k, func(c rune) bool { return c < 0x21 || c > 0x7e }) >= 0 {
		problem.Write(w, problem.IdempotencyNeeded)
		return false
	}
	return true
}

// RateLimited sends 429 with Retry-After set to the window that refused, which always clears it.
func RateLimited(w http.ResponseWriter, wait time.Duration) {
	w.Header().Set("Retry-After", strconv.Itoa(int(max(wait, time.Second).Seconds())))
	problem.Write(w, problem.RateLimited)
}

// Package httpx holds the small pieces every outbound HTTP adapter needs: a client that never
// follows redirects (a redirect would carry credentials elsewhere), base-URL validation (https
// only, except explicit loopback for local sandboxes), and a bounded body read.
package httpx

import (
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// NewClient returns a client with a total timeout and no redirect following.
func NewClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout:       timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func IsLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// ValidateBase accepts an https URL without credentials, query or fragment. Plain http is accepted
// only when allowInsecure is set AND the host is loopback (a local sandbox).
func ValidateBase(raw string, allowInsecure bool) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("base URL must be a plain absolute URL")
	}
	switch u.Scheme {
	case "https":
		return u, nil
	case "http":
		if allowInsecure && IsLoopbackHost(u.Hostname()) {
			return u, nil
		}
	}
	return nil, errors.New("base URL must be https (http only for an explicitly allowed loopback host)")
}

// MaxBody bounds how much of a provider response is read.
const MaxBody = 1 << 20

// ReadBody reads at most MaxBody bytes.
func ReadBody(r io.Reader) ([]byte, error) { return io.ReadAll(io.LimitReader(r, MaxBody)) }

package httpprovider

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/kwegofx/kwegofx/internal/platform/clock"
)

// HMACAuth signs outgoing requests: X-Key-Id, X-Timestamp and
// X-Signature = hex(HMAC-SHA256(secret, timestamp "." METHOD "." path "." hex(sha256(body)))).
// It is the common scheme; a provider with a different one implements Authenticator itself.
type HMACAuth struct {
	KeyID  string
	Secret []byte
	Clock  clock.Clock
}

func (a HMACAuth) Authenticate(r *http.Request, body []byte) error {
	if a.KeyID == "" || len(a.Secret) < 16 {
		return errors.New("hmac: key id and a secret of at least 16 bytes are required")
	}
	ts := strconv.FormatInt(a.Clock.Now().Unix(), 10)
	r.Header.Set("X-Key-Id", a.KeyID)
	r.Header.Set("X-Timestamp", ts)
	r.Header.Set("X-Signature", SignRequest(a.Secret, ts, r.Method, r.URL.Path, body))
	return nil
}

// SignRequest is exported so a provider's sandbox (or a test server) can verify it.
func SignRequest(secret []byte, ts, method, path string, body []byte) string {
	sum := sha256.Sum256(body)
	m := hmac.New(sha256.New, secret)
	m.Write([]byte(ts + "." + method + "." + path + "." + hex.EncodeToString(sum[:])))
	return hex.EncodeToString(m.Sum(nil))
}

// ErrBadSignature is the one thing a webhook caller is ever told: no detail, so
// a forger learns nothing about which check failed.
var ErrBadSignature = errors.New("httpprovider: webhook signature invalid")

// WebhookVerifier authenticates inbound provider webhooks:
//
//	X-Timestamp: unix seconds
//	X-Signature: v1=<hex>[,v1=<hex>...]   hex(HMAC-SHA256(secret, timestamp "." body))
//
// Several secrets are accepted at once so a secret can be rotated without
// dropping events, and the timestamp must be within Tolerance (replay window).
type WebhookVerifier struct {
	Secrets   [][]byte
	Tolerance time.Duration // default 5 minutes
	Clock     clock.Clock
}

func (v WebhookVerifier) Verify(h http.Header, body []byte) error {
	tol := v.Tolerance
	if tol <= 0 {
		tol = 5 * time.Minute
	}
	tsRaw := h.Get("X-Timestamp")
	sec, err := strconv.ParseInt(tsRaw, 10, 64)
	if err != nil {
		return ErrBadSignature
	}
	skew := v.Clock.Now().Sub(time.Unix(sec, 0))
	if skew > tol || skew < -tol {
		return ErrBadSignature
	}
	var sigs [][]byte
	for _, part := range strings.Split(h.Get("X-Signature"), ",") {
		hexSig, ok := strings.CutPrefix(strings.TrimSpace(part), "v1=")
		if !ok {
			continue
		}
		if b, err := hex.DecodeString(hexSig); err == nil {
			sigs = append(sigs, b)
		}
	}
	valid := false // check every combination: do not stop early, so timing says nothing
	for _, secret := range v.Secrets {
		if len(secret) < 16 {
			continue
		}
		m := hmac.New(sha256.New, secret)
		m.Write([]byte(tsRaw + "."))
		m.Write(body)
		want := m.Sum(nil)
		for _, got := range sigs {
			if hmac.Equal(want, got) {
				valid = true
			}
		}
	}
	if !valid {
		return ErrBadSignature
	}
	return nil
}

// SignWebhook builds the headers a provider would send; used by tests and by
// provider sandboxes that want to replay events at us.
func SignWebhook(secret []byte, at time.Time, body []byte) http.Header {
	ts := strconv.FormatInt(at.Unix(), 10)
	m := hmac.New(sha256.New, secret)
	m.Write([]byte(ts + "."))
	m.Write(body)
	h := http.Header{}
	h.Set("X-Timestamp", ts)
	h.Set("X-Signature", "v1="+hex.EncodeToString(m.Sum(nil)))
	return h
}

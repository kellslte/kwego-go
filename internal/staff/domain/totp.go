package domain

import (
	"crypto/hmac"
	"crypto/sha1" //nolint:gosec // RFC 6238 specifies HMAC-SHA1; authenticator apps require it. It is used as a MAC, not for collision resistance.
	"crypto/subtle"
	"encoding/base32"
	"encoding/binary"
	"fmt"
	"time"
)

// TOTP is RFC 6238: HMAC-SHA1, 30-second steps, six digits. Authenticator apps implement exactly this.
const (
	TOTPStep   = 30 * time.Second
	totpDigits = 1_000_000
)

// TOTPStepAt is the time step number for a moment.
func TOTPStepAt(t time.Time) int64 { return t.Unix() / int64(TOTPStep/time.Second) }

func hotp(secret []byte, counter int64) string {
	var msg [8]byte
	binary.BigEndian.PutUint64(msg[:], uint64(counter)) //nolint:gosec // counter is a positive time step
	m := hmac.New(sha1.New, secret)
	m.Write(msg[:])
	sum := m.Sum(nil)
	off := sum[len(sum)-1] & 0x0f
	v := binary.BigEndian.Uint32(sum[off:off+4]) & 0x7fffffff
	return fmt.Sprintf("%06d", v%totpDigits)
}

// TOTPCode is the code for a time step (exported for tests and enrolment checks).
func TOTPCode(secret []byte, step int64) string { return hotp(secret, step) }

// VerifyTOTP accepts the current step and one either side (clock drift). It returns the step that
// matched so the caller can refuse to accept the same step twice: a code is single use.
func VerifyTOTP(secret []byte, code string, now time.Time) (step int64, ok bool) {
	cur := TOTPStepAt(now)
	for _, s := range []int64{cur - 1, cur, cur + 1} {
		if subtle.ConstantTimeCompare([]byte(hotp(secret, s)), []byte(code)) == 1 {
			return s, true
		}
	}
	return 0, false
}

// ProvisioningURI is what an authenticator app scans.
func ProvisioningURI(issuer, account string, secret []byte) string {
	return fmt.Sprintf("otpauth://totp/%s:%s?secret=%s&issuer=%s&algorithm=SHA1&digits=6&period=30",
		issuer, account, base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(secret), issuer)
}

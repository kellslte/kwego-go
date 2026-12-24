package logging

import (
	"log/slog"
	"strings"
)

// Redacted replaces the value of an attribute whose key names a secret or personal data. Logs
// should never carry these at all; this is the second line of defence against a call site that
// slips, so a log file or shipper never holds them.
const Redacted = "[redacted]"

// sensitiveExact are keys (the last segment, lower case) that always hold a secret or personal
// data. "code" is not here: it is also the stable problem code, which logs need.
var sensitiveExact = map[string]bool{
	"pin": true, "otp": true, "cvv": true, "cvc": true, "pan": true, "card_number": true,
	"account_number": true, "iban": true, "bvn": true, "nin": true, "national_id": true,
	"document_number": true, "date_of_birth": true, "dob": true, "address": true, "phone": true,
	"email": true, "verification_code": true, "security_answer": true, "body": true,
}

// sensitivePart are substrings that mark a key as sensitive wherever they appear.
var sensitivePart = []string{"password", "passwd", "secret", "token", "api_key", "apikey", "authorization", "cookie", "private_key"}

func sensitive(key string) bool {
	k := strings.ToLower(key)
	if i := strings.LastIndexByte(k, '.'); i >= 0 {
		k = k[i+1:]
	}
	if sensitiveExact[k] {
		return true
	}
	for _, p := range sensitivePart {
		if strings.Contains(k, p) {
			return true
		}
	}
	return false
}

// redactJSON is slog.HandlerOptions.ReplaceAttr for the JSON console. slog does not call it for
// a group itself, so a sensitive group name is checked through the groups path.
func redactJSON(groups []string, a slog.Attr) slog.Attr {
	for _, g := range groups {
		if sensitive(g) {
			return slog.String(a.Key, Redacted)
		}
	}
	if sensitive(a.Key) {
		return slog.String(a.Key, Redacted)
	}
	return a
}

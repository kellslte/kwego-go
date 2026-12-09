// Package secrets makes staff tokens and authenticator secrets from the OS random source.
package secrets

import (
	"crypto/rand"
	"encoding/base64"
)

type Rand struct{}

func read(n int) []byte {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic("secrets: no randomness: " + err.Error()) // never continue with weak secrets
	}
	return b
}

// Token is 256 bits, URL safe.
func (Rand) Token() string { return base64.RawURLEncoding.EncodeToString(read(32)) }

// TOTPSecret is 160 bits, the RFC 4226 recommended length.
func (Rand) TOTPSecret() []byte { return read(20) }

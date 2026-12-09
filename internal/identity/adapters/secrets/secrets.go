// Package secrets makes tokens and one-time codes from crypto/rand.
package secrets

import (
	"crypto/rand"
	"encoding/base64"
	"math/big"
)

type Rand struct{}

// Token is 256 bits, URL-safe.
func (Rand) Token() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic("crypto/rand unavailable") // a host without entropy must not issue credentials
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// Code is six decimal digits, uniform (rand.Int rejects bias).
func (Rand) Code() string {
	n, err := rand.Int(rand.Reader, big.NewInt(1_000_000))
	if err != nil {
		panic("crypto/rand unavailable")
	}
	s := n.String()
	return "000000"[len(s):] + s
}

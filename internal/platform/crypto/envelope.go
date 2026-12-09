// Package crypto seals personal data at rest with AES-256-GCM under a keyring. Each sealed value
// names the key that sealed it, so keys rotate without re-encrypting everything at once.
// Keys come from the secret manager at start; they are never stored with the data.
package crypto

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"strings"
)

var (
	ErrNoKey   = errors.New("crypto: the key that sealed this value is not in the keyring")
	ErrInvalid = errors.New("crypto: sealed value is malformed or has been altered")
)

const keySize = 32

// Keyring holds named keys; Current seals, any held key opens.
type Keyring struct {
	keys    map[string][]byte
	current string
}

// NewKeyring requires 32-byte keys and a current key id that is in the set.
func NewKeyring(keys map[string][]byte, current string) (*Keyring, error) {
	if _, ok := keys[current]; !ok {
		return nil, errors.New("crypto: the current key id is not in the keyring")
	}
	cp := make(map[string][]byte, len(keys))
	for id, k := range keys {
		if len(k) != keySize || id == "" || strings.Contains(id, ".") {
			return nil, errors.New("crypto: keys must be 32 bytes with non-empty ids without dots")
		}
		cp[id] = append([]byte(nil), k...)
	}
	return &Keyring{keys: cp, current: current}, nil
}

func gcm(key []byte) (cipher.AEAD, error) {
	b, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(b)
}

// Seal encrypts plaintext. aad (for example the record id) is authenticated but not stored: a
// sealed value copied onto another record fails to open.
func (k *Keyring) Seal(plaintext []byte, aad string) (string, error) {
	g, err := gcm(k.keys[k.current])
	if err != nil {
		return "", err
	}
	nonce := make([]byte, g.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	ct := g.Seal(nil, nonce, plaintext, []byte(aad))
	b64 := base64.RawURLEncoding
	return k.current + "." + b64.EncodeToString(nonce) + "." + b64.EncodeToString(ct), nil
}

func (k *Keyring) Open(sealed, aad string) ([]byte, error) {
	parts := strings.Split(sealed, ".")
	if len(parts) != 3 {
		return nil, ErrInvalid
	}
	key, ok := k.keys[parts[0]]
	if !ok {
		return nil, ErrNoKey
	}
	b64 := base64.RawURLEncoding
	nonce, e1 := b64.DecodeString(parts[1])
	ct, e2 := b64.DecodeString(parts[2])
	g, err := gcm(key)
	if err != nil || e1 != nil || e2 != nil || len(nonce) != g.NonceSize() {
		return nil, ErrInvalid
	}
	pt, err := g.Open(nil, nonce, ct, []byte(aad))
	if err != nil {
		return nil, ErrInvalid
	}
	return pt, nil
}

// NeedsRotation reports whether a sealed value was made under an older key.
func (k *Keyring) NeedsRotation(sealed string) bool {
	id, _, _ := strings.Cut(sealed, ".")
	return id != k.current
}

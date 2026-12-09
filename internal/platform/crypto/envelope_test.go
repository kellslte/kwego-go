package crypto_test

import (
	"bytes"
	"errors"
	"testing"

	"github.com/kwegofx/kwegofx/internal/platform/crypto"
)

func key(b byte) []byte { return bytes.Repeat([]byte{b}, 32) }

func TestSealOpenBindsToContextAndRotates(t *testing.T) {
	old, _ := crypto.NewKeyring(map[string][]byte{"k1": key(1)}, "k1")
	sealed, err := old.Seal([]byte("passport 123"), "party-1")
	if err != nil || bytes.Contains([]byte(sealed), []byte("passport")) {
		t.Fatalf("%v", err)
	}
	if pt, err := old.Open(sealed, "party-1"); err != nil || string(pt) != "passport 123" {
		t.Fatalf("%s %v", pt, err)
	}
	if _, err := old.Open(sealed, "party-2"); !errors.Is(err, crypto.ErrInvalid) {
		t.Fatalf("a value moved to another record must not open: %v", err)
	}
	if again, _ := old.Seal([]byte("passport 123"), "party-1"); again == sealed {
		t.Fatal("nonces must differ")
	}
	rotated, _ := crypto.NewKeyring(map[string][]byte{"k1": key(1), "k2": key(2)}, "k2")
	if pt, err := rotated.Open(sealed, "party-1"); err != nil || string(pt) != "passport 123" || !rotated.NeedsRotation(sealed) {
		t.Fatalf("old values still open after rotation and are flagged: %v", err)
	}
	if _, err := mustRing(t, "k2", 2).Open(sealed, "party-1"); !errors.Is(err, crypto.ErrNoKey) {
		t.Fatalf("%v", err)
	}
}

func mustRing(t *testing.T, id string, b byte) *crypto.Keyring {
	k, err := crypto.NewKeyring(map[string][]byte{id: key(b)}, id)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func TestTamperedAndMalformedValuesFail(t *testing.T) {
	k := mustRing(t, "k1", 1)
	s, _ := k.Seal([]byte("x"), "a")
	for _, bad := range []string{"", "k1", "k1.a.b", s[:len(s)-2] + "AA", s + "A"} {
		if _, err := k.Open(bad, "a"); err == nil {
			t.Errorf("%q opened", bad)
		}
	}
	if _, err := crypto.NewKeyring(map[string][]byte{"k": []byte("short")}, "k"); err == nil {
		t.Fatal("short key accepted")
	}
	if _, err := crypto.NewKeyring(map[string][]byte{"k": key(1)}, "missing"); err == nil {
		t.Fatal("unknown current key accepted")
	}
}

package argon2_test

import (
	"strings"
	"testing"

	"github.com/kwegofx/kwegofx/internal/identity/adapters/argon2"
)

func TestHashVerifyAndRehash(t *testing.T) {
	h := argon2.New(argon2.Cheap)
	enc, err := h.Hash("a long password")
	if err != nil || !strings.HasPrefix(enc, "$argon2id$v=19$m=8,t=1,p=1$") {
		t.Fatalf("%v %s", err, enc)
	}
	if ok, re := h.Verify("a long password", enc); !ok || re {
		t.Fatalf("%v %v", ok, re)
	}
	if ok, _ := h.Verify("another password", enc); ok {
		t.Fatal("wrong password accepted")
	}
	if enc2, _ := h.Hash("a long password"); enc2 == enc {
		t.Fatal("salts must differ")
	}
	stronger := argon2.New(argon2.Params{MemoryKiB: 16, Time: 2, Threads: 1})
	if ok, re := stronger.Verify("a long password", enc); !ok || !re {
		t.Fatalf("an older, cheaper hash must verify and be flagged for upgrade: %v %v", ok, re)
	}
}

func TestMalformedHashesAreNeverOk(t *testing.T) {
	h := argon2.New(argon2.Cheap)
	for _, bad := range []string{"", "plain", "$argon2id$", "$argon2i$v=19$m=8,t=1,p=1$c2FsdA$aGFzaA",
		"$argon2id$v=19$m=999999999,t=1,p=1$c2FsdA$aGFzaA", "$argon2id$v=19$m=8,t=999,p=1$c2FsdA$aGFzaA",
		"$argon2id$v=19$m=8,t=1,p=0$c2FsdA$aGFzaA", "$argon2id$v=19$m=8,t=1,p=1$!!$aGFzaA"} {
		if ok, _ := h.Verify("x", bad); ok {
			t.Errorf("%q accepted", bad)
		}
	}
}

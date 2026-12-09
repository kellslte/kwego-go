package argon2_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/kwegofx/kwegofx/internal/identity/adapters/argon2"
	"github.com/kwegofx/kwegofx/internal/identity/app"
)

func TestHashVerifyAndRehash(t *testing.T) {
	h := argon2.New(argon2.Cheap)
	enc, err := h.Hash(ctx, "a long password")
	if err != nil || !strings.HasPrefix(enc, "$argon2id$v=19$m=8,t=1,p=1$") {
		t.Fatalf("%v %s", err, enc)
	}
	if ok, re, _ := h.Verify(ctx, "a long password", enc); !ok || re {
		t.Fatalf("%v %v", ok, re)
	}
	if ok, _, _ := h.Verify(ctx, "another password", enc); ok {
		t.Fatal("wrong password accepted")
	}
	if enc2, _ := h.Hash(ctx, "a long password"); enc2 == enc {
		t.Fatal("salts must differ")
	}
	stronger := argon2.New(argon2.Params{MemoryKiB: 16, Time: 2, Threads: 1})
	if ok, re, _ := stronger.Verify(ctx, "a long password", enc); !ok || !re {
		t.Fatalf("an older, cheaper hash must verify and be flagged for upgrade: %v %v", ok, re)
	}
}

func TestMalformedHashesAreNeverOk(t *testing.T) {
	h := argon2.New(argon2.Cheap)
	for _, bad := range []string{"", "plain", "$argon2id$", "$argon2i$v=19$m=8,t=1,p=1$c2FsdA$aGFzaA",
		"$argon2id$v=19$m=999999999,t=1,p=1$c2FsdA$aGFzaA", "$argon2id$v=19$m=8,t=999,p=1$c2FsdA$aGFzaA",
		"$argon2id$v=19$m=8,t=1,p=0$c2FsdA$aGFzaA", "$argon2id$v=19$m=8,t=1,p=1$!!$aGFzaA"} {
		if ok, _, _ := h.Verify(ctx, "x", bad); ok {
			t.Errorf("%q accepted", bad)
		}
	}
}

var ctx = context.Background()

func TestACancelledCallerDoesNotWaitForAHashingSlot(t *testing.T) {
	h := argon2.New(argon2.Cheap)
	enc, _ := h.Hash(ctx, "x")
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	// Fill every slot, then ask with a dead context: it must give up instead of queueing.
	release := h.HoldAllSlots()
	defer release()
	if _, err := h.Hash(cancelled, "x"); !errors.Is(err, app.ErrBusy) {
		t.Fatalf("%v", err)
	}
	if _, _, err := h.Verify(cancelled, "x", enc); !errors.Is(err, app.ErrBusy) {
		t.Fatalf("%v", err)
	}
}

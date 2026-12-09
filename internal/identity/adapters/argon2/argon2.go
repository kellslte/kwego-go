// Package argon2 is the PasswordHasher: Argon2id in the standard PHC string form, so
// parameters travel with each hash and can be raised later (Verify reports needsRehash).
package argon2

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"strings"

	"golang.org/x/crypto/argon2"

	"github.com/kwegofx/kwegofx/internal/identity/app"
)

// Params are the cost settings. Production uses Default; tests may use Cheap.
type Params struct {
	MemoryKiB uint32
	Time      uint32
	Threads   uint8
}

var (
	Default = Params{MemoryKiB: 64 * 1024, Time: 3, Threads: 2} // above the OWASP minimum (19 MiB, t=2)
	Cheap   = Params{MemoryKiB: 8, Time: 1, Threads: 1}         // tests only
)

// keyLen is a uint32 because that is what argon2.IDKey takes.
const keyLen uint32 = 32

const saltLen = 16

type Hasher struct {
	p   Params
	sem chan struct{} // bounds concurrent hashing: each one allocates MemoryKiB, and Register/Login are unauthenticated
}

// maxConcurrent: ponytail: a fixed cap; make it configurable if hashing latency under load matters.
const maxConcurrent = 8

func New(p Params) *Hasher { return &Hasher{p: p, sem: make(chan struct{}, maxConcurrent)} }

var _ app.PasswordHasher = (*Hasher)(nil)

// acquire takes a hashing slot or gives up when the caller does: a client that has gone away must
// not queue for 64 MiB of work it will never read.
func (h *Hasher) acquire(ctx context.Context) error {
	select {
	case h.sem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return app.ErrBusy
	}
}

func (h *Hasher) Hash(ctx context.Context, password string) (string, error) {
	if err := h.acquire(ctx); err != nil {
		return "", err
	}
	defer func() { <-h.sem }()
	salt := make([]byte, saltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	key := argon2.IDKey([]byte(password), salt, h.p.Time, h.p.MemoryKiB, h.p.Threads, keyLen)
	b64 := base64.RawStdEncoding
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s", argon2.Version, h.p.MemoryKiB, h.p.Time, h.p.Threads,
		b64.EncodeToString(salt), b64.EncodeToString(key)), nil
}

// Verify never panics on a malformed hash: that is simply "not ok". A hash whose cost
// parameters are lower than ours reports needsRehash.
func (h *Hasher) Verify(ctx context.Context, password, encoded string) (ok, needsRehash bool, err error) {
	parts := strings.Split(encoded, "$")
	if len(parts) != 6 || parts[1] != "argon2id" {
		return false, false, nil
	}
	var v int
	var p Params
	var threads uint
	if _, err := fmt.Sscanf(parts[2], "v=%d", &v); err != nil || v != argon2.Version {
		return false, false, nil
	}
	if _, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &p.MemoryKiB, &p.Time, &threads); err != nil || threads == 0 || threads > 255 {
		return false, false, nil
	}
	p.Threads = uint8(threads)
	// Refuse absurd parameters from a corrupted row rather than allocating them.
	if p.MemoryKiB > 1<<20 || p.Time > 20 || p.Time < 1 || p.MemoryKiB < 8*uint32(p.Threads) {
		return false, false, nil // IDKey panics below its minimums; a corrupted row must not take a request down
	}
	b64 := base64.RawStdEncoding
	salt, err1 := b64.DecodeString(parts[4])
	want, err2 := b64.DecodeString(parts[5])
	if err1 != nil || err2 != nil || len(want) != int(keyLen) {
		return false, false, nil
	}
	if err := h.acquire(ctx); err != nil {
		return false, false, err
	}
	defer func() { <-h.sem }()
	got := argon2.IDKey([]byte(password), salt, p.Time, p.MemoryKiB, p.Threads, keyLen)
	if subtle.ConstantTimeCompare(got, want) != 1 {
		return false, false, nil
	}
	return true, p.MemoryKiB < h.p.MemoryKiB || p.Time < h.p.Time || p.Threads < h.p.Threads, nil
}

// HoldAllSlots occupies every hashing slot until the returned function is called. It exists so tests
// can prove that callers give up instead of queueing; production code never calls it.
func (h *Hasher) HoldAllSlots() (release func()) {
	for i := 0; i < cap(h.sem); i++ {
		h.sem <- struct{}{}
	}
	return func() {
		for i := 0; i < cap(h.sem); i++ {
			<-h.sem
		}
	}
}

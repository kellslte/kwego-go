// Package app holds the identity use cases and the ports they depend on.
package app

import (
	"context"
	"errors"
	"time"

	"github.com/kwegofx/kwegofx/internal/identity/domain"
	"github.com/kwegofx/kwegofx/internal/platform/id"
)

var (
	// Errors safe to show to the caller. None of them reveals whether an email is registered.
	ErrInvalidCredentials = errors.New("identity: email or password is not correct")
	ErrAccountNotActive   = errors.New("identity: the account cannot sign in yet or any more")
	ErrVerificationFailed = errors.New("identity: the code is not valid")
	ErrSessionInvalid     = errors.New("identity: session is not valid")
	ErrNotFound           = errors.New("identity: not found")
	ErrEmailTaken         = errors.New("identity: email already registered") // store-level; Register hides it
	ErrConcurrentUpdate   = errors.New("identity: the record changed underneath us")
	ErrPhoneNotSet        = errors.New("identity: no phone number to verify")
	ErrPhoneTaken         = errors.New("identity: phone number belongs to another account") // store-level; the service hides it
	ErrThrottled          = errors.New("identity: a code was sent a moment ago; wait before asking again")
	ErrRateLimited        = errors.New("identity: too many requests; try again later")
	ErrBusy               = errors.New("identity: the service is busy; try again")
)

// PasswordHasher is Argon2id in production. Verify also says whether the stored hash
// uses weaker parameters than current policy, so it can be upgraded on a good login.
//
// Both take a context: hashing is memory-hard and bounded in concurrency, so a caller that gives
// up (client gone, deadline) must not wait for a slot. The error is ErrBusy in that case.
type PasswordHasher interface {
	Hash(ctx context.Context, password string) (string, error)
	Verify(ctx context.Context, password, hash string) (ok, needsRehash bool, err error)
}

// Limiter counts uses of a key. Allow reports whether this use is within limit per period.
type Limiter interface {
	Allow(ctx context.Context, key string, limit int, period time.Duration) bool
}

// Secrets makes unguessable values. Token is URL-safe and at least 256 bits; Code is six digits.
type Secrets interface {
	Token() string
	Code() string
}

// Notifier delivers messages. Implementations must not log the code.
type Notifier interface {
	SendCode(ctx context.Context, to string, purpose domain.Purpose, code string) error
	SendAccountExists(ctx context.Context, to string) error
}

// Store persists the identity aggregates. Saves are optimistic (version checked).
type Store interface {
	// InsertParty stores a new party with its credential and first email challenge
	// atomically, or returns ErrEmailTaken.
	InsertParty(ctx context.Context, p domain.Party, c domain.Credential, ch domain.Challenge) error
	GetParty(ctx context.Context, party id.ID) (domain.Party, error)
	GetPartyByEmail(ctx context.Context, email string) (domain.Party, error)
	SaveParty(ctx context.Context, before, after domain.Party) error // ErrConcurrentUpdate

	GetCredential(ctx context.Context, party id.ID) (domain.Credential, error)
	SaveCredential(ctx context.Context, before, after domain.Credential) error
	// RecordLoginFailure counts a wrong password ATOMICALLY (no read-modify-write), locking the
	// credential at domain.MaxFailedAttempts. Concurrent guesses cannot undercount.
	// SetPassword replaces the hash unconditionally and clears the lockout (used when the owner
	// proves inbox control and chooses a password). No version check: it must not lose a race
	// to a stranger's failed login.
	SetPassword(ctx context.Context, party id.ID, hash string) error
	RecordLoginFailure(ctx context.Context, party id.ID, now time.Time) error

	// ReplaceChallenge makes next the party's one live challenge for its purpose, provided the
	// current one is still before (nil: there was none). Otherwise ErrConcurrentUpdate.
	ReplaceChallenge(ctx context.Context, before *domain.Challenge, next domain.Challenge) error
	LiveChallenge(ctx context.Context, party id.ID, p domain.Purpose) (domain.Challenge, error)
	SaveChallenge(ctx context.Context, before, after domain.Challenge) error

	InsertSession(ctx context.Context, s domain.Session) error
	SessionByAccess(ctx context.Context, hash []byte) (domain.Session, error)
	// SessionByRefresh finds the session whose current refresh hash matches, or whose
	// previous one does (reused = true).
	SessionByRefresh(ctx context.Context, hash []byte) (s domain.Session, reused bool, err error)
	SaveSession(ctx context.Context, before, after domain.Session) error
	// RevokeSession ends one session unconditionally (no version check): logout and reuse
	// detection must win over a racing refresh.
	RevokeSession(ctx context.Context, session id.ID, now time.Time) error
	// RevokeSessions revokes every live session of a party (suspension, password change).
	RevokeSessions(ctx context.Context, party id.ID, now time.Time) error
}

// Tokens is what a successful sign-in or refresh returns. The raw tokens exist only here.
type Tokens struct {
	Party          id.ID
	Access         string
	AccessExpires  time.Time
	Refresh        string
	RefreshExpires time.Time
}

// Principal is who an access token belongs to. Later contexts (eligibility) read it.
type Principal struct {
	Party         id.ID
	Session       id.ID
	Roles         []domain.Role
	EmailVerified bool
	PhoneVerified bool
}

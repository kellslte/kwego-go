package domain

import (
	"errors"
	"time"

	"github.com/kwegofx/kwegofx/internal/platform/id"
)

const (
	ResendEvery          = time.Minute // a fresh code is not issued more often than this
	ChallengeTTL         = 10 * time.Minute
	MaxChallengeAttempts = 5
)

type Purpose string

const (
	PurposeEmail Purpose = "email"
	PurposePhone Purpose = "phone"
	PurposeReset Purpose = "reset" // password reset by email code: the out-of-band way back into a locked account
)

var (
	ErrChallengeExpired = errors.New("identity: the code has expired")
	ErrChallengeSpent   = errors.New("identity: the code was already used or has too many attempts")
	ErrWrongCode        = errors.New("identity: the code is not correct")
)

// Challenge is a one-time code sent to an address the party claims. Only a hash of the
// code is kept. A new challenge for the same party and purpose supersedes the old one
// (the repository keeps one live challenge per party and purpose).
type Challenge struct {
	ID        id.ID
	Party     id.ID
	Purpose   Purpose
	Target    string // the address or number the code was sent to, so a changed number voids it
	CodeHash  []byte
	ExpiresAt time.Time
	Attempts  int
	Consumed  bool
	Version   int64
}

func NewChallenge(cid, party id.ID, p Purpose, target string, codeHash []byte, now time.Time) Challenge {
	return Challenge{ID: cid, Party: party, Purpose: p, Target: target, CodeHash: codeHash, ExpiresAt: now.Add(ChallengeTTL)}
}

// Attempt checks a presented code hash (compared by the caller in constant time via match).
// Every attempt, right or wrong, is counted before the answer, so guessing is bounded.
func (c Challenge) Attempt(match bool, now time.Time) (Challenge, error) {
	if c.Consumed || c.Attempts >= MaxChallengeAttempts {
		return c, ErrChallengeSpent
	}
	if !now.Before(c.ExpiresAt) {
		return c, ErrChallengeExpired
	}
	c.Attempts++
	if !match {
		return c, ErrWrongCode
	}
	c.Consumed = true
	return c, nil
}

// IssuedAt is when the code was made.
func (c Challenge) IssuedAt() time.Time { return c.ExpiresAt.Add(-ChallengeTTL) }

// Successor is the challenge that replaces c with a new code. While c is still live the
// attempt count carries over, so asking for a fresh code cannot reset the guessing budget.
func (c Challenge) Successor(cid id.ID, target string, codeHash []byte, now time.Time) Challenge {
	n := NewChallenge(cid, c.Party, c.Purpose, target, codeHash, now)
	if now.Before(c.ExpiresAt) {
		n.Attempts = c.Attempts
	}
	return n
}

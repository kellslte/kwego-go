package domain

import (
	"errors"
	"time"

	"github.com/kwegofx/kwegofx/internal/platform/id"
)

const (
	MaxFailedAttempts = 5
	LockoutFor        = 15 * time.Minute
	MinPassword       = 12
	MaxPassword       = 128 // bounds the hashing work an attacker can request
)

var (
	ErrLocked       = errors.New("identity: too many failed attempts; try again later")
	ErrWeakPassword = errors.New("identity: password must be 12 to 128 characters and must not be the email address")
)

// CheckPassword applies the password policy. Breached-password screening is deferred.
func CheckPassword(password, email string) error {
	n := len([]rune(password))
	if n < MinPassword || n > MaxPassword || password == email {
		return ErrWeakPassword
	}
	return nil
}

// Credential is a party's password hash and its lockout state. The hash string is
// produced by the PasswordHasher port and is opaque here.
type Credential struct {
	Party       id.ID
	Hash        string
	Failed      int
	LockedUntil *time.Time
	Version     int64
}

func (c Credential) Locked(now time.Time) bool {
	return c.LockedUntil != nil && now.Before(*c.LockedUntil)
}

// RecordFailure counts a wrong password and locks after MaxFailedAttempts in a row.
func (c Credential) RecordFailure(now time.Time) Credential {
	c.Failed++
	if c.Failed >= MaxFailedAttempts {
		until := now.Add(LockoutFor)
		c.LockedUntil, c.Failed = &until, 0
	}
	return c
}

func (c Credential) RecordSuccess() Credential {
	c.Failed, c.LockedUntil = 0, nil
	return c
}

func (c Credential) WithHash(hash string) Credential { c.Hash = hash; return c }

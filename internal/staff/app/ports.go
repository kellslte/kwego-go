// Package app holds the staff use cases: enrol, sign in with a second factor, authenticate, authorize.
package app

import (
	"context"
	"errors"
	"time"

	"github.com/kwegofx/kwegofx/internal/platform/id"
	"github.com/kwegofx/kwegofx/internal/staff/domain"
)

var (
	ErrInvalidCredentials = errors.New("staff: email, password or code is not correct") // one answer for every failure
	ErrSessionInvalid     = errors.New("staff: session is not valid")
	ErrForbidden          = errors.New("staff: not permitted")
	ErrNotFound           = errors.New("staff: not found")
	ErrEmailTaken         = errors.New("staff: email already enrolled")
	ErrWeakPassword       = errors.New("staff: password must be at least 12 characters")
	ErrRateLimited        = errors.New("staff: too many attempts; try again later")
	ErrInvalidOperator    = errors.New("staff: an operator label is required for the audit trail")
	ErrBusy               = errors.New("staff: the service is busy; try again")
)

type PasswordHasher interface {
	Hash(ctx context.Context, password string) (string, error)
	Verify(ctx context.Context, password, hash string) (ok, needsRehash bool, err error)
}

type Limiter interface {
	Allow(ctx context.Context, key string, limit int, period time.Duration) bool
}

// Sealer encrypts the TOTP secret at rest (platform/crypto Keyring).
type Sealer interface {
	Seal(plaintext []byte, aad string) (string, error)
	Open(sealed, aad string) ([]byte, error)
}

type Secrets interface {
	Token() string      // >= 256 bits, URL safe
	TOTPSecret() []byte // 20 random bytes
}

// Credential is the stored sign-in material.
type Credential struct {
	Hash        string
	TOTPSealed  string
	LastStep    int64
	Failed      int
	LockedUntil *time.Time
}

type Store interface {
	InsertStaff(ctx context.Context, s domain.Staff, c Credential, operator string) error // ErrEmailTaken
	GetStaff(ctx context.Context, sid id.ID) (domain.Staff, error)
	GetStaffByEmail(ctx context.Context, email string) (domain.Staff, error)
	// ClearLock lifts a lockout (operator action, audited).
	ClearLock(ctx context.Context, sid id.ID, operator string) error
	SetStatus(ctx context.Context, sid id.ID, st domain.Status, operator string) error
	GetCredential(ctx context.Context, sid id.ID) (Credential, error)
	// RecordFailure counts atomically and locks at domain.MaxFailures.
	RecordFailure(ctx context.Context, sid id.ID, now time.Time) error
	// AcceptStep records a used TOTP step and clears the failure count, but only if step is newer
	// than the last accepted one. false = replay.
	// It also refuses while the account is locked, so a burst of guesses cannot slip through.
	AcceptStep(ctx context.Context, sid id.ID, step int64, now time.Time) (bool, error)
	InsertSession(ctx context.Context, s domain.Session) error
	SessionByAccess(ctx context.Context, hash []byte) (domain.Session, error)
	RevokeSession(ctx context.Context, sid id.ID, now time.Time) error
	RevokeSessions(ctx context.Context, staff id.ID, now time.Time) error
}

// Principal is an authenticated staff member as of this request (roles read fresh).
type Principal struct {
	Staff   id.ID
	Session id.ID
	Roles   []domain.Role
}

func (p Principal) Can(perm domain.Permission) bool {
	for _, x := range domain.PermissionsOf(p.Roles) {
		if x == perm {
			return true
		}
	}
	return false
}

// Authorizer is what other contexts depend on to check a permission.
type Authorizer interface {
	Authorize(ctx context.Context, p Principal, perm domain.Permission) error
}

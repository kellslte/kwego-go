// Package domain holds the identity rules: who a party is, what state its account is in,
// and the credentials, verification codes and sessions that prove it. No I/O.
package domain

import (
	"errors"
	"fmt"
	"net/mail"
	"regexp"
	"strings"
	"time"

	"github.com/kwegofx/kwegofx/internal/platform/id"
)

type Role string

const (
	RoleCustomer Role = "customer"
	RoleAgent    Role = "agent"
	RoleMerchant Role = "merchant"
)

func (r Role) valid() bool { return r == RoleCustomer || r == RoleAgent || r == RoleMerchant }

type Status string

const (
	Pending   Status = "pending" // registered, email not yet verified: cannot sign in
	Active    Status = "active"
	Suspended Status = "suspended" // by staff or compliance: reversible, cannot sign in
	Closed    Status = "closed"    // terminal
)

var (
	ErrInvalidEmail    = errors.New("identity: invalid email address")
	ErrInvalidPhone    = errors.New("identity: phone must be E.164, for example +447700900123")
	ErrInvalidRole     = errors.New("identity: unknown role")
	ErrInvalidState    = errors.New("identity: that change is not allowed from the current account state")
	ErrAlreadyVerified = errors.New("identity: already verified")
)

// Party is a person or business known to the platform. Staff are NOT parties.
type Party struct {
	ID              id.ID
	Email           string // normalised: trimmed, lower case
	EmailVerifiedAt *time.Time
	Phone           string // E.164, empty until given
	PhoneVerifiedAt *time.Time
	Roles           []Role
	Status          Status
	CreatedAt       time.Time
	Version         int64
}

var phoneRe = regexp.MustCompile(`^\+[1-9][0-9]{7,14}$`)

// NormalizeEmail trims, lower-cases and validates an address. It accepts only a bare
// address (no display name) of reasonable length.
func NormalizeEmail(s string) (string, error) {
	s = strings.ToLower(strings.TrimSpace(s))
	a, err := mail.ParseAddress(s)
	if err != nil || a.Address != s || len(s) > 254 || a.Name != "" {
		return "", ErrInvalidEmail
	}
	return s, nil
}

func NormalizePhone(s string) (string, error) {
	s = strings.NewReplacer(" ", "", "-", "").Replace(strings.TrimSpace(s))
	if !phoneRe.MatchString(s) {
		return "", ErrInvalidPhone
	}
	return s, nil
}

// NewParty registers a pending party with at least one role.
func NewParty(pid id.ID, email string, roles []Role, now time.Time) (Party, error) {
	e, err := NormalizeEmail(email)
	if err != nil {
		return Party{}, err
	}
	if len(roles) == 0 {
		return Party{}, ErrInvalidRole
	}
	seen := map[Role]bool{}
	var rs []Role
	for _, r := range roles {
		if !r.valid() {
			return Party{}, fmt.Errorf("%w: %q", ErrInvalidRole, r)
		}
		if !seen[r] {
			seen[r] = true
			rs = append(rs, r)
		}
	}
	return Party{ID: pid, Email: e, Roles: rs, Status: Pending, CreatedAt: now}, nil
}

func (p Party) HasRole(r Role) bool {
	for _, x := range p.Roles {
		if x == r {
			return true
		}
	}
	return false
}

func (p Party) EmailVerified() bool { return p.EmailVerifiedAt != nil }
func (p Party) PhoneVerified() bool { return p.PhoneVerifiedAt != nil }

// VerifyEmail confirms the address and activates a pending account. A suspended or
// closed account stays as it is: verification must never lift a staff decision.
func (p Party) VerifyEmail(now time.Time) (Party, error) {
	if p.Status == Closed {
		return Party{}, ErrInvalidState
	}
	if p.EmailVerifiedAt == nil {
		p.EmailVerifiedAt = &now
	}
	if p.Status == Pending {
		p.Status = Active
	}
	return p, nil
}

// SetPhone records an unverified number. Changing the number clears its verification.
func (p Party) SetPhone(phone string) (Party, error) {
	n, err := NormalizePhone(phone)
	if err != nil {
		return Party{}, err
	}
	if p.Status == Closed {
		return Party{}, ErrInvalidState
	}
	if n != p.Phone {
		p.Phone, p.PhoneVerifiedAt = n, nil
	}
	return p, nil
}

func (p Party) VerifyPhone(now time.Time) (Party, error) {
	if p.Phone == "" || p.Status == Closed {
		return Party{}, ErrInvalidState
	}
	if p.PhoneVerifiedAt == nil {
		p.PhoneVerifiedAt = &now
	}
	return p, nil
}

// Suspend is allowed from pending or active; Reinstate returns a suspended account to
// active (or pending if its email was never verified); Close is terminal.
func (p Party) Suspend() (Party, error) {
	if p.Status != Active && p.Status != Pending {
		return Party{}, ErrInvalidState
	}
	p.Status = Suspended
	return p, nil
}

func (p Party) Reinstate() (Party, error) {
	if p.Status != Suspended {
		return Party{}, ErrInvalidState
	}
	p.Status = Active
	if p.EmailVerifiedAt == nil {
		p.Status = Pending
	}
	return p, nil
}

func (p Party) Close() (Party, error) {
	if p.Status == Closed {
		return Party{}, ErrInvalidState
	}
	p.Status = Closed
	return p, nil
}

// CanSignIn is the single rule for who may hold a session.
func (p Party) CanSignIn() bool { return p.Status == Active }

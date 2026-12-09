// Package domain holds staff identity: who works at the company, what they may do and how they
// prove it. Staff are NOT customer parties (spec 12.2): separate table, separate login, mandatory
// second factor, short sessions.
package domain

import (
	"errors"
	"net/mail"
	"slices"
	"strings"
	"time"

	"github.com/kwegofx/kwegofx/internal/platform/id"
)

// Permission is a capability checked in code. Permissions are constants; roles (below) are data
// that group them.
type Permission string

const (
	PermPayoutResolutionRequest Permission = "payout.resolution.request"
	PermPayoutResolutionDecide  Permission = "payout.resolution.decide"
	PermControlsRequest         Permission = "controls.change.request"
	PermControlsDecide          Permission = "controls.change.decide"
	PermKYCReview               Permission = "kyc.review"
	PermKYCManualRequest        Permission = "kyc.manual.request"
	PermKYCManualDecide         Permission = "kyc.manual.decide"
	PermAccessRequest           Permission = "access.grant.request"
	PermAccessDecide            Permission = "access.grant.decide"
	PermStaffManage             Permission = "staff.manage"
	PermAuditRead               Permission = "audit.read"
)

type Role string

const (
	RolePayoutOps          Role = "payout_ops"
	RolePayoutApprover     Role = "payout_approver"
	RoleCompliance         Role = "compliance_officer"
	RoleComplianceApprover Role = "compliance_approver"
	RoleControlsAdmin      Role = "controls_admin"
	RoleControlsApprover   Role = "controls_approver"
	RoleStaffAdmin         Role = "staff_admin"
	RoleAuditor            Role = "auditor"
)

// rolePerms is the role table. A role that can ask for a change never also decides it: the
// request and decide sides of every four-eyes pair are in different roles, so one person with one
// role can never complete both halves. (Two roles on one person is possible; the approval context
// also refuses requester == approver.)
var rolePerms = map[Role][]Permission{
	RolePayoutOps:          {PermPayoutResolutionRequest},
	RolePayoutApprover:     {PermPayoutResolutionDecide},
	RoleCompliance:         {PermKYCReview, PermKYCManualRequest, PermAccessRequest},
	RoleComplianceApprover: {PermKYCManualDecide, PermAccessDecide},
	RoleControlsAdmin:      {PermControlsRequest},
	RoleControlsApprover:   {PermControlsDecide},
	RoleStaffAdmin:         {PermStaffManage},
	RoleAuditor:            {PermAuditRead},
}

// PermissionsOf is the union of the roles' permissions.
func PermissionsOf(roles []Role) []Permission {
	var out []Permission
	for _, r := range roles {
		for _, p := range rolePerms[r] {
			if !slices.Contains(out, p) {
				out = append(out, p)
			}
		}
	}
	return out
}

// AllRoles lists the defined roles (for tests and admin screens).
func AllRoles() []Role {
	out := make([]Role, 0, len(rolePerms))
	for r := range rolePerms {
		out = append(out, r)
	}
	slices.Sort(out)
	return out
}

func (r Role) Valid() bool { _, ok := rolePerms[r]; return ok }

type Status string

const (
	Active   Status = "active"
	Disabled Status = "disabled"
)

var ErrInvalid = errors.New("staff: invalid email, name or roles")

// FourEyesPairs are the (ask, decide) permissions of each four-eyes workflow. One member must
// never hold both halves of a pair.
var FourEyesPairs = [][2]Permission{
	{PermPayoutResolutionRequest, PermPayoutResolutionDecide},
	{PermControlsRequest, PermControlsDecide},
	{PermKYCManualRequest, PermKYCManualDecide},
	{PermAccessRequest, PermAccessDecide},
}

type Staff struct {
	ID        id.ID
	Email     string
	Name      string
	Roles     []Role
	Status    Status
	CreatedAt time.Time
	Version   int64
}

func NewStaff(sid id.ID, email, name string, roles []Role, now time.Time) (Staff, error) {
	e := strings.ToLower(strings.TrimSpace(email))
	a, err := mail.ParseAddress(e)
	name = strings.TrimSpace(name)
	if err != nil || a.Address != e || a.Name != "" || name == "" || len(name) > 100 || len(roles) == 0 {
		return Staff{}, ErrInvalid
	}
	var rs []Role
	for _, r := range roles {
		if !r.Valid() {
			return Staff{}, ErrInvalid
		}
		if !slices.Contains(rs, r) {
			rs = append(rs, r)
		}
	}
	perms := PermissionsOf(rs)
	for _, p := range FourEyesPairs {
		if slices.Contains(perms, p[0]) && slices.Contains(perms, p[1]) {
			return Staff{}, ErrInvalid // one person may not both ask and decide
		}
	}
	return Staff{ID: sid, Email: e, Name: name, Roles: rs, Status: Active, CreatedAt: now}, nil
}

func (s Staff) Can(p Permission) bool {
	return s.Status == Active && slices.Contains(PermissionsOf(s.Roles), p)
}

func (s Staff) Disable() Staff { s.Status = Disabled; return s }

const (
	MaxFailures = 5
	LockFor     = 15 * time.Minute
	SessionTTL  = 8 * time.Hour // absolute; staff sign in again, there is no refresh
)

// Session is a staff sign-in. Only the SHA-256 of the token is stored.
type Session struct {
	ID         id.ID
	Staff      id.ID
	AccessHash []byte
	CreatedAt  time.Time
	ExpiresAt  time.Time
	RevokedAt  *time.Time
}

func NewSession(sid, staff id.ID, accessHash []byte, now time.Time) Session {
	return Session{ID: sid, Staff: staff, AccessHash: accessHash, CreatedAt: now, ExpiresAt: now.Add(SessionTTL)}
}

func (s Session) Live(now time.Time) bool { return s.RevokedAt == nil && now.Before(s.ExpiresAt) }

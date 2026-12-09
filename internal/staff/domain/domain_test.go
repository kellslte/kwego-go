package domain_test

import (
	"encoding/hex"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/kwegofx/kwegofx/internal/platform/id"
	"github.com/kwegofx/kwegofx/internal/staff/domain"
)

// RFC 6238 appendix B test vectors (SHA-1, secret "12345678901234567890", 8 digits there; we use
// the low six digits, which are the same trailing digits).
func TestTOTPMatchesRFC6238Vectors(t *testing.T) {
	secret := []byte("12345678901234567890")
	for unix, want := range map[int64]string{59: "287082", 1111111109: "081804", 1111111111: "050471", 1234567890: "005924", 2000000000: "279037"} {
		step := domain.TOTPStepAt(time.Unix(unix, 0))
		if got := domain.TOTPCode(secret, step); got != want {
			t.Errorf("t=%d: got %s want %s", unix, got, want)
		}
	}
	_ = hex.EncodeToString
}

func TestVerifyTOTPWindowAndStep(t *testing.T) {
	secret := []byte("12345678901234567890")
	now := time.Unix(1111111109, 0)
	cur := domain.TOTPStepAt(now)
	for _, d := range []int64{-1, 0, 1} {
		if s, ok := domain.VerifyTOTP(secret, domain.TOTPCode(secret, cur+d), now); !ok || s != cur+d {
			t.Fatalf("offset %d: %d %v", d, s, ok)
		}
	}
	if _, ok := domain.VerifyTOTP(secret, domain.TOTPCode(secret, cur+2), now); ok {
		t.Fatal("two steps ahead must be refused")
	}
	if _, ok := domain.VerifyTOTP(secret, "000000x", now); ok {
		t.Fatal("garbage accepted")
	}
}

func TestStaffAndRoles(t *testing.T) {
	now := time.Now()
	s, err := domain.NewStaff(id.V7{}.New(), " Ops@Example.com ", "Ops", []domain.Role{domain.RolePayoutOps, domain.RolePayoutOps}, now)
	if err != nil || s.Email != "ops@example.com" || len(s.Roles) != 1 || !s.Can(domain.PermPayoutResolutionRequest) || s.Can(domain.PermPayoutResolutionDecide) {
		t.Fatalf("%+v %v", s, err)
	}
	if s.Disable().Can(domain.PermPayoutResolutionRequest) {
		t.Fatal("a disabled member can do nothing")
	}
	for _, bad := range []struct {
		e, n string
		r    []domain.Role
	}{{"x", "N", []domain.Role{domain.RoleAuditor}}, {"a@b.co", "", []domain.Role{domain.RoleAuditor}}, {"a@b.co", "N", nil}, {"a@b.co", "N", []domain.Role{"root"}}} {
		if _, err := domain.NewStaff(id.V7{}.New(), bad.e, bad.n, bad.r, now); !errors.Is(err, domain.ErrInvalid) {
			t.Errorf("%+v", bad)
		}
	}
}

// The request half and the decide half of every approval pair live in different roles, so no single
// role can complete a four-eyes decision alone.
func TestNoRoleHoldsBothHalvesOfAFourEyesPair(t *testing.T) {
	pairs := domain.FourEyesPairs
	for _, r := range domain.AllRoles() {
		perms := domain.PermissionsOf([]domain.Role{r})
		for _, p := range pairs {
			if slices.Contains(perms, p[0]) && slices.Contains(perms, p[1]) {
				t.Errorf("role %s can both %s and %s", r, p[0], p[1])
			}
		}
	}
}

// A member given two roles that together hold both halves of a pair is refused at enrolment.
func TestEnrolmentRefusesRoleSetsHoldingBothHalves(t *testing.T) {
	_, err := domain.NewStaff(id.V7{}.New(), "a@b.co", "A", []domain.Role{domain.RoleControlsAdmin, domain.RoleControlsApprover}, time.Now())
	if !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("%v", err)
	}
	if _, err := domain.NewStaff(id.V7{}.New(), "a@b.co", "A", []domain.Role{domain.RoleControlsAdmin, domain.RoleAuditor}, time.Now()); err != nil {
		t.Fatal(err)
	}
}

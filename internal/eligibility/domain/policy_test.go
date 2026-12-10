package domain_test

import (
	"testing"

	"github.com/kwegofx/kwegofx/internal/eligibility/domain"
)

// No action may exist without rules, and every rule must be able to refuse: a new action added
// to AllActions without a Policy entry fails here instead of silently falling through.
func TestEveryActionHasACompleteRule(t *testing.T) {
	for _, a := range domain.AllActions() {
		r, ok := domain.RuleFor(a)
		if !ok {
			t.Fatalf("action %q has no rule", a)
		}
		// The only exceptions, each deliberate (see Policy): opening an account moves no amount,
		// and money that has already arrived is not stranded by a closed switch.
		exempt := map[domain.Action]domain.Check{domain.ActionFundAccount: domain.WithinLimit, domain.ActionFundCredit: domain.CapabilityOpen}[a]
		if len(r.Checks) == 0 || (r.CapabilityKey == "") != (exempt == domain.CapabilityOpen) || r.MinTier < 1 {
			t.Errorf("action %q has an incomplete rule: %+v", a, r)
		}
		seen := map[domain.Check]bool{}
		for _, c := range r.Checks {
			if seen[c] {
				t.Errorf("%q repeats %s", a, c)
			}
			seen[c] = true
		}
		for _, must := range []domain.Check{domain.AccountActive, domain.EmailVerified, domain.AccessAllowed, domain.KYCTier, domain.CapabilityOpen, domain.WithinLimit} {
			if !seen[must] && must != exempt {
				t.Errorf("%q is missing check %s", a, must)
			}
		}
		if exempt != domain.WithinLimit && r.Checks[len(r.Checks)-1] != domain.WithinLimit {
			t.Errorf("%q: the limit check must be last", a)
		}
	}
	if len(domain.Policy) != len(domain.AllActions()) {
		t.Error("the policy table has an action that AllActions does not list")
	}
	if _, ok := domain.RuleFor("anything.else"); ok {
		t.Error("an unlisted action must have no rule")
	}
}

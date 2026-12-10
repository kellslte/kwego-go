// Package domain is the eligibility policy table (spec 7): which checks run, in which order, for
// each action. It is data in code so a test can prove no action is left without rules.
package domain

// Action is something a party asks to do that the platform may refuse.
type Action string

const (
	ActionPayout      Action = "payout"
	ActionFundAccount Action = "fund_account" // open a receiving account
	ActionFundCredit  Action = "fund_credit"  // credit money that has already arrived
)

// AllActions is every action the platform knows. Adding one here without a Rule fails the tests.
func AllActions() []Action { return []Action{ActionPayout, ActionFundAccount, ActionFundCredit} }

// Check names one step of the chain.
type Check string

const (
	AccountActive  Check = "account_active"
	EmailVerified  Check = "email_verified"
	PhoneVerified  Check = "phone_verified" // only when the SMS-required control is on
	KYCTier        Check = "kyc_tier"
	AccessAllowed  Check = "access_allowed"  // compliance has not blocked the party
	CapabilityOpen Check = "capability_open" // the action's runtime switch is on
	WithinLimit    Check = "within_limit"
)

// Reason codes written to the audit log and returned to callers' logs. They are codes, not prose.
const (
	ReasonOK              = "ok"
	ReasonAccountInactive = "account_inactive"
	ReasonEmailUnverified = "email_unverified"
	ReasonPhoneUnverified = "phone_unverified"
	ReasonTierTooLow      = "kyc_tier_too_low"
	ReasonAccessBlocked   = "access_blocked"
	ReasonCapabilityOff   = "capability_off"
	ReasonLimitExceeded   = "limit_exceeded"
	ReasonLimitNotSet     = "limit_not_set"
	ReasonUnknownAction   = "unknown_action"
	ReasonUndecidable     = "dependency_error" // could not decide: refuse, but do not call it a verdict on the party
)

// Rule is the ordered chain for an action. Cheap, definitive checks come first; the amount limit
// is last because it needs the most reads.
type Rule struct {
	MinTier       int    // lowest KYC tier allowed to attempt the action
	CapabilityKey string // runtime control that must be on
	Checks        []Check
}

// Policy is the Action -> Rule table.
var Policy = map[Action]Rule{
	ActionPayout: {
		MinTier:       1,
		CapabilityKey: "payout.enabled",
		Checks:        []Check{AccountActive, EmailVerified, PhoneVerified, AccessAllowed, KYCTier, CapabilityOpen, WithinLimit},
	},
	// Tier 2: the provider needs a verified document. No amount, so no limit.
	ActionFundAccount: {
		MinTier:       2,
		CapabilityKey: "funding.enabled",
		Checks:        []Check{AccountActive, EmailVerified, PhoneVerified, AccessAllowed, KYCTier, CapabilityOpen},
	},
	// No capability switch: closing funding stops new accounts, it must not strand money that has
	// arrived. A deposit above the limit is held, not returned.
	ActionFundCredit: {
		MinTier: 2,
		Checks:  []Check{AccountActive, EmailVerified, AccessAllowed, KYCTier, WithinLimit},
	},
}

// RuleFor returns the rule, or false for an action with none (which is always refused).
func RuleFor(a Action) (Rule, bool) { r, ok := Policy[a]; return r, ok }

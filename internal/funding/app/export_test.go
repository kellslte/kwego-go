package app

import "time"

// SetLookupBudget shortens how long a run spends on single lookups, and returns the old value.
func SetLookupBudget(d time.Duration) time.Duration {
	old := lookupBudget
	lookupBudget = d
	return old
}

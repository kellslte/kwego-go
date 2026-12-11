package domain

import (
	"slices"
	"strings"

	"github.com/kwegofx/kwegofx/internal/platform/money"
)

// ReportEntry is one row of the provider's transaction report. An order appears once per status
// it passed through.
type ReportEntry struct {
	OrderReference string
	Type           string
	Status         string
	Amount         string // applied to our balance, so net of the provider's fee
	Currency       string // of our balance
}

// Differences between the provider's report and our records.
const (
	DiffNotCredited    = "not_credited"          // the provider completed it, we have not credited it
	DiffAmount         = "amount_mismatch"       // credited, but not what the provider reports
	DiffReversed       = "reversed_after_credit" // credited, then reversed at the provider
	DiffNotConfirmed   = "not_confirmed"         // credited, absent from the report and not confirmed on asking
	DiffProviderReturn = "provider_reversal"     // a return or chargeback the report does not tie to an order
	// Lookups that failed, asked again by later runs. For a refund the reference is the refund's.
	DiffRefundUnchecked = "refund_unchecked"
	DiffCreditUnchecked = "credit_unchecked"
)

// ClosesItself reports whether later runs can settle a difference; the rest need a person.
func ClosesItself(kind string) bool {
	return kind == DiffNotCredited || kind == DiffRefundUnchecked || kind == DiffCreditUnchecked
}

// MayHaveMoved is false only for statuses under which no money has moved. Anything unrecognised
// may have.
func MayHaveMoved(status string) bool {
	return !slices.Contains([]string{"created", "pending", "authorized", "declined", "rejected", "canceled", "expired"}, strings.ToLower(status))
}

// Difference is one disagreement about one order.
type Difference struct {
	OrderReference string
	Kind           string
	Amount         money.Money // what the provider reports; zero when it could not be read
}

// Outcome is what the report says finally happened to a pay-in.
type Outcome struct {
	OrderReference string
	Completed      bool
	Reversed       bool
	// Unclear: a status we do not recognise. The order is then neither matched nor passed over:
	// the provider is asked about it, and nothing is ever credited from the report.
	Unclear bool
	Amount  money.Money // set when Completed and readable
}

// PayinOutcomes folds the report's rows into one outcome per pay-in order, in the order first
// seen. Row order within an order does not matter: any refusal wins over any completion.
func PayinOutcomes(entries []ReportEntry) []Outcome {
	var out []Outcome
	at := map[string]int{}
	unreadable := map[string]bool{}
	for _, e := range entries {
		if e.Type != "Payin" {
			continue
		}
		ref := strings.ToLower(e.OrderReference)
		i, ok := at[ref]
		if !ok {
			i, at[ref] = len(out), len(out)
			out = append(out, Outcome{OrderReference: ref})
		}
		switch status := strings.ToLower(e.Status); {
		case slices.Contains(refused, status):
			out[i].Reversed = true
		case status == "created" || status == "pending" || status == "authorized":
		case status == "captured" || status == "settled":
			amount := ReportAmount(e)
			// Rows that disagree with each other are not an amount to compare with.
			if amount.Minor() == 0 || (out[i].Completed && out[i].Amount != amount) {
				unreadable[ref] = true
			}
			out[i].Completed, out[i].Amount = true, amount
		default:
			out[i].Unclear = true
		}
	}
	for i := range out {
		if unreadable[out[i].OrderReference] {
			out[i].Amount = money.Money{}
		}
	}
	return out
}

// ReportAmount is the row's amount, or zero when it is not an exact amount of a funding currency.
func ReportAmount(e ReportEntry) money.Money {
	cur, ok := Currency(e.Currency)
	if !ok {
		return money.Money{}
	}
	m, err := parse(e.Amount, cur)
	if err != nil || m.Minor() <= 0 {
		return money.Money{}
	}
	return m
}

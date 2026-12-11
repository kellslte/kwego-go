package domain_test

import (
	"testing"

	"github.com/kwegofx/kwegofx/internal/funding/domain"
)

func TestOutcomesUseTheRefusalListAndMarkTheUnknown(t *testing.T) {
	e := func(status string) domain.ReportEntry {
		return domain.ReportEntry{OrderReference: "o", Type: "Payin", Status: status, Amount: "1.00", Currency: "GBP"}
	}
	for status, want := range map[string]domain.Outcome{
		"blocked": {OrderReference: "o", Reversed: true}, "failed": {OrderReference: "o", Reversed: true},
		"pending": {OrderReference: "o"}, "on_hold": {OrderReference: "o", Unclear: true},
	} {
		if got := domain.PayinOutcomes([]domain.ReportEntry{e(status)}); len(got) != 1 || got[0] != want {
			t.Errorf("%s: %+v", status, got)
		}
	}
}

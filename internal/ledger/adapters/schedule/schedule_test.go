package schedule

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/kwegofx/kwegofx/internal/platform/id"
	"github.com/kwegofx/kwegofx/internal/platform/metrics"
)

type verifier struct {
	bad []id.ID
	err error
}

func (v *verifier) VerifyBalances(context.Context) ([]id.ID, error) { return v.bad, v.err }

func TestVerifyRaisesTheAlertAndOnlyACleanPassClearsIt(t *testing.T) {
	v := &verifier{bad: []id.ID{id.V7{}.New()}}
	m := metrics.New()
	job := Verify(v, m, slog.New(slog.NewTextHandler(io.Discard, nil)), time.Hour)
	gauge := func() string {
		for _, l := range strings.Split(m.Text(), "\n") {
			if strings.HasPrefix(l, "ledger_balance_discrepancies ") {
				return strings.TrimPrefix(l, "ledger_balance_discrepancies ")
			}
		}
		return ""
	}

	if err := job.Run(t.Context()); err == nil || gauge() != "1" {
		t.Fatalf("discrepancy: err=%v gauge=%q", err, gauge())
	}
	v.bad, v.err = nil, errors.New("db down")
	if err := job.Run(t.Context()); err == nil || gauge() != "1" {
		t.Fatalf("a failed pass must not clear the alert: err=%v gauge=%q", err, gauge())
	}
	v.err = nil
	if err := job.Run(t.Context()); err != nil || gauge() != "0" {
		t.Fatalf("clean pass: err=%v gauge=%q", err, gauge())
	}
}

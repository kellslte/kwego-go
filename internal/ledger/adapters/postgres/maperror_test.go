package postgres

import (
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/kwegofx/kwegogo/internal/ledger/app"
	"github.com/kwegofx/kwegogo/internal/platform/money"
)

func TestOnlyTheBalanceFloorMeansInsufficientFunds(t *testing.T) {
	floor := &pgconn.PgError{Code: "23514", ConstraintName: "balance_above_minimum"}
	if err := mapPostError(floor); !errors.Is(err, app.ErrInsufficientFunds) {
		t.Errorf("balance floor: %v", err)
	}
	other := &pgconn.PgError{Code: "23514", ConstraintName: "entries_amount_check"}
	if err := mapPostError(other); errors.Is(err, app.ErrInsufficientFunds) {
		t.Error("an unrelated CHECK must not be reported as insufficient funds")
	}
	if err := mapPostError(&pgconn.PgError{Code: "22003"}); !errors.Is(err, money.ErrOverflow) {
		t.Errorf("overflow: %v", err)
	}
	boom := errors.New("boom")
	if err := mapPostError(boom); !errors.Is(err, boom) {
		t.Errorf("passthrough: %v", err)
	}
}

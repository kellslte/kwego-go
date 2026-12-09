package postgres_test

import (
	"context"
	"testing"
	"time"

	"github.com/kwegofx/kwegofx/internal/controls/adapters/postgres"
	"github.com/kwegofx/kwegofx/internal/controls/app"
	"github.com/kwegofx/kwegofx/internal/platform/id"
	"github.com/kwegofx/kwegofx/internal/platform/pgtest"
)

func TestDatabaseKeepsHistoryAppendOnlyAndSecondPersonDistinct(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.New(t)
	st := postgres.NewStore(pool)
	a := id.V7{}.New()
	if _, err := st.Apply(ctx, app.Change{Key: "k.one", New: "true", Reason: "r", Actor: a, At: time.Now()}, "false"); err != nil {
		t.Fatal(err)
	}
	for name, sql := range map[string]string{
		"edit history":     `UPDATE controls.history SET new_value='false'`,
		"delete history":   `DELETE FROM controls.history`,
		"truncate history": `TRUNCATE controls.history`,
		"delete value":     `DELETE FROM controls.values`,
		"bad key":          `INSERT INTO controls.values (key,value,updated_at) VALUES ('Bad Key','x',now())`,
	} {
		if _, err := pool.Exec(ctx, sql); err == nil {
			t.Errorf("%s: database allowed it", name)
		}
	}
	if _, err := st.Apply(ctx, app.Change{Key: "k.two", New: "true", Reason: "r", Actor: a, ApprovedBy: &a, At: time.Now()}, "false"); err == nil {
		t.Error("a change approved by the person who asked for it was stored")
	}
	// A failed history insert must not leave the value changed.
	if v, _, _ := st.Value(ctx, "k.two"); v == "true" {
		t.Error("value changed although the audit row was refused")
	}
}

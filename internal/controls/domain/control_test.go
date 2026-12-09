package domain_test

import (
	"testing"

	"github.com/kwegofx/kwegofx/internal/controls/domain"
)

func TestRestrictiveDirections(t *testing.T) {
	open := domain.Definition{Key: "a", Type: domain.Bool, ClosedBool: false}
	must := domain.Definition{Key: "b", Type: domain.Bool, ClosedBool: true}
	lim := domain.Definition{Key: "c", Type: domain.Int}
	for _, c := range []struct {
		d         domain.Definition
		cur, next string
		want      bool
	}{
		{open, "true", "false", true}, {open, "false", "true", false}, {open, "false", "false", false},
		{must, "false", "true", true}, {must, "true", "false", false},
		{lim, "100", "50", true}, {lim, "50", "100", false}, {lim, "5", "5", false},
	} {
		if got := c.d.Restrictive(c.cur, c.next); got != c.want {
			t.Errorf("%s %s->%s: %v", c.d.Key, c.cur, c.next, got)
		}
	}
}

func TestRegistryRefusesBadDefinitions(t *testing.T) {
	good := domain.Definition{Key: "k", Type: domain.Bool, Default: "false", Description: "d"}
	if _, err := domain.NewRegistry(good, good); err == nil {
		t.Error("duplicate key")
	}
	if _, err := domain.NewRegistry(domain.Definition{Key: "k", Type: domain.Bool, Default: "yes", Description: "d"}); err == nil {
		t.Error("bad default")
	}
	if _, err := domain.NewRegistry(domain.Definition{Key: "k", Type: domain.Bool, Default: "true"}); err == nil {
		t.Error("missing description")
	}
	if _, err := domain.Platform().Get("nope"); err == nil {
		t.Error("unknown control")
	}
}

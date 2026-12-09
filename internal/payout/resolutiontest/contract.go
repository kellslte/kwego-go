// Package resolutiontest is the shared contract for app.ResolutionRepository. The
// in-memory fake and the PostgreSQL implementation must both pass it.
package resolutiontest

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/kwegofx/kwegofx/internal/payout/app"
	"github.com/kwegofx/kwegofx/internal/payout/domain"
	"github.com/kwegofx/kwegofx/internal/platform/id"
)

var (
	ids  = id.V7{}
	base = time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
)

// Harness gives the suite a repository and a way to make a payout id that exists.
type Harness struct {
	Repo   app.ResolutionRepository
	Payout func() id.ID
}

func Run(t *testing.T, newHarness func(t *testing.T) Harness) {
	ctx := context.Background()
	mk := func(t *testing.T, h Harness, payout id.ID, at time.Duration) domain.Resolution {
		t.Helper()
		r, err := domain.NewResolution(ids.New(), payout, domain.ResolveSettled, "provider confirmed", "dashboard ref 1", ids.New(), base.Add(at))
		if err != nil {
			t.Fatal(err)
		}
		return r
	}

	t.Run("insert and get round trip; a miss is ErrResolutionNotFound", func(t *testing.T) {
		h := newHarness(t)
		r := mk(t, h, h.Payout(), 0)
		if err := h.Repo.Insert(ctx, r); err != nil {
			t.Fatal(err)
		}
		got, err := h.Repo.Get(ctx, r.ID)
		if err != nil || got.ID != r.ID || got.Action != r.Action || got.Reason != r.Reason ||
			got.Evidence != r.Evidence || got.RequestedBy != r.RequestedBy || got.Status != domain.ResolutionOpen {
			t.Fatalf("%+v %v", got, err)
		}
		if _, err := h.Repo.Get(ctx, ids.New()); !errors.Is(err, app.ErrResolutionNotFound) {
			t.Fatalf("got %v", err)
		}
	})

	t.Run("one live resolution per payout, until it is rejected", func(t *testing.T) {
		h := newHarness(t)
		p := h.Payout()
		first := mk(t, h, p, 0)
		if err := h.Repo.Insert(ctx, first); err != nil {
			t.Fatal(err)
		}
		if err := h.Repo.Insert(ctx, mk(t, h, p, time.Second)); !errors.Is(err, app.ErrResolutionOpen) {
			t.Fatalf("a second live resolution: %v", err)
		}
		// Approved but not applied is still live.
		approved, _ := first.Decide(ids.New(), true, base.Add(time.Minute))
		if err := h.Repo.Save(ctx, first, approved); err != nil {
			t.Fatal(err)
		}
		if err := h.Repo.Insert(ctx, mk(t, h, p, 2*time.Second)); !errors.Is(err, app.ErrResolutionOpen) {
			t.Fatalf("approved and not yet applied is still live: %v", err)
		}
		// Another payout is unaffected.
		if err := h.Repo.Insert(ctx, mk(t, h, h.Payout(), 0)); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("a rejected resolution frees the payout for a new request", func(t *testing.T) {
		h := newHarness(t)
		p := h.Payout()
		first := mk(t, h, p, 0)
		_ = h.Repo.Insert(ctx, first)
		rejected, _ := first.Decide(ids.New(), false, base.Add(time.Minute))
		if err := h.Repo.Save(ctx, first, rejected); err != nil {
			t.Fatal(err)
		}
		if err := h.Repo.Insert(ctx, mk(t, h, p, time.Hour)); err != nil {
			t.Fatalf("after a rejection: %v", err)
		}
	})

	t.Run("save is optimistic and stores the decision", func(t *testing.T) {
		h := newHarness(t)
		r := mk(t, h, h.Payout(), 0)
		_ = h.Repo.Insert(ctx, r)
		approver := ids.New()
		decided, _ := r.Decide(approver, true, base.Add(time.Minute))
		if err := h.Repo.Save(ctx, r, decided); err != nil {
			t.Fatal(err)
		}
		if err := h.Repo.Save(ctx, r, decided); !errors.Is(err, app.ErrConcurrentUpdate) {
			t.Fatalf("a stale save must lose: %v", err)
		}
		got, _ := h.Repo.Get(ctx, r.ID)
		if got.Status != domain.ResolutionApproved || got.DecidedBy == nil || *got.DecidedBy != approver || got.DecidedAt == nil {
			t.Fatalf("%+v", got)
		}
		applied, _ := got.MarkApplied(base.Add(2 * time.Minute))
		if err := h.Repo.Save(ctx, got, applied); err != nil {
			t.Fatal(err)
		}
		got, _ = h.Repo.Get(ctx, r.ID)
		if got.Status != domain.ResolutionApplied || got.AppliedAt == nil {
			t.Fatalf("%+v", got)
		}
	})

	t.Run("by status lists oldest first and respects the limit", func(t *testing.T) {
		h := newHarness(t)
		var want []id.ID
		for i := 0; i < 3; i++ {
			r := mk(t, h, h.Payout(), time.Duration(i)*time.Second)
			_ = h.Repo.Insert(ctx, r)
			want = append(want, r.ID)
		}
		got, err := h.Repo.ByStatus(ctx, domain.ResolutionOpen, id.ID{}, 10)
		if err != nil || len(got) != 3 {
			t.Fatalf("%d %v", len(got), err)
		}
		for i := range want {
			if got[i].ID != want[i] {
				t.Fatal("not oldest first")
			}
		}
		if got, _ := h.Repo.ByStatus(ctx, domain.ResolutionOpen, id.ID{}, 2); len(got) != 2 {
			t.Fatalf("limit ignored: %d", len(got))
		}
		if got, _ := h.Repo.ByStatus(ctx, domain.ResolutionOpen, want[0], 10); len(got) != 2 || got[0].ID != want[1] || got[1].ID != want[2] {
			t.Fatalf("cursor must continue after the given resolution: %d", len(got))
		}
		if got, _ := h.Repo.ByStatus(ctx, domain.ResolutionApplied, id.ID{}, 10); len(got) != 0 {
			t.Fatal("wrong status returned")
		}
	})
}

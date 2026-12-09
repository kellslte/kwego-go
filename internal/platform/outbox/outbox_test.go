package outbox_test

import (
	"context"
	"testing"
	"time"

	"github.com/kwegofx/kwegofx/internal/platform/outbox"
	"github.com/kwegofx/kwegofx/internal/platform/pgtest"
)

func TestEnqueueClaimDoneRetryAndLeases(t *testing.T) {
	ctx := context.Background()
	s := outbox.New(pgtest.New(t))
	now := time.Now().UTC().Add(time.Minute) // rows are stamped by the database clock
	for _, p := range []string{`{"n":1}`, `{"n":2}`} {
		if err := s.Enqueue(ctx, "mail", []byte(p)); err != nil {
			t.Fatal(err)
		}
	}
	_ = s.Enqueue(ctx, "other", []byte(`{}`))
	got, err := s.Claim(ctx, "mail", 10, now, time.Minute)
	if err != nil || len(got) != 2 || got[0].Attempts != 0 {
		t.Fatalf("%v %+v", err, got)
	}
	if again, _ := s.Claim(ctx, "mail", 10, now, time.Minute); len(again) != 0 {
		t.Fatal("a leased message must not be handed to a second worker")
	}
	if err := s.Done(ctx, got[0].ID, now); err != nil {
		t.Fatal(err)
	}
	if err := s.Retry(ctx, got[1].ID, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if due, _ := s.Claim(ctx, "mail", 10, now, time.Minute); len(due) != 0 {
		t.Fatal("not yet due")
	}
	due, _ := s.Claim(ctx, "mail", 10, now.Add(2*time.Second), time.Minute)
	if len(due) != 1 || due[0].ID != got[1].ID || due[0].Attempts != 1 {
		t.Fatalf("%+v", due)
	}
	// A crashed worker never finishes: after the lease the message is due again.
	if back, _ := s.Claim(ctx, "mail", 10, now.Add(5*time.Minute), time.Minute); len(back) != 1 {
		t.Fatalf("%d", len(back))
	}
}

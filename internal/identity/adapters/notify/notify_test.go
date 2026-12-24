package notify_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/kwegofx/kwegofx/internal/identity/adapters/notify"
	"github.com/kwegofx/kwegofx/internal/identity/domain"
	"github.com/kwegofx/kwegofx/internal/platform/clock"
	"github.com/kwegofx/kwegofx/internal/platform/crypto"
	"github.com/kwegofx/kwegofx/internal/platform/outbox"
	"github.com/kwegofx/kwegofx/internal/platform/pgtest"
)

type sender struct {
	got []notify.Message
	err error
}

func (s *sender) Send(_ context.Context, m notify.Message) error {
	if s.err != nil {
		return s.err
	}
	s.got = append(s.got, m)
	return nil
}

func TestMessagesAreSealedInTheOutboxAndDeliveredLater(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.New(t)
	keys, _ := crypto.NewKeyring(map[string][]byte{"k1": []byte(strings.Repeat("k", 32))}, "k1")
	store := outbox.New(pool)
	n := notify.Outbox{Store: store, Keys: keys}
	if err := n.SendCode(ctx, "ada@example.com", domain.PurposeEmail, "424242"); err != nil {
		t.Fatal(err)
	}
	if err := n.SendAccountExists(ctx, "bob@example.com"); err != nil {
		t.Fatal(err)
	}
	var raw string
	if err := pool.QueryRow(ctx, `SELECT string_agg(payload::text, ' ') FROM platform.outbox`).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"424242", "ada@example.com", "bob@example.com"} {
		if strings.Contains(raw, secret) {
			t.Fatalf("%q is stored in clear in the outbox", secret)
		}
	}

	clk := clock.NewFixed(time.Now().UTC().Add(time.Minute)) // outbox rows are stamped by the database clock
	snd := &sender{err: errors.New("provider down")}
	relay := notify.Relay{Store: store, Keys: keys, Sender: snd, Clock: clk}
	if sent, failed, err := relay.Pass(ctx); err != nil || sent != 0 || failed != 2 {
		t.Fatalf("%d %d %v", sent, failed, err)
	}
	if sent, failed, _ := relay.Pass(ctx); sent+failed != 0 {
		t.Fatal("failed messages back off, they are not retried in a tight loop")
	}
	snd.err = nil
	clk.Advance(time.Minute + time.Second)
	if sent, failed, err := relay.Pass(ctx); err != nil || sent != 2 || failed != 0 {
		t.Fatalf("%d %d %v", sent, failed, err)
	}
	if len(snd.got) != 2 || snd.got[0].Code != "424242" || snd.got[0].To != "ada@example.com" || snd.got[1].Kind != "account_exists" {
		t.Fatalf("%+v", snd.got)
	}
	if err := pool.QueryRow(ctx, `SELECT string_agg(payload::text, ' ') FROM platform.outbox`).Scan(&raw); err != nil || raw != "{} {}" {
		t.Fatalf("a delivered message must leave nothing behind: %q %v", raw, err)
	}
	if err := (notify.Unwired{}).Send(ctx, notify.Message{}); !errors.Is(err, notify.ErrNotWired) {
		t.Fatal(err)
	}
}

type stoppingSender struct {
	stop    context.CancelFunc
	sends   int
	sendErr error // the send's own context error, read after the shutdown
}

func (s *stoppingSender) Send(ctx context.Context, _ notify.Message) error {
	s.sends++
	s.stop()
	s.sendErr = ctx.Err()
	return s.sendErr
}

func TestShutdownFinishesTheSendInProgressAndLeavesTheRestUntried(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.New(t)
	keys, _ := crypto.NewKeyring(map[string][]byte{"k1": []byte(strings.Repeat("k", 32))}, "k1")
	store := outbox.New(pool)
	n := notify.Outbox{Store: store, Keys: keys}
	for _, to := range []string{"ada@example.com", "bob@example.com"} {
		if err := n.SendAccountExists(ctx, to); err != nil {
			t.Fatal(err)
		}
	}
	cctx, cancel := context.WithCancel(ctx)
	snd := &stoppingSender{stop: cancel}
	relay := notify.Relay{Store: store, Keys: keys, Sender: snd, Clock: clock.NewFixed(time.Now().UTC().Add(time.Minute))}
	sent, failed, err := relay.Pass(cctx)
	if !errors.Is(err, context.Canceled) || sent != 1 || failed != 0 || snd.sends != 1 || snd.sendErr != nil {
		t.Fatalf("sent=%d failed=%d err=%v sends=%d sendErr=%v", sent, failed, err, snd.sends, snd.sendErr)
	}
	var done, untried int
	if err := pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE processed_at IS NOT NULL),
		count(*) FILTER (WHERE processed_at IS NULL AND attempts = 0) FROM platform.outbox`).Scan(&done, &untried); err != nil {
		t.Fatal(err)
	}
	if done != 1 || untried != 1 {
		t.Fatalf("done=%d untried=%d", done, untried)
	}
}

// A message that can never be delivered is dropped after MaxAttempts and its payload (address and
// code) is blanked, instead of sitting in the outbox and paging forever.
func TestUndeliverableMessagesAreDroppedAndBlanked(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.New(t)
	keys, _ := crypto.NewKeyring(map[string][]byte{"k1": []byte(strings.Repeat("k", 32))}, "k1")
	store := outbox.New(pool)
	if err := (notify.Outbox{Store: store, Keys: keys}).SendCode(ctx, "ada@example.com", domain.PurposeEmail, "424242"); err != nil {
		t.Fatal(err)
	}
	clk := clock.NewFixed(time.Now().UTC().Add(time.Minute)) // outbox rows are stamped by the database clock
	relay := notify.Relay{Store: store, Keys: keys, Sender: &sender{err: errors.New("down")}, Clock: clk}
	for i := 0; i < notify.MaxAttempts+3; i++ {
		_, _, _ = relay.Pass(ctx)
		clk.Advance(2 * time.Hour)
	}
	var raw string
	if err := pool.QueryRow(ctx, `SELECT payload::text FROM platform.outbox`).Scan(&raw); err != nil || raw != "{}" {
		t.Fatalf("payload still held after the retry cap: %q %v", raw, err)
	}
}

// flakyDone fails the first Done calls, as a database blip would.
type flakyDone struct {
	*outbox.Store
	fails int
}

func (f *flakyDone) Done(ctx context.Context, id int64, now time.Time) error {
	if f.fails > 0 {
		f.fails--
		return errors.New("connection reset")
	}
	return f.Store.Done(ctx, id, now)
}

func TestAnAcceptedMessageIsRecordedThroughABlipAndNotSentTwice(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.New(t)
	keys, _ := crypto.NewKeyring(map[string][]byte{"k1": []byte(strings.Repeat("k", 32))}, "k1")
	store := outbox.New(pool)
	if err := (notify.Outbox{Store: store, Keys: keys}).SendAccountExists(ctx, "ada@example.com"); err != nil {
		t.Fatal(err)
	}
	snd := &sender{}
	clk := clock.NewFixed(time.Now().UTC().Add(time.Minute))
	relay := notify.Relay{Store: &flakyDone{Store: store, fails: 2}, Keys: keys, Sender: snd, Clock: clk}
	if sent, failed, err := relay.Pass(ctx); err != nil || sent != 1 || failed != 0 {
		t.Fatalf("sent=%d failed=%d err=%v", sent, failed, err)
	}
	clk.Advance(time.Hour) // long past the lease: an unrecorded message would be due again
	if sent, failed, err := relay.Pass(ctx); err != nil || sent+failed != 0 || len(snd.got) != 1 {
		t.Fatalf("sent=%d failed=%d err=%v sends=%d", sent, failed, err, len(snd.got))
	}
}

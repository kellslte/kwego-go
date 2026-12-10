// Package notify delivers identity messages (verification and reset codes, account notices).
//
// Messages are not sent inside the request: Outbox seals them (the code and the address are
// personal data) and enqueues them, and Relay delivers them later through a Sender. A slow or
// failing mail provider therefore never slows a request or reveals, by timing or by error, whether
// an address has an account.
package notify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/kwegofx/kwegofx/internal/identity/app"
	"github.com/kwegofx/kwegofx/internal/identity/domain"
	"github.com/kwegofx/kwegofx/internal/platform/clock"
	"github.com/kwegofx/kwegofx/internal/platform/crypto"
	"github.com/kwegofx/kwegofx/internal/platform/jobs"
	"github.com/kwegofx/kwegofx/internal/platform/outbox"
)

const topic = "identity.message"

// Message is what a Sender delivers. Kind is "code" or "account_exists".
type Message struct {
	Kind    string         `json:"kind"`
	To      string         `json:"to"`
	Purpose domain.Purpose `json:"purpose,omitempty"`
	Code    string         `json:"code,omitempty"`
}

// Sender delivers one message by email or SMS. Implementations must not log the Code.
type Sender interface {
	Send(ctx context.Context, m Message) error
}

// ErrNotWired is what the placeholder Sender returns until a provider is chosen. Messages then
// retry with backoff and, after MaxAttempts, are dropped and blanked: wire a real Sender before launch.
var ErrNotWired = errors.New("identity: no email/SMS provider is wired in this build")

type Unwired struct{}

func (Unwired) Send(context.Context, Message) error { return ErrNotWired }

// Outbox is the app.Notifier: it enqueues sealed messages.
type Outbox struct {
	Store *outbox.Store
	Keys  *crypto.Keyring
}

var _ app.Notifier = Outbox{}

func (o Outbox) enqueue(ctx context.Context, m Message) error {
	plain, err := json.Marshal(m)
	if err != nil {
		return err
	}
	sealed, err := o.Keys.Seal(plain, topic)
	if err != nil {
		return err
	}
	payload, err := json.Marshal(map[string]string{"sealed": sealed})
	if err != nil {
		return err
	}
	return o.Store.Enqueue(ctx, topic, payload)
}

func (o Outbox) SendCode(ctx context.Context, to string, p domain.Purpose, code string) error {
	return o.enqueue(ctx, Message{Kind: "code", To: to, Purpose: p, Code: code})
}

func (o Outbox) SendAccountExists(ctx context.Context, to string) error {
	return o.enqueue(ctx, Message{Kind: "account_exists", To: to})
}

// MaxAttempts bounds retries (backoff 1m, 2m, 4m ... 1h reaches about two hours): verification
// codes live ten minutes, so a message that long undelivered is dead, not late.
const MaxAttempts = 8

// sendTimeout bounds one delivery. It stays under the worker's shutdown grace.
const sendTimeout = 30 * time.Second

// Relay delivers queued messages. A failed one is retried with exponential backoff (1m, 2m, 4m, ...
// capped at 1h) up to MaxAttempts, after which the message is dropped and its payload blanked.
type Relay struct {
	Store  *outbox.Store
	Keys   *crypto.Keyring
	Sender Sender
	Clock  clock.Clock
	Batch  int
	Log    *slog.Logger // optional
}

// Pass delivers one batch and returns how many were sent and how many failed.
func (r Relay) Pass(ctx context.Context) (sent, failed int, err error) {
	now := r.Clock.Now()
	batch := r.Batch
	if batch <= 0 {
		batch = 50
	}
	msgs, err := r.Store.Claim(ctx, topic, batch, now, 2*time.Minute)
	if err != nil {
		return 0, 0, err
	}
	for _, m := range msgs {
		// Shutdown or the job's deadline: start nothing more. Untried messages keep their
		// attempts and become due again when the claim's lease ends.
		if err := ctx.Err(); err != nil {
			return sent, failed, err
		}
		if m.Attempts >= MaxAttempts {
			// Undeliverable for hours (and any code it carries expired long ago): stop holding the
			// address, blank the payload and report it once.
			wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			derr := r.Store.Done(wctx, m.ID, r.Clock.Now())
			cancel()
			if derr != nil {
				return sent, failed, derr
			}
			if r.Log != nil {
				r.Log.Warn("message dropped after the retry cap", "message_id", m.ID, "attempts", m.Attempts)
			}
			failed++
			continue
		}
		// A send in progress is finished, not cut: cutting it after the vendor accepted it
		// would send the same SMS or email again.
		dctx, dcancel := context.WithTimeout(context.WithoutCancel(ctx), sendTimeout)
		derr := r.deliver(dctx, m)
		dcancel()
		if derr != nil {
			if errors.Is(derr, ErrUndeliverable) { // refused for good: drop it now, nothing to retry
				wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
				e := r.Store.Done(wctx, m.ID, r.Clock.Now())
				cancel()
				if e != nil {
					return sent, failed, e
				}
				if r.Log != nil { // no address, no code: a spike here means a misclassifying vendor adapter
					r.Log.Warn("message dropped as undeliverable", "message_id", m.ID)
				}
				continue // a bad address is the user's typo, not an outage: it must not page anyone
			}
			failed++
			if r.Log != nil { // adapter errors are fixed sentinels: no address, no code
				r.Log.Warn("message delivery failed, will retry", "message_id", m.ID, "attempts", m.Attempts+1, "error", derr.Error())
			}
			back := time.Minute << min(m.Attempts, 6)
			if back > time.Hour {
				back = time.Hour
			}
			// A fresh context: if the job's own deadline caused the failure, the bookkeeping must still land.
			wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			rerr := r.Store.Retry(wctx, m.ID, now.Add(back))
			cancel()
			if rerr != nil {
				return sent, failed, rerr
			}
			continue
		}
		wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		derr = r.Store.Done(wctx, m.ID, r.Clock.Now())
		cancel()
		if derr != nil {
			return sent, failed, derr
		}
		sent++
	}
	return sent, failed, nil
}

func (r Relay) deliver(ctx context.Context, m outbox.Message) error {
	var p struct {
		Sealed string `json:"sealed"`
	}
	if err := json.Unmarshal(m.Payload, &p); err != nil {
		return errors.New("malformed outbox payload")
	}
	plain, err := r.Keys.Open(p.Sealed, topic)
	if err != nil {
		return fmt.Errorf("cannot open outbox payload: %w", err)
	}
	var msg Message
	if err := json.Unmarshal(plain, &msg); err != nil {
		return errors.New("malformed message")
	}
	return r.Sender.Send(ctx, msg)
}

// Job runs the relay on a schedule for the worker. It fails (so job_failures_total counts it) when
// any message could not be delivered.
func (r Relay) Job(every time.Duration) jobs.Job {
	return jobs.Job{Name: "identity_message_relay", Every: every, Timeout: 5 * every, Run: func(ctx context.Context) error {
		_, failed, err := r.Pass(ctx)
		if err != nil {
			return err
		}
		if failed > 0 {
			return fmt.Errorf("relay: %d messages could not be delivered", failed)
		}
		return nil
	}}
}

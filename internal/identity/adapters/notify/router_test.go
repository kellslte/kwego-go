package notify_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/kwegofx/kwegofx/internal/identity/adapters/mail"
	"github.com/kwegofx/kwegofx/internal/identity/adapters/notify"
	"github.com/kwegofx/kwegofx/internal/identity/adapters/sms"
	"github.com/kwegofx/kwegofx/internal/identity/domain"
)

type mailbox struct {
	to, subject, body string
	err               error
}

func (m *mailbox) Send(_ context.Context, to, subject, body string) error {
	m.to, m.subject, m.body = to, subject, body
	return m.err
}

type phone struct {
	to, body string
	err      error
}

func (p *phone) Send(_ context.Context, to, body string) error { p.to, p.body = to, body; return p.err }

func TestRoutesByPurposeAndTheCodeAppearsOnlyInTheBody(t *testing.T) {
	m, p := &mailbox{}, &phone{}
	r := notify.Router{Email: m, SMS: p, Brand: "KwegoFx"}
	ctx := context.Background()
	if err := r.Send(ctx, notify.Message{Kind: "code", To: "ada@example.com", Purpose: domain.PurposeEmail, Code: "424242"}); err != nil {
		t.Fatal(err)
	}
	if m.to != "ada@example.com" || !strings.Contains(m.body, "424242") || strings.Contains(m.subject, "424242") || p.to != "" {
		t.Fatalf("%+v %+v", m, p)
	}
	if err := r.Send(ctx, notify.Message{Kind: "code", To: "+2348012345678", Purpose: domain.PurposePhone, Code: "111222"}); err != nil {
		t.Fatal(err)
	}
	if p.to != "+2348012345678" || !strings.Contains(p.body, "111222") || len(p.body) > 160 {
		t.Fatalf("%+v", p)
	}
	_ = r.Send(ctx, notify.Message{Kind: "code", To: "ada@example.com", Purpose: domain.PurposeReset, Code: "333444"})
	if !strings.Contains(m.subject, "Reset") {
		t.Fatal(m.subject)
	}
	_ = r.Send(ctx, notify.Message{Kind: "account_exists", To: "ada@example.com"})
	if !strings.Contains(m.body, "already exists") || strings.Contains(m.body, "444") {
		t.Fatal(m.body)
	}
	if !strings.Contains(p.body, "10 minutes") || domain.ChallengeTTL.Minutes() != 10 {
		t.Fatal("the message must state the real code lifetime")
	}
}

func TestMissingChannelWaitsAndRefusalsAreUndeliverable(t *testing.T) {
	r := notify.Router{Brand: "KwegoFx"}
	if err := r.Send(context.Background(), notify.Message{Kind: "code", To: "a@b.co", Purpose: domain.PurposeEmail, Code: "1"}); !errors.Is(err, notify.ErrNotWired) {
		t.Fatalf("%v", err)
	}
	r = notify.Router{Email: &mailbox{err: mail.ErrRejected}, SMS: &phone{err: sms.ErrRejected}, Brand: "KwegoFx"}
	for _, m := range []notify.Message{{Kind: "code", To: "a@b.co", Purpose: domain.PurposeEmail}, {Kind: "code", To: "+2348012345678", Purpose: domain.PurposePhone}, {Kind: "weird"}} {
		if err := r.Send(context.Background(), m); !errors.Is(err, notify.ErrUndeliverable) {
			t.Errorf("%+v: %v", m, err)
		}
	}
	r = notify.Router{Email: &mailbox{err: mail.ErrTemporary}, Brand: "KwegoFx"}
	if err := r.Send(context.Background(), notify.Message{Kind: "code", To: "a@b.co", Purpose: domain.PurposeEmail}); errors.Is(err, notify.ErrUndeliverable) {
		t.Fatal("a temporary failure must be retried, not dropped")
	}
}

package notify

import (
	"context"
	"errors"
	"fmt"

	"github.com/kwegofx/kwegofx/internal/identity/adapters/mail"
	"github.com/kwegofx/kwegofx/internal/identity/adapters/sms"
	"github.com/kwegofx/kwegofx/internal/identity/domain"
)

// ErrUndeliverable marks a message no retry can fix (a refused address or number). The relay
// drops it at once and blanks its payload instead of retrying for hours.
var ErrUndeliverable = errors.New("identity: message is undeliverable")

type EmailSender interface {
	Send(ctx context.Context, to, subject, body string) error
}

type SMSSender interface {
	Send(ctx context.Context, to, body string) error
}

// Router is the production Sender: codes for the phone purpose go by SMS, everything else by
// email. A channel that is not configured returns ErrNotWired (the message keeps retrying until
// the cap), never a silent drop.
type Router struct {
	Email EmailSender
	SMS   SMSSender
	Brand string // shown to the recipient, e.g. "KwegoFx"
}

var _ Sender = Router{}

var codeMinutes = int(domain.ChallengeTTL.Minutes())

func (r Router) Send(ctx context.Context, m Message) error {
	var err error
	switch {
	case m.Kind == "code" && m.Purpose == domain.PurposePhone:
		if r.SMS == nil {
			return ErrNotWired
		}
		err = r.SMS.Send(ctx, m.To, fmt.Sprintf("%s: your verification code is %s. It expires in %d minutes. Do not share it.", r.Brand, m.Code, codeMinutes))
	case m.Kind == "code":
		if r.Email == nil {
			return ErrNotWired
		}
		subject, lead := "Your "+r.Brand+" verification code", "verification code"
		if m.Purpose == domain.PurposeReset {
			subject, lead = "Reset your "+r.Brand+" password", "password reset code"
		}
		err = r.Email.Send(ctx, m.To, subject, fmt.Sprintf("Your %s %s is %s.\n\nIt expires in %d minutes and works once. If you did not ask for it, ignore this message; nobody can use it without access to this inbox.\n\n%s", r.Brand, lead, m.Code, codeMinutes, r.Brand))
	case m.Kind == "account_exists":
		if r.Email == nil {
			return ErrNotWired
		}
		err = r.Email.Send(ctx, m.To, "About your "+r.Brand+" account", fmt.Sprintf("Someone tried to create a %s account with this address, but one already exists.\n\nIf that was you, sign in or use \"forgot password\". If not, you can ignore this message.\n\n%s", r.Brand, r.Brand))
	default:
		return fmt.Errorf("%w: unknown message kind", ErrUndeliverable)
	}
	if errors.Is(err, mail.ErrRejected) || errors.Is(err, sms.ErrRejected) {
		return fmt.Errorf("%w: %v", ErrUndeliverable, err)
	}
	return err
}

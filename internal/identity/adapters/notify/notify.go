// Package notify holds Notifier implementations.
package notify

import (
	"context"
	"errors"

	"github.com/kwegofx/kwegofx/internal/identity/app"
	"github.com/kwegofx/kwegofx/internal/identity/domain"
)

// ErrNotWired is returned until a real email/SMS provider is chosen (a Notification
// context decision). Fails closed: registration reports an error rather than silently
// creating accounts nobody can verify.
var ErrNotWired = errors.New("identity: no notification provider is wired in this build")

type Unwired struct{}

var _ app.Notifier = Unwired{}

func (Unwired) SendCode(context.Context, string, domain.Purpose, string) error { return ErrNotWired }
func (Unwired) SendAccountExists(context.Context, string) error                { return ErrNotWired }

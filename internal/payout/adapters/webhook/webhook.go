// Package webhook is the driving adapter that receives provider outcome events.
//
// Order of operations is the security model:
//  1. the path names a configured provider, else 404
//  2. the body is size-capped, then its signature is verified with THAT provider's
//     secrets, else 401 with no detail
//  3. only then is the body parsed
//  4. the provider identity on the event comes from the endpoint that verified it,
//     never from the body, so one provider cannot move another's payouts
//
// Outcomes the sender cannot fix by retrying (unknown payout, contradicting
// outcome) are acknowledged with 202 and surfaced to operators in the log;
// failures that a retry could fix return 500 so the provider retries.
package webhook

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"

	"github.com/kwegofx/kwegofx/internal/payout/adapters/provider/httpprovider"
	"github.com/kwegofx/kwegofx/internal/payout/app"
	"github.com/kwegofx/kwegofx/internal/platform/problem"
)

// Applier is what the handler needs from the payout service.
type Applier interface {
	ApplyProviderEvent(ctx context.Context, ev app.ProviderEvent) error
}

// Verifier authenticates a request body for one provider.
type Verifier interface {
	Verify(h http.Header, body []byte) error
}

// Endpoint is one provider's webhook configuration.
type Endpoint struct {
	Verifier Verifier
	Dialect  httpprovider.EventDialect
}

// Handler serves POST /webhooks/payouts/{provider}.
type Handler struct {
	Endpoints map[string]Endpoint
	Svc       Applier
	Log       *slog.Logger
	MaxBody   int64 // bytes; default 64 KiB
}

// Register mounts the handler on mux.
func (h *Handler) Register(mux *http.ServeMux) { mux.Handle("POST /webhooks/payouts/{provider}", h) }

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("provider")
	ep, ok := h.Endpoints[name]
	if !ok || ep.Verifier == nil || ep.Dialect == nil {
		problem.Write(w, problem.NotFound)
		return
	}
	limit := h.MaxBody
	if limit <= 0 {
		limit = 64 << 10
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			problem.Write(w, problem.New("payload_too_large", http.StatusRequestEntityTooLarge, "The request body is too large"))
			return
		}
		problem.Write(w, problem.New("bad_request", http.StatusBadRequest, "The request could not be read"))
		return
	}
	if err := ep.Verifier.Verify(r.Header, body); err != nil {
		h.Log.Warn("webhook rejected: bad signature", "provider", name)
		problem.Write(w, problem.Unauthenticated)
		return
	}
	ev, err := ep.Dialect.ParseEvent(body)
	switch {
	case errors.Is(err, httpprovider.ErrIgnoreEvent):
		w.WriteHeader(http.StatusNoContent) // nothing to apply yet
		return
	case err != nil:
		h.Log.Warn("webhook with an unusable body", "provider", name)
		problem.Write(w, problem.New("bad_request", http.StatusBadRequest, "The event could not be understood"))
		return
	}
	ev.Provider = name // from the endpoint that verified the signature, never from the body

	switch err := h.Svc.ApplyProviderEvent(r.Context(), ev); {
	case err == nil:
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, app.ErrNotFound):
		h.Log.Warn("webhook for an unknown payout", "provider", name) // never reveal which claims exist
		w.WriteHeader(http.StatusAccepted)
	case errors.Is(err, app.ErrProviderMismatch), errors.Is(err, app.ErrConflictingOutcome):
		h.Log.Error("webhook contradicts the recorded payout: needs a human", "provider", name, "err", err)
		w.WriteHeader(http.StatusAccepted) // a retry cannot fix it
	default:
		h.Log.Error("webhook could not be applied", "provider", name, "err", err)
		problem.Write(w, problem.Internal) // the provider should retry
	}
}

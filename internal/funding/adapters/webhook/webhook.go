// Package webhook receives Clear Junction notifications. A notification is only a hint to go
// and ask: after the signature check, the order reference is stored and nothing else in the body
// is believed.
package webhook

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"

	"github.com/kwegofx/kwegofx/internal/platform/problem"
)

type Notes interface {
	NotePayin(ctx context.Context, orderReference string) error
	NoteAccount(ctx context.Context, clientOrder string) error
	NoteOther(ctx context.Context, orderReferences ...string) error
	NoteRefund(ctx context.Context, orderReference, refundReference string) error
}

type Verifier interface {
	Verify(h http.Header, body []byte) error
}

// Path is where the provider posts both payin and allocation notifications.
const Path = "/webhooks/funding/clearjunction"

const maxBody = 64 << 10

type Handler struct {
	Verifier Verifier
	Notes    Notes
	Log      *slog.Logger
}

func (h *Handler) Register(mux *http.ServeMux) { mux.Handle("POST "+Path, h) }

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		problem.Write(w, problem.New("payload_too_large", http.StatusRequestEntityTooLarge, "The request body is too large"))
		return
	}
	if err := h.Verifier.Verify(r.Header, body); err != nil {
		h.Log.Warn("funding webhook rejected: bad signature")
		problem.Write(w, problem.Unauthenticated)
		return
	}
	var ev struct {
		OrderReference  string `json:"orderReference"`
		ClientOrder     string `json:"clientOrder"`
		Type            string `json:"type"`
		TransactionType string `json:"transactionType"`
		Related         string `json:"relatedOrderReference"`
	}
	if err := json.Unmarshal(body, &ev); err != nil || ev.OrderReference == "" || len(ev.OrderReference) > 100 {
		problem.Write(w, problem.New("bad_request", http.StatusBadRequest, "The event could not be understood"))
		return
	}
	// type names the notification; transactionType is the fallback for one without it. A payin
	// missed here is acknowledged and never sent again, so the test is generous.
	switch {
	case ev.Type == "refundNotification" || ev.TransactionType == "Refund":
		if ev.Related == "" {
			h.Log.Error("funding: a refund notice names no original order: needs a human")
		} else {
			err = h.Notes.NoteRefund(r.Context(), ev.Related, ev.OrderReference)
		}
	case ev.Type == "payinNotification" || ev.Type == "transactionNotification" || ev.TransactionType == "Payin":
		err = h.Notes.NotePayin(r.Context(), ev.OrderReference)
	default:
		// Allocation notices and anything else.
		err = errors.Join(h.Notes.NoteAccount(r.Context(), ev.ClientOrder), h.Notes.NoteOther(r.Context(), ev.OrderReference, ev.Related))
	}
	if err != nil {
		h.Log.Error("funding webhook could not be stored", "err", err)
		problem.Write(w, problem.New("unavailable", http.StatusServiceUnavailable, "Try again later")) // the provider retries
		return
	}
	// The provider takes the order reference, as plain text, as the acknowledgement.
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write([]byte(ev.OrderReference)) //nolint:gosec // signed sender, plain text, nosniff
}

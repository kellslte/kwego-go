package webhook

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type signed struct{}

func (signed) Verify(http.Header, []byte) error { return nil }

type notes struct{ got string }

func (n *notes) NotePayin(_ context.Context, ref string) error { n.got = "payin " + ref; return nil }
func (n *notes) NoteAccount(context.Context, string) error     { return nil }
func (n *notes) NoteOther(context.Context, ...string) error    { return nil }
func (n *notes) NoteRefund(_ context.Context, order, refund string) error {
	n.got = "refund " + order + " " + refund
	return nil
}

// A refund must never be taken for a deposit, however the notice names itself.
func TestRefundNoticesAreNeverPayins(t *testing.T) {
	for body, want := range map[string]string{
		`{"orderReference":"r","type":"refundNotification","relatedOrderReference":"p"}`:                                 "refund p r",
		`{"orderReference":"r","type":"transactionNotification","transactionType":"Refund","relatedOrderReference":"p"}`: "refund p r",
		`{"orderReference":"p","type":"transactionNotification","transactionType":"Payin"}`:                              "payin p",
	} {
		n := &notes{}
		h := &Handler{Verifier: signed{}, Notes: n, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodPost, Path, strings.NewReader(body)))
		if w.Code != http.StatusOK || n.got != want {
			t.Errorf("%s: %d %q, want %q", body, w.Code, n.got, want)
		}
	}
}

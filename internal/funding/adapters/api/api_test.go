package api

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/kwegofx/kwegofx/internal/platform/id"
)

// An outage must not tell a signed-in customer their session is bad.
func TestOnlyABadSessionIsUnauthenticated(t *testing.T) {
	for err, want := range map[error]int{ErrUnauthenticated: http.StatusUnauthorized, errors.New("db down"): http.StatusInternalServerError} {
		h := &Handler{Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
			Authenticate: func(context.Context, string) (id.ID, error) { return id.ID{}, err }}
		mux := http.NewServeMux()
		h.Register(mux)
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/funding/accounts", nil)
		r.Header.Set("Authorization", "Bearer t")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != want {
			t.Errorf("%v: status %d, want %d", err, w.Code, want)
		}
	}
}

// Package api is the customer-facing HTTP adapter for receiving accounts.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/kwegofx/kwegofx/internal/funding/app"
	"github.com/kwegofx/kwegofx/internal/funding/domain"
	"github.com/kwegofx/kwegofx/internal/platform/id"
	"github.com/kwegofx/kwegofx/internal/platform/problem"
)

type Funding interface {
	RequestAccount(ctx context.Context, party id.ID, d domain.Details) (domain.Account, error)
	View(a domain.Account) (app.AccountView, error)
	Accounts(ctx context.Context, party id.ID) ([]app.AccountView, error)
}

// ErrUnauthenticated: the token does not entitle its holder.
var ErrUnauthenticated = errors.New("unauthenticated")

type Handler struct {
	Funding Funding
	// Authenticate turns a bearer token into the party it belongs to, or ErrUnauthenticated.
	Authenticate func(ctx context.Context, token string) (id.ID, error)
	Log          *slog.Logger
}

func (h *Handler) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /funding/accounts", h.authed(h.list))
	mux.HandleFunc("POST /funding/accounts", h.authed(h.create))
}

func (h *Handler) authed(next func(http.ResponseWriter, *http.Request, id.ID)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || token == "" {
			problem.Write(w, problem.Unauthenticated)
			return
		}
		party, err := h.Authenticate(r.Context(), token)
		if errors.Is(err, ErrUnauthenticated) {
			problem.Write(w, problem.Unauthenticated)
			return
		}
		if err != nil {
			h.Log.Error("funding api: authentication", "error", err.Error())
			problem.Write(w, problem.Internal)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		next(w, r, party)
	}
}

type account struct {
	ID     string `json:"id"`
	Status string `json:"status"`
	IBAN   string `json:"iban,omitempty"`
}

func wire(v app.AccountView) account {
	return account{ID: v.ID.String(), Status: string(v.Status), IBAN: v.IBAN}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (h *Handler) list(w http.ResponseWriter, r *http.Request, party id.ID) {
	views, err := h.Funding.Accounts(r.Context(), party)
	if err != nil {
		h.fail(w, err)
		return
	}
	data := make([]account, len(views))
	for i, v := range views {
		data[i] = wire(v)
	}
	// Bounded: one live account per party, plus failed attempts.
	writeJSON(w, http.StatusOK, map[string]any{"data": data, "page": map[string]any{"next_cursor": nil}})
}

func (h *Handler) create(w http.ResponseWriter, r *http.Request, party id.ID) {
	// Required by convention but not stored: this operation is idempotent per party (ADR 0009).
	if r.Header.Get("Idempotency-Key") == "" {
		problem.Write(w, problem.IdempotencyNeeded)
		return
	}
	var in struct {
		BirthPlace      string `json:"birth_place"`
		Street          string `json:"street"`
		City            string `json:"city"`
		PostCode        string `json:"post_code"`
		State           string `json:"state"`
		Country         string `json:"country"`
		DocumentCountry string `json:"document_country"`
		DocumentExpiry  string `json:"document_expiry"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		problem.Write(w, problem.New("bad_request", http.StatusBadRequest, "The request could not be read"))
		return
	}
	a, err := h.Funding.RequestAccount(r.Context(), party, domain.Details{
		BirthPlace: in.BirthPlace, Street: in.Street, City: in.City, PostCode: in.PostCode, State: in.State,
		Country: in.Country, DocumentCountry: in.DocumentCountry, DocumentExpiry: in.DocumentExpiry,
	})
	if err != nil {
		h.fail(w, err)
		return
	}
	v, err := h.Funding.View(a)
	if err != nil {
		h.fail(w, err)
		return
	}
	status := http.StatusOK
	switch a.Status {
	case domain.AccountPending:
		status = http.StatusAccepted
	case domain.AccountFailed:
		problem.Write(w, problem.AccountRefused)
		return
	}
	writeJSON(w, status, wire(v))
}

func (h *Handler) fail(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, domain.ErrNotEligible):
		// One answer for every refusal: the reason stays in the audit log (no tipping-off).
		problem.Write(w, problem.NotEligible)
	case errors.Is(err, domain.ErrInvalid):
		problem.Write(w, problem.Validation)
	case errors.Is(err, domain.ErrConcurrent):
		problem.Write(w, problem.Conflict)
	default:
		h.Log.Error("funding request failed", "err", err)
		problem.Write(w, problem.Internal)
	}
}

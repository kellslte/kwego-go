// Package api is the customer-facing HTTP adapter for identity verification (KYC): submit the
// details for the next tier, and read where verification stands.
package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/kwegofx/kwegofx/internal/compliance/app"
	"github.com/kwegofx/kwegofx/internal/compliance/domain"
	"github.com/kwegofx/kwegofx/internal/platform/httpx"
	"github.com/kwegofx/kwegofx/internal/platform/id"
	"github.com/kwegofx/kwegofx/internal/platform/problem"
)

type Compliance interface {
	SubmitOnce(ctx context.Context, party id.ID, key string, target domain.Tier, sub domain.Submission) (domain.Case, error)
	Standing(ctx context.Context, party id.ID) (app.Standing, error)
	LatestCase(ctx context.Context, party id.ID) (domain.Case, error)
}

// ErrUnauthenticated: the token does not entitle its holder.
var ErrUnauthenticated = errors.New("unauthenticated")

type Handler struct {
	Compliance Compliance
	// Authenticate turns a bearer token into the party it belongs to, or ErrUnauthenticated.
	Authenticate func(ctx context.Context, token string) (id.ID, error)
	Log          *slog.Logger
}

func (h *Handler) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /v1/kyc", h.authed(h.status))
	mux.HandleFunc("POST /v1/kyc", h.authed(h.submit))
}

func (h *Handler) authed(next func(http.ResponseWriter, *http.Request, id.ID)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token, ok := httpx.Bearer(r)
		if !ok {
			problem.Write(w, problem.Unauthenticated)
			return
		}
		party, err := h.Authenticate(r.Context(), token)
		if errors.Is(err, ErrUnauthenticated) {
			problem.Write(w, problem.Unauthenticated)
			return
		}
		if err != nil {
			h.Log.Error("kyc api: authentication", "error", err.Error())
			problem.Write(w, problem.Internal)
			return
		}
		next(w, r, party)
	}
}

type caseView struct {
	ID          string     `json:"id"`
	TargetTier  int        `json:"target_tier"`
	Status      string     `json:"status"`
	ActionURL   string     `json:"action_url,omitempty"` // where to finish verification with the provider
	SubmittedAt time.Time  `json:"submitted_at"`
	DecidedAt   *time.Time `json:"decided_at,omitempty"`
}

// view leaves the reason out: it can name a screening match. Times are cut to microseconds, the
// precision the store keeps, so the answer to a submission and its replay read the same.
func view(c domain.Case) caseView {
	v := caseView{ID: c.ID.String(), TargetTier: int(c.Target), Status: string(c.Status), SubmittedAt: c.SubmittedAt.UTC().Truncate(time.Microsecond)}
	if c.Status == domain.Submitted {
		v.ActionURL = c.ActionURL
	}
	if c.DecidedAt != nil {
		t := c.DecidedAt.UTC().Truncate(time.Microsecond)
		v.DecidedAt = &t
	}
	return v
}

func (h *Handler) status(w http.ResponseWriter, r *http.Request, party id.ID) {
	st, err := h.Compliance.Standing(r.Context(), party)
	if err != nil {
		h.Log.Error("kyc api: standing", "error", err.Error())
		problem.Write(w, problem.Internal)
		return
	}
	out := struct {
		Tier int       `json:"tier"`
		Case *caseView `json:"case,omitempty"`
	}{Tier: int(st.Tier)}
	c, err := h.Compliance.LatestCase(r.Context(), party)
	switch {
	case err == nil:
		v := view(c)
		out.Case = &v
	case !errors.Is(err, domain.ErrNotFound):
		h.Log.Error("kyc api: latest case", "error", err.Error())
		problem.Write(w, problem.Internal)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, out)
}

type submission struct {
	TargetTier     int            `json:"target_tier"`
	FullName       string         `json:"full_name"`
	DateOfBirth    string         `json:"date_of_birth"`
	Country        string         `json:"country"`
	DocumentType   string         `json:"document_type"`
	DocumentNumber string         `json:"document_number"`
	Address        domain.Address `json:"address"`
	NationalID     string         `json:"national_id"`
}

// submit opens a verification. A retry with the same Idempotency-Key answers with the case the
// first opened. Each new submission may call a paid provider, so a party gets five a day.
func (h *Handler) submit(w http.ResponseWriter, r *http.Request, party id.ID) {
	if !httpx.RequireIdempotencyKey(w, r) {
		return
	}
	var in submission
	if !httpx.ReadJSON(w, r, &in) {
		return
	}
	c, err := h.Compliance.SubmitOnce(r.Context(), party, r.Header.Get("Idempotency-Key"), domain.Tier(in.TargetTier), domain.Submission{
		FullName: in.FullName, DateOfBirth: in.DateOfBirth, Country: in.Country, DocumentType: in.DocumentType,
		DocumentNumber: in.DocumentNumber, Address: in.Address, NationalID: in.NationalID})
	switch {
	case err == nil:
		w.Header().Set("Location", "/v1/kyc")
		httpx.WriteJSON(w, http.StatusAccepted, view(c))
	case errors.As(err, new(app.RateLimit)):
		var limited app.RateLimit
		errors.As(err, &limited)
		httpx.RateLimited(w, limited.Period)
	case errors.Is(err, app.ErrKeyReused):
		problem.Write(w, problem.IdempotencyReused)
	case errors.Is(err, domain.ErrInvalid):
		// Which field is not said: the rules differ by country and tier, and are in the API docs.
		problem.Write(w, problem.Validation)
	case errors.Is(err, domain.ErrCaseOpen):
		problem.Write(w, problem.CaseOpen)
	case errors.Is(err, domain.ErrNotUpgrade):
		problem.Write(w, problem.NotUpgrade)
	case errors.Is(err, app.ErrNotActive):
		problem.Write(w, problem.AccountNotActive)
	default:
		h.Log.Error("kyc api: submit", "error", err.Error())
		problem.Write(w, problem.Internal)
	}
}

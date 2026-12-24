// Package api is the customer-facing HTTP adapter for accounts: sign-up, email verification,
// sign-in, sessions, password reset and the phone number.
//
// Answers never say whether an address is registered: sign-up, resends and reset requests answer
// 202 whatever the address, and every unproved code is the same 422.
package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/kwegofx/kwegofx/internal/identity/app"
	"github.com/kwegofx/kwegofx/internal/identity/domain"
	"github.com/kwegofx/kwegofx/internal/platform/httpx"
	"github.com/kwegofx/kwegofx/internal/platform/id"
	"github.com/kwegofx/kwegofx/internal/platform/problem"
)

type Accounts interface {
	Register(ctx context.Context, email string) error
	ResendEmailCode(ctx context.Context, email string) error
	VerifyEmail(ctx context.Context, email, code, password string) error
	Login(ctx context.Context, email, password, device string) (app.Tokens, error)
	Refresh(ctx context.Context, refresh string) (app.Tokens, error)
	Logout(ctx context.Context, access string) error
	RequestPasswordReset(ctx context.Context, email string) error
	ResetPassword(ctx context.Context, email, code, password string) error
	Authenticate(ctx context.Context, access string) (app.Principal, error)
	StartPhoneVerification(ctx context.Context, party id.ID, phone string) error
	VerifyPhone(ctx context.Context, party id.ID, code string) error
	Contact(ctx context.Context, party id.ID) (email, phone string, err error)
}

type Handler struct {
	Accounts Accounts
	Log      *slog.Logger
}

func (h *Handler) Register(mux *http.ServeMux) {
	mux.HandleFunc("POST /v1/auth/register", h.post(h.register))
	mux.HandleFunc("POST /v1/auth/register/resend", h.post(h.resend))
	mux.HandleFunc("POST /v1/auth/verify-email", h.post(h.verifyEmail))
	mux.HandleFunc("POST /v1/auth/login", h.post(h.login))
	mux.HandleFunc("POST /v1/auth/refresh", h.post(h.refresh))
	mux.HandleFunc("POST /v1/auth/logout", h.post(h.logout))
	mux.HandleFunc("POST /v1/auth/password-reset", h.post(h.resetRequest))
	mux.HandleFunc("POST /v1/auth/password-reset/confirm", h.post(h.resetConfirm))
	mux.HandleFunc("GET /v1/me", h.authed(h.me))
	mux.HandleFunc("POST /v1/me/phone", h.post(h.authed(h.startPhone)))
	mux.HandleFunc("POST /v1/me/phone/verify", h.post(h.authed(h.verifyPhone)))
}

type partyKey struct{}

// post requires the Idempotency-Key of a state-changing request.
func (h *Handler) post(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if httpx.RequireIdempotencyKey(w, r) {
			next(w, r)
		}
	}
}

func (h *Handler) authed(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token, ok := httpx.Bearer(r)
		if !ok {
			problem.Write(w, problem.Unauthenticated)
			return
		}
		p, err := h.Accounts.Authenticate(r.Context(), token)
		if err != nil {
			h.fail(w, err)
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), partyKey{}, p.Party)))
	}
}

func party(r *http.Request) id.ID { return r.Context().Value(partyKey{}).(id.ID) }

// fail maps a use-case error to its problem. Anything unrecognised is logged and is a 500.
func (h *Handler) fail(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, app.ErrThrottled):
		httpx.RateLimited(w, domain.ResendEvery)
	case errors.Is(err, app.ErrRateLimited):
		wait := time.Hour // the longest window a limit here uses, but for the phone's day
		var limited app.RateLimit
		if errors.As(err, &limited) {
			wait = limited.Period
		}
		httpx.RateLimited(w, wait)
	case errors.Is(err, domain.ErrInvalidEmail):
		problem.Write(w, problem.Validation.WithErrors(problem.FieldError{Pointer: "/email", Code: "invalid_email"}))
	case errors.Is(err, domain.ErrInvalidPhone):
		problem.Write(w, problem.Validation.WithErrors(problem.FieldError{Pointer: "/phone", Code: "invalid_phone", Detail: "E.164, for example +447700900123"}))
	case errors.Is(err, domain.ErrWeakPassword):
		problem.Write(w, problem.Validation.WithErrors(problem.FieldError{Pointer: "/password", Code: "weak_password", Detail: "12 to 128 characters, not the email address"}))
	case errors.Is(err, app.ErrVerificationFailed):
		problem.Write(w, problem.VerificationFailed)
	case errors.Is(err, app.ErrInvalidCredentials):
		problem.Write(w, problem.InvalidCredentials)
	case errors.Is(err, app.ErrAccountNotActive):
		problem.Write(w, problem.AccountNotActive)
	case errors.Is(err, app.ErrSessionInvalid), errors.Is(err, domain.ErrSessionInvalid), errors.Is(err, domain.ErrRefreshReused):
		problem.Write(w, problem.Unauthenticated)
	case errors.Is(err, app.ErrPhoneNotSet):
		problem.Write(w, problem.Conflict.WithDetail("Add a phone number first"))
	case errors.Is(err, domain.ErrInvalidState), errors.Is(err, domain.ErrAlreadyVerified):
		problem.Write(w, problem.Conflict)
	case errors.Is(err, app.ErrConcurrentUpdate), errors.Is(err, app.ErrBusy):
		w.Header().Set("Retry-After", "1")
		problem.Write(w, problem.Unavailable)
	default:
		h.Log.Error("identity api", "error", err.Error())
		problem.Write(w, problem.Internal)
	}
}

type emailBody struct {
	Email string `json:"email"`
}

type codeBody struct {
	Email    string `json:"email"`
	Code     string `json:"code"`
	Password string `json:"password"`
}

func (h *Handler) accepted(w http.ResponseWriter, err error) {
	if err != nil {
		h.fail(w, err)
		return
	}
	w.WriteHeader(http.StatusAccepted)
}

func (h *Handler) done(w http.ResponseWriter, err error) {
	if err != nil {
		h.fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) register(w http.ResponseWriter, r *http.Request) {
	var in emailBody
	if httpx.ReadJSON(w, r, &in) {
		h.accepted(w, h.Accounts.Register(r.Context(), in.Email))
	}
}

func (h *Handler) resend(w http.ResponseWriter, r *http.Request) {
	var in emailBody
	if httpx.ReadJSON(w, r, &in) {
		h.accepted(w, h.Accounts.ResendEmailCode(r.Context(), in.Email))
	}
}

func (h *Handler) verifyEmail(w http.ResponseWriter, r *http.Request) {
	var in codeBody
	if httpx.ReadJSON(w, r, &in) {
		h.done(w, h.Accounts.VerifyEmail(r.Context(), in.Email, in.Code, in.Password))
	}
}

func (h *Handler) resetRequest(w http.ResponseWriter, r *http.Request) {
	var in emailBody
	if httpx.ReadJSON(w, r, &in) {
		h.accepted(w, h.Accounts.RequestPasswordReset(r.Context(), in.Email))
	}
}

func (h *Handler) resetConfirm(w http.ResponseWriter, r *http.Request) {
	var in codeBody
	if httpx.ReadJSON(w, r, &in) {
		h.done(w, h.Accounts.ResetPassword(r.Context(), in.Email, in.Code, in.Password))
	}
}

type tokens struct {
	TokenType        string    `json:"token_type"`
	AccessToken      string    `json:"access_token"`
	AccessExpiresAt  time.Time `json:"access_expires_at"`
	RefreshToken     string    `json:"refresh_token"`
	RefreshExpiresAt time.Time `json:"refresh_expires_at"`
}

func (h *Handler) session(w http.ResponseWriter, t app.Tokens, err error) {
	if err != nil {
		h.fail(w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, tokens{TokenType: "Bearer", AccessToken: t.Access, AccessExpiresAt: t.AccessExpires.UTC(),
		RefreshToken: t.Refresh, RefreshExpiresAt: t.RefreshExpires.UTC()})
}

func (h *Handler) login(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Email    string `json:"email"`
		Password string `json:"password"`
		Device   string `json:"device"`
	}
	if !httpx.ReadJSON(w, r, &in) {
		return
	}
	if len(in.Device) > 100 {
		problem.Write(w, problem.Validation.WithErrors(problem.FieldError{Pointer: "/device", Code: "too_long"}))
		return
	}
	t, err := h.Accounts.Login(r.Context(), in.Email, in.Password, in.Device)
	h.session(w, t, err)
}

// refresh rotates the session's tokens. It is the one call a client must not blindly retry: a
// refresh token presented twice ends the session (reuse means theft). After a lost response,
// sign in again.
func (h *Handler) refresh(w http.ResponseWriter, r *http.Request) {
	var in struct {
		RefreshToken string `json:"refresh_token"`
	}
	if !httpx.ReadJSON(w, r, &in) {
		return
	}
	t, err := h.Accounts.Refresh(r.Context(), in.RefreshToken)
	h.session(w, t, err)
}

// logout ends the session of the access token it carries. An unknown token is already logged out.
// Retrying is safe.
func (h *Handler) logout(w http.ResponseWriter, r *http.Request) {
	token, ok := httpx.Bearer(r)
	if !ok {
		problem.Write(w, problem.Unauthenticated)
		return
	}
	h.done(w, h.Accounts.Logout(r.Context(), token))
}

func (h *Handler) me(w http.ResponseWriter, r *http.Request) {
	email, phone, err := h.Accounts.Contact(r.Context(), party(r))
	if err != nil {
		h.fail(w, err)
		return
	}
	out := struct {
		PartyID string `json:"party_id"`
		Email   string `json:"email"`
		Phone   string `json:"phone,omitempty"` // only once verified
	}{party(r).String(), email, phone}
	httpx.WriteJSON(w, http.StatusOK, out)
}

func (h *Handler) startPhone(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Phone string `json:"phone"`
	}
	if httpx.ReadJSON(w, r, &in) {
		h.accepted(w, h.Accounts.StartPhoneVerification(r.Context(), party(r), in.Phone))
	}
}

func (h *Handler) verifyPhone(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Code string `json:"code"`
	}
	if httpx.ReadJSON(w, r, &in) {
		h.done(w, h.Accounts.VerifyPhone(r.Context(), party(r), in.Code))
	}
}

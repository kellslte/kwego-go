// Package problem is the one error shape every HTTP response uses: RFC 9457
// "Problem Details for HTTP APIs" (media type application/problem+json).
// Internal error text, SQL, stack traces and provider messages never go in it.
package problem

import (
	"encoding/json"
	"net/http"
)

const ContentType = "application/problem+json"

// FieldError locates one validation failure. Pointer is an RFC 6901 JSON Pointer.
type FieldError struct {
	Pointer string `json:"pointer"`
	Code    string `json:"code"`
	Detail  string `json:"detail,omitempty"`
}

// Problem members type/title/status/detail/instance are the RFC 9457 standard
// ones; code and errors are our registered extensions.
type Problem struct {
	Type     string       `json:"type"`
	Title    string       `json:"title"`
	Status   int          `json:"status"`
	Detail   string       `json:"detail,omitempty"`
	Instance string       `json:"instance,omitempty"`
	Code     string       `json:"code"`
	Errors   []FieldError `json:"errors,omitempty"`
}

// New builds a problem whose type is urn:kwego:problem:<code>. The code is the
// stable, machine-readable identity clients switch on; the title is for humans
// and may be reworded, so clients must not parse it.
func New(code string, status int, title string) Problem {
	return Problem{Type: "urn:kwego:problem:" + code, Title: title, Status: status, Code: code}
}

func (p Problem) WithDetail(d string) Problem        { p.Detail = d; return p }
func (p Problem) WithInstance(i string) Problem      { p.Instance = i; return p }
func (p Problem) WithErrors(e ...FieldError) Problem { p.Errors = e; return p }

// The catalogue. Add here, not ad hoc in handlers.
var (
	Validation         = New("validation_failed", http.StatusUnprocessableEntity, "The request is not valid")
	Unauthenticated    = New("unauthenticated", http.StatusUnauthorized, "Authentication is required")
	Forbidden          = New("forbidden", http.StatusForbidden, "You are not allowed to do this")
	NotFound           = New("not_found", http.StatusNotFound, "Resource not found")
	Conflict           = New("conflict", http.StatusConflict, "The request conflicts with the current state")
	NotEligible        = New("not_eligible", http.StatusForbidden, "This is not available on your account")
	AccountRefused     = New("account_refused", http.StatusUnprocessableEntity, "The account could not be opened")
	IdempotencyNeeded  = New("idempotency_key_required", http.StatusBadRequest, "An Idempotency-Key header is required")
	IdempotencyReused  = New("idempotency_key_reused", http.StatusUnprocessableEntity, "The Idempotency-Key was already used with a different request")
	InsufficientFunds  = New("insufficient_funds", http.StatusUnprocessableEntity, "Insufficient funds")
	RateLimited        = New("rate_limited", http.StatusTooManyRequests, "Too many requests")
	Malformed          = New("malformed_request", http.StatusBadRequest, "The request body is not valid JSON of the expected shape")
	VerificationFailed = New("verification_failed", http.StatusUnprocessableEntity, "The code is not valid")
	InvalidCredentials = New("invalid_credentials", http.StatusUnauthorized, "Email or password is not correct")
	AccountNotActive   = New("account_not_active", http.StatusForbidden, "This account cannot do that yet or any more")
	CaseOpen           = New("verification_in_progress", http.StatusConflict, "A verification is already in progress")
	NotUpgrade         = New("tier_not_higher", http.StatusConflict, "That verification level is not above the current one")
	AddressUnsupported = New("address_unsupported", http.StatusUnprocessableEntity, "The verified address cannot be used for this account")
	TooLarge           = New("payload_too_large", http.StatusRequestEntityTooLarge, "The request body is too large")
	Unavailable        = New("unavailable", http.StatusServiceUnavailable, "Try again shortly")
	Internal           = New("internal_error", http.StatusInternalServerError, "Something went wrong on our side")
)

// Write sends the problem. Callers must log the underlying error themselves;
// it is deliberately not a parameter here.
func Write(w http.ResponseWriter, p Problem) {
	w.Header().Set("Content-Type", ContentType)
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(p.Status)
	_ = json.NewEncoder(w).Encode(p) // a failed write to a closed connection has no recovery
}

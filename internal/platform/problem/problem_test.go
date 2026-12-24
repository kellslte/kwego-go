package problem

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestWriteIsRFC9457(t *testing.T) {
	rec := httptest.NewRecorder()
	Write(rec, Validation.WithErrors(FieldError{Pointer: "/amount", Code: "too_many_decimals"}))

	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/problem+json" {
		t.Fatalf("content-type %q", ct)
	}
	var got map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"type", "title", "status", "code", "errors"} {
		if _, ok := got[k]; !ok {
			t.Errorf("missing member %q", k)
		}
	}
	if !strings.HasPrefix(got["type"].(string), "urn:kwego:problem:") || int(got["status"].(float64)) != 422 {
		t.Errorf("bad type/status: %v", got)
	}
}

func TestCatalogueStatusAndCodesAreUnique(t *testing.T) {
	seen := map[string]bool{}
	for _, p := range []Problem{Validation, Unauthenticated, Forbidden, NotFound, Conflict,
		IdempotencyNeeded, NotEligible, AccountRefused, IdempotencyReused, InsufficientFunds, RateLimited, Malformed, VerificationFailed, InvalidCredentials, AccountNotActive, CaseOpen, NotUpgrade, AddressUnsupported, TooLarge, Unavailable, Internal} {
		if seen[p.Code] {
			t.Errorf("duplicate code %s", p.Code)
		}
		seen[p.Code] = true
		if p.Status < 400 || p.Status > 599 {
			t.Errorf("%s: status %d is not an error status", p.Code, p.Status)
		}
	}
}

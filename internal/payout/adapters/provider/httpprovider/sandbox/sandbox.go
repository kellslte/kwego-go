// Package sandbox is a provider in a box: an HTTP server speaking the Reference
// dialect, idempotent on the reference, authenticated with the HMAC scheme, and able
// to misbehave in every way a real provider does. It is for tests and for local
// development; it moves no money and must never be deployed.
//
// The account number in the destination picks the behaviour:
//
//	REJECT*     422 with a rejection whose code is raw text (proves sanitising)
//	SERVER5XX   503
//	SLOW        never answers (until the caller gives up)
//	GARBAGE     200 with an HTML body
//	NOREF       201 "accepted" with no id
//	REDIRECT    307 to /elsewhere
//	HUGE        a 4 MiB body
//	anything else: accepted, once per reference
package sandbox

import (
	"crypto/hmac"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/kwegofx/kwegofx/internal/payout/adapters/provider/httpprovider"
)

// Server implements http.Handler.
type Server struct {
	secret []byte
	keyID  string

	mu        sync.Mutex
	created   map[string]string // reference -> id
	status    map[string]string // reference -> pending|paid|failed
	posts     int
	elsewhere int
}

// New returns a sandbox that accepts requests signed with secret under key id keyID.
func New(keyID string, secret []byte) *Server {
	return &Server{keyID: keyID, secret: secret, created: map[string]string{}, status: map[string]string{}}
}

// Settle marks a reference paid; Fail marks it failed. Lookups then report it.
func (s *Server) Settle(ref string) { s.set(ref, "paid") }
func (s *Server) Fail(ref string)   { s.set(ref, "failed") }
func (s *Server) set(ref, st string) {
	s.mu.Lock()
	s.status[ref] = st
	s.mu.Unlock()
}

// Set forces any status word, including ones a dialect does not know.
func (s *Server) Set(ref, status string) { s.set(ref, status) }

// Posts is how many payouts were actually created (repeats of a reference count once).
func (s *Server) Posts() int { s.mu.Lock(); defer s.mu.Unlock(); return s.posts }

// Redirected is how many requests reached the redirect target (should always be 0).
func (s *Server) Redirected() int { s.mu.Lock(); defer s.mu.Unlock(); return s.elsewhere }

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	want := httpprovider.SignRequest(s.secret, r.Header.Get("X-Timestamp"), r.Method, r.URL.Path, body)
	if r.Header.Get("X-Key-Id") != s.keyID || !hmac.Equal([]byte(r.Header.Get("X-Signature")), []byte(want)) {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	reply := func(code int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(v)
	}
	switch {
	case r.Method == "POST" && r.URL.Path == "/v1/payouts":
		var req struct {
			Reference   string `json:"reference"`
			Destination struct {
				AccountNumber string `json:"account_number"`
			} `json:"destination"`
		}
		if json.Unmarshal(body, &req) != nil || req.Reference == "" || r.Header.Get("Idempotency-Key") != req.Reference {
			reply(400, map[string]string{"status": "error"})
			return
		}
		switch acct := req.Destination.AccountNumber; {
		case strings.HasPrefix(acct, "REJECT"):
			reply(422, map[string]string{"status": "rejected", "code": "Invalid account! John Smith 12345678"})
		case acct == "SERVER5XX":
			reply(503, map[string]string{"error": "down " + acct})
		case acct == "SLOW":
			<-r.Context().Done()
		case acct == "GARBAGE":
			w.WriteHeader(200)
			_, _ = w.Write([]byte("<html>maintenance</html>"))
		case acct == "NOREF":
			reply(201, map[string]string{"status": "accepted"})
		case acct == "REDIRECT":
			http.Redirect(w, r, "/elsewhere", http.StatusTemporaryRedirect)
		case acct == "HUGE":
			w.WriteHeader(200)
			_, _ = w.Write([]byte(strings.Repeat("x", 4<<20)))
		default:
			s.mu.Lock()
			defer s.mu.Unlock()
			id, seen := s.created[req.Reference]
			if !seen {
				s.posts++
				id = "po_" + strconv.Itoa(s.posts)
				s.created[req.Reference], s.status[req.Reference] = id, "pending"
			}
			code := 201
			if seen {
				code = 200 // the idempotent repeat of a known reference
			}
			reply(code, map[string]string{"id": id, "status": "accepted"})
		}
	case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/v1/payouts/by-reference/"):
		ref := strings.TrimPrefix(r.URL.Path, "/v1/payouts/by-reference/")
		s.mu.Lock()
		defer s.mu.Unlock()
		if st, ok := s.status[ref]; ok {
			reply(200, map[string]string{"id": s.created[ref], "status": st, "code": "bank_rejected"})
			return
		}
		reply(404, map[string]string{"status": "not_found"})
	case r.URL.Path == "/elsewhere":
		s.mu.Lock()
		s.elsewhere++
		s.mu.Unlock()
		w.WriteHeader(200)
	default:
		w.WriteHeader(404)
	}
}

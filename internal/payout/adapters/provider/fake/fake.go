// Package fake is an in-memory payout provider for tests and local development.
// It behaves like a well-run real provider: Submit is idempotent on the claim
// key, a timeout can hide a payout that really happened, and Lookup answers
// "unknown" for claims it never saw. It must pass the providertest contract.
package fake

import (
	"context"
	"errors"
	"strconv"
	"sync"

	"github.com/kwegofx/kwegofx/internal/payout/app"
)

// Mode decides what the next new Submit does.
type Mode int

const (
	Accept            Mode = iota // take the payout, say so
	Reject                        // certainly refuse
	TimeoutProcessed              // take the payout but the reply is lost: the nastiest case
	TimeoutLost                   // the request never arrived and the reply is lost
	AcceptNoReference             // takes the payout but answers "accepted" with no reference
)

type record struct {
	status app.LookupStatus
	ref    string
	code   string
	calls  int
}

type Provider struct {
	mu        sync.Mutex
	mode      Mode
	records   map[string]*record
	total     int
	seq       int
	lookupErr error
	lookups   int
	blankRefs bool
	// Hook runs inside Submit before it answers; tests use it to widen race windows.
	Hook func()
	// LookupHook runs inside Lookup before it checks its context; tests use it to end that context mid-call.
	LookupHook func()
}

func New() *Provider { return &Provider{records: map[string]*record{}} }

// SetLookupError makes every Lookup fail until it is set to nil.
func (p *Provider) SetLookupError(err error) { p.mu.Lock(); p.lookupErr = err; p.mu.Unlock() }

func (p *Provider) SetMode(m Mode) { p.mu.Lock(); p.mode = m; p.mu.Unlock() }

// TotalCalls is the number of Submit calls received, repeats included.
// BlankReferences makes Lookup answer without a provider reference, like a sloppy API.
func (p *Provider) BlankReferences(b bool) { p.mu.Lock(); p.blankRefs = b; p.mu.Unlock() }

// Lookups is how many times Lookup was called.
func (p *Provider) Lookups() int { p.mu.Lock(); defer p.mu.Unlock(); return p.lookups }

func (p *Provider) TotalCalls() int { p.mu.Lock(); defer p.mu.Unlock(); return p.total }

// Calls is how many times this claim key was submitted.
func (p *Provider) Calls(claim string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	if r := p.records[claim]; r != nil {
		return r.calls
	}
	return 0
}

// Settle and Fail simulate the provider later finishing a payout it holds.
func (p *Provider) Settle(claim string)     { p.set(claim, app.LookupSettled, "") }
func (p *Provider) Fail(claim, code string) { p.set(claim, app.LookupFailed, code) }

func (p *Provider) set(claim string, s app.LookupStatus, code string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if r := p.records[claim]; r != nil {
		r.status, r.code = s, code
	}
}

var errTimeout = errors.New("fake: timeout")

func (p *Provider) Submit(ctx context.Context, req app.SubmitRequest) (app.SubmitResult, error) {
	if p.Hook != nil {
		p.Hook()
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.total++
	if err := ctx.Err(); err != nil {
		return app.SubmitResult{}, err // never arrived
	}
	if r := p.records[req.ClaimKey]; r != nil { // idempotent on the claim key
		r.calls++
		switch r.status {
		case app.LookupFailed:
			return app.SubmitResult{Outcome: app.Rejected, Code: r.code}, nil
		default:
			return app.SubmitResult{Outcome: app.Accepted, Reference: r.ref}, nil
		}
	}
	switch p.mode {
	case TimeoutLost:
		return app.SubmitResult{}, errTimeout
	case Reject:
		p.records[req.ClaimKey] = &record{status: app.LookupFailed, code: "declined", calls: 1}
		return app.SubmitResult{Outcome: app.Rejected, Code: "declined"}, nil
	}
	p.seq++
	r := &record{status: app.LookupPending, ref: "fake-ref-" + strconv.Itoa(p.seq), calls: 1}
	p.records[req.ClaimKey] = r
	switch p.mode {
	case TimeoutProcessed:
		return app.SubmitResult{}, errTimeout
	case AcceptNoReference:
		return app.SubmitResult{Outcome: app.Accepted}, nil
	}
	return app.SubmitResult{Outcome: app.Accepted, Reference: r.ref}, nil
}

func (p *Provider) Lookup(ctx context.Context, claim string) (app.LookupResult, error) {
	if p.LookupHook != nil {
		p.LookupHook()
	}
	if err := ctx.Err(); err != nil {
		return app.LookupResult{}, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.lookups++
	if p.lookupErr != nil {
		return app.LookupResult{}, p.lookupErr
	}
	r := p.records[claim]
	if r == nil {
		return app.LookupResult{Status: app.LookupUnknown}, nil
	}
	if p.blankRefs {
		return app.LookupResult{Status: r.status, Code: r.code}, nil
	}
	return app.LookupResult{Status: r.status, Reference: r.ref, Code: r.code}, nil
}

// Registry is a Providers implementation over named providers. A name that is
// not registered is unavailable: readiness fails closed.
type Registry map[string]app.PayoutProvider

func (r Registry) For(name string) (app.PayoutProvider, error) {
	if p, ok := r[name]; ok && p != nil {
		return p, nil
	}
	return nil, app.ErrProviderUnavailable
}

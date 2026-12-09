package app_test

import (
	"bytes"
	"context"
	"errors"
	"sort"
	"sync"
	"time"

	"github.com/kwegofx/kwegogo/internal/payout/app"
	"github.com/kwegofx/kwegogo/internal/payout/domain"
	"github.com/kwegofx/kwegogo/internal/platform/id"
)

// memRepo is an in-memory Repository with the same optimistic-locking and
// one-payout-per-quote behaviour as the PostgreSQL one.
type memRepo struct {
	mu        sync.Mutex
	rows      map[id.ID]domain.Payout
	saves     int
	lastLimit int                                    // the Limit of the most recent List call
	failSave  func(n int, after domain.Payout) error // test hook: fail the n-th Save
}

func newMemRepo() *memRepo { return &memRepo{rows: map[id.ID]domain.Payout{}} }

func (r *memRepo) Insert(_ context.Context, p domain.Payout) (domain.Payout, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, e := range r.rows {
		if e.Quote == p.Quote {
			return e, false, nil
		}
	}
	r.rows[p.ID] = p
	return p, true, nil
}

func (r *memRepo) find(f func(domain.Payout) bool) (domain.Payout, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, e := range r.rows {
		if f(e) {
			return e, nil
		}
	}
	return domain.Payout{}, app.ErrNotFound
}

func (r *memRepo) Get(_ context.Context, i id.ID) (domain.Payout, error) {
	return r.find(func(p domain.Payout) bool { return p.ID == i })
}
func (r *memRepo) GetByQuote(_ context.Context, q id.ID) (domain.Payout, error) {
	return r.find(func(p domain.Payout) bool { return p.Quote == q })
}
func (r *memRepo) GetByClaimKey(_ context.Context, k string) (domain.Payout, error) {
	return r.find(func(p domain.Payout) bool { return p.ClaimKey == k })
}

func (r *memRepo) Save(_ context.Context, before, after domain.Payout) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.saves++
	if r.failSave != nil {
		if err := r.failSave(r.saves, after); err != nil {
			return err
		}
	}
	cur, ok := r.rows[before.ID]
	if !ok || cur.Version != before.Version {
		return app.ErrConcurrentUpdate
	}
	after.Version = before.Version + 1
	r.rows[before.ID] = after
	return nil
}

func (r *memRepo) List(_ context.Context, f app.ListFilter) ([]domain.Payout, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lastLimit = f.Limit
	var out []domain.Payout
	for _, p := range r.rows {
		if len(f.States) > 0 {
			ok := false
			for _, s := range f.States {
				ok = ok || s == p.State
			}
			if !ok {
				continue
			}
		}
		if f.LedgerPending && p.LedgerDone {
			continue
		}
		if !f.UpdatedBefore.IsZero() && !p.UpdatedAt.Before(f.UpdatedBefore) {
			continue
		}
		if f.After != nil && !after(p, *f.After) {
			continue
		}
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].UpdatedAt.Equal(out[j].UpdatedAt) {
			return out[i].UpdatedAt.Before(out[j].UpdatedAt)
		}
		return bytes.Compare(out[i].ID[:], out[j].ID[:]) < 0
	})
	if f.Limit > 0 && len(out) > f.Limit {
		out = out[:f.Limit]
	}
	return out, nil
}

// after reports whether p sorts strictly after the cursor in (updated_at, id) order.
func after(p domain.Payout, c app.Cursor) bool {
	if !p.UpdatedAt.Equal(c.UpdatedAt) {
		return p.UpdatedAt.After(c.UpdatedAt)
	}
	return bytes.Compare(p.ID[:], c.ID[:]) > 0
}

func (r *memRepo) state(i id.ID) domain.State { p, _ := r.Get(context.Background(), i); return p.State }

// memLedger models the three accounts a payout touches, idempotent per step.
type memLedger struct {
	mu       sync.Mutex
	wallet   map[id.ID]int64
	inflight int64
	clearing int64
	posted   map[string]int // step key -> times actually applied
	failOnce map[string]error
	// afterDecision runs once inside Reserve, after the outcome is decided but
	// before it is returned: it lets a test interleave another actor there.
	afterDecision func()
	// beforeDecision runs once at the start of Reserve: it models a holder that stalls before posting.
	beforeDecision func()
}

func newMemLedger() *memLedger {
	return &memLedger{wallet: map[id.ID]int64{}, posted: map[string]int{}, failOnce: map[string]error{}}
}

func (l *memLedger) takeFail(name string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	err := l.failOnce[name]
	delete(l.failOnce, name)
	return err
}

func (l *memLedger) step(r app.LedgerRef, name string, do func()) error {
	if name != "reserve" { // Reserve takes its injected failure before deciding, above
		if err := l.takeFail(name); err != nil {
			return err
		}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	key := r.Payout.String() + ":" + name
	if l.posted[key] > 0 {
		return nil // replay: no effect
	}
	do()
	l.posted[key]++
	return nil
}

func (l *memLedger) Reserve(_ context.Context, r app.LedgerRef) error {
	l.mu.Lock()
	before := l.beforeDecision
	l.beforeDecision = nil
	l.mu.Unlock()
	if before != nil {
		before()
	}
	l.mu.Lock()
	short := l.posted[r.Payout.String()+":reserve"] == 0 && l.wallet[r.Party] < r.Amount.Minor()
	hook := l.afterDecision
	l.afterDecision = nil
	l.mu.Unlock()
	if hook != nil {
		hook()
	}
	if err := l.takeFail("reserve"); err != nil {
		return err
	}
	if short {
		return app.ErrInsufficientFunds
	}
	return l.step(r, "reserve", func() { l.wallet[r.Party] -= r.Amount.Minor(); l.inflight += r.Amount.Minor() })
}
func (l *memLedger) Settle(_ context.Context, r app.LedgerRef) error {
	return l.step(r, "settle", func() { l.inflight -= r.Amount.Minor(); l.clearing += r.Amount.Minor() })
}
func (l *memLedger) Release(_ context.Context, r app.LedgerRef) error {
	return l.step(r, "release", func() { l.inflight -= r.Amount.Minor(); l.wallet[r.Party] += r.Amount.Minor() })
}

func (l *memLedger) Reserved(_ context.Context, r app.LedgerRef) (bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.posted[r.Payout.String()+":reserve"] > 0, nil
}

func (l *memLedger) snapshot(party id.ID) (wallet, inflight, clearing int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.wallet[party], l.inflight, l.clearing
}

type quotes map[id.ID]app.Quote

func (q quotes) Get(_ context.Context, i id.ID) (app.Quote, error) {
	if v, ok := q[i]; ok {
		return v, nil
	}
	return app.Quote{}, app.ErrQuoteNotFound
}

type beneficiaries struct {
	mu  sync.Mutex
	m   map[id.ID]app.Beneficiary
	err error
}

func (b *beneficiaries) Get(_ context.Context, i id.ID) (app.Beneficiary, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.err != nil {
		return app.Beneficiary{}, b.err
	}
	if v, ok := b.m[i]; ok {
		return v, nil
	}
	return app.Beneficiary{}, app.ErrBeneficiaryNotFound
}

func (b *beneficiaries) set(f func(*app.Beneficiary), i id.ID) {
	b.mu.Lock()
	defer b.mu.Unlock()
	v := b.m[i]
	f(&v)
	b.m[i] = v
}

type eligibility struct {
	mu  sync.Mutex
	err error
}

func (e *eligibility) Check(context.Context, id.ID, string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.err
}
func (e *eligibility) set(err error) { e.mu.Lock(); e.err = err; e.mu.Unlock() }

var errBoom = errors.New("boom")

const hour = time.Hour

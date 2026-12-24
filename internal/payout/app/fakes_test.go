package app_test

import (
	"bytes"
	"context"
	"errors"
	"sort"
	"sync"
	"time"

	"github.com/kwegofx/kwegofx/internal/payout/app"
	"github.com/kwegofx/kwegofx/internal/payout/domain"
	"github.com/kwegofx/kwegofx/internal/platform/id"
	"github.com/kwegofx/kwegofx/internal/platform/money"
)

// memRepo is an in-memory Repository with the same optimistic-locking and
// one-payout-per-quote behaviour as the PostgreSQL one.
type memRepo struct {
	mu        sync.Mutex
	rows      map[id.ID]domain.Payout
	saves     int
	lastLimit int                                    // the Limit of the most recent List call
	failSave  func(n int, after domain.Payout) error // test hook: fail the n-th Save
	checked   map[id.ID]time.Time
	staleGet  *domain.Payout // test hook: the next Get returns this old copy once, as a racing reader would see
	onList    func()         // test hook: runs after a successful List (e.g. to cancel mid-step)
}

func newMemRepo() *memRepo {
	return &memRepo{rows: map[id.ID]domain.Payout{}, checked: map[id.ID]time.Time{}}
}

func (r *memRepo) MarkChecked(ctx context.Context, payout id.ID, at time.Time) error {
	if err := ctx.Err(); err != nil {
		return err // as the PostgreSQL adapter does
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.checked[payout] = at
	return nil
}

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

func (r *memRepo) Get(ctx context.Context, i id.ID) (domain.Payout, error) {
	if err := ctx.Err(); err != nil {
		return domain.Payout{}, err // as the PostgreSQL adapter does
	}
	r.mu.Lock()
	if r.staleGet != nil && r.staleGet.ID == i {
		p := *r.staleGet
		r.staleGet = nil
		r.mu.Unlock()
		return p, nil
	}
	r.mu.Unlock()
	return r.find(func(p domain.Payout) bool { return p.ID == i })
}
func (r *memRepo) GetByQuote(_ context.Context, q id.ID) (domain.Payout, error) {
	return r.find(func(p domain.Payout) bool { return p.Quote == q })
}
func (r *memRepo) GetByClaimKey(_ context.Context, k string) (domain.Payout, error) {
	return r.find(func(p domain.Payout) bool { return p.ClaimKey == k })
}

func (r *memRepo) Save(ctx context.Context, before, after domain.Payout) error {
	if err := ctx.Err(); err != nil {
		return err // as the PostgreSQL adapter does
	}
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

func (r *memRepo) Count(ctx context.Context, f app.ListFilter) (int, error) {
	r.mu.Lock()
	keep := r.lastLimit // counting is not a page request; do not disturb what tests assert about List
	r.mu.Unlock()
	f.Limit, f.After = 0, nil
	ps, err := r.List(ctx, f)
	r.mu.Lock()
	r.lastLimit = keep
	r.mu.Unlock()
	return len(ps), err
}

func (r *memRepo) List(ctx context.Context, f app.ListFilter) ([]domain.Payout, error) {
	if err := ctx.Err(); err != nil {
		return nil, err // as the PostgreSQL adapter does
	}
	r.mu.Lock()
	if hook := r.onList; hook != nil {
		defer hook() // deferred first, so it runs after the Unlock below: a hook may call back in
	}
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
		if f.Parked && p.ReturnRoute != domain.Parked {
			continue
		}
		if f.LedgerPending && p.LedgerDone {
			continue
		}
		if !f.UpdatedBefore.IsZero() && !p.UpdatedAt.Before(f.UpdatedBefore) {
			continue
		}
		if !f.UpdatedAfter.IsZero() && !p.UpdatedAt.After(f.UpdatedAfter) {
			continue
		}
		if t, ok := r.checked[p.ID]; ok && !f.CheckedBefore.IsZero() && !t.Before(f.CheckedBefore) {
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
	fees     int64
	suspense int64
	frozen   map[id.ID]bool
	routes   map[string]domain.ReturnRoute
	refs     map[string]app.LedgerRef // what each posted step was posted with
	corrupt  map[string]bool          // test hook: Verify reports this step as inconsistent
	posted   map[string]int           // step key -> times actually applied
	failOnce map[string]error
	// afterDecision runs once inside Reserve, after the outcome is decided but
	// before it is returned: it lets a test interleave another actor there.
	afterDecision func()
	// beforeDecision runs once at the start of Reserve: it models a holder that stalls before posting.
	beforeDecision func()
}

func newMemLedger() *memLedger {
	return &memLedger{wallet: map[id.ID]int64{}, posted: map[string]int{}, failOnce: map[string]error{}, corrupt: map[string]bool{}, refs: map[string]app.LedgerRef{}, frozen: map[id.ID]bool{}, routes: map[string]domain.ReturnRoute{}}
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
	l.refs[key] = r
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
	short := l.posted[r.Payout.String()+":reserve"] == 0 && l.wallet[r.Party] < tot(r)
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
	return l.step(r, "reserve", func() { l.wallet[r.Party] -= tot(r); l.inflight += tot(r) })
}
func (l *memLedger) Settle(_ context.Context, r app.LedgerRef) error {
	return l.step(r, "settle", func() { l.inflight -= tot(r); l.clearing += r.Amount.Minor(); l.fees += r.Fee.Minor() })
}
func (l *memLedger) Release(_ context.Context, r app.LedgerRef) (domain.ReturnRoute, error) {
	if err := l.takeFail("release"); err != nil {
		return "", err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	key := r.Payout.String() + ":release"
	if l.posted[key] > 0 {
		return l.routes[key], nil // replay: the route was decided once
	}
	route := domain.ToWallet
	if l.frozen[r.Party] {
		route = domain.Parked
	}
	l.inflight -= tot(r)
	if route == domain.ToWallet {
		l.wallet[r.Party] += tot(r)
	} else {
		l.suspense += tot(r)
	}
	l.posted[key]++
	l.refs[key], l.routes[key] = r, route
	return route, nil
}

func (l *memLedger) ReleaseSuspense(_ context.Context, r app.LedgerRef) error {
	if err := l.takeFail("suspense_release"); err != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.frozen[r.Party] {
		return app.ErrWalletUnavailable
	}
	key := r.Payout.String() + ":suspense_release"
	if l.posted[key] > 0 {
		return nil
	}
	l.suspense -= tot(r)
	l.wallet[r.Party] += tot(r)
	l.posted[key]++
	l.refs[key] = r
	return nil
}

func (l *memLedger) freeze(party id.ID, frozen bool) {
	l.mu.Lock()
	l.frozen[party] = frozen
	l.mu.Unlock()
}

// tot is the wallet debit: amount plus fee.
func tot(r app.LedgerRef) int64 { return r.Amount.Minor() + r.Fee.Minor() }

func (l *memLedger) Verify(_ context.Context, r app.LedgerRef, step app.Step) (app.Posting, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	k := r.Payout.String() + ":" + string(step)
	was, posted := l.refs[k], l.posted[k] > 0
	same := was.Amount == r.Amount && was.Fee == r.Fee
	if step == app.StepRelease && posted {
		want := r.Return
		if want == domain.ReleasedFromHold {
			want = domain.Parked // the release journal went to suspense either way
		}
		same = same && l.routes[k] == want
	}
	return app.Posting{Posted: posted, Consistent: !l.corrupt[k] && (!posted || same)}, nil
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

func (e *eligibility) Check(context.Context, id.ID, string, money.Money) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.err
}
func (e *eligibility) set(err error) { e.mu.Lock(); e.err = err; e.mu.Unlock() }

var errBoom = errors.New("boom")

const hour = time.Hour

// memResolutions is an in-memory app.ResolutionRepository.
type memResolutions struct {
	mu   sync.Mutex
	rows map[id.ID]domain.Resolution
}

func newMemResolutions() *memResolutions { return &memResolutions{rows: map[id.ID]domain.Resolution{}} }

func (m *memResolutions) Insert(_ context.Context, r domain.Resolution) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, o := range m.rows {
		if o.Payout == r.Payout && (o.Status == domain.ResolutionOpen || o.Status == domain.ResolutionApproved) {
			return app.ErrResolutionOpen
		}
	}
	m.rows[r.ID] = r
	return nil
}

func (m *memResolutions) Get(_ context.Context, i id.ID) (domain.Resolution, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r, ok := m.rows[i]; ok {
		return r, nil
	}
	return domain.Resolution{}, app.ErrResolutionNotFound
}

func (m *memResolutions) Save(_ context.Context, before, after domain.Resolution) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if cur, ok := m.rows[before.ID]; !ok || cur.Version != before.Version {
		return app.ErrConcurrentUpdate
	}
	after.Version = before.Version + 1
	m.rows[before.ID] = after
	return nil
}

func (m *memResolutions) ByStatus(_ context.Context, st domain.ResolutionStatus, after id.ID, limit int) ([]domain.Resolution, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []domain.Resolution
	for _, r := range m.rows {
		if r.Status == st {
			out = append(out, r)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].RequestedAt.Equal(out[j].RequestedAt) {
			return out[i].RequestedAt.Before(out[j].RequestedAt)
		}
		return bytes.Compare(out[i].ID[:], out[j].ID[:]) < 0
	})
	if after != (id.ID{}) {
		for k, r := range out {
			if r.ID == after {
				out = out[k+1:]
				break
			}
		}
	}
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

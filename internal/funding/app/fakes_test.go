package app_test

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"time"

	"github.com/kwegofx/kwegofx/internal/funding/app"
	"github.com/kwegofx/kwegofx/internal/funding/domain"
	"github.com/kwegofx/kwegofx/internal/platform/id"
	"github.com/kwegofx/kwegofx/internal/platform/money"
)

type accountRow struct {
	a    domain.Account
	next *time.Time
}

type payinRow struct {
	p        domain.Payin
	next     *time.Time
	credited *time.Time
}

type memStore struct {
	accounts []*accountRow
	payins   []*payinRow
	refunds  map[string][]string
	covered  time.Time
	differs  []*differenceRow
}

type differenceRow struct {
	provider string
	d        app.OpenDifference
	resolved bool
}

func (m *memStore) InsertAccount(_ context.Context, a domain.Account, next time.Time) error {
	for _, r := range m.accounts {
		if r.a.Party == a.Party && r.a.Provider == a.Provider && r.a.Status != domain.AccountFailed {
			return domain.ErrExists
		}
	}
	m.accounts = append(m.accounts, &accountRow{a, &next})
	return nil
}

func (m *memStore) find(match func(domain.Account) bool) (domain.Account, error) {
	for _, r := range m.accounts {
		if match(r.a) {
			return r.a, nil
		}
	}
	return domain.Account{}, domain.ErrNotFound
}

func (m *memStore) LiveAccount(_ context.Context, party id.ID, provider string) (domain.Account, error) {
	return m.find(func(a domain.Account) bool {
		return a.Party == party && a.Provider == provider && a.Status != domain.AccountFailed
	})
}

func (m *memStore) Account(_ context.Context, aid id.ID) (domain.Account, error) {
	return m.find(func(a domain.Account) bool { return a.ID == aid })
}

func (m *memStore) AccountByIBAN(_ context.Context, provider string, hash []byte) (domain.Account, error) {
	return m.find(func(a domain.Account) bool {
		return a.Provider == provider && (bytes.Equal(a.IBANHash, hash) || bytes.Equal(a.LocalHash, hash))
	})
}

func (m *memStore) Accounts(_ context.Context, party id.ID) (out []domain.Account, _ error) {
	for _, r := range m.accounts {
		if r.a.Party == party {
			out = append(out, r.a)
		}
	}
	return out, nil
}

func (m *memStore) UpdateAccount(_ context.Context, before, after domain.Account, next *time.Time) error {
	for _, r := range m.accounts {
		if r.a.ID == before.ID && r.a.Version == before.Version {
			after.Version, after.Attempts = before.Version+1, r.a.Attempts
			r.a, r.next = after, next
			return nil
		}
	}
	return domain.ErrConcurrent
}

func (m *memStore) WakeAccount(_ context.Context, aid id.ID, now time.Time) error {
	for _, r := range m.accounts {
		if r.a.ID == aid && r.a.Status == domain.AccountPending {
			r.next, r.a.Attempts = &now, 0
		}
	}
	return nil
}

func backoff(attempts int) time.Duration {
	return min(30*time.Second<<min(attempts, 7), time.Hour)
}

func (m *memStore) DueAccounts(_ context.Context, now time.Time, limit int) (out []domain.Account, _ error) {
	for _, r := range m.accounts {
		if r.next != nil && !r.next.After(now) && len(out) < limit {
			t := now.Add(backoff(r.a.Attempts))
			r.next, r.a.Attempts = &t, r.a.Attempts+1
			out = append(out, r.a)
		}
	}
	return out, nil
}

func (m *memStore) order(provider, ref string) *payinRow {
	i := slices.IndexFunc(m.payins, func(r *payinRow) bool { return r.p.Provider == provider && r.p.OrderReference == ref })
	if i < 0 {
		return nil
	}
	return m.payins[i]
}

func (m *memStore) RecordPayin(ctx context.Context, p domain.Payin, now time.Time) error {
	if m.order(p.Provider, p.OrderReference) == nil {
		m.payins = append(m.payins, &payinRow{p: p, next: &now})
		return nil
	}
	return m.WakePayin(ctx, p.Provider, p.OrderReference, now)
}

func (m *memStore) WakePayin(_ context.Context, provider, ref string, now time.Time) error {
	if r := m.order(provider, ref); r != nil {
		r.next, r.p.Attempts, r.p.Version = &now, 0, r.p.Version+1
	}
	return nil
}

func (m *memStore) RecordRefund(ctx context.Context, provider, order, refund string, now time.Time) error {
	k := provider + "/" + order
	if !slices.Contains(m.refunds[k], refund) {
		if m.refunds == nil {
			m.refunds = map[string][]string{}
		}
		m.refunds[k] = append(m.refunds[k], refund)
	}
	return m.WakePayin(ctx, provider, order, now)
}

func (m *memStore) DuePayins(_ context.Context, now time.Time, limit int) (out []domain.Payin, _ error) {
	for _, r := range m.payins {
		if r.next != nil && !r.next.After(now) && len(out) < limit {
			t := now.Add(backoff(r.p.Attempts))
			r.next, r.p.Attempts = &t, r.p.Attempts+1
			p := r.p
			p.Refunds = slices.Clone(m.refunds[p.Provider+"/"+p.OrderReference])
			out = append(out, p)
		}
	}
	return out, nil
}

func (m *memStore) UpdatePayin(_ context.Context, before, after domain.Payin, next *time.Time, now time.Time) error {
	for _, r := range m.payins {
		if r.p.ID == before.ID && r.p.Version == before.Version {
			after.Version, after.Attempts = before.Version+1, r.p.Attempts
			r.p, r.next = after, next
			if after.State == domain.Credited && r.credited == nil {
				r.credited = &now
			}
			return nil
		}
	}
	return domain.ErrConcurrent
}

func (m *memStore) CreditedSince(_ context.Context, since time.Time) (out []domain.Payin, _ error) {
	for _, r := range m.payins {
		if r.p.State == domain.Credited && (!r.credited.Before(since) || r.p.Reason != "") {
			out = append(out, r.p)
		}
	}
	return out, nil
}

func (m *memStore) PayinByOrder(_ context.Context, provider, ref string) (domain.Payin, error) {
	if r := m.order(provider, ref); r != nil {
		return r.p, nil
	}
	return domain.Payin{}, domain.ErrNotFound
}

func (m *memStore) CreditedBetween(_ context.Context, from, to time.Time) (out []domain.Payin, _ error) {
	for _, r := range m.payins {
		if r.p.State == domain.Credited && !r.credited.Before(from) && r.credited.Before(to) {
			out = append(out, r.p)
		}
	}
	return out, nil
}

func (m *memStore) ReconciledUntil(context.Context, string) (time.Time, error) {
	return m.covered, nil
}

func (m *memStore) SaveReconciliation(_ context.Context, provider string, r app.Reconciliation) error {
	if r.To.After(m.covered) {
		m.covered = r.To
	}
	for _, d := range r.Differences {
		i := slices.IndexFunc(m.differs, func(x *differenceRow) bool {
			return x.provider == provider && x.d.OrderReference == d.OrderReference && x.d.Kind == d.Kind
		})
		if i < 0 {
			m.differs = append(m.differs, &differenceRow{provider: provider, d: app.OpenDifference{Difference: d, FirstSeen: r.At}})
			continue
		}
		if m.differs[i].resolved {
			m.differs[i].d.FirstSeen = r.At
		}
		m.differs[i].d.Amount, m.differs[i].resolved = d.Amount, false
	}
	for _, d := range r.Resolved {
		if !domain.ClosesItself(d.Kind) {
			return errors.New("needs a person")
		}
		for _, x := range m.differs {
			if x.provider == provider && x.d.OrderReference == d.OrderReference && x.d.Kind == d.Kind {
				x.resolved = true
			}
		}
	}
	for _, x := range m.differs {
		if o := m.order(provider, x.d.OrderReference); x.provider == provider && x.d.Kind == domain.DiffNotCredited &&
			o != nil && o.p.State == domain.Credited && (x.d.Amount.Minor() == 0 || o.p.Amount == x.d.Amount) {
			x.resolved = true
		}
	}
	return nil
}

func (m *memStore) OpenDifferences(_ context.Context, provider string) (out []app.OpenDifference, _ error) {
	for _, x := range m.differs {
		if x.provider == provider && !x.resolved {
			out = append(out, x.d)
		}
	}
	return out, nil
}

func (m *memStore) StuckPayins(_ context.Context, before time.Time) (n int, _ error) {
	for _, r := range m.payins {
		if r.p.State != domain.Credited && r.p.Reason != domain.ReasonRefused && r.p.CreatedAt.Before(before) {
			n++
		}
	}
	return n, nil
}

type provider struct {
	evidence    map[string]domain.Evidence
	iban        string
	created     []string
	onPayin     func()          // runs once, while the payin is being asked about
	declined    map[string]bool // refunds the provider reports as declined
	report      []domain.ReportEntry
	reportErr   error
	periods     [][2]time.Time
	refunded    map[string]string // refund reference to the order refunded
	refundAsked int
	payinErr    map[string]error
	hang        bool // refund lookups never answer
}

func (*provider) Name() string { return "p" }
func (p *provider) CreateIBAN(_ context.Context, r app.IBANRequest) (app.IBANResult, error) {
	p.created = append(p.created, r.ClientOrder)
	return app.IBANResult{State: app.IBANAllocated, IBAN: p.iban}, nil
}
func (*provider) IBANStatus(context.Context, string) (app.IBANResult, error) {
	return app.IBANResult{}, app.ErrProviderNotFound
}
func (p *provider) Report(_ context.Context, from, to time.Time) ([]domain.ReportEntry, error) {
	p.periods = append(p.periods, [2]time.Time{from, to})
	return p.report, p.reportErr
}

func (p *provider) RefundedOrder(ctx context.Context, ref string) (string, error) {
	if p.hang {
		<-ctx.Done()
		return "", ctx.Err()
	}
	p.refundAsked++
	order, ok := p.refunded[ref]
	if !ok {
		return "", app.ErrProviderNotFound
	}
	return order, nil
}

func (p *provider) RefundDeclined(_ context.Context, ref string) (bool, error) {
	return p.declined[ref], nil
}
func (p *provider) Payin(_ context.Context, ref string) (domain.Evidence, error) {
	if hook := p.onPayin; hook != nil {
		p.onPayin = nil
		hook()
	}
	if err := p.payinErr[ref]; err != nil {
		return domain.Evidence{}, err
	}
	e, ok := p.evidence[ref]
	if !ok {
		return domain.Evidence{}, app.ErrProviderNotFound
	}
	return e, nil
}

type ledger struct {
	posted map[id.ID]money.Money
	err    error
	onPost func() // runs after a post, before the caller records it
}

func (*ledger) OpenWallet(context.Context, id.ID, money.Currency) error { return nil }
func (l *ledger) Credit(_ context.Context, p domain.Payin) error {
	if l.err != nil {
		return l.err
	}
	l.posted[p.ID] = p.Amount // idempotent by payin id, like the journal key
	if l.onPost != nil {
		l.onPost()
		l.onPost = nil
	}
	return nil
}
func (l *ledger) Posted(_ context.Context, p domain.Payin) (bool, error) {
	_, ok := l.posted[p.ID]
	return ok, nil
}
func (l *ledger) Verify(_ context.Context, p domain.Payin) (bool, error) {
	return l.posted[p.ID] == p.Amount, nil
}

type customers struct{}

func (customers) Customer(context.Context, id.ID) (app.Customer, error) {
	return app.Customer{FullName: "Ada Lovelace", DateOfBirth: "1990-05-17", DocumentType: "passport", DocumentNumber: "X1",
		Address: domain.Address{Line1: "12 Analytical Row", City: "London", PostalCode: "N1 7AA", Country: "GB"}, Country: "GB", Email: "ada@example.com", Phone: "+447700900123"}, nil
}

type eligibility struct{ refuse bool }

func (e *eligibility) Check(context.Context, id.ID, string, money.Money) error {
	if e.refuse {
		return domain.ErrNotEligible
	}
	return nil
}

type sealer struct{}

func (sealer) Seal(b []byte, _ string) (string, error) { return string(b), nil }
func (sealer) Open(s, _ string) ([]byte, error)        { return []byte(s), nil }

func newPosted() map[id.ID]money.Money { return map[id.ID]money.Money{} }

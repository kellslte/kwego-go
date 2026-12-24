package app

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/kwegofx/kwegofx/internal/funding/domain"
	"github.com/kwegofx/kwegofx/internal/platform/money"
)

const (
	// reportSpan is the longest period the provider's report covers in one request.
	reportSpan = 7 * 24 * time.Hour
	// reportOverlap is how much of the covered time is read again, for orders that changed late.
	reportOverlap = 72 * time.Hour
	// reportLag keeps the newest minutes out: their notifications are still arriving.
	reportLag = 15 * time.Minute
)

// lookupBudget is how long one run spends asking about single orders, well inside the job's
// timeout. What is left is kept as unchecked and asked first next time.
var lookupBudget = 3 * time.Minute

// Reconciliation is one completed comparison with the provider's report.
type Reconciliation struct {
	From, To    time.Time
	Matched     int
	Differences []domain.Difference
	// Resolved are open differences this run settled (see domain.ClosesItself).
	Resolved []domain.Difference
	At       time.Time
}

// OpenDifference is a disagreement nobody and nothing has closed yet.
type OpenDifference struct {
	domain.Difference
	FirstSeen time.Time
}

// Reconcile compares the next period of the provider's report with our records. It never moves
// money: a pay-in we never heard of is only recorded, and then proved by the status check like
// any other. A failure saves nothing, so the same period is read again.
//
// Two workers running it at once do no harm: every write is idempotent.
func (s *Service) Reconcile(ctx context.Context) error {
	provider, now := s.d.Provider.Name(), s.d.Clock.Now()
	covered, err := s.d.Store.ReconciledUntil(ctx, provider)
	if err != nil {
		return err
	}
	from := covered.Add(-reportOverlap)
	if covered.IsZero() {
		from = now.Add(-reportSpan)
	}
	to := from.Add(reportSpan)
	if latest := now.Add(-reportLag); to.After(latest) {
		to = latest
	}
	if !to.After(from) {
		return nil
	}
	entries, err := s.d.Provider.Report(ctx, from, to)
	if err != nil {
		return err
	}
	open, err := s.d.Store.OpenDifferences(ctx, provider)
	if err != nil {
		return err
	}
	run := Reconciliation{From: from, To: to, At: now}
	asking, cancel := context.WithTimeout(ctx, lookupBudget)
	defer cancel()
	if err := s.compareRefunds(ctx, asking, entries, open, &run); err != nil {
		return err
	}
	compareReturns(entries, &run)
	outcomes := domain.PayinOutcomes(entries)
	if err := s.comparePayins(ctx, outcomes, &run); err != nil {
		return err
	}
	if err := s.compareCredited(ctx, asking, outcomes, open, &run); err != nil {
		return err
	}
	if err := s.d.Store.SaveReconciliation(ctx, provider, run); err != nil {
		return err
	}
	return s.openDifferences(ctx, provider, now)
}

// differ records a disagreement once per run, however many rows report it.
func (r *Reconciliation) differ(ref, kind string, amount money.Money) {
	if !slices.ContainsFunc(r.Differences, func(d domain.Difference) bool { return d.OrderReference == ref && d.Kind == kind }) {
		r.Differences = append(r.Differences, domain.Difference{OrderReference: ref, Kind: kind, Amount: amount})
	}
}

func (r *Reconciliation) resolve(ref, kind string) {
	r.Resolved = append(r.Resolved, domain.Difference{OrderReference: ref, Kind: kind})
}

// unchecked lists what an earlier run could not ask the provider about.
func unchecked(open []OpenDifference, kind string) (refs []string) {
	for _, d := range open {
		if d.Kind == kind {
			refs = append(refs, d.OrderReference)
		}
	}
	return refs
}

// compareRefunds learns of refunds whose notification never arrived. The report does not say what
// was refunded; the refund's own status does. A lookup that fails is kept and asked again by
// later runs, so that it never holds up the periods after it.
//
// A refund never closes a missing credit by itself: whether it returned everything cannot be
// told from amounts not yet confirmed against the provider, so a person decides.
func (s *Service) compareRefunds(ctx, asking context.Context, entries []domain.ReportEntry, open []OpenDifference, run *Reconciliation) error {
	refs := unchecked(open, domain.DiffRefundUnchecked) // first, so that none starves
	for _, e := range entries {
		if e.Type == "Refund" {
			refs = append(refs, canonical(e.OrderReference))
		}
	}
	seen := map[string]bool{}
	for _, ref := range refs {
		if seen[ref] {
			continue
		}
		seen[ref] = true
		order, err := s.d.Provider.RefundedOrder(asking, ref)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err == nil {
			err = s.NoteRefund(ctx, order, ref)
		}
		if err != nil {
			s.d.Log.Warn("funding: a reported refund could not be checked", "refund", ref, "error", err.Error())
			run.differ(ref, domain.DiffRefundUnchecked, money.Money{})
			continue
		}
		run.resolve(ref, domain.DiffRefundUnchecked)
	}
	return nil
}

// compareReturns opens a difference for money the report shows going back that it does not tie
// to an order. Only a status under which no money moved is passed over.
func compareReturns(entries []domain.ReportEntry, run *Reconciliation) {
	for _, e := range entries {
		switch e.Type {
		case "PayinReturn", "Chargback", "Chargeback": // the contract spells it "Chargback"
			if domain.MayHaveMoved(e.Status) {
				e.Amount = strings.TrimPrefix(e.Amount, "-") // outflows may be reported negative
				run.differ(canonical(e.OrderReference), domain.DiffProviderReturn, domain.ReportAmount(e))
			}
		}
	}
}

// comparePayins checks every pay-in the report names against our records.
func (s *Service) comparePayins(ctx context.Context, outcomes []domain.Outcome, run *Reconciliation) error {
	for _, o := range outcomes {
		p, err := s.d.Store.PayinByOrder(ctx, s.d.Provider.Name(), o.OrderReference)
		if err != nil && !errors.Is(err, domain.ErrNotFound) {
			return err
		}
		credited := err == nil && p.State == domain.Credited
		switch {
		case o.Unclear && !o.Reversed:
			// Asked about below if credited; otherwise followed up like any announced order.
			if !credited {
				if err := s.NotePayin(ctx, o.OrderReference); err != nil {
					return err
				}
			}
		case o.Reversed && credited:
			run.differ(o.OrderReference, domain.DiffReversed, p.Amount) // the report may show no amount
			if err := s.NoteOther(ctx, o.OrderReference); err != nil {
				return err
			}
		case o.Reversed:
			// Returned before we credited it: nothing is owed any more.
			run.resolve(o.OrderReference, domain.DiffNotCredited)
			if err := s.NoteOther(ctx, o.OrderReference); err != nil {
				return err
			}
		case !o.Completed:
		case !credited:
			// The notification may have been lost, or the order held since: record or wake it.
			if err := s.NotePayin(ctx, o.OrderReference); err != nil {
				return err
			}
			run.differ(o.OrderReference, domain.DiffNotCredited, o.Amount)
		case p.Amount != o.Amount:
			run.differ(o.OrderReference, domain.DiffAmount, o.Amount)
		default:
			run.Matched++
		}
	}
	return nil
}

// compareCredited looks the other way: a credit made in the period that the report does not show
// as completed. Crediting can happen long after the provider completed an order, so absence alone
// proves nothing: ask about it. A reversal already flagged is the audit's.
func (s *Service) compareCredited(ctx, asking context.Context, outcomes []domain.Outcome, open []OpenDifference, run *Reconciliation) error {
	shown := map[string]bool{}
	for _, o := range outcomes {
		if (o.Completed || o.Reversed) && !o.Unclear {
			shown[o.OrderReference] = true
		}
	}
	// Those an earlier run could not check go first, so that none starves.
	var ask []domain.Payin
	for _, ref := range unchecked(open, domain.DiffCreditUnchecked) {
		p, err := s.d.Store.PayinByOrder(ctx, s.d.Provider.Name(), ref)
		if err != nil {
			return err
		}
		ask = append(ask, p)
	}
	made, err := s.d.Store.CreditedBetween(ctx, run.From, run.To)
	if err != nil {
		return err
	}
	for _, p := range made {
		if !slices.ContainsFunc(ask, func(a domain.Payin) bool { return a.ID == p.ID }) {
			ask = append(ask, p)
		}
	}
	for _, p := range ask {
		if p.Provider != s.d.Provider.Name() {
			continue
		}
		if shown[p.OrderReference] || p.Reason == domain.ReasonReversal {
			run.resolve(p.OrderReference, domain.DiffCreditUnchecked)
			continue
		}
		e, err := s.d.Provider.Payin(asking, p.OrderReference)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil && !errors.Is(err, ErrProviderNotFound) {
			s.d.Log.Warn("funding: a credit could not be checked", "payin", p.ID.String(), "error", err.Error())
			run.differ(p.OrderReference, domain.DiffCreditUnchecked, p.Amount)
			continue
		}
		run.resolve(p.OrderReference, domain.DiffCreditUnchecked)
		if err != nil || !strings.EqualFold(e.OrderReference, p.OrderReference) || domain.Disputes(e, p.Amount) {
			run.differ(p.OrderReference, domain.DiffNotConfirmed, p.Amount)
		}
	}
	return nil
}

// openDifferences fails while anything is unresolved. What can still close by itself gets the
// usual grace first.
func (s *Service) openDifferences(ctx context.Context, provider string, now time.Time) error {
	open, err := s.d.Store.OpenDifferences(ctx, provider)
	if err != nil {
		return err
	}
	var errs []error
	for _, d := range open {
		if !domain.ClosesItself(d.Kind) || now.Sub(d.FirstSeen) > stuckAfter {
			errs = append(errs, fmt.Errorf("funding: order %s differs from the provider: %s", d.OrderReference, d.Kind))
		}
	}
	return errors.Join(errs...)
}

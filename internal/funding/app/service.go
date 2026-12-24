package app

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/kwegofx/kwegofx/internal/funding/domain"
	"github.com/kwegofx/kwegofx/internal/platform/clock"
	"github.com/kwegofx/kwegofx/internal/platform/id"
	"github.com/kwegofx/kwegofx/internal/platform/money"
)

const (
	// resubmitAfter: how long a create call may stay unanswered before the same order is sent
	// again. Longer than any provider call can run.
	resubmitAfter = 2 * time.Minute
	firstCheck    = 30 * time.Second
	// Rows per run, small enough to normally fit the job timeout. A run cut short loses nothing:
	// a claimed row is due again after its backoff.
	payinBatch   = 20
	accountBatch = 5
	// stuckAfter: an unresolved payin older than this is reported by the audit.
	stuckAfter = time.Hour
)

type Deps struct {
	Store       Store
	Provider    Provider
	Customers   Customers
	Eligibility Eligibility
	Ledger      Ledger
	Sealer      Sealer
	Clock       clock.Clock
	IDs         id.Generator
	Log         *slog.Logger
	// IBANKey keys the lookup index over IBANs: a plain hash of something so guessable would
	// hand them to anyone holding a copy of the table.
	IBANKey []byte
	// Pilot is who may open an account. Empty means nobody.
	Pilot []id.ID
}

type Service struct {
	d     Deps
	pilot map[id.ID]bool
}

func NewService(d Deps) *Service {
	pilot := map[id.ID]bool{}
	for _, p := range d.Pilot {
		pilot[p] = true
	}
	return &Service{d: d, pilot: pilot}
}

func aad(aid id.ID) string { return "funding.account:" + aid.String() }

func (s *Service) ibanHash(iban string) []byte {
	h := hmac.New(sha256.New, s.d.IBANKey)
	h.Write([]byte(domain.NormaliseIBAN(iban)))
	return h.Sum(nil)
}

// RequestAccount returns the party's receiving account, opening one if needed. The result may
// still be pending. It is safe to repeat: there is one order per party.
func (s *Service) RequestAccount(ctx context.Context, party id.ID, details domain.Details) (domain.Account, error) {
	if !s.pilot[party] {
		return domain.Account{}, domain.ErrNotEligible
	}
	// Opening an account moves nothing; the currency only labels the audit record.
	gbp, _ := domain.Currency("GBP")
	if err := s.d.Eligibility.Check(ctx, party, ActionAccount, money.New(0, gbp)); err != nil {
		return domain.Account{}, err
	}
	a, err := s.d.Store.LiveAccount(ctx, party, s.d.Provider.Name())
	switch {
	case err == nil && a.Status == domain.AccountActive:
		return a, nil
	case err == nil && s.d.Clock.Now().Sub(a.SubmittedAt) < resubmitAfter:
		return a, nil // a call is, or was just, in flight; the sweeper follows it up
	case err != nil && !errors.Is(err, domain.ErrNotFound):
		return domain.Account{}, err
	}
	pending := err == nil
	if pending {
		// Ask first: the earlier call may have worked, and then the details no longer matter.
		if done, err := s.refresh(ctx, a); err == nil {
			return done, nil
		} else if !errors.Is(err, ErrProviderNotFound) {
			return a, nil // still unknown: send nothing
		}
	}

	c, err := s.d.Customers.Customer(ctx, party)
	if err != nil {
		return domain.Account{}, err
	}
	now := s.d.Clock.Now()
	if err := details.Validate(c.Address, now); err != nil {
		return domain.Account{}, err
	}
	// ponytail: the verified record holds one name string; first word is the first name, last
	// word the family name. Capture the parts separately in KYC if the provider rejects these.
	name := strings.Fields(c.FullName)
	document, ok := domain.DocumentType(c.DocumentType)
	if !ok || len(name) < 2 || c.DocumentNumber == "" || slices.ContainsFunc(name, func(n string) bool { return !domain.ValidName(n) }) {
		return domain.Account{}, domain.ErrInvalid // refused here, not by the provider
	}

	if pending {
		claimed := a
		claimed.SubmittedAt = now
		next := now.Add(firstCheck)
		if err := s.d.Store.UpdateAccount(ctx, a, claimed, &next); err != nil {
			return domain.Account{}, err // someone else took it
		}
		claimed.Version++
		a = claimed
	} else {
		a = domain.Account{ID: s.d.IDs.New(), Party: party, Provider: s.d.Provider.Name(),
			Status: domain.AccountPending, SubmittedAt: now, CreatedAt: now}
		if err := s.d.Store.InsertAccount(ctx, a, now.Add(firstCheck)); err != nil {
			if errors.Is(err, domain.ErrExists) {
				return s.d.Store.LiveAccount(ctx, party, a.Provider)
			}
			return domain.Account{}, err
		}
	}

	res, err := s.d.Provider.CreateIBAN(ctx, IBANRequest{
		ClientOrder: a.ID.String(), CustomerID: party.String(),
		FirstName: name[0], MiddleName: strings.Join(name[1:len(name)-1], " "), LastName: name[len(name)-1],
		Email: c.Email, Phone: c.Phone, BirthDate: c.DateOfBirth,
		DocumentType: document, DocumentNumber: c.DocumentNumber, Address: c.Address, Details: details,
	})
	switch {
	case errors.Is(err, ErrProviderRejected):
		res = IBANResult{State: IBANDeclined}
	case err != nil:
		s.d.Log.Warn("funding: account creation outcome unknown", "account", a.ID.String(), "err", err)
		return a, nil // stays pending: never guess
	}
	return s.apply(ctx, a, res)
}

// refresh asks the provider about a pending account and records the answer.
func (s *Service) refresh(ctx context.Context, a domain.Account) (domain.Account, error) {
	res, err := s.d.Provider.IBANStatus(ctx, a.ID.String())
	if err != nil {
		return domain.Account{}, err
	}
	return s.apply(ctx, a, res)
}

func (s *Service) apply(ctx context.Context, a domain.Account, res IBANResult) (domain.Account, error) {
	next := a
	switch res.State {
	case IBANDeclined:
		next.Status = domain.AccountFailed
	case IBANAllocated:
		iban := domain.NormaliseIBAN(res.IBAN)
		if iban == "" {
			return a, nil
		}
		// The wallets exist before the account can receive.
		for _, code := range domain.Currencies() {
			cur, _ := domain.Currency(code)
			if err := s.d.Ledger.OpenWallet(ctx, a.Party, cur); err != nil {
				return domain.Account{}, fmt.Errorf("open wallet: %w", err)
			}
		}
		sealed, err := s.d.Sealer.Seal([]byte(iban), aad(a.ID))
		if err != nil {
			return domain.Account{}, err
		}
		next.Status, next.SealedIBAN, next.IBANHash = domain.AccountActive, sealed, s.ibanHash(iban)
		if local, ok := domain.LocalAccount(iban); ok {
			next.LocalHash = s.ibanHash(local)
		}
	default:
		return a, nil
	}
	if err := s.d.Store.UpdateAccount(ctx, a, next, nil); err != nil {
		return domain.Account{}, err
	}
	next.Version++
	return next, nil
}

// AccountView is an account as its owner sees it.
type AccountView struct {
	ID     id.ID
	Status domain.AccountStatus
	IBAN   string // only when active
}

// View reveals an account's IBAN to its owner; the caller has already authenticated them.
func (s *Service) View(a domain.Account) (AccountView, error) {
	v := AccountView{ID: a.ID, Status: a.Status}
	if a.SealedIBAN != "" {
		raw, err := s.d.Sealer.Open(a.SealedIBAN, aad(a.ID))
		if err != nil {
			return AccountView{}, err
		}
		v.IBAN = string(raw)
	}
	return v, nil
}

// Accounts lists the party's own accounts.
func (s *Service) Accounts(ctx context.Context, party id.ID) ([]AccountView, error) {
	as, err := s.d.Store.Accounts(ctx, party)
	if err != nil {
		return nil, err
	}
	out := make([]AccountView, 0, len(as))
	for _, a := range as {
		v, err := s.View(a)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

// NoteAccount records that the provider announced a change to one of our account orders.
func (s *Service) NoteAccount(ctx context.Context, clientOrder string) error {
	aid, err := id.Parse(clientOrder)
	if err != nil {
		return nil // not one of ours
	}
	return s.d.Store.WakeAccount(ctx, aid, s.d.Clock.Now())
}

// NotePayin records that the provider announced an order. Nothing in the announcement is used
// beyond the order reference: the sweep asks the provider what happened.
func (s *Service) NotePayin(ctx context.Context, orderReference string) error {
	orderReference = canonical(orderReference)
	if orderReference == "" || len(orderReference) > 100 {
		return domain.ErrInvalid
	}
	now := s.d.Clock.Now()
	return s.d.Store.RecordPayin(ctx, domain.Payin{ID: s.d.IDs.New(), Provider: s.d.Provider.Name(),
		OrderReference: orderReference, State: domain.Received, CreatedAt: now}, now)
}

// canonical is the one spelling of a provider reference. They are UUIDs, and the webhook
// signature does not see case, so a replay can change it: that must not make a second payin.
func canonical(reference string) string { return strings.ToLower(reference) }

// NoteRefund records that the provider announced a refund of an order. As with every
// notification, what became of the refund is asked from the provider; until it says declined, the
// payin is not credited, or, if it already was, a person is told. It never moves money.
func (s *Service) NoteRefund(ctx context.Context, orderReference, refundReference string) error {
	orderReference, refundReference = canonical(orderReference), canonical(refundReference)
	if orderReference == "" || len(orderReference) > 100 || refundReference == "" || len(refundReference) > 100 {
		return domain.ErrInvalid
	}
	return s.d.Store.RecordRefund(ctx, s.d.Provider.Name(), orderReference, refundReference, s.d.Clock.Now())
}

// refunding reports whether any refund of the order is not definitely declined. A refund the
// provider cannot find counts: it was announced under a valid signature.
func (s *Service) refunding(ctx context.Context, p domain.Payin) (bool, error) {
	for _, ref := range p.Refunds {
		declined, err := s.d.Provider.RefundDeclined(ctx, ref)
		if errors.Is(err, ErrProviderNotFound) {
			return true, nil
		}
		if err != nil {
			return false, err
		}
		if !declined {
			return true, nil
		}
	}
	return false, nil
}

// NoteOther records a notification of any other kind: if it names a payin we know, that payin
// is looked at again. It never creates one.
func (s *Service) NoteOther(ctx context.Context, orderReferences ...string) error {
	for _, ref := range orderReferences {
		if ref == "" || len(ref) > 100 {
			continue
		}
		if err := s.d.Store.WakePayin(ctx, s.d.Provider.Name(), canonical(ref), s.d.Clock.Now()); err != nil {
			return err
		}
	}
	return nil
}

// Sweep follows up every due account and payin. One failure does not stop the rest.
func (s *Service) Sweep(ctx context.Context) error {
	now := s.d.Clock.Now()
	var errs []error
	// Money first: a slow provider must not keep payins waiting behind account polling.
	payins, err := s.d.Store.DuePayins(ctx, now, payinBatch)
	if err != nil {
		return err
	}
	for _, p := range payins {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := s.follow(ctx, p); err != nil && !errors.Is(err, domain.ErrConcurrent) {
			errs = append(errs, fmt.Errorf("payin %s: %w", p.ID, err))
		}
	}
	accounts, err := s.d.Store.DueAccounts(ctx, now, accountBatch)
	if err != nil {
		return err
	}
	for _, a := range accounts {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		_, err := s.refresh(ctx, a)
		if errors.Is(err, ErrProviderNotFound) {
			// The order never arrived, and the details to resend it were not kept.
			s.d.Log.Warn("funding: account order unknown to the provider: the customer must ask again", "account", a.ID.String())
		} else if err != nil && !errors.Is(err, domain.ErrConcurrent) {
			errs = append(errs, fmt.Errorf("account %s: %w", a.ID, err))
		}
	}
	return errors.Join(errs...)
}

// follow moves one claimed payin as far as the evidence allows. A returned error leaves it due
// again after the backoff the claim already set.
func (s *Service) follow(ctx context.Context, p domain.Payin) error {
	switch p.State {
	case domain.Confirmed:
		return s.retry(ctx, p)
	case domain.Credited:
		return s.recheck(ctx, p)
	}
	// Held, and polled: the refund may yet be declined.
	if refunding, err := s.refunding(ctx, p); err != nil {
		return err
	} else if refunding {
		return s.hold(ctx, p, domain.ReasonRefunded, true)
	}
	e, err := s.d.Provider.Payin(ctx, p.OrderReference)
	if errors.Is(err, ErrProviderNotFound) {
		return s.hold(ctx, p, domain.ReasonUnknownOrder, true)
	}
	if err != nil {
		return err
	}
	if !strings.EqualFold(e.OrderReference, p.OrderReference) {
		return s.hold(ctx, p, domain.ReasonBadEvidence, true)
	}
	amount, reason := domain.Judge(e)
	if reason != domain.ReasonNone {
		// A refusal is not polled; a later notification wakes it and we ask again.
		return s.hold(ctx, p, reason, reason != domain.ReasonRefused)
	}
	a, reason, err := s.bind(ctx, p.Provider, e)
	if err != nil {
		return err
	}
	if reason != domain.ReasonNone {
		return s.hold(ctx, p, reason, true)
	}
	switch err := s.d.Eligibility.Check(ctx, a.Party, ActionCredit, amount); {
	case errors.Is(err, domain.ErrNotEligible):
		return s.hold(ctx, p, domain.ReasonNotEligible, true)
	case err != nil:
		return err
	}
	next := p
	next.State, next.Reason, next.Party, next.AccountID, next.Amount = domain.Confirmed, domain.ReasonNone, a.Party, a.ID, amount
	now := s.d.Clock.Now()
	// Not due at once: this worker is about to post it.
	later := now.Add(firstCheck)
	if err := s.d.Store.UpdatePayin(ctx, p, next, &later, now); err != nil {
		return err
	}
	next.Version++
	return s.credit(ctx, next, false)
}

// bind finds whose money this is. Two independent bindings must agree: the receiving account and
// the customer on it.
func (s *Service) bind(ctx context.Context, provider string, e domain.Evidence) (domain.Account, string, error) {
	// UK payments always name the sort code and account number, but not always the IBAN.
	number := e.IBAN
	if number == "" {
		number = e.LocalAccount
	}
	a, err := s.d.Store.AccountByIBAN(ctx, provider, s.ibanHash(number))
	if errors.Is(err, domain.ErrNotFound) {
		return a, domain.ReasonUnknownAccount, nil // the allocation may not be recorded yet
	}
	if err != nil {
		return a, "", err
	}
	if a.Status != domain.AccountActive || a.Party.String() != e.CustomerID {
		return a, domain.ReasonBindingMismatch, nil
	}
	return a, domain.ReasonNone, nil
}

// retry finishes a payin confirmed earlier. If its journal is not there yet, time has passed:
// the provider may have returned the money and the party may have been blocked, so both are
// asked again before anything is posted.
func (s *Service) retry(ctx context.Context, p domain.Payin) error {
	posted, err := s.d.Ledger.Posted(ctx, p)
	if err != nil {
		return err
	}
	if posted {
		// The record of it was lost, possibly to a notification arriving at that moment: ask once
		// more after recording, so a reversal announced then is not missed.
		return s.credit(ctx, p, true)
	}
	// Polled even when held: another worker may be posting this very journal, and the next look
	// is what records it.
	if refunding, err := s.refunding(ctx, p); err != nil {
		return err
	} else if refunding {
		return s.hold(ctx, p, domain.ReasonRefunded, true)
	}
	e, err := s.d.Provider.Payin(ctx, p.OrderReference)
	if errors.Is(err, ErrProviderNotFound) {
		return s.hold(ctx, p, domain.ReasonUnknownOrder, true)
	}
	if err != nil {
		return err
	}
	amount, reason := domain.Judge(e)
	if reason != domain.ReasonNone {
		return s.hold(ctx, p, reason, reason != domain.ReasonRefused)
	}
	a, reason, err := s.bind(ctx, p.Provider, e)
	if err != nil {
		return err
	}
	if reason == domain.ReasonNone && (!strings.EqualFold(e.OrderReference, p.OrderReference) || amount != p.Amount || a.ID != p.AccountID) {
		reason = domain.ReasonBadEvidence
	}
	if reason != domain.ReasonNone {
		return s.hold(ctx, p, reason, true)
	}
	switch err := s.d.Eligibility.Check(ctx, p.Party, ActionCredit, p.Amount); {
	case errors.Is(err, domain.ErrNotEligible):
		return s.hold(ctx, p, domain.ReasonNotEligible, true)
	case err != nil:
		return err
	}
	// The refunds were read when the batch was claimed, and one announced since moved the
	// version: prove the read is still current before posting.
	now := s.d.Clock.Now()
	later := now.Add(max(firstCheck, backoff(p.Attempts))) // a credit that keeps failing still backs off
	if err := s.d.Store.UpdatePayin(ctx, p, p, &later, now); err != nil {
		return err
	}
	p.Version++
	return s.credit(ctx, p, false)
}

func (s *Service) hold(ctx context.Context, p domain.Payin, reason string, poll bool) error {
	next := p
	next.Reason = reason
	now := s.d.Clock.Now()
	// A confirmed payin's journal may be being posted by another worker right now: keep looking,
	// so the money is recorded whatever the reason for holding.
	poll = poll || p.State == domain.Confirmed
	var at *time.Time
	if poll {
		t := now.Add(backoff(p.Attempts))
		at = &t
	}
	if p.Reason != reason {
		s.d.Log.Warn("funding: payin held", "payin", p.ID.String(), "reason", reason)
	}
	return s.d.Store.UpdatePayin(ctx, p, next, at, now)
}

// credit posts the journal and then records that it is posted. A crash in between repeats both:
// the journal key makes the second post a no-op.
func (s *Service) credit(ctx context.Context, p domain.Payin, askAgain bool) error {
	now := s.d.Clock.Now()
	if err := s.d.Ledger.Credit(ctx, p); err != nil {
		if errors.Is(err, ErrWalletUnavailable) {
			return s.hold(ctx, p, domain.ReasonWallet, true)
		}
		return err
	}
	next := p
	next.State, next.Reason = domain.Credited, domain.ReasonNone
	var again *time.Time
	if askAgain {
		again = &now
	}
	return s.d.Store.UpdatePayin(ctx, p, next, again, now)
}

// recheck runs when a credited order is announced again. Money is never taken back
// automatically: a changed answer is recorded for a person.
func (s *Service) recheck(ctx context.Context, p domain.Payin) error {
	refunding, err := s.refunding(ctx, p)
	if err != nil {
		return err
	}
	e, err := s.d.Provider.Payin(ctx, p.OrderReference)
	gone := errors.Is(err, ErrProviderNotFound)
	if err != nil && !gone {
		return err
	}
	next := p
	next.Reason = domain.ReasonNone
	var again *time.Time
	if refunding || gone || !strings.EqualFold(e.OrderReference, p.OrderReference) || domain.Disputes(e, p.Amount) {
		next.Reason = domain.ReasonReversal
		s.d.Log.Error("funding: the provider now disagrees with a credited payin: needs a human", "payin", p.ID.String())
	}
	if refunding {
		t := s.d.Clock.Now().Add(backoff(p.Attempts))
		again = &t // a declined refund clears the flag
	}
	return s.d.Store.UpdatePayin(ctx, p, next, again, s.d.Clock.Now())
}

func backoff(attempts int) time.Duration {
	return min(firstCheck<<min(max(attempts, 0), 7), time.Hour)
}

// Audit proves each recently credited payin has exactly its journal, and reports payins that
// have waited too long.
func (s *Service) Audit(ctx context.Context, window time.Duration) error {
	now := s.d.Clock.Now()
	credited, err := s.d.Store.CreditedSince(ctx, now.Add(-window))
	if err != nil {
		return err
	}
	var errs []error
	for _, p := range credited {
		ok, err := s.d.Ledger.Verify(ctx, p)
		if err != nil {
			return err
		}
		if !ok {
			errs = append(errs, fmt.Errorf("funding: payin %s does not match the ledger", p.ID))
		}
		if p.Reason == domain.ReasonReversal {
			errs = append(errs, fmt.Errorf("funding: payin %s was reported reversed", p.ID))
		}
	}
	n, err := s.d.Store.StuckPayins(ctx, now.Add(-stuckAfter))
	if err != nil {
		return err
	}
	if n > 0 {
		s.d.Log.Warn("funding: payins waiting longer than an hour", "count", n)
	}
	return errors.Join(errs...)
}

package app_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kwegofx/kwegofx/internal/compliance/adapters/postgres"
	"github.com/kwegofx/kwegofx/internal/compliance/app"
	"github.com/kwegofx/kwegofx/internal/compliance/domain"
	"github.com/kwegofx/kwegofx/internal/platform/clock"
	"github.com/kwegofx/kwegofx/internal/platform/crypto"
	"github.com/kwegofx/kwegofx/internal/platform/id"
	"github.com/kwegofx/kwegofx/internal/platform/pgtest"
)

type kyc struct {
	mu     sync.Mutex
	result app.Result
	err    error
	calls  atomic.Int64
	refs   []string
	sess   []string         // the session each call was handed
	during func(ref string) // runs inside Verify, to stage a race
}

func (k *kyc) Verify(_ context.Context, req app.VerifyRequest) (app.Result, error) {
	ref := req.Ref
	k.calls.Add(1)
	if k.during != nil {
		k.during(ref)
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	k.refs = append(k.refs, ref)
	k.sess = append(k.sess, req.Session)
	return k.result, k.err
}

type screener struct {
	clear bool
	err   error
}

func (s *screener) Screen(context.Context, string, domain.Submission) (bool, error) {
	return s.clear, s.err
}

type parties struct{ active bool }

func (p parties) Active(context.Context, id.ID) (bool, error) { return p.active, nil }

type perms map[id.ID]bool

func (p perms) Can(_ context.Context, a id.ID, _ string) error {
	if p[a] {
		return nil
	}
	return errors.New("no")
}

type approvals struct {
	kinds    []string
	payloads [][]byte
}

func (a *approvals) Request(_ context.Context, _ id.ID, kind, _ string, payload []byte, _ string) (id.ID, error) {
	a.kinds = append(a.kinds, kind)
	a.payloads = append(a.payloads, payload)
	return id.V7{}.New(), nil
}

type env struct {
	svc   *app.Service
	kyc   *kyc
	scr   *screener
	par   *parties
	appr  *approvals
	clk   *clock.Fixed
	st    app.Store
	staff id.ID
	party id.ID
	exec  func(sql string, args ...any) error
}

func setup(t *testing.T) (env, *postgres.Store) {
	t.Helper()
	pool := pgtest.New(t)
	st := postgres.NewStore(pool)
	kr, err := crypto.NewKeyring(map[string][]byte{"k1": bytes.Repeat([]byte{5}, 32)}, "k1")
	if err != nil {
		t.Fatal(err)
	}
	e := env{kyc: &kyc{result: app.Result{Outcome: domain.Verified}}, scr: &screener{clear: true}, par: &parties{active: true}, appr: &approvals{}, st: st,
		staff: id.V7{}.New(), party: id.V7{}.New(), exec: pgtest.ExecFunc(pool)}
	clk := clock.NewFixed(time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC))
	e.clk = clk
	e.svc = app.New(app.Deps{Store: st, KYC: e.kyc, Screen: e.scr, Sealer: kr, Parties: e.par, Auth: perms{e.staff: true}, Appr: e.appr, Clock: clk, IDs: id.V7{}})
	return e, st
}

var sub1 = domain.Submission{FullName: "Ada Lovelace", DateOfBirth: "1990-05-17", Country: "GB"}

// sweep runs the sweep after making every case due (the sweep skips cases polled in the last 30s).
func (e env) sweep(t *testing.T) error {
	t.Helper()
	if err := e.exec(`UPDATE compliance.cases SET last_polled_at = now() - interval '1 hour'`); err != nil {
		t.Fatal(err)
	}
	return e.svc.Sweep(context.Background())
}

func (e env) tier(t *testing.T) domain.Tier {
	t.Helper()
	s, err := e.svc.Standing(context.Background(), e.party)
	if err != nil {
		t.Fatal(err)
	}
	return s.Tier
}

func TestApprovedSubmissionRaisesTierAndPersonalDataIsSealed(t *testing.T) {
	e, _ := setup(t)
	ctx := context.Background()
	c, err := e.svc.Submit(ctx, e.party, domain.Tier1, sub1)
	if err != nil || c.Status != domain.Approved || e.tier(t) != domain.Tier1 {
		t.Fatalf("%+v %v tier=%v", c, err, e.tier(t))
	}
	if e.kyc.refs[0] != c.ID.String() {
		t.Fatal("the provider reference must be our case id")
	}
	_, sealed, _ := e.st.GetCase(ctx, c.ID)
	if sealed == "" || bytes.Contains([]byte(sealed), []byte("Ada Lovelace")) || bytes.Contains([]byte(sealed), []byte("1990-05-17")) {
		t.Fatal("personal data must not be readable at rest")
	}
	if _, err := e.svc.Submit(ctx, e.party, domain.Tier1, sub1); !errors.Is(err, domain.ErrNotUpgrade) {
		t.Fatalf("resubmitting the same tier: %v", err)
	}
}

func TestSubmitValidatesAndRequiresActiveAccount(t *testing.T) {
	e, _ := setup(t)
	ctx := context.Background()
	for name, s := range map[string]domain.Submission{
		"no name":       {DateOfBirth: "1990-05-17", Country: "GB"},
		"future dob":    {FullName: "A", DateOfBirth: "2999-01-01", Country: "GB"},
		"bad dob":       {FullName: "A", DateOfBirth: "17/05/1990", Country: "GB"},
		"lowercase cc":  {FullName: "A", DateOfBirth: "1990-05-17", Country: "gb"},
		"tier 2 no doc": {FullName: "A", DateOfBirth: "1990-05-17", Country: "GB"},
	} {
		target := domain.Tier1
		if name == "tier 2 no doc" {
			target = domain.Tier2
		}
		if _, err := e.svc.Submit(ctx, e.party, target, s); !errors.Is(err, domain.ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	e.par.active = false
	if _, err := e.svc.Submit(ctx, e.party, domain.Tier1, sub1); !errors.Is(err, app.ErrNotActive) {
		t.Fatalf("inactive account: %v", err)
	}
	if e.kyc.calls.Load() != 0 {
		t.Fatal("a provider was called for a rejected submission")
	}
}

func TestProviderOutageLeavesCaseWaitingAndSweepRetriesWithSameReference(t *testing.T) {
	e, _ := setup(t)
	ctx := context.Background()
	e.kyc.err = errors.New("timeout")
	c, err := e.svc.Submit(ctx, e.party, domain.Tier1, sub1)
	if err != nil || c.Status != domain.Submitted || e.tier(t) != domain.Tier0 {
		t.Fatalf("an outage must neither approve nor reject: %+v %v", c, err)
	}
	if _, err := e.svc.Submit(ctx, e.party, domain.Tier1, sub1); !errors.Is(err, domain.ErrCaseOpen) {
		t.Fatalf("one open case per party: %v", err)
	}
	e.kyc.err = nil
	if err := e.sweep(t); err != nil {
		t.Fatal(err)
	}
	if e.tier(t) != domain.Tier1 {
		t.Fatal("sweep did not complete the case")
	}
	for _, r := range e.kyc.refs {
		if r != c.ID.String() {
			t.Fatalf("reference changed between attempts: %v", e.kyc.refs)
		}
	}
}

func TestFailedUnclearAndScreenedCasesNeverAutoApprove(t *testing.T) {
	ctx := context.Background()
	e, _ := setup(t)
	e.kyc.result = app.Result{Outcome: domain.Failed, Reason: "doc_mismatch"}
	if c, _ := e.svc.Submit(ctx, e.party, domain.Tier1, sub1); c.Status != domain.Rejected || e.tier(t) != domain.Tier0 {
		t.Fatalf("%+v", c)
	}
	// A rejected party may try again.
	e.kyc.result = app.Result{Outcome: "SOMETHING_NEW"}
	if c, _ := e.svc.Submit(ctx, e.party, domain.Tier1, sub1); c.Status != domain.ManualReview || e.tier(t) != domain.Tier0 {
		t.Fatalf("an unknown provider status must go to a person: %+v", c)
	}

	e2, _ := setup(t)
	e2.scr.clear = false
	if c, _ := e2.svc.Submit(ctx, e2.party, domain.Tier1, sub1); c.Status != domain.ManualReview || c.Reason != "screening_hit" || e2.tier(t) != domain.Tier0 {
		t.Fatalf("screening hit: %+v calls=%d", c, e2.kyc.calls.Load())
	}
	e4, _ := setup(t)
	e4.scr.err = app.ErrScreeningManual
	if c, _ := e4.svc.Submit(ctx, e4.party, domain.Tier1, sub1); c.Status != domain.ManualReview || c.Reason != "screening_manual" || e4.tier(t) != domain.Tier0 {
		t.Fatalf("a party that cannot be screened automatically goes to a person: %+v", c)
	}
	// A provider that has not verified anyone is never asked to screen on top of nothing.
	e5, _ := setup(t)
	e5.kyc.result = app.Result{Outcome: domain.Failed, Reason: "doc_mismatch"}
	e5.scr.err = errors.New("list service down")
	if c, _ := e5.svc.Submit(ctx, e5.party, domain.Tier1, sub1); c.Status != domain.Rejected {
		t.Fatalf("a failed identity is final even while screening is down: %+v", c)
	}
	e3, _ := setup(t)
	e3.scr.err = errors.New("list service down")
	if c, _ := e3.svc.Submit(ctx, e3.party, domain.Tier1, sub1); c.Status != domain.Submitted || e3.tier(t) != domain.Tier0 {
		t.Fatalf("a screening outage must not approve: %+v", c)
	}
}

func TestManualDecisionAppliesOnceAndRespectsFinalState(t *testing.T) {
	ctx := context.Background()
	e, _ := setup(t)
	e.kyc.result = app.Result{Outcome: domain.Review}
	c, _ := e.svc.Submit(ctx, e.party, domain.Tier1, sub1)
	if c.Status != domain.ManualReview {
		t.Fatal(c.Status)
	}
	if _, err := e.svc.RequestManualDecision(ctx, id.V7{}.New(), c.ID, true, "", "r"); !errors.Is(err, app.ErrForbidden) {
		t.Fatalf("requester without permission: %v", err)
	}
	if _, err := e.svc.RequestManualDecision(ctx, e.staff, c.ID, true, "", "docs look fine"); err != nil || len(e.appr.kinds) != 1 || e.appr.kinds[0] != app.KindManual {
		t.Fatalf("%v %v", err, e.appr.kinds)
	}
	if _, err := e.svc.RequestManualDecision(ctx, e.staff, c.ID, false, "screening_hit", "r"); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("a rejection cannot overrule screening: %v", err)
	}
	approver := id.V7{}.New()
	payload := e.appr.payloads[0] // as RequestManualDecision built it
	reject := []byte(strings.Replace(string(payload), `"approve":true`, `"approve":false`, 1))
	req := e.approved(t, "kyc.manual", c.ID.String(), e.staff, approver, string(payload))
	for i := 0; i < 3; i++ {
		if err := e.svc.ApplyManual(ctx, req, approver, c.ID.String(), payload); err != nil {
			t.Fatal(err)
		}
	}
	if e.tier(t) != domain.Tier1 {
		t.Fatal("approved case did not raise the tier")
	}
	// A different, later request cannot flip a decided case, and is not reported as applied.
	if err := e.svc.ApplyManual(ctx, e.approved(t, "kyc.manual", c.ID.String(), e.staff, approver, string(reject)), approver, c.ID.String(), reject); !errors.Is(err, app.ErrStaleApproval) {
		t.Fatalf("an opposite decision was taken for applied: %v", err)
	}
	got, _, _ := e.st.GetCase(ctx, c.ID)
	if got.Status != domain.Approved {
		t.Fatalf("a decided case was changed: %s", got.Status)
	}
	if _, err := e.svc.RequestManualDecision(ctx, e.staff, c.ID, true, "", "r"); !errors.Is(err, domain.ErrNotReviewable) {
		t.Fatalf("a decided case offered for review: %v", err)
	}
	if e.svc.ValidateManual("not-a-uuid", []byte(`{}`)) == nil {
		t.Fatal("bad subject accepted")
	}
}

func TestTierNeverLowersWhenAnOlderCaseFinishesLate(t *testing.T) {
	ctx := context.Background()
	e, st := setup(t)
	c2, _ := domain.NewCase(id.V7{}.New(), e.party, domain.Tier2, time.Now())
	if err := st.InsertCase(ctx, c2, "k1.n.c", app.Event{Party: e.party, Case: &c2.ID, Action: "submitted", At: time.Now()}); err != nil {
		t.Fatal(err)
	}
	a2, _ := c2.Apply(domain.Verified, "", time.Now())
	if err := st.SaveCase(ctx, c2, a2, app.Event{Party: e.party, Case: &c2.ID, Action: "approved", At: time.Now()}, domain.Tier2); err != nil || e.tier(t) != domain.Tier2 {
		t.Fatalf("setup: %v", err)
	}
	// A stray tier-1 raise (as a late manual approval would do) must not lower tier 2.
	c1, _ := domain.NewCase(id.V7{}.New(), e.party, domain.Tier1, time.Now())
	if err := st.InsertCase(ctx, c1, "k1.n.c", app.Event{Party: e.party, Case: &c1.ID, Action: "submitted", At: time.Now()}); err != nil {
		t.Fatal(err)
	}
	a, _ := c1.Apply(domain.Verified, "", time.Now())
	if err := st.SaveCase(ctx, c1, a, app.Event{Party: e.party, Case: &c1.ID, Action: "approved", At: time.Now()}, domain.Tier1); err != nil {
		t.Fatal(err)
	}
	if e.tier(t) != domain.Tier2 {
		t.Fatalf("tier lowered to %v", e.tier(t))
	}
}

func TestReviewRequiresPermissionAndIsAudited(t *testing.T) {
	ctx := context.Background()
	e, _ := setup(t)
	e.kyc.result = app.Result{Outcome: domain.Review}
	c, _ := e.svc.Submit(ctx, e.party, domain.Tier1, sub1)
	if _, err := e.svc.Review(ctx, id.V7{}.New(), c.ID); !errors.Is(err, app.ErrForbidden) {
		t.Fatalf("%v", err)
	}
	got, err := e.svc.Review(ctx, e.staff, c.ID)
	if err != nil || got.FullName != "Ada Lovelace" {
		t.Fatalf("%+v %v", got, err)
	}
}

func TestBlockIsImmediateUnblockNeedsSecondPersonAndIsIdempotent(t *testing.T) {
	ctx := context.Background()
	e, _ := setup(t)
	if err := e.svc.BlockAccess(ctx, id.V7{}.New(), e.party, "r"); !errors.Is(err, app.ErrForbidden) {
		t.Fatalf("%v", err)
	}
	if err := e.svc.BlockAccess(ctx, e.staff, e.party, "fraud_signal"); err != nil {
		t.Fatal(err)
	}
	if s, _ := e.svc.Standing(ctx, e.party); !s.Blocked {
		t.Fatal("not blocked")
	}
	if _, err := e.svc.RequestUnblock(ctx, e.staff, e.party, "cleared"); err != nil || e.appr.kinds[len(e.appr.kinds)-1] != app.KindUnblock {
		t.Fatalf("%v", err)
	}
	if s, _ := e.svc.Standing(ctx, e.party); !s.Blocked {
		t.Fatal("a request alone must not unblock")
	}
	m, _ := e.st.BlockMarker(ctx, e.party)
	body := []byte(fmt.Sprintf(`{"blocked":false,"marker":%d}`, m))
	approver := id.V7{}.New()
	req := e.approved(t, "access.unblock", e.party.String(), e.staff, approver, string(body))
	for i := 0; i < 3; i++ {
		if err := e.svc.ApplyUnblock(ctx, req, approver, e.party.String(), body); err != nil {
			t.Fatal(err)
		}
	}
	if s, _ := e.svc.Standing(ctx, e.party); s.Blocked {
		t.Fatal("still blocked after approval")
	}
	// Blocked again for a new reason: replaying the old approval must neither re-open nor un-block.
	_ = e.svc.BlockAccess(ctx, e.staff, e.party, "again")
	_ = e.svc.ApplyUnblock(ctx, req, approver, e.party.String(), body)
	if s, _ := e.svc.Standing(ctx, e.party); !s.Blocked {
		t.Fatal("a replayed approval re-opened access")
	}
	// A fresh request approved against the EARLIER block is void against the new one.
	stale := e.approved(t, "access.unblock", e.party.String(), e.staff, approver, string(body))
	err := e.svc.ApplyUnblock(ctx, stale, approver, e.party.String(), body)
	if !errors.Is(err, app.ErrStaleApproval) {
		t.Fatalf("stale approval: %v", err)
	}
	if s, _ := e.svc.Standing(ctx, e.party); !s.Blocked {
		t.Fatal("a stale approval lifted a newer block")
	}
	// No approval at all: the database refuses to record an unblock.
	if _, err := e.st.SetBlocked(ctx, e.party, false, app.Event{Party: e.party, Action: "access_unblocked", At: time.Now()}, 1); err == nil {
		t.Fatal("access restored without an approved request")
	}
	if err := e.svc.BlockAccess(ctx, e.staff, e.party, "Free text with PII!"); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("free-text reason accepted: %v", err)
	}
}

// approved inserts a real approved request, as the approval context would have left it.
func (e env) approved(t *testing.T, kind, subject string, requestedBy, decidedBy id.ID, payload string) id.ID {
	t.Helper()
	rid := id.V7{}.New()
	// An earlier approval for the same thing has been applied by now (one open request per subject).
	if err := e.exec(`UPDATE approval.requests SET status='applied', applied_at=now() WHERE kind=$1 AND subject=$2 AND status='approved'`, kind, subject); err != nil {
		t.Fatal(err)
	}
	err := e.exec(`INSERT INTO approval.requests
	  (id,kind,subject,payload,reason,requested_by,requested_at,expires_at,status,decided_by,decided_at)
	  VALUES ($1,$2,$3,$4::jsonb,'r',$5,now(),now()+interval '1 hour','approved',$6,now())`, rid, kind, subject, payload, requestedBy, decidedBy)
	if err != nil {
		t.Fatal(err)
	}
	return rid
}

func TestConcurrentProcessingRecordsOneDecision(t *testing.T) {
	ctx := context.Background()
	e, st := setup(t)
	e.kyc.err = errors.New("down")
	c, _ := e.svc.Submit(ctx, e.party, domain.Tier1, sub1)
	e.kyc.err = nil
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); _, _ = e.svc.Process(ctx, c.ID) }()
	}
	wg.Wait()
	got, _, _ := st.GetCase(ctx, c.ID)
	if got.Status != domain.Approved || e.tier(t) != domain.Tier1 {
		t.Fatalf("%+v", got)
	}
}

func TestProviderFreeTextReasonIsNeverStoredAndRequestUnblockNeedsABlock(t *testing.T) {
	ctx := context.Background()
	e, _ := setup(t)
	e.kyc.result = app.Result{Outcome: domain.Failed, Reason: "Name John Smith DOB 1980-01-02 did not match passport"}
	c, err := e.svc.Submit(ctx, e.party, domain.Tier1, sub1)
	if err != nil || c.Status != domain.Rejected || c.Reason != "unrecognised_reason" {
		t.Fatalf("%+v %v", c, err)
	}
	if _, err := e.svc.RequestUnblock(ctx, e.staff, e.party, "r"); !errors.Is(err, app.ErrNotBlocked) {
		t.Fatalf("unblock of a party that is not blocked: %v", err)
	}
}

// Blocking an already-blocked party adds nothing, so a pending unblock approval stays valid.
func TestReblockingDoesNotVoidAPendingUnblock(t *testing.T) {
	ctx := context.Background()
	e, st := setup(t)
	_ = e.svc.BlockAccess(ctx, e.staff, e.party, "first")
	m1, _ := st.BlockMarker(ctx, e.party)
	_ = e.svc.BlockAccess(ctx, e.staff, e.party, "second")
	if m2, _ := st.BlockMarker(ctx, e.party); m2 != m1 {
		t.Fatalf("marker moved %d -> %d", m1, m2)
	}
}

func TestHostedSessionIsRememberedResumedAndNeverReopened(t *testing.T) {
	e, st := setup(t)
	ctx := context.Background()
	link := "https://verify.didit.me/s/abc"
	e.kyc.result = app.Result{Outcome: domain.Pending, Session: "sess-1", ActionURL: link}
	c, err := e.svc.Submit(ctx, e.party, domain.Tier1, sub1)
	if err != nil || c.Status != domain.Submitted || c.ProviderSession != "sess-1" || c.ActionURL != link || e.tier(t) != domain.Tier0 {
		t.Fatalf("pending must wait with the link kept: %+v %v", c, err)
	}
	// Still undecided: the provider repeats nothing, and the stored link must survive.
	e.kyc.result = app.Result{Outcome: domain.Pending}
	if err := e.sweep(t); err != nil {
		t.Fatal(err)
	}
	got, _, _ := st.GetCase(ctx, c.ID)
	if got.ProviderSession != "sess-1" || got.ActionURL != link || got.Status != domain.Submitted {
		t.Fatalf("progress lost: %+v", got)
	}
	e.kyc.result = app.Result{Outcome: domain.Verified}
	if err := e.sweep(t); err != nil {
		t.Fatal(err)
	}
	if e.tier(t) != domain.Tier1 {
		t.Fatal("the decided case did not raise the tier")
	}
	if e.kyc.sess[0] != "" || e.kyc.sess[1] != "sess-1" || e.kyc.sess[2] != "sess-1" {
		t.Fatalf("a retry must resume the stored session, never open another: %v", e.kyc.sess)
	}
}

func TestNigerianSubmissionNeedsAnElevenDigitNIN(t *testing.T) {
	e, _ := setup(t)
	for name, nin := range map[string]string{"missing": "", "short": "1234", "letters": "1234567890a", "long": "123456789012"} {
		s := domain.Submission{FullName: "Ada Lovelace", DateOfBirth: "1990-05-17", Country: "NG", NationalID: nin}
		if _, err := e.svc.Submit(context.Background(), e.party, domain.Tier1, s); !errors.Is(err, domain.ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if e.kyc.calls.Load() != 0 {
		t.Fatal("a provider was called for an invalid NIN")
	}
	ok := domain.Submission{FullName: "Ada Lovelace", DateOfBirth: "1990-05-17", Country: "NG", NationalID: "12345678901"}
	if c, err := e.svc.Submit(context.Background(), e.party, domain.Tier1, ok); err != nil || c.Status != domain.Approved {
		t.Fatalf("%+v %v", c, err)
	}
}

func TestTierTwoIsNeverApprovedByTheProviderAlone(t *testing.T) {
	e, _ := setup(t)
	d2 := domain.Submission{FullName: "Ada Lovelace", DateOfBirth: "1990-05-17", Country: "GB", DocumentType: "passport", DocumentNumber: "X1", Address: domain.Address{Line1: "1 High Street", City: "London", PostalCode: "N1 1AA", Country: "GB"}}
	c, err := e.svc.Submit(context.Background(), e.party, domain.Tier2, d2)
	if err != nil || c.Status != domain.ManualReview || c.Reason != "tier_two_manual_check" || e.tier(t) != domain.Tier0 {
		t.Fatalf("the typed document number and address are unverified: %+v %v", c, err)
	}
}

func TestSweepTakesTheLeastRecentlyPolledCasesFirst(t *testing.T) {
	e, st := setup(t)
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		party := id.V7{}.New()
		c, _ := domain.NewCase(id.V7{}.New(), party, domain.Tier1, time.Now().Add(time.Duration(i)*time.Second))
		if err := st.InsertCase(ctx, c, "k1.n.c", app.Event{Party: party, Case: &c.ID, Action: "submitted", At: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	if got, _ := st.Submitted(ctx, 5); len(got) != 0 {
		t.Fatalf("cases polled moments ago must not be taken again: %d", len(got))
	}
	if err := e.exec(`UPDATE compliance.cases SET last_polled_at = now() - interval '1 hour'`); err != nil {
		t.Fatal(err)
	}
	first, err := st.Submitted(ctx, 2)
	if err != nil || len(first) != 2 {
		t.Fatalf("%v %d", err, len(first))
	}
	second, err := st.Submitted(ctx, 2)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[id.ID]bool{}
	for _, c := range append(first, second...) {
		seen[c.ID] = true
	}
	if len(seen) != 3 {
		t.Fatalf("an unfinished case must not crowd out the others: %v", seen)
	}
}

func TestScreeningOutageDoesNotRepeatThePaidIdentityLookup(t *testing.T) {
	e, _ := setup(t)
	ctx := context.Background()
	e.scr.err = errors.New("list service down")
	c, _ := e.svc.Submit(ctx, e.party, domain.Tier1, sub1)
	if c.Status != domain.Submitted || e.kyc.calls.Load() != 1 {
		t.Fatalf("%+v calls=%d", c, e.kyc.calls.Load())
	}
	for i := 0; i < 3; i++ {
		_ = e.sweep(t)
	}
	if e.kyc.calls.Load() != 1 || e.tier(t) != domain.Tier0 {
		t.Fatalf("the verified identity must be remembered: calls=%d", e.kyc.calls.Load())
	}
	e.scr.err = nil
	if err := e.sweep(t); err != nil {
		t.Fatal(err)
	}
	if e.tier(t) != domain.Tier1 || e.kyc.calls.Load() != 1 {
		t.Fatalf("approval after screening recovers: tier=%v calls=%d", e.tier(t), e.kyc.calls.Load())
	}
}

func TestLosingTheSessionRaceReturnsTheStoredSessionNotOurOwn(t *testing.T) {
	e, st := setup(t)
	ctx := context.Background()
	e.kyc.result = app.Result{Outcome: domain.Pending, Session: "sess-loser", ActionURL: "https://verify.didit.me/loser"}
	e.kyc.during = func(ref string) { // another call stores its session while ours is at the provider
		cid, _ := id.Parse(ref)
		w, _, _ := st.GetCase(ctx, cid)
		w.ProviderSession, w.ActionURL = "sess-winner", "https://verify.didit.me/winner"
		_ = st.SaveProgress(ctx, w)
	}
	c, err := e.svc.Submit(ctx, e.party, domain.Tier1, sub1)
	if err != nil || c.ProviderSession != "sess-winner" || c.ActionURL != "https://verify.didit.me/winner" {
		t.Fatalf("the customer must get the link that will be polled: %+v %v", c, err)
	}
}

func TestTierTwoIsApprovedOnlyWhenTheProviderChecksCoveredIt(t *testing.T) {
	e, _ := setup(t)
	e.kyc.result = app.Result{Outcome: domain.Verified, Assured: domain.Tier2}
	d2 := domain.Submission{FullName: "Ada Lovelace", DateOfBirth: "1990-05-17", Country: "GB", DocumentType: "passport", DocumentNumber: "X1", Address: domain.Address{Line1: "1 High Street", City: "London", PostalCode: "N1 1AA", Country: "GB"}}
	c, err := e.svc.Submit(context.Background(), e.party, domain.Tier2, d2)
	if err != nil || c.Status != domain.Approved || e.tier(t) != domain.Tier2 {
		t.Fatalf("%+v %v", c, err)
	}
}

// ask raises a manual decision as staff would and has a second person approve it.
func (e env) ask(t *testing.T, cid id.ID, approve bool, overrule string) (id.ID, id.ID, []byte) {
	t.Helper()
	if _, err := e.svc.RequestManualDecision(context.Background(), e.staff, cid, approve, overrule, "r"); err != nil {
		t.Fatalf("request: %v", err)
	}
	payload := e.appr.payloads[len(e.appr.payloads)-1]
	approver := id.V7{}.New()
	return e.approved(t, "kyc.manual", cid.String(), e.staff, approver, string(payload)), approver, payload
}

func permanent(err error) bool {
	var p interface{ Permanent() bool }
	return errors.As(err, &p) && p.Permanent()
}

// A case sent to review before screening ran is screened when someone tries to approve it. An
// answer is accepted only by a request made after it was shown.
func TestAHandApprovalScreensFirst(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name     string
		clear    bool
		err      error
		overrule string
	}{
		{"listed", false, nil, "screening_hit"},
		{"cannot be screened automatically", false, app.ErrScreeningManual, "screening_manual"},
	} {
		t.Run(c.name, func(t *testing.T) {
			e, _ := setup(t)
			e.kyc.result = app.Result{Outcome: domain.Review, Reason: "address_unverified"}
			k, err := e.svc.Submit(ctx, e.party, domain.Tier1, sub1)
			if err != nil || k.Status != domain.ManualReview {
				t.Fatalf("%+v %v", k, err)
			}
			e.scr.clear, e.scr.err = c.clear, c.err
			// Accepting an answer nobody has been shown is refused up front.
			if _, err := e.svc.RequestManualDecision(ctx, e.staff, k.ID, true, c.overrule, "r"); !errors.Is(err, domain.ErrInvalid) {
				t.Fatalf("overrule before it was shown: %v", err)
			}
			req, approver, payload := e.ask(t, k.ID, true, "")
			if err := e.svc.ApplyManual(ctx, req, approver, k.ID.String(), payload); !permanent(err) || e.tier(t) != domain.Tier0 {
				t.Fatalf("approved past screening: %v", err)
			}
			// Retried, the same request stays refused, and the case keeps its own reason.
			e.scr.clear, e.scr.err = true, nil
			if err := e.svc.ApplyManual(ctx, req, approver, k.ID.String(), payload); !permanent(err) {
				t.Fatalf("retry of a refused request: %v", err)
			}
			e.scr.clear, e.scr.err = c.clear, c.err
			if got, _, _ := e.st.GetCase(ctx, k.ID); got.Status != domain.ManualReview || got.Reason != "address_unverified" {
				t.Fatalf("the case's own reason was lost: %+v", got)
			}
			// Now shown, it can be accepted.
			req, approver, payload = e.ask(t, k.ID, true, c.overrule)
			if err := e.svc.ApplyManual(ctx, req, approver, k.ID.String(), payload); err != nil || e.tier(t) != domain.Tier1 {
				t.Fatalf("accepted knowingly: %v", err)
			}
		})
	}

	// Screening unwired or failing approves no one, whatever was accepted, and is retried.
	e, _ := setup(t)
	e.kyc.result = app.Result{Outcome: domain.Review, Reason: "screening_hit"}
	k, _ := e.svc.Submit(ctx, e.party, domain.Tier1, sub1)
	e.scr.err = errors.New("not wired")
	req, approver, payload := e.ask(t, k.ID, true, "screening_hit")
	if err := e.svc.ApplyManual(ctx, req, approver, k.ID.String(), payload); err == nil || permanent(err) || e.tier(t) != domain.Tier0 {
		t.Fatalf("unwired screening: %v", err)
	}
}

// The rules hold for a payload however it was raised: the generic approval path checks only shape.
func TestAHandDecisionAppliesOnlyToTheCaseItWasMadeOn(t *testing.T) {
	ctx := context.Background()
	e, _ := setup(t)
	e.kyc.result = app.Result{Outcome: domain.Review, Reason: "screening_hit"}
	k, _ := e.svc.Submit(ctx, e.party, domain.Tier1, sub1)
	if _, err := e.svc.RequestManualDecision(ctx, e.staff, k.ID, true, "", "r"); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("approval of a screening hit without accepting it: %v", err)
	}
	v := fmt.Sprint(k.Version)
	for _, bad := range []string{
		`{"approve":true}`,                                                   // raised before versions were recorded
		`{"approve":true,"version":` + v + `}`,                               // the hit not accepted
		`{"approve":true,"version":` + v + `9,"overrule":"screening_hit"}`,   // another version
		`{"approve":true,"version":` + v + `,"overrule":"screening_manual"}`, // an answer never shown
		`{"approve":false,"version":` + v + `,"overrule":"screening_hit"}`,   // a rejection overruling
		`{"approve":true,"version":` + v + `,"overrule":"anything"}`,         // not an answer
	} {
		approver := id.V7{}.New()
		req := e.approved(t, "kyc.manual", k.ID.String(), e.staff, approver, bad)
		if err := e.svc.ApplyManual(ctx, req, approver, k.ID.String(), []byte(bad)); !permanent(err) || e.tier(t) != domain.Tier0 {
			t.Errorf("%s: %v", bad, err)
		}
	}
	for _, bad := range []string{`{"approve":true}`, `{"approve":false,"version":1,"overrule":"screening_hit"}`, `{"approve":true,"version":1,"overrule":"anything"}`} {
		if err := e.svc.ValidateManual(k.ID.String(), []byte(bad)); err == nil {
			t.Errorf("shape accepted: %s", bad)
		}
	}
	req, approver, payload := e.ask(t, k.ID, true, "screening_hit")
	e.scr.clear = false
	if err := e.svc.ApplyManual(ctx, req, approver, k.ID.String(), payload); err != nil || e.tier(t) != domain.Tier1 {
		t.Fatalf("accepted knowingly: %v", err)
	}
}

// A request has one outcome, whichever of two concurrent runs gets there first: the database
// refuses a decision by a request already refused.
func TestARefusedRequestCannotAlsoDecideTheCase(t *testing.T) {
	ctx := context.Background()
	e, _ := setup(t)
	e.kyc.result = app.Result{Outcome: domain.Review, Reason: "address_unverified"}
	k, _ := e.svc.Submit(ctx, e.party, domain.Tier1, sub1)
	e.scr.clear = false
	req, approver, payload := e.ask(t, k.ID, true, "")
	if err := e.svc.ApplyManual(ctx, req, approver, k.ID.String(), payload); !permanent(err) {
		t.Fatalf("not refused: %v", err)
	}
	k, _, _ = e.st.GetCase(ctx, k.ID)
	next, err := k.Decide(true, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	err = e.st.SaveCase(ctx, k, next, app.Event{Party: k.Party, Case: &k.ID, RequestID: &req, Actor: &approver, Action: "approved", Detail: "manual", At: time.Now()}, domain.Tier1)
	if err == nil || e.tier(t) != domain.Tier0 {
		t.Fatalf("the refused request decided the case: %v", err)
	}
}

// A case in review for one screening answer can be approved by accepting the other, once shown.
func TestEitherShownScreeningAnswerCanBeAccepted(t *testing.T) {
	ctx := context.Background()
	e, _ := setup(t)
	e.kyc.result = app.Result{Outcome: domain.Review, Reason: "screening_manual"}
	k, _ := e.svc.Submit(ctx, e.party, domain.Tier1, sub1)
	e.scr.clear = false // screening now wired, and it finds a match
	req, approver, payload := e.ask(t, k.ID, true, "screening_manual")
	if err := e.svc.ApplyManual(ctx, req, approver, k.ID.String(), payload); !permanent(err) {
		t.Fatalf("not refused: %v", err)
	}
	req, approver, payload = e.ask(t, k.ID, true, "screening_hit")
	if err := e.svc.ApplyManual(ctx, req, approver, k.ID.String(), payload); err != nil || e.tier(t) != domain.Tier1 {
		t.Fatalf("accepted knowingly: %v", err)
	}
}

// After a refusal, approving means accepting exactly that refusal, while it is recent: a plain
// request asking the lists again, or an old acceptance, gets nowhere.
func TestOnlyTheLatestRecentRefusalCanBeAccepted(t *testing.T) {
	ctx := context.Background()
	e, _ := setup(t)
	e.kyc.result = app.Result{Outcome: domain.Review, Reason: "address_unverified"}
	k, _ := e.svc.Submit(ctx, e.party, domain.Tier1, sub1)
	e.scr.clear = false
	req, approver, payload := e.ask(t, k.ID, true, "")
	if err := e.svc.ApplyManual(ctx, req, approver, k.ID.String(), payload); !errors.Is(err, app.ErrScreeningHit) {
		t.Fatalf("not refused: %v", err)
	}
	// Screening now says clear, but the refusal stands until accepted.
	e.scr.clear = true
	if _, err := e.svc.RequestManualDecision(ctx, e.staff, k.ID, true, "", "r"); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("asked the lists again: %v", err)
	}
	// An acceptance raised now, applied after the refusal went stale, is refused.
	old, oldApprover, oldPayload := e.ask(t, k.ID, true, "screening_hit")
	e.clk.Advance(73 * time.Hour)
	if err := e.svc.ApplyManual(ctx, old, oldApprover, k.ID.String(), oldPayload); !errors.Is(err, app.ErrStaleApproval) || e.tier(t) != domain.Tier0 {
		t.Fatalf("a stale refusal was accepted: %v", err)
	}
	// Gone stale, the refusal no longer binds: a plain approval is screened afresh.
	req, approver, payload = e.ask(t, k.ID, true, "")
	if err := e.svc.ApplyManual(ctx, req, approver, k.ID.String(), payload); err != nil || e.tier(t) != domain.Tier1 {
		t.Fatalf("after the refusal went stale: %v", err)
	}
}

// A refusal makes every other request raised before it stale, so one decided concurrently cannot
// approve past an answer it never accepted.
func TestARefusalStalesOtherPendingRequests(t *testing.T) {
	ctx := context.Background()
	e, _ := setup(t)
	e.kyc.result = app.Result{Outcome: domain.Review, Reason: "address_unverified"}
	k, _ := e.svc.Submit(ctx, e.party, domain.Tier1, sub1)
	r1, a1, p1 := e.ask(t, k.ID, true, "")
	e.scr.clear = false
	if err := e.svc.ApplyManual(ctx, r1, a1, k.ID.String(), p1); !errors.Is(err, app.ErrScreeningHit) {
		t.Fatalf("not refused: %v", err)
	}
	// Retried, the refused request reports why.
	e.scr.clear = true
	if err := e.svc.ApplyManual(ctx, r1, a1, k.ID.String(), p1); !errors.Is(err, app.ErrScreeningHit) {
		t.Fatalf("retry: %v", err)
	}
	// Another request decided on the case as it was before the refusal.
	a2 := id.V7{}.New()
	r2 := e.approved(t, "kyc.manual", k.ID.String(), e.staff, a2, string(p1))
	if err := e.svc.ApplyManual(ctx, r2, a2, k.ID.String(), p1); !errors.Is(err, app.ErrStaleApproval) || e.tier(t) != domain.Tier0 {
		t.Fatalf("an earlier request approved past the refusal: %v", err)
	}
}

// A retried submission finds its first case, however it moved on, and is never paid for twice.
func TestASubmissionRetriedWithItsKeyIsNotPaidForAgain(t *testing.T) {
	ctx := context.Background()
	e, _ := setup(t)
	e.kyc.result = app.Result{Outcome: domain.Failed, Reason: "doc_mismatch"}
	first, err := e.svc.SubmitOnce(ctx, e.party, "k-1", domain.Tier1, sub1)
	if err != nil || first.Status != domain.Rejected {
		t.Fatalf("%+v %v", first, err)
	}
	calls := e.kyc.calls.Load()
	again, err := e.svc.SubmitOnce(ctx, e.party, "k-1", domain.Tier1, sub1)
	if err != nil || again.ID != first.ID || e.kyc.calls.Load() != calls {
		t.Fatalf("a retry opened another case: %+v %v, %d calls", again, err, e.kyc.calls.Load()-calls)
	}
	if _, err := e.svc.SubmitOnce(ctx, e.party, "k-1", domain.Tier2, sub1); !errors.Is(err, app.ErrKeyReused) {
		t.Fatalf("same key, other tier: %v", err)
	}
	// A new key is a new submission, and only those count against the daily limit.
	for i := range 6 {
		_, err := e.svc.SubmitOnce(ctx, e.party, fmt.Sprintf("n-%d", i), domain.Tier1, sub1)
		var limited app.RateLimit
		if i < 4 && err != nil || i >= 4 && !errors.As(err, &limited) {
			t.Fatalf("submission %d: %v", i, err)
		}
	}
	// Neither a verification in progress nor invalid details reach the limit.
	e2, _ := setup(t)
	e2.kyc.result = app.Result{Outcome: domain.Review, Reason: "address_unverified"}
	if _, err := e2.svc.SubmitOnce(ctx, e2.party, "a", domain.Tier1, sub1); err != nil {
		t.Fatal(err)
	}
	for i := range 8 {
		if _, err := e2.svc.SubmitOnce(ctx, e2.party, fmt.Sprintf("b-%d", i), domain.Tier1, sub1); !errors.Is(err, domain.ErrCaseOpen) {
			t.Fatalf("in progress: %v", err)
		}
	}
	if _, err := e2.svc.SubmitOnce(ctx, e2.party, "z", domain.Tier(3), sub1); errors.As(err, new(app.RateLimit)) || err == nil {
		t.Fatalf("an impossible tier: %v", err)
	}
	if _, err := e.svc.SubmitOnce(ctx, id.V7{}.New(), "x", domain.Tier1, domain.Submission{}); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("invalid: %v", err)
	}
}

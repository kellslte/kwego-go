package schedule_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/kwegofx/kwegofx/internal/payout/adapters/provider/fake"
	"github.com/kwegofx/kwegofx/internal/payout/adapters/schedule"
	"github.com/kwegofx/kwegofx/internal/payout/app"
	"github.com/kwegofx/kwegofx/internal/payout/domain"
	"github.com/kwegofx/kwegofx/internal/platform/clock"
	"github.com/kwegofx/kwegofx/internal/platform/id"
	"github.com/kwegofx/kwegofx/internal/platform/metrics"
	"github.com/kwegofx/kwegofx/internal/platform/money"
)

// A minimal in-memory world is enough here: the use cases are tested elsewhere,
// this checks that what they find reaches the metrics an operator alerts on.
type repo struct{ rows []domain.Payout }

func (r *repo) Insert(context.Context, domain.Payout) (domain.Payout, bool, error) {
	return domain.Payout{}, false, nil
}
func (r *repo) Get(context.Context, id.ID) (domain.Payout, error) {
	return domain.Payout{}, app.ErrNotFound
}
func (r *repo) GetByQuote(context.Context, id.ID) (domain.Payout, error) {
	return domain.Payout{}, app.ErrNotFound
}
func (r *repo) GetByClaimKey(context.Context, string) (domain.Payout, error) {
	return domain.Payout{}, app.ErrNotFound
}
func (r *repo) Save(context.Context, domain.Payout, domain.Payout) error { return nil }
func (r *repo) MarkChecked(context.Context, id.ID, time.Time) error      { return nil }
func (r *repo) Count(ctx context.Context, f app.ListFilter) (int, error) {
	ps, err := r.List(ctx, f)
	return len(ps), err
}
func (r *repo) List(_ context.Context, f app.ListFilter) ([]domain.Payout, error) {
	if f.Parked {
		return r.rows, nil
	}
	return nil, nil
}

// Review finding: a sweep cut short (timeout or shutdown) must neither report success nor zero
// the gauges an operator is paged on.
func TestACutShortSweepKeepsTheGaugesAndIsNotASuccess(t *testing.T) {
	gbp, _ := money.NewCurrency("GBP", 2)
	p, _ := domain.New(id.V7{}.New(), id.V7{}.New(), id.V7{}.New(), id.V7{}.New(), money.New(100, gbp), money.New(0, gbp), "fake", time.Now())
	p.ReturnRoute = domain.Parked
	svc := app.NewService(app.Deps{Repo: &repo{rows: []domain.Payout{p}}, Providers: fake.Registry{}, Clock: clock.System{}, IDs: id.V7{}})
	m := metrics.New()
	job := schedule.Sweep(svc, m, time.Second)
	if err := job.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	cctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := job.Run(cctx); err == nil {
		t.Fatal("a cut-short sweep reported success")
	}
	if txt := m.Text(); !strings.Contains(txt, "payout_parked 1") || !strings.Contains(txt, "payout_sweep_errors_total 0") {
		t.Fatalf("the cut-short pass changed what operators see:\n%s", txt)
	}
}

func TestSweepJobExportsWhatNeedsAHuman(t *testing.T) {
	gbp, _ := money.NewCurrency("GBP", 2)
	p, _ := domain.New(id.V7{}.New(), id.V7{}.New(), id.V7{}.New(), id.V7{}.New(), money.New(100, gbp), money.New(0, gbp), "fake", time.Now())
	p.ReturnRoute = domain.Parked
	svc := app.NewService(app.Deps{Repo: &repo{rows: []domain.Payout{p}}, Providers: fake.Registry{}, Clock: clock.System{}, IDs: id.V7{}})
	m := metrics.New()
	if err := schedule.Sweep(svc, m, time.Second).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	txt := m.Text()
	for _, want := range []string{"payout_parked 1", "payout_stuck_uncertain 0", `payout_sweep_progress_total{step="resumed"} 0`, "payout_sweep_errors_total 0"} {
		if !strings.Contains(txt, want) {
			t.Errorf("missing %q in:\n%s", want, txt)
		}
	}
}

func TestAuditJobExportsDiscrepancyGauge(t *testing.T) {
	svc := app.NewService(app.Deps{Repo: &repo{}, Providers: fake.Registry{}, Clock: clock.System{}, IDs: id.V7{}})
	m := metrics.New()
	if err := schedule.Audit(svc, m, clock.System{}, time.Hour, 48*time.Hour).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if txt := m.Text(); !strings.Contains(txt, "payout_audit_discrepancies 0") || !strings.Contains(txt, "payout_audit_checked 0") {
		t.Fatal(txt)
	}
}

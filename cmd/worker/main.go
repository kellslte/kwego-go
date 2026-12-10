// Command worker runs the periodic jobs: the payout sweeper and the ledger audit.
// It also serves /metrics and /healthz on KWEGO_METRICS_ADDR (loopback by default).
// Alert rules for what it exports are in docs/operations.md.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kwegofx/kwegofx/internal/bootstrap"
	"github.com/kwegofx/kwegofx/internal/platform/clock"
	"github.com/kwegofx/kwegofx/internal/platform/httpx"
	"github.com/kwegofx/kwegofx/internal/platform/jobs"
	"github.com/kwegofx/kwegofx/internal/platform/logging"
	"github.com/kwegofx/kwegofx/internal/platform/metrics"
)

func main() {
	log, closeLog := logging.MustOpen("worker", os.Stdout)
	err := run(log)
	if err != nil {
		log.Error("worker stopped", "err", err)
	}
	_ = closeLog()
	if err != nil {
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	cfg, err := bootstrap.LoadConfig(os.Getenv)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	pool, err := pgxpool.New(ctx, cfg.DatabaseURL)
	if err != nil {
		return errors.New("cannot create the database pool")
	}
	defer bootstrap.ClosePool(pool, log, 5*time.Second) // after the jobs: see Runner.Grace
	if err := pool.Ping(ctx); err != nil {
		return errors.New("cannot reach the database")
	}

	clk := clock.System{}
	var ports bootstrap.Ports
	var coreJobs []jobs.Job
	var funding *bootstrap.Funding
	if len(cfg.EncryptionKeys) > 0 {
		core, err := bootstrap.BuildCore(ctx, pool, cfg, log, clk, bootstrap.CoreProviders{})
		if err != nil {
			return err
		}
		ports.Eligibility = core.PayoutEligibility()
		coreJobs = core.Jobs(cfg)
		if funding, err = bootstrap.BuildFunding(pool, cfg, core, log, clk); err != nil {
			return err
		}
		coreJobs = append(coreJobs, funding.Jobs(cfg)...)
	} else {
		log.Warn("KWEGO_ENCRYPTION_KEYS is not set: message relay, approval and KYC sweeps are off, and payouts fail closed")
	}
	payout, err := bootstrap.BuildPayout(pool, cfg, ports, log, clk)
	if err != nil {
		return err
	}
	if err := payout.Ready(ctx); err != nil {
		return err // refuse to run sweeps against a ledger that cannot take returns or fees; run cmd/provision
	}
	if err := funding.Ready(ctx); err != nil {
		return err // a payin must never wait on a missing clearing account; run cmd/provision
	}
	reg := metrics.New()

	mux := http.NewServeMux()
	mux.Handle("GET /metrics", reg.Handler())
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	srv := &http.Server{Addr: cfg.MetricsAddr, Handler: mux, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second}
	// Bind before any job starts: a taken port must refuse to start, not cancel a sweep mid-flight.
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", cfg.MetricsAddr)
	if err != nil {
		return fmt.Errorf("cannot listen on the metrics address: %w", err)
	}
	// The metrics server outlives the jobs, so the last runs' outcomes can still be scraped
	// while they drain; it stops once they have.
	// The jobs stop on a signal or when the metrics server fails. The latter cancels jobsCtx only:
	// signal handling stays in place, so an orchestrator's SIGTERM still drains rather than kills.
	jobsCtx, stopJobs := context.WithCancel(ctx)
	defer stopJobs()
	metricsCtx, stopMetrics := context.WithCancel(context.Background())
	defer stopMetrics()
	serveErr := make(chan error, 1)
	go func() {
		err := httpx.Serve(metricsCtx, srv, ln, 5*time.Second)
		switch {
		case err == nil:
		case metricsCtx.Err() != nil:
			// The jobs already stopped cleanly; a scrape still open at exit is not a crash.
			log.Warn("metrics server cut a slow scrape at shutdown", "err", err)
			err = nil
		default:
			log.Error("metrics server stopped", "err", err)
			err = errors.New("metrics server failed") // exit non-zero so a supervisor restarts and alerts
			stopJobs()
		}
		serveErr <- err
	}()
	// Never stop waiting while a claimed payout's provider call and record may still be running.
	grace := max(cfg.ShutdownGrace, payout.Service.DetachedStepBound()+5*time.Second)
	stopAnnounce := context.AfterFunc(ctx, func() {
		stop() // restore default signal handling: a second Ctrl-C / SIGTERM exits immediately
		log.Info("stopping: in-flight job runs finish their current step, no new run starts", "grace", grace.String())
	})
	defer stopAnnounce()

	log.Info("worker started", "sweep_every", cfg.SweepEvery.String(), "audit_every", cfg.AuditEvery.String(), "providers", len(cfg.Providers))
	drained := jobs.Runner{Log: log, Metrics: reg, Clock: clk, Grace: grace}.Run(jobsCtx, append(payout.Jobs(cfg, reg, clk), coreJobs...)...)
	stopMetrics()
	if err := <-serveErr; err != nil {
		return err
	}
	if !drained {
		return errors.New("job runs were still going when the shutdown grace ran out") // exit 1, as the api does
	}
	log.Info("worker stopped cleanly")
	return nil
}

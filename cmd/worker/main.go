// Command worker runs the periodic jobs: the payout sweeper and the ledger audit.
// It also serves /metrics and /healthz on KWEGO_METRICS_ADDR (loopback by default).
// Alert rules for what it exports are in docs/operations.md.
package main

import (
	"context"
	"errors"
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
	"github.com/kwegofx/kwegofx/internal/platform/jobs"
	"github.com/kwegofx/kwegofx/internal/platform/metrics"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if err := run(log); err != nil {
		log.Error("worker stopped", "err", err)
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
	defer pool.Close()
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
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdown)
	}()
	// Bind before any job starts: a taken port must refuse to start, not cancel a sweep mid-flight.
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", cfg.MetricsAddr)
	if err != nil {
		return errors.New("cannot listen on the metrics address")
	}
	serveErr := make(chan error, 1)
	go func() {
		if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
			log.Error("metrics server stopped", "err", err)
			serveErr <- errors.New("metrics server failed") // exit non-zero so a supervisor restarts and alerts
			stop()
		}
	}()

	log.Info("worker started", "sweep_every", cfg.SweepEvery.String(), "audit_every", cfg.AuditEvery.String(), "providers", len(cfg.Providers))
	jobs.Runner{Log: log, Metrics: reg, Clock: clk}.Run(ctx, append(payout.Jobs(cfg, reg, clk), coreJobs...)...)
	log.Info("worker stopped")
	select {
	case err := <-serveErr:
		return err
	default:
		return nil
	}
}

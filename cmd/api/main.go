// Command api serves HTTP: health checks and the provider webhook endpoint.
// Customer-facing handlers are driving adapters and arrive with the first use case
// that needs one (the payout request endpoint waits for the auth, quote and beneficiary contexts).
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kwegofx/kwegofx/internal/bootstrap"
	"github.com/kwegofx/kwegofx/internal/platform/clock"
	"github.com/kwegofx/kwegofx/internal/platform/problem"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if err := run(log); err != nil {
		log.Error("api stopped", "err", err)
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
	var ports bootstrap.Ports
	var funding *bootstrap.Funding
	if len(cfg.EncryptionKeys) > 0 {
		core, err := bootstrap.BuildCore(ctx, pool, cfg, log, clock.System{}, bootstrap.CoreProviders{})
		if err != nil {
			return err
		}
		ports.Eligibility = core.PayoutEligibility()
		if funding, err = bootstrap.BuildFunding(pool, cfg, core, log, clock.System{}); err != nil {
			return err
		}
	} else {
		log.Warn("KWEGO_ENCRYPTION_KEYS is not set: identity, compliance and eligibility are off, so payouts fail closed")
	}
	payout, err := bootstrap.BuildPayout(pool, cfg, ports, log, clock.System{})
	if err != nil {
		return err
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	// Readiness is "can serve traffic", which needs the database. Liveness (healthz) must not.
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		c, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		// Ready needs the database and the platform ledger accounts: an enabled provider with
		// missing accounts is not operationally ready (fails closed).
		if err := pool.Ping(c); err != nil || payout.Ready(c) != nil || funding.Ready(c) != nil {
			problem.Write(w, problem.New("not_ready", http.StatusServiceUnavailable, "The service is not ready"))
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	payout.Webhooks.Register(mux)
	funding.Register(mux)

	srv := &http.Server{
		Addr: cfg.APIAddr, Handler: mux,
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second,
		WriteTimeout: 30 * time.Second, IdleTimeout: 60 * time.Second,
	}
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdown)
	}()
	log.Info("api listening", "addr", cfg.APIAddr, "providers", len(cfg.Providers))
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

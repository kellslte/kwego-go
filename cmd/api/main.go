// Command api serves HTTP: health checks and the provider webhook endpoint.
// Customer-facing handlers are driving adapters and arrive with the first use case
// that needs one (the payout request endpoint waits for the auth, quote and beneficiary contexts).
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
	"sync/atomic"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kwegofx/kwegofx/internal/bootstrap"
	"github.com/kwegofx/kwegofx/internal/platform/clock"
	"github.com/kwegofx/kwegofx/internal/platform/httpx"
	"github.com/kwegofx/kwegofx/internal/platform/logging"
	"github.com/kwegofx/kwegofx/internal/platform/problem"
)

func main() {
	log, closeLog := logging.MustOpen("api", os.Stdout)
	err := run(log)
	if err != nil {
		log.Error("api stopped", "err", err)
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
	// Deferred first so it runs last: the pool closes only after the server has drained.
	defer bootstrap.ClosePool(pool, log, 5*time.Second)
	var ports bootstrap.Ports
	var funding *bootstrap.Funding
	var core *bootstrap.Core
	if len(cfg.EncryptionKeys) > 0 {
		core, err = bootstrap.BuildCore(ctx, pool, cfg, log, clock.System{}, bootstrap.CoreProviders{})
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

	// Graceful stop: on the first signal /readyz fails (so a load balancer stops sending traffic),
	// the server keeps serving for ShutdownDrain, then refuses new connections and gives
	// in-flight requests up to ShutdownGrace. A second signal kills the process at once.
	var draining atomic.Bool

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	// Readiness is "can serve traffic", which needs the database. Liveness (healthz) must not.
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		c, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		// Ready needs the database and the platform ledger accounts: an enabled provider with
		// missing accounts is not operationally ready (fails closed).
		if draining.Load() || pool.Ping(c) != nil || payout.Ready(c) != nil || funding.Ready(c) != nil {
			problem.Write(w, problem.New("not_ready", http.StatusServiceUnavailable, "The service is not ready"))
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	payout.Webhooks.Register(mux)
	funding.Register(mux)
	core.RegisterCustomerAPI(mux, log)

	srv := &http.Server{
		Addr:              cfg.APIAddr,
		Handler:           httpx.ClientSource(cfg.TrustedProxies, closeWhileDraining(mux, &draining)),
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second,
		WriteTimeout: 30 * time.Second, IdleTimeout: 60 * time.Second,
	}
	shutdown, beginShutdown := context.WithCancel(context.Background())
	defer beginShutdown()
	stopDrain := context.AfterFunc(ctx, func() {
		stop() // restore default signal handling: a second Ctrl-C / SIGTERM exits immediately
		draining.Store(true)
		log.Info("stop signal received; draining", "drain", cfg.ShutdownDrain.String(), "grace", cfg.ShutdownGrace.String())
		time.Sleep(cfg.ShutdownDrain)
		beginShutdown()
	})
	defer stopDrain() // a run that ends on its own (listen failure) is not a shutdown to announce
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", cfg.APIAddr)
	if err != nil {
		return fmt.Errorf("cannot listen on the api address: %w", err)
	}
	log.Info("api listening", "addr", cfg.APIAddr, "providers", len(cfg.Providers))
	if err := httpx.Serve(shutdown, srv, ln, cfg.ShutdownGrace); err != nil {
		return err
	}
	log.Info("api stopped cleanly")
	return nil
}

// closeWhileDraining answers each request that arrives while draining with "Connection: close",
// so a client or load balancer reconnects elsewhere instead of racing the close of an idle
// keep-alive connection later. Not SetKeepAlivesEnabled: it closes every idle connection at
// once, mid-drain. Not a ResponseWriter wrapper: it hides net/http's MaxBytesReader hook.
// ponytail: a request already running at the signal keeps its connection; Shutdown closes it.
func closeWhileDraining(next http.Handler, draining *atomic.Bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if draining.Load() {
			w.Header().Set("Connection", "close")
		}
		next.ServeHTTP(w, r)
	})
}

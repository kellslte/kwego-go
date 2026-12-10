// Command provision opens the platform ledger accounts (in-flight, suspense, fee revenue,
// one clearing account per enabled provider) for every configured payout currency.
// It is idempotent: run it after migrate and whenever a provider or currency is added.
package main

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kwegofx/kwegofx/internal/bootstrap"
	"github.com/kwegofx/kwegofx/internal/platform/clock"
	"github.com/kwegofx/kwegofx/internal/platform/logging"
)

func main() {
	log, closeLog := logging.MustOpen("provision", os.Stdout)
	err := run(log)
	if err != nil {
		log.Error("provision failed", "err", err)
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
	defer pool.Close()
	p, err := bootstrap.BuildPayout(pool, cfg, bootstrap.Ports{}, log, clock.System{})
	if err != nil {
		return err
	}
	if err := p.Provision(ctx); err != nil {
		return err
	}
	if cfg.Vendors.ClearJunction != nil {
		if err := bootstrap.ProvisionFunding(ctx, pool); err != nil {
			return err
		}
	}
	log.Info("platform accounts provisioned", "currencies", len(cfg.Currencies), "providers", len(cfg.Providers))
	return nil
}

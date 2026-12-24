// Command migrate applies pending SQL migrations to KWEGO_DATABASE_URL.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/kwegofx/kwegofx/db"
	"github.com/kwegofx/kwegofx/internal/platform/logging"
)

func main() {
	log, closeLog := logging.MustOpen("migrate", os.Stdout)
	url := os.Getenv("KWEGO_DATABASE_URL")
	if url == "" {
		log.Error("KWEGO_DATABASE_URL is required")
		_ = closeLog()
		os.Exit(2) // a usage error, told apart from a failed migration
	}
	err := run(log, url)
	if err != nil {
		log.Error("migrate failed", "err", err)
	}
	_ = closeLog()
	if err != nil {
		os.Exit(1)
	}
}

func run(log *slog.Logger, url string) error {
	// A stop signal cancels the statement in progress; the migration's transaction rolls back.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	context.AfterFunc(ctx, stop) // after the first signal, a second one exits at once
	conn, err := pgx.Connect(ctx, url)
	if err != nil {
		// A dial or auth failure (ConnectError) names host, user and database, never the password,
		// and says why. A malformed URL is reported without its text: pgx masks passwords there only
		// on a best-effort basis.
		if _, ok := errors.AsType[*pgconn.ConnectError](err); ok {
			return fmt.Errorf("cannot connect to the database: %w", err)
		}
		return errors.New("cannot connect to the database: KWEGO_DATABASE_URL is not a valid connection string")
	}
	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()
	if err := db.Migrate(ctx, conn); err != nil {
		return err
	}
	log.Info("migrations applied")
	return nil
}

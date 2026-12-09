// Command migrate applies pending SQL migrations to KWEGO_DATABASE_URL.
package main

import (
	"context"
	"log/slog"
	"os"

	"github.com/jackc/pgx/v5"

	"github.com/kwegofx/kwegofx/db"
)

func main() {
	url := os.Getenv("KWEGO_DATABASE_URL")
	if url == "" {
		slog.Error("KWEGO_DATABASE_URL is required")
		os.Exit(2)
	}
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, url)
	if err != nil {
		slog.Error("connect failed", "err", err)
		os.Exit(1)
	}
	defer func() { _ = conn.Close(ctx) }()
	if err := db.Migrate(ctx, conn); err != nil {
		slog.Error("migrate failed", "err", err)
		os.Exit(1)
	}
	slog.Info("migrations applied")
}

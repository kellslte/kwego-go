// Command worker will run the outbox relay, scheduled jobs and reconciliation
// (see spec §8.5). It is an empty, deployable shell until the first job exists.
package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	log.Info("worker started; no jobs registered")
	<-ctx.Done()
	log.Info("worker stopped")
}

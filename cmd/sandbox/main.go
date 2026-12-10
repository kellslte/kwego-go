// Command sandbox runs the local fake payout provider (see internal/payout/adapters/provider/httpprovider/sandbox).
// It exists so a developer can run api and worker against a provider without any
// credentials. It moves no money. Never deploy it.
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

	"github.com/kwegofx/kwegofx/internal/payout/adapters/provider/httpprovider/sandbox"
	"github.com/kwegofx/kwegofx/internal/platform/httpx"
	"github.com/kwegofx/kwegofx/internal/platform/logging"
)

func main() {
	log, closeLog := logging.MustOpen("sandbox", os.Stdout)
	err := run(log)
	if err != nil {
		log.Error("sandbox stopped", "err", err)
	}
	_ = closeLog()
	if err != nil {
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	secret := os.Getenv("KWEGO_SANDBOX_SECRET")
	if len(secret) < 16 {
		return errors.New("KWEGO_SANDBOX_SECRET must be at least 16 characters")
	}
	addr := os.Getenv("KWEGO_SANDBOX_ADDR")
	if addr == "" {
		addr = "127.0.0.1:9090"
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	context.AfterFunc(ctx, stop) // after the first signal, a second one exits at once
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", addr)
	if err != nil {
		return fmt.Errorf("cannot listen on the sandbox address: %w", err)
	}
	srv := &http.Server{Addr: addr, Handler: sandbox.New("kwego", []byte(secret)), ReadHeaderTimeout: 5 * time.Second}
	log.Info("sandbox provider listening; it moves no money", "addr", addr)
	return httpx.Serve(ctx, srv, ln, 5*time.Second)
}

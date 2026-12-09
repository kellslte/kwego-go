// Command sandbox runs the local fake payout provider (see internal/payout/adapters/provider/httpprovider/sandbox).
// It exists so a developer can run api and worker against a provider without any
// credentials. It moves no money. Never deploy it.
package main

import (
	"log/slog"
	"net/http"
	"os"
	"time"

	"github.com/kwegofx/kwegofx/internal/payout/adapters/provider/httpprovider/sandbox"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	secret := os.Getenv("KWEGO_SANDBOX_SECRET")
	if len(secret) < 16 {
		log.Error("KWEGO_SANDBOX_SECRET must be at least 16 characters")
		os.Exit(1)
	}
	addr := os.Getenv("KWEGO_SANDBOX_ADDR")
	if addr == "" {
		addr = "127.0.0.1:9090"
	}
	srv := &http.Server{Addr: addr, Handler: sandbox.New("kwego", []byte(secret)), ReadHeaderTimeout: 5 * time.Second}
	log.Info("sandbox provider listening; it moves no money", "addr", addr)
	if err := srv.ListenAndServe(); err != nil {
		log.Error("sandbox stopped", "err", err)
		os.Exit(1)
	}
}

package bootstrap

import (
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// ClosePool closes the pool at exit, waiting at most d for borrowed connections to come back.
// pool.Close alone waits for ever; a request or job run that outlived its shutdown grace and
// ignores its cancelled context must not hold the process past the orchestrator's kill timeout.
func ClosePool(pool *pgxpool.Pool, log *slog.Logger, d time.Duration) {
	closed := make(chan struct{})
	go func() { pool.Close(); close(closed) }()
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-closed:
	case <-t.C:
		log.Warn("database pool still busy at exit; leaving it to the process end", "waited", d.String())
	}
}

package httpx

import (
	"context"
	"errors"
	"net"
	"net/http"
	"time"
)

// Serve runs srv on ln until ctx is cancelled, then shuts it down gracefully: new connections
// are refused, idle ones closed, and in-flight requests get up to grace to complete. When they
// do, Serve returns nil after they have finished, so the caller may close the database pool.
// When the grace runs out, the remaining connections are cut (cancelling those requests'
// contexts) and Serve returns an error at once, without waiting for those handlers to return.
//
// A listener error other than a normal close is returned as is.
func Serve(ctx context.Context, srv *http.Server, ln net.Listener, grace time.Duration) error {
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(ln) }()
	select {
	case err := <-serveErr:
		return err // failed before any shutdown was asked for
	case <-ctx.Done():
	}
	sctx, cancel := context.WithTimeout(context.Background(), grace)
	defer cancel()
	err := srv.Shutdown(sctx)
	if err != nil {
		_ = srv.Close() // grace spent: cut the remaining connections (their request contexts end)
	}
	if serr := <-serveErr; !errors.Is(serr, http.ErrServerClosed) {
		return serr
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return errors.New("shutdown grace elapsed with requests still in flight")
	}
	return err
}

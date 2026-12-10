package httpx

import (
	"context"
	"io"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func listen(t *testing.T) net.Listener {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return ln
}

func get(ln net.Listener) (*http.Response, error) {
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://"+ln.Addr().String(), nil)
	if err != nil {
		return nil, err
	}
	return http.DefaultClient.Do(req)
}

func TestServeReturnsOnlyAfterInFlightRequestsFinish(t *testing.T) {
	inHandler, release := make(chan struct{}), make(chan struct{})
	var finished atomic.Bool
	srv := &http.Server{ReadHeaderTimeout: time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(inHandler)
		<-release
		finished.Store(true)
		_, _ = io.WriteString(w, "done")
	})}
	ln := listen(t)
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- Serve(ctx, srv, ln, 5*time.Second) }()

	body := make(chan string, 1)
	go func() {
		resp, err := get(ln)
		if err != nil {
			body <- err.Error()
			return
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		body <- string(b)
	}()
	<-inHandler
	cancel()
	select {
	case err := <-served:
		t.Fatalf("Serve returned while a request was in flight: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	if err := <-served; err != nil {
		t.Fatal(err)
	}
	if !finished.Load() || <-body != "done" {
		t.Fatal("the in-flight request did not complete")
	}
}

func TestServeCutsRequestsThatOutlastGrace(t *testing.T) {
	inHandler := make(chan struct{})
	srv := &http.Server{ReadHeaderTimeout: time.Second, Handler: http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		close(inHandler)
		<-r.Context().Done() // ends only when the connection is cut
	})}
	ln := listen(t)
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- Serve(ctx, srv, ln, 20*time.Millisecond) }()
	go func() {
		if resp, err := get(ln); err == nil {
			_ = resp.Body.Close()
		}
	}()
	<-inHandler
	cancel()
	select {
	case err := <-served:
		if err == nil || !strings.Contains(err.Error(), "grace") {
			t.Fatalf("want a grace-elapsed error, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return after the grace period")
	}
}

func TestServeReportsAListenerFailure(t *testing.T) {
	ln := listen(t)
	_ = ln.Close()
	srv := &http.Server{ReadHeaderTimeout: time.Second}
	if err := Serve(context.Background(), srv, ln, time.Second); err == nil {
		t.Fatal("a closed listener was not reported")
	}
}

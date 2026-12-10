package main

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestDrainingClosesKeepAliveConnections(t *testing.T) {
	var draining atomic.Bool
	srv := httptest.NewServer(closeWhileDraining(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}), &draining))
	defer srv.Close()
	closes := func() bool {
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL, nil)
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.Close
	}
	if closes() {
		t.Fatal("closed while not draining")
	}
	draining.Store(true)
	if !closes() {
		t.Fatal("kept alive while draining")
	}
}

package main

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/http"
	"testing"
	"time"

	"skein-api/internal/auth"
	"skein-api/internal/mcpentry"
)

// TestMCPListener_DNSRebindingProtection — matrix row 23 (D6): the listener's
// server (mcpentry.NewServer) on a real 127.0.0.1 socket, with a valid key:
// a Host that is neither localhost nor a loopback address gets the SDK's 403;
// with localhost in any case, with or without a port, and with the loopback
// addresses initialize is served with 200. The SDK decides by the connection's local address, which only the
// assembled server supplies.
func TestMCPListener_DNSRebindingProtection(t *testing.T) {
	s := newWiringStack(t)
	srv := mcpentry.NewServer(s.mcpRouter, mcpentry.NewInflight())
	ln, err := mcpentry.Bind("127.0.0.1:0")
	if err != nil {
		t.Fatalf("Bind: %v", err)
	}
	served := make(chan error, 1)
	go func() { served <- srv.HTTP.Serve(ln) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.HTTP.Shutdown(ctx)
		if err := <-served; err != nil && !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("Serve: %v", err)
		}
	})
	_, port, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}

	initialize := jsonRPC(t, "initialize", initializeParams("2025-06-18"))
	post := func(host string) int {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, "http://"+ln.Addr().String()+"/mcp", bytes.NewReader(initialize))
		if err != nil {
			t.Fatal(err)
		}
		req.Host = host
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set(auth.HeaderAPIKey, s.key)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST /mcp with Host %q: %v", host, err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}

	if got := post("evil.example"); got != http.StatusForbidden {
		t.Errorf("Host evil.example = %d, want 403", got)
	}
	for _, host := range []string{"localhost", "LOCALHOST:5104", "127.0.0.1:" + port, "[::1]"} {
		if got := post(host); got != http.StatusOK {
			t.Errorf("Host %q = %d, want initialize served with 200", host, got)
		}
	}
}

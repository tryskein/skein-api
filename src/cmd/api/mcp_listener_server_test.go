package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"skein-api/internal/config"
	"skein-api/internal/mcp"
	"skein-api/internal/mcpentry"
	"skein-api/internal/publicapi"
)

// publicWriteWindow is the effective write window of the public API server
// with the default operation deadline: publicapi.WriteTimeout of the value
// config.Load gives SKEIN_PUBLIC_API_WRITE_TIMEOUT when it is unset.
func publicWriteWindow(t *testing.T) time.Duration {
	t.Helper()
	t.Setenv("DATABASE_URL", "postgres://unused@127.0.0.1:1/unused")
	t.Setenv("SKEIN_INTERNAL_SECRET", wiringInternalSecret)
	t.Setenv("SKEIN_AGENT_PUBLIC_URL", "http://skein-window.test")
	t.Setenv("ENVIRONMENT", "development")
	t.Setenv("SKEIN_PUBLIC_API_WRITE_TIMEOUT", "")
	if err := os.Unsetenv("SKEIN_PUBLIC_API_WRITE_TIMEOUT"); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	return publicapi.WriteTimeout(cfg.PublicAPIWriteTimeout)
}

// TestMCPListenerServer_GETStreamOutlivesThePublicWriteWindow — matrix row 24
// (INV-6, SC-006, US-4, INV-8), in a synctest bubble: the server main() builds
// for the MCP listener (mcpListenerServer, with the drain hook it registers)
// serves the MCP handler with a short heartbeat on a net.Pipe listener. The
// GET stream still gets heartbeats after virtual time passed the public
// server's write window, and the server has not closed it. Stop with the
// listener's share of the shutdown budget then ends the stream cleanly on the
// client side (the body reaches EOF, no read error) and returns Stopped well
// before its deadline: the drain hook, not Close at the deadline, ended it.
func TestMCPListenerServer_GETStreamOutlivesThePublicWriteWindow(t *testing.T) {
	const heartbeat = time.Second
	window := publicWriteWindow(t)
	stopBudget := shutdownTimeout - mcpentry.HandlerExitGrace

	synctest.Test(t, func(t *testing.T) {
		handler, drain := mcp.Setup(nil, heartbeat, nil)
		inflight := mcpentry.NewInflight()
		srv := mcpListenerServer(servingRouters{mcp: handler, inflight: inflight, drainMCPStreams: drain}, "0")
		if srv.HTTP.WriteTimeout != 0 {
			t.Errorf("the listener's WriteTimeout = %v, want none", srv.HTTP.WriteTimeout)
		}
		ln := newStartLn()
		served := make(chan error, 1)
		go func() { served <- srv.HTTP.Serve(ln) }()
		tr := &http.Transport{DialContext: ln.dial}
		client := &http.Client{Transport: tr}

		var (
			mu        sync.Mutex
			lastPing  time.Time
			readErr   error
			streamEnd = make(chan struct{})
			stream    *http.Response
		)
		// Unconditional release, whatever assertion stops the test: the
		// stream, the client's connections, the server and its listener.
		t.Cleanup(func() {
			if stream != nil {
				_ = stream.Body.Close()
			}
			tr.CloseIdleConnections()
			_ = srv.HTTP.Close()
			_ = ln.Close()
			<-served
		})

		post := func(session, body string) *http.Response {
			t.Helper()
			req, err := http.NewRequest(http.MethodPost, "http://pipe/mcp", strings.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			if session != "" {
				req.Header.Set("Mcp-Session-Id", session)
			}
			resp, err := client.Do(req)
			if err != nil {
				t.Fatalf("POST: %v", err)
			}
			_ = resp.Body.Close()
			return resp
		}
		init := post("", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18",`+
			`"capabilities":{},"clientInfo":{"name":"listener-server-test","version":"1"}}}`)
		sid := init.Header.Get("Mcp-Session-Id")
		if init.StatusCode != http.StatusOK || sid == "" {
			t.Fatalf("initialize = %d, session %q", init.StatusCode, sid)
		}
		post(sid, `{"jsonrpc":"2.0","method":"notifications/initialized"}`)

		req, err := http.NewRequest(http.MethodGet, "http://pipe/mcp", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Accept", "text/event-stream")
		req.Header.Set("Mcp-Session-Id", sid)
		stream, err = client.Do(req)
		if err != nil {
			t.Fatalf("GET stream: %v", err)
		}
		if stream.StatusCode != http.StatusOK {
			t.Fatalf("GET stream = %d, want 200", stream.StatusCode)
		}
		start := time.Now()
		go func() {
			defer close(streamEnd)
			scanner := bufio.NewScanner(stream.Body)
			for scanner.Scan() {
				payload, ok := strings.CutPrefix(scanner.Text(), "data: ")
				if !ok {
					continue
				}
				var frame struct {
					Method string `json:"method"`
				}
				if json.Unmarshal([]byte(payload), &frame) == nil && frame.Method == "ping" {
					mu.Lock()
					lastPing = time.Now()
					mu.Unlock()
				}
			}
			mu.Lock()
			readErr = scanner.Err()
			mu.Unlock()
		}()

		time.Sleep(window + 2*heartbeat)
		synctest.Wait()
		mu.Lock()
		got := lastPing
		mu.Unlock()
		if !got.After(start.Add(window)) {
			t.Errorf("last heartbeat %v after the stream opened, want after the public write window %v", got.Sub(start), window)
		}
		select {
		case <-streamEnd:
			t.Fatalf("the server closed the GET stream before Stop")
		default:
		}

		ctx, cancel := context.WithTimeout(context.Background(), stopBudget)
		defer cancel()
		stopStart := time.Now()
		if res := srv.Stop(ctx); res != mcpentry.Stopped {
			t.Errorf("Stop = %v, want Stopped", res)
		}
		if elapsed := time.Since(stopStart); elapsed >= stopBudget {
			t.Errorf("Stop took %v, the whole budget %v: the open stream held Shutdown until its deadline", elapsed, stopBudget)
		}
		synctest.Wait()
		select {
		case <-streamEnd:
		default:
			t.Fatalf("the GET stream is still open on the client side after Stop")
		}
		mu.Lock()
		gotErr := readErr
		mu.Unlock()
		if gotErr != nil {
			t.Errorf("the GET stream ended with a read error %v, want a clean end of the body", gotErr)
		}
		if err := <-served; !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("Serve = %v, want http.ErrServerClosed", err)
		}
		served <- http.ErrServerClosed // for the cleanup's receive
	})
}

// TestMCPListenerServer_StopClosesTheGateOfTheBuiltRouter — the listener as
// main() assembles it from buildRouter: mcpListenerServer serves on the port
// it is given, and its Stop closes the admission gate the built router
// admits through, so the router answers 503 afterwards.
func TestMCPListenerServer_StopClosesTheGateOfTheBuiltRouter(t *testing.T) {
	routers := buildListenerRouters(t, lazyPool(t), "https://skein-mcp.test", nil)
	srv := mcpListenerServer(routers, "5104")
	if srv.HTTP.Addr != ":5104" {
		t.Errorf("Addr = %q, want :5104", srv.HTTP.Addr)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if res := srv.Stop(ctx); res != mcpentry.Stopped {
		t.Fatalf("Stop = %v, want Stopped", res)
	}
	rec := httptest.NewRecorder()
	routers.mcp.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/mcp", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("POST /mcp after Stop = %d, want 503: Stop closed another gate than the router's", rec.Code)
	}
}

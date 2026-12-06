package main

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"skein-api/internal/mcpentry"
)

// stoppedServer is one HTTP server stopServers shuts down besides the
// internal one.
type stoppedServer struct {
	name string
	srv  mcpentry.Stopper
}

// mcpListenerStop is the MCP listener as stopServers stops it: its server
// and its admission gate.
type mcpListenerStop struct {
	srv  mcpentry.Stopper
	gate *mcpentry.Inflight
}

// shutdownResult is the outcome of stopServers; main turns it into the
// process's exit.
type shutdownResult int

const (
	// shutdownClean — every server stopped; teardown ran.
	shutdownClean shutdownResult = iota
	// shutdownInternalError — Shutdown of the internal server failed;
	// teardown still ran, the process exits 1.
	shutdownInternalError
	// shutdownHandlersRunning — handlers of the MCP listener did not return
	// in time; teardown did NOT run (the pool and the workers stay up under
	// them), the process exits 1.
	shutdownHandlersRunning
)

// httpShutdownBudget is the deadline of Shutdown of every HTTP server: the
// process's shutdown budget minus the MCP listener's handler-exit grace, so
// the grace is spent inside shutdownTimeout and never on top of it.
const httpShutdownBudget = shutdownTimeout - mcpentry.HandlerExitGrace

// stopServers shuts the HTTP servers down and then runs teardown, or not.
//
// Every server — internal, others, the MCP listener (optional) — is shut
// down at once, in one context with the deadline httpShutdownBudget from
// now. The MCP listener is stopped by mcpentry.Stop: after its budget it
// closes admission and connections and waits for its handlers at most
// mcpentry.HandlerExitGrace. On both branches — clean, and Shutdown of the
// internal server failing — stopServers waits for every server, the MCP
// listener included, before deciding on teardown:
//
//   - MCP handlers still running → no teardown, shutdownHandlersRunning;
//   - Shutdown of the internal server failed → teardown, shutdownInternalError;
//   - otherwise → teardown, shutdownClean.
//
// teardown stops the background work; it is never called while a handler of
// the MCP listener runs. stopServers does not exit the process. Its waits use
// only the standard library's contexts and timers.
func stopServers(internal mcpentry.Stopper, others []stoppedServer, mcp *mcpListenerStop, teardown func()) shutdownResult {
	shutdownCtx, cancel := context.WithTimeout(context.Background(), httpShutdownBudget)
	defer cancel()

	var wg sync.WaitGroup
	for _, s := range others {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := s.srv.Shutdown(shutdownCtx); err != nil {
				slog.Error(s.name+" shutdown error", "error", err.Error())
			}
		}()
	}

	mcpResult := mcpentry.Stopped
	if mcp != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			mcpResult = mcpentry.Stop(shutdownCtx, mcp.srv, mcp.gate)
		}()
	}

	internalErr := internal.Shutdown(shutdownCtx)
	if internalErr != nil {
		slog.Error("HTTP server shutdown error", "error", internalErr.Error())
	}
	wg.Wait()

	if mcpResult == mcpentry.HandlersRunning {
		slog.Error("MCP listener handlers did not return; skipping teardown",
			"grace", mcpentry.HandlerExitGrace.String(),
			"budget", (httpShutdownBudget + mcpentry.HandlerExitGrace).Round(time.Second).String(),
		)
		return shutdownHandlersRunning
	}
	teardown()
	if internalErr != nil {
		return shutdownInternalError
	}
	return shutdownClean
}

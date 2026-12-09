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

// stopServers shuts the HTTP servers down and then runs teardown, or not,
// within shutdownTimeout from now; see stopServersBy.
func stopServers(internal mcpentry.Stopper, others []stoppedServer, mcp *mcpListenerStop, teardown func()) shutdownResult {
	return stopServersBy(time.Now().Add(shutdownTimeout), internal, others, mcp, teardown)
}

// stopServersBy shuts the HTTP servers down and then runs teardown, or not.
// deadline is absolute, fixed once on entry: stopServersBy decides by it
// whatever its servers do.
//
// Every server — internal, others, the MCP listener (optional) — is shut
// down at once, in one context whose deadline is deadline minus
// mcpentry.HandlerExitGrace. The MCP listener is stopped by mcpentry.Stop:
// after that context it closes admission and connections and waits for its
// handlers until deadline, closing the connections included. stopServersBy
// waits for every server; for the MCP listener no longer than deadline — a
// stop not confirmed by then counts as handlers still running. Then:
//
//   - MCP handlers still running, or their stop unconfirmed → no teardown,
//     shutdownHandlersRunning;
//   - Shutdown of the internal server failed → teardown, shutdownInternalError;
//   - otherwise → teardown, shutdownClean.
//
// teardown stops the background work; it is never called while a handler of
// the MCP listener may run, and it is the only step that may end after
// deadline. stopServersBy does not exit the process. Its waits use only the
// standard library's contexts and timers.
func stopServersBy(deadline time.Time, internal mcpentry.Stopper, others []stoppedServer, mcp *mcpListenerStop, teardown func()) shutdownResult {
	shutdownCtx, cancel := context.WithDeadline(context.Background(), deadline.Add(-mcpentry.HandlerExitGrace))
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

	// Buffered: a Stop that outlives deadline still finishes its send.
	mcpDone := make(chan mcpentry.StopResult, 1)
	if mcp != nil {
		go func() { mcpDone <- mcpentry.Stop(shutdownCtx, mcp.srv, mcp.gate) }()
	}

	internalErr := internal.Shutdown(shutdownCtx)
	if internalErr != nil {
		slog.Error("HTTP server shutdown error", "error", internalErr.Error())
	}
	wg.Wait()

	if mcp != nil {
		exit := time.NewTimer(time.Until(deadline))
		defer exit.Stop()
		select {
		case result := <-mcpDone:
			if result == mcpentry.HandlersRunning {
				slog.Error("MCP listener handlers did not return; skipping teardown",
					"grace", mcpentry.HandlerExitGrace.String())
				return shutdownHandlersRunning
			}
		case <-exit.C:
			slog.Error("MCP listener stop not confirmed by the shutdown deadline; skipping teardown",
				"grace", mcpentry.HandlerExitGrace.String())
			return shutdownHandlersRunning
		}
	}
	teardown()
	if internalErr != nil {
		return shutdownInternalError
	}
	return shutdownClean
}

// importStopBudget bounds the stop of the import executors at the start of
// shutdown: each live import is cancelled and ended by its own executor
// within imports.TerminalizeBudget, and the stop waits for them no longer
// than this. It precedes stopServers, so it adds to the worst case of the
// shutdown chain (see shutdownTimeout).
const importStopBudget = 5 * time.Second

// importStopper is the import executor as afterSignal stops it.
type importStopper interface {
	Stop(ctx context.Context) error
}

// afterSignal is the sequence main runs once the shutdown signal arrives.
// The import executors stop first (INV-20): the admission of import calls
// closes and every live import is ended by its executor, within
// importStopBudget, while the servers and the pool still serve it. Then
// stopServers shuts the servers down and runs teardown.
func afterSignal(imp importStopper, internal mcpentry.Stopper, others []stoppedServer, mcp *mcpListenerStop, teardown func()) shutdownResult {
	ctx, cancel := context.WithTimeout(context.Background(), importStopBudget)
	if err := imp.Stop(ctx); err != nil {
		slog.Error("import executors did not stop within their budget; the janitor ends their imports",
			"budget", importStopBudget.String(), "error", err.Error())
	}
	cancel()
	return stopServers(internal, others, mcp, teardown)
}

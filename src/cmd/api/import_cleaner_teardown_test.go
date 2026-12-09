package main

import (
	"testing"
	"time"
)

// TestRunTeardown_WaitsForTheImportSweeper: the teardown does not return
// while the import sweeper is still in a pass, and returns once it has
// ended, well before the runner ceiling.
func TestRunTeardown_WaitsForTheImportSweeper(t *testing.T) {
	prev := runnerShutdownTimeout
	runnerShutdownTimeout = 5 * time.Second
	t.Cleanup(func() { runnerShutdownTimeout = prev })

	closed := make(chan struct{})
	close(closed)
	sweeperDone := make(chan struct{})
	const pass = 200 * time.Millisecond
	go func() {
		time.Sleep(pass)
		close(sweeperDone)
	}()

	start := time.Now()
	runTeardown(teardownDeps{
		stopWorker:        func() {},
		pushRunnerDone:    closed,
		cleanupDone:       closed,
		nudgeDone:         closed,
		importJanitorDone: closed,
		importCleanerDone: sweeperDone,
	})
	elapsed := time.Since(start)

	if elapsed < pass {
		t.Errorf("the teardown returned after %v, before the import sweeper ended (%v)", elapsed, pass)
	}
	if elapsed >= runnerShutdownTimeout {
		t.Errorf("the teardown took %v: it waited for the ceiling, not for the sweeper", elapsed)
	}
}

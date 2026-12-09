package main

import (
	"testing"
	"time"
)

// TestRunTeardown_WaitsForTheImportSweeper: the teardown waits for the
// import sweeper, does not return while the sweeper is still in a pass, and
// returns once it has ended, not at the runner ceiling.
func TestRunTeardown_WaitsForTheImportSweeper(t *testing.T) {
	prevCeiling, prevSeam := runnerShutdownTimeout, awaitRunnerSeam
	// A ceiling the test never reaches: the teardown can only return by
	// the end of the sweeper.
	runnerShutdownTimeout = time.Hour
	waiting := make(chan struct{})
	awaitRunnerSeam = func(name string) {
		if name == "import sweeper" {
			close(waiting)
		}
	}
	t.Cleanup(func() { runnerShutdownTimeout, awaitRunnerSeam = prevCeiling, prevSeam })

	closed := make(chan struct{})
	close(closed)
	sweeperDone := make(chan struct{})
	returned := make(chan struct{})
	go func() {
		defer close(returned)
		runTeardown(teardownDeps{
			stopWorker:        func() {},
			pushRunnerDone:    closed,
			cleanupDone:       closed,
			nudgeDone:         closed,
			importJanitorDone: closed,
			importCleanerDone: sweeperDone,
		})
	}()

	select {
	case <-waiting:
	case <-returned:
		close(sweeperDone)
		t.Fatal("the teardown returned without waiting for the import sweeper")
	case <-time.After(30 * time.Second):
		close(sweeperDone)
		t.Fatal("the teardown did not start to wait for the import sweeper")
	}
	select {
	case <-returned:
		t.Fatal("the teardown returned while the import sweeper was in a pass")
	default:
	}
	close(sweeperDone)
	select {
	case <-returned:
	case <-time.After(30 * time.Second):
		t.Fatal("the teardown did not return after the import sweeper ended")
	}
}

package main

import (
	"testing"
	"time"
)

// TestRunTeardown_WaitsForTheImportSweeper: the teardown waits for each
// background runner of the imports (the sweeper and the janitor of lost
// imports), does not return (and so does not close the pool) while the
// runner is still in a pass, and returns once it has ended, not at the
// runner ceiling.
func TestRunTeardown_WaitsForTheImportSweeper(t *testing.T) {
	for _, runner := range []string{"import sweeper", "import janitor"} {
		t.Run(runner, func(t *testing.T) {
			prevCeiling, prevSeam := runnerShutdownTimeout, awaitRunnerSeam
			// A ceiling the test never reaches: the teardown can only
			// return by the end of the runner.
			runnerShutdownTimeout = time.Hour
			waiting := make(chan struct{})
			awaitRunnerSeam = func(name string) {
				if name == runner {
					close(waiting)
				}
			}
			t.Cleanup(func() { runnerShutdownTimeout, awaitRunnerSeam = prevCeiling, prevSeam })

			closed := make(chan struct{})
			close(closed)
			runnerDone := make(chan struct{})
			deps := teardownDeps{
				stopWorker:        func() {},
				pushRunnerDone:    closed,
				cleanupDone:       closed,
				nudgeDone:         closed,
				importJanitorDone: closed,
				importCleanerDone: closed,
			}
			if runner == "import sweeper" {
				deps.importCleanerDone = runnerDone
			} else {
				deps.importJanitorDone = runnerDone
			}
			returned := make(chan struct{})
			go func() {
				defer close(returned)
				runTeardown(deps)
			}()

			select {
			case <-waiting:
			case <-returned:
				close(runnerDone)
				t.Fatalf("the teardown returned without waiting for the %s", runner)
			case <-time.After(30 * time.Second):
				close(runnerDone)
				t.Fatalf("the teardown did not start to wait for the %s", runner)
			}
			select {
			case <-returned:
				t.Fatalf("the teardown returned while the %s was in a pass", runner)
			default:
			}
			close(runnerDone)
			select {
			case <-returned:
			case <-time.After(30 * time.Second):
				t.Fatalf("the teardown did not return after the %s ended", runner)
			}
		})
	}
}

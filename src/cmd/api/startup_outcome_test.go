package main

import (
	"context"
	"errors"
	"testing"
)

// TestWaitOutcome_ServerErrorWinsOverASimultaneousSignal — when a server's
// error is already in the channel and the stop signal has arrived too, the
// outcome is the error: the process exits non-zero instead of stopping
// cleanly over a dead server. Both inputs are ready before waitOutcome runs;
// select would pick either at random, so the check repeats.
func TestWaitOutcome_ServerErrorWinsOverASimultaneousSignal(t *testing.T) {
	serveErr := errors.New("MCP listener: accept: too many open files")
	for i := range 200 {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		errs := make(chan error, 1)
		errs <- serveErr
		if out := waitOutcome(ctx, errs); !errors.Is(out.err, serveErr) {
			t.Fatalf("attempt %d: waitOutcome = %v, want the server error", i, out.err)
		}
	}
}

// TestWaitOutcome_SignalWithoutError — the stop signal alone is a clean
// outcome.
func TestWaitOutcome_SignalWithoutError(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if out := waitOutcome(ctx, make(chan error, 1)); out.err != nil {
		t.Fatalf("waitOutcome = %v, want no error", out.err)
	}
}

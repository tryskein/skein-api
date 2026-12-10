package imports

import (
	"context"
	"errors"
	"testing"
	"time"
)

// TestSweepSteps_BacklogLeavesTheLaterSteps: a step with an endless backlog
// runs until the context of its share of the pass ends — it waits for that
// end — and the steps after it still run, each within a share of what is
// left; the failure of the cut step is reported as it was.
func TestSweepSteps_BacklogLeavesTheLaterSteps(t *testing.T) {
	const budget = 3 * time.Minute
	clock := &handClock{}
	errCut := errors.New("the backlog step was cut by its share")
	started := make(chan struct{})
	backlog := sweepStep{name: "backlog", run: func(ctx context.Context) (int, error) {
		closeOnce(started)
		// Synchronized on its own end: it returns only once its share is
		// over, a third of the pass later by the clock of the pass.
		<-ctx.Done()
		clock.advance(budget / 3)
		return cleanupBatch, errCut
	}}
	var ran []string
	var laterContexts []context.Context
	after := func(name string) sweepStep {
		return sweepStep{name: name, run: func(ctx context.Context) (int, error) {
			if ctx.Err() != nil {
				t.Errorf("%s ran in a context already ended", name)
			}
			ran = append(ran, name)
			laterContexts = append(laterContexts, ctx)
			return 0, nil
		}}
	}
	done := make(chan error, 1)
	go func() {
		done <- runSweepSteps(context.Background(), clock, []sweepStep{backlog, after("second"), after("third")}, budget)
	}()
	waitClosed(t, started, "the backlog step did not run")
	clock.fire()
	var err error
	select {
	case err = <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("the pass did not end after the share of the backlog step")
	}
	if !errors.Is(err, errCut) {
		t.Errorf("the pass answered %v, want the failure of the cut step", err)
	}
	if len(ran) != 2 || ran[0] != "second" || ran[1] != "third" {
		t.Fatalf("the steps after the backlog ran %v, want second and third", ran)
	}
	for i, ctx := range laterContexts {
		if !errors.Is(ctx.Err(), context.Canceled) {
			t.Errorf("step %s still has a live window after the pass: %v", ran[i], ctx.Err())
		}
	}
	clock.mu.Lock()
	asked := append([]time.Duration(nil), clock.asked...)
	clock.mu.Unlock()
	// A third for each of three steps; the second spends none of its
	// share, so the third gets what is left of the pass.
	want := []time.Duration{budget / 3, budget / 3, 2 * budget / 3}
	if len(asked) != len(want) {
		t.Fatalf("the shares %v, want %v", asked, want)
	}
	for i := range want {
		if asked[i] != want[i] {
			t.Errorf("share %d is %s, want %s", i+1, asked[i], want[i])
		}
	}
}

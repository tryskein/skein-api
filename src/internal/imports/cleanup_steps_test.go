package imports

import (
	"context"
	"testing"
	"time"
)

// TestSweepSteps_BacklogLeavesTheLaterSteps: a step with an endless backlog
// runs within the context of its share of the pass, not past it, and the
// steps after it still run, each within a share of its own.
func TestSweepSteps_BacklogLeavesTheLaterSteps(t *testing.T) {
	const budget = 3 * time.Second
	start := time.Now()
	var backlogDeadline time.Time
	backlog := sweepStep{name: "backlog", run: func(ctx context.Context) (int, error) {
		dl, ok := ctx.Deadline()
		if !ok {
			t.Fatal("the step runs without the deadline of its share")
		}
		backlogDeadline = dl
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		default:
			return cleanupBatch, nil
		}
	}}
	var later []time.Duration
	after := func(name string) sweepStep {
		return sweepStep{name: name, run: func(ctx context.Context) (int, error) {
			dl, ok := ctx.Deadline()
			if !ok {
				t.Fatalf("%s runs without the deadline of its share", name)
			}
			later = append(later, time.Until(dl))
			return 0, nil
		}}
	}
	if err := runSweepSteps(context.Background(), []sweepStep{backlog, after("second"), after("third")}, budget); err == nil {
		t.Errorf("the pass hid the failure of the step cut by its share")
	}
	if share := backlogDeadline.Sub(start); share > budget/3+100*time.Millisecond {
		t.Errorf("the step with a backlog was given %s of a pass of %s, want its third", share, budget)
	}
	if len(later) != 2 {
		t.Fatalf("%d of the steps after the backlog ran, want 2", len(later))
	}
	for i, left := range later {
		if left < budget/3-100*time.Millisecond {
			t.Errorf("step %d after the backlog was left %s, want at least a third of %s", i+2, left, budget)
		}
	}
}

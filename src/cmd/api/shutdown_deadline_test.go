package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"skein-api/internal/mcpentry"
)

// quickStopper shuts down at once.
type quickStopper struct{}

func (quickStopper) Shutdown(context.Context) error { return nil }
func (quickStopper) Close() error                   { return nil }

// stuckListener is an MCP listener whose Shutdown runs out its context and
// whose Close takes closeTook (or blocks until the test ends when release is
// set).
type stuckListener struct {
	closeTook time.Duration
	release   chan struct{}
}

func (s stuckListener) Shutdown(ctx context.Context) error {
	<-ctx.Done()
	return ctx.Err()
}

func (s stuckListener) Close() error {
	if s.release != nil {
		<-s.release
		return nil
	}
	time.Sleep(s.closeTook)
	return nil
}

// TestStopServersBy_DeadlineHoldsWhateverTheListenerDoes — ИНВ-8: the
// shutdown ends by the deadline fixed on entry. A POST of the MCP listener
// is held (its handler ignores the cancellation), so teardown must not run;
// closing the listener's connections takes part of the handler-exit grace,
// or does not finish at all, and stopServersBy still answers by the deadline
// with handlers running and no teardown.
func TestStopServersBy_DeadlineHoldsWhateverTheListenerDoes(t *testing.T) {
	// Scheduling slack only; well below the Close times below.
	const slack = 500 * time.Millisecond
	cases := []struct {
		name     string
		listener func(t *testing.T) stuckListener
	}{
		{"close takes part of the grace", func(*testing.T) stuckListener {
			return stuckListener{closeTook: 2 * time.Second}
		}},
		{"close does not finish", func(t *testing.T) stuckListener {
			release := make(chan struct{})
			t.Cleanup(func() { close(release) })
			return stuckListener{release: release}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gate := mcpentry.NewInflight()
			held := make(chan struct{})
			admitted := make(chan struct{})
			t.Cleanup(func() { close(held) })
			go gate.Gate(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
				close(admitted)
				<-held
			})).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/mcp", nil))
			<-admitted

			var tornDown atomic.Bool
			deadline := time.Now().Add(mcpentry.HandlerExitGrace + 300*time.Millisecond)
			got := stopServersBy(deadline, quickStopper{},
				[]stoppedServer{{name: "public API", srv: quickStopper{}}},
				&mcpListenerStop{srv: tc.listener(t), gate: gate},
				func() { tornDown.Store(true) })

			if over := time.Since(deadline); over > slack {
				t.Errorf("stopServersBy returned %v after its deadline", over.Round(time.Millisecond))
			}
			if got != shutdownHandlersRunning {
				t.Errorf("result = %v, want shutdownHandlersRunning (a POST is held)", got)
			}
			if tornDown.Load() {
				t.Error("teardown ran while a handler of the MCP listener was held")
			}
		})
	}
}

// TestStopServersBy_CleanStopRunsTeardown — with nothing held, every server
// stops at once and teardown runs.
func TestStopServersBy_CleanStopRunsTeardown(t *testing.T) {
	var tornDown atomic.Bool
	got := stopServersBy(time.Now().Add(mcpentry.HandlerExitGrace+time.Second), quickStopper{}, nil,
		&mcpListenerStop{srv: quickStopper{}, gate: mcpentry.NewInflight()},
		func() { tornDown.Store(true) })
	if got != shutdownClean || !tornDown.Load() {
		t.Fatalf("result = %v, teardown ran = %v; want shutdownClean and teardown", got, tornDown.Load())
	}
}

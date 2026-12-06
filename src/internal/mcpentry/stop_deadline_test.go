package mcpentry

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"
)

// slowCloseStopper is a server whose Shutdown runs out its context and whose
// Close takes closeTook.
type slowCloseStopper struct {
	closeTook time.Duration
}

func (s slowCloseStopper) Shutdown(ctx context.Context) error {
	<-ctx.Done()
	return ctx.Err()
}

func (s slowCloseStopper) Close() error {
	time.Sleep(s.closeTook)
	return nil
}

// holdHandler admits one request through gate and keeps its handler running
// until the test ends: a POST that ignores the cancellation of its context.
func holdHandler(t *testing.T, gate *Inflight) {
	t.Helper()
	release := make(chan struct{})
	admitted := make(chan struct{})
	t.Cleanup(func() { close(release) })
	go gate.Gate(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		close(admitted)
		<-release
	})).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/mcp", nil))
	<-admitted
}

// TestStop_CloseIsSpentInsideTheHandlerExitGrace — ИНВ-8: the wait for the
// listener's handlers ends HandlerExitGrace after the shutdown deadline, not
// HandlerExitGrace after Close returned. Closing the connections takes part
// of the grace; a handler that does not return leaves Stop with
// HandlersRunning within the shutdown deadline plus the grace.
func TestStop_CloseIsSpentInsideTheHandlerExitGrace(t *testing.T) {
	const shutdownBudget = 200 * time.Millisecond
	const closeTook = 2 * time.Second
	// Scheduling slack only; far below closeTook, so a wait that starts its
	// grace after Close cannot fit.
	const slack = 500 * time.Millisecond

	gate := NewInflight()
	holdHandler(t, gate)

	ctx, cancel := context.WithTimeout(context.Background(), shutdownBudget)
	defer cancel()
	deadline, _ := ctx.Deadline()
	if got := Stop(ctx, slowCloseStopper{closeTook: closeTook}, gate); got != HandlersRunning {
		t.Fatalf("Stop = %v, want HandlersRunning (a handler is held)", got)
	}
	if over := time.Since(deadline.Add(HandlerExitGrace)); over > slack {
		t.Errorf("Stop returned %v after the shutdown deadline plus HandlerExitGrace; Close's %v must be spent inside the grace",
			over.Round(time.Millisecond), closeTook)
	}
}

// TestStop_WithoutADeadlineTheGraceStartsWhenShutdownReturns — a ctx without
// a deadline gets HandlerExitGrace from the moment Shutdown returned: a
// handler that returns inside it, in virtual time, leaves Stop with Stopped
// once it has returned.
func TestStop_WithoutADeadlineTheGraceStartsWhenShutdownReturns(t *testing.T) {
	const handlerTook = 2 * time.Second
	synctest.Test(t, func(t *testing.T) {
		gate := NewInflight()
		admitted := make(chan struct{})
		go gate.Gate(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			close(admitted)
			time.Sleep(handlerTook)
		})).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/mcp", nil))
		<-admitted

		start := time.Now()
		if got := Stop(context.Background(), barrierStopper{shutdown: cleanShutdown}, gate); got != Stopped {
			t.Fatalf("Stop = %v, want Stopped (the handler returns %v after Shutdown, inside the grace)", got, handlerTook)
		}
		if took := time.Since(start); took != handlerTook {
			t.Errorf("Stop returned %v after Shutdown, want %v: when the handler returned", took, handlerTook)
		}
	})
}

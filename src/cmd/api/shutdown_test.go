package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"skein-api/internal/mcpentry"
)

// The budget literals of the shutdown: the whole stop and the grace for the
// listener's handlers carved out of it.
const (
	wantShutdownBudget = 25 * time.Second
	wantHandlerGrace   = 5 * time.Second
)

// seamStopper is a stop seam whose Shutdown answers by shutdown, records the
// deadline of the context it got, and whose Close calls onClose.
type seamStopper struct {
	mu       sync.Mutex
	shutdown func(ctx context.Context) error
	onClose  func()
	deadline time.Time
}

func (s *seamStopper) Shutdown(ctx context.Context) error {
	d, _ := ctx.Deadline()
	s.mu.Lock()
	s.deadline = d
	s.mu.Unlock()
	return s.shutdown(ctx)
}

func (s *seamStopper) Close() error {
	if s.onClose != nil {
		s.onClose()
	}
	return nil
}

func (s *seamStopper) gotDeadline() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.deadline
}

func untilDone(ctx context.Context) error {
	<-ctx.Done()
	return ctx.Err()
}

// heldPost admits one POST through gate and runs body as its handler; it
// returns a channel closed with the virtual moment the handler returned.
func heldPost(gate *mcpentry.Inflight, body func(r *http.Request)) (admitted <-chan struct{}, returned <-chan time.Time) {
	in := make(chan struct{})
	out := make(chan time.Time, 1)
	go gate.Gate(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		close(in)
		body(r)
		out <- time.Now()
	})).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/mcp", nil))
	return in, out
}

// teardownStamp is a teardown that records the virtual moment it ran.
type teardownStamp struct {
	mu  sync.Mutex
	at  time.Time
	ran bool
}

func (s *teardownStamp) run() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.at, s.ran = time.Now(), true
}

func (s *teardownStamp) get() (time.Time, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.at, s.ran
}

// TestStopServers_OrderAndBudget — matrix row 26 (SC-007, INV-8, P-8), in a
// synctest bubble: the stop of the servers over stop seams and a POST behind
// the listener's gate; teardown is observed with its virtual time.
func TestStopServers_OrderAndBudget(t *testing.T) {
	t.Run("clean: teardown after the POST returned", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			gate := mcpentry.NewInflight()
			admitted, returned := heldPost(gate, func(*http.Request) { time.Sleep(2 * time.Second) })
			<-admitted
			start := time.Now()
			var td teardownStamp
			res := stopServers(&seamStopper{shutdown: func(context.Context) error { return nil }}, nil,
				&mcpListenerStop{srv: &seamStopper{shutdown: func(context.Context) error { return nil }}, gate: gate}, td.run)
			if res != shutdownClean {
				t.Errorf("result = %v, want shutdownClean", res)
			}
			postAt := <-returned
			at, ran := td.get()
			if !ran || at.Before(postAt) {
				t.Errorf("teardown ran %v at %v, the POST returned at %v; want teardown after it", ran, at, postAt)
			}
			if at.After(start.Add(wantShutdownBudget)) {
				t.Errorf("teardown at %v after the start, want within %v", at.Sub(start), wantShutdownBudget)
			}
		})
	})

	t.Run("internal Shutdown error: teardown still after the handlers", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			logs := captureLogs(t)
			gate := mcpentry.NewInflight()
			admitted, returned := heldPost(gate, func(*http.Request) { time.Sleep(3 * time.Second) })
			<-admitted
			start := time.Now()
			var td teardownStamp
			res := stopServers(&seamStopper{shutdown: func(context.Context) error { return errors.New("internal shutdown failed") }}, nil,
				&mcpListenerStop{srv: &seamStopper{shutdown: func(context.Context) error { return nil }}, gate: gate}, td.run)
			if res != shutdownInternalError {
				t.Errorf("result = %v, want shutdownInternalError", res)
			}
			if want := `level=ERROR msg="HTTP server shutdown error" error="internal shutdown failed"`; !strings.Contains(logs(), want) {
				t.Errorf("no line %s in the log:\n%s", want, logs())
			}
			postAt := <-returned
			at, ran := td.get()
			if !ran || at.Before(postAt) {
				t.Errorf("teardown ran %v at %v, the POST returned at %v; want teardown after it", ran, at, postAt)
			}
			if at.After(start.Add(wantShutdownBudget)) {
				t.Errorf("teardown at %v after the start, want within %v", at.Sub(start), wantShutdownBudget)
			}
		})
	})

	t.Run("spent budget: the POST leaves inside the grace", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			gate := mcpentry.NewInflight()
			closed := make(chan struct{})
			var closedAt time.Time
			admitted, returned := heldPost(gate, func(*http.Request) {
				<-closed
				time.Sleep(2 * time.Second)
			})
			<-admitted
			start := time.Now()
			internal := &seamStopper{shutdown: untilDone}
			listener := &seamStopper{shutdown: untilDone, onClose: func() { closedAt = time.Now(); close(closed) }}
			var td teardownStamp
			res := stopServers(internal, nil, &mcpListenerStop{srv: listener, gate: gate}, td.run)
			if want := start.Add(wantShutdownBudget - wantHandlerGrace); !internal.gotDeadline().Equal(want) ||
				!listener.gotDeadline().Equal(want) {
				t.Errorf("Shutdown deadlines %v / %v after the start, want %v",
					internal.gotDeadline().Sub(start), listener.gotDeadline().Sub(start), wantShutdownBudget-wantHandlerGrace)
			}
			if res != shutdownInternalError {
				t.Errorf("result = %v, want shutdownInternalError (the internal Shutdown ran out its context)", res)
			}
			postAt := <-returned
			at, ran := td.get()
			if !ran || at.Before(postAt) || !postAt.After(closedAt) {
				t.Errorf("Close at %v, POST returned at %v, teardown ran %v at %v; want teardown after the POST",
					closedAt.Sub(start), postAt.Sub(start), ran, at.Sub(start))
			}
			if at.After(start.Add(wantShutdownBudget)) {
				t.Errorf("teardown at %v after the start, want within %v", at.Sub(start), wantShutdownBudget)
			}
		})
	})

	t.Run("spent budget: the POST does not leave within the grace", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			gate := mcpentry.NewInflight()
			release := make(chan struct{})
			admitted, returned := heldPost(gate, func(*http.Request) { <-release })
			<-admitted
			start := time.Now()
			var td teardownStamp
			res := stopServers(&seamStopper{shutdown: untilDone}, nil,
				&mcpListenerStop{srv: &seamStopper{shutdown: untilDone}, gate: gate}, td.run)
			end := time.Now()
			if res != shutdownHandlersRunning {
				t.Errorf("result = %v, want shutdownHandlersRunning", res)
			}
			if _, ran := td.get(); ran {
				t.Errorf("teardown ran while a handler of the listener runs")
			}
			if end.After(start.Add(wantShutdownBudget)) {
				t.Errorf("the stop returned %v after the start, want within %v", end.Sub(start), wantShutdownBudget)
			}
			close(release)
			<-returned
		})
	})

	t.Run("other servers: one window, waited for, errors logged", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			logs := captureLogs(t)
			const slowTook = 3 * time.Second
			start := time.Now()
			slow := &seamStopper{shutdown: func(context.Context) error {
				time.Sleep(slowTook)
				return errors.New("public shutdown failed")
			}}
			quick := &seamStopper{shutdown: func(context.Context) error { return nil }}
			var td teardownStamp
			res := stopServers(&seamStopper{shutdown: func(context.Context) error { return nil }},
				[]stoppedServer{{name: "operator API", srv: quick}, {name: "public API", srv: slow}}, nil, td.run)
			if res != shutdownClean {
				t.Errorf("result = %v, want shutdownClean (only the internal server's error counts)", res)
			}
			want := start.Add(wantShutdownBudget - wantHandlerGrace)
			for name, s := range map[string]*seamStopper{"operator API": quick, "public API": slow} {
				if got := s.gotDeadline(); !got.Equal(want) {
					t.Errorf("%s Shutdown deadline %v after the start, want %v", name, got.Sub(start), want.Sub(start))
				}
			}
			if at, ran := td.get(); !ran || at.Sub(start) < slowTook {
				t.Errorf("teardown ran %v at %v after the start; want it after the public API's Shutdown returned, at %v",
					ran, at.Sub(start), slowTook)
			}
			if want := `level=ERROR msg="public API shutdown error" error="public shutdown failed"`; !strings.Contains(logs(), want) {
				t.Errorf("no line %s in the log:\n%s", want, logs())
			}
		})
	})
}

package mcpentry

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// TestNewServer_LimitsAreTheInternalPorts — matrix row 24 (INV-6): the
// listener's server has no write limit and the read-header, read and idle
// limits of the shared definition the internal port uses.
func TestNewServer_LimitsAreTheInternalPorts(t *testing.T) {
	s := NewServer(http.NotFoundHandler(), NewInflight())
	if s.HTTP.WriteTimeout != 0 {
		t.Errorf("WriteTimeout = %v, want 0", s.HTTP.WriteTimeout)
	}
	if s.HTTP.ReadHeaderTimeout != ReadHeaderTimeout || s.HTTP.ReadTimeout != ReadTimeout || s.HTTP.IdleTimeout != IdleTimeout {
		t.Errorf("limits = %v/%v/%v, want %v/%v/%v", s.HTTP.ReadHeaderTimeout, s.HTTP.ReadTimeout, s.HTTP.IdleTimeout,
			ReadHeaderTimeout, ReadTimeout, IdleTimeout)
	}
}

// ---- row 25: the admission gate ---------------------------------------------

// gateRig is the listener's router whose public loader route leads to a
// receiver the test controls; requests go to the root's ServeHTTP.
type gateRig struct {
	router   http.Handler
	gate     *Inflight
	receiver func(w http.ResponseWriter, r *http.Request)
	entered  atomic.Int64
}

// newGateRig builds the router inside the bubble (the gate's channels must
// belong to it) over deps built outside it (the pool starts goroutines of
// its own).
func newGateRig(deps Deps, receiver func(w http.ResponseWriter, r *http.Request)) *gateRig {
	g := &gateRig{gate: NewInflight(), receiver: receiver}
	deps.Inflight = g.gate
	deps.MonitorLoader = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.entered.Add(1)
		g.receiver(w, r)
	})
	g.router = NewRouter(deps)
	return g
}

func (g *gateRig) get(ctx context.Context) int {
	return g.serve(ctx).Code
}

func (g *gateRig) serve(ctx context.Context) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, PathMonitorLoader, nil).WithContext(ctx)
	rec := httptest.NewRecorder()
	g.router.ServeHTTP(rec, req)
	return rec
}

// barrierStopper is a stop seam whose Shutdown answers as told and whose
// Close calls onClose.
type barrierStopper struct {
	shutdown func(ctx context.Context) error
	onClose  func()
}

func (s barrierStopper) Shutdown(ctx context.Context) error { return s.shutdown(ctx) }
func (s barrierStopper) Close() error {
	if s.onClose != nil {
		s.onClose()
	}
	return nil
}

func expiredShutdown(ctx context.Context) error {
	<-ctx.Done()
	return ctx.Err()
}

func cleanShutdown(context.Context) error { return nil }

// expiredCtx is a context whose deadline has already passed.
func expiredCtx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	t.Cleanup(cancel)
	return ctx
}

// TestGate_AdmissionClosesBeforeClose — matrix row 25 (P-8, INV-8): with
// the budget spent and no handler running, while Close has not returned a
// request at the root gets 503 and the receiver is not reached; once Close
// returns, Stop reports Stopped.
func TestGate_AdmissionClosesBeforeClose(t *testing.T) {
	deps := stubDeps(t, "")
	synctest.Test(t, func(t *testing.T) {
		g := newGateRig(deps, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
		inClose, release := make(chan struct{}), make(chan struct{})
		stopper := barrierStopper{shutdown: expiredShutdown, onClose: func() { close(inClose); <-release }}
		result := make(chan StopResult, 1)
		go func() { result <- Stop(expiredCtx(t), stopper, g.gate) }()
		<-inClose
		if code := g.get(context.Background()); code != http.StatusServiceUnavailable {
			t.Errorf("a request while Close runs = %d, want 503", code)
		}
		if n := g.entered.Load(); n != 0 {
			t.Errorf("the receiver was reached %d times while Close ran", n)
		}
		close(release)
		if res := <-result; res != Stopped {
			t.Errorf("Stop = %v, want Stopped", res)
		}
	})
}

// TestGate_StopWaitsForAnAdmittedRequest — matrix row 25: a request admitted
// before Stop and held in the receiver keeps Stop from returning; when the
// receiver returns, Stop reports Stopped.
func TestGate_StopWaitsForAnAdmittedRequest(t *testing.T) {
	deps := stubDeps(t, "")
	synctest.Test(t, func(t *testing.T) {
		admitted, release := make(chan struct{}), make(chan struct{})
		g := newGateRig(deps, func(w http.ResponseWriter, _ *http.Request) {
			close(admitted)
			<-release
			w.WriteHeader(http.StatusOK)
		})
		served := make(chan int, 1)
		go func() { served <- g.get(context.Background()) }()
		<-admitted

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		result := make(chan StopResult, 1)
		go func() { result <- Stop(ctx, barrierStopper{shutdown: cleanShutdown}, g.gate) }()
		synctest.Wait()
		select {
		case res := <-result:
			t.Fatalf("Stop returned %v while an admitted request runs", res)
		default:
		}
		close(release)
		if res := <-result; res != Stopped {
			t.Errorf("Stop = %v, want Stopped", res)
		}
		if code := <-served; code != http.StatusOK {
			t.Errorf("the admitted request = %d, want 200", code)
		}
	})
}

// TestGate_ConcurrentEntryAndStop — matrix row 25: on the expired branch, K
// requests start together with Stop, over many schedules: each either gets
// 503 without reaching the receiver or enters the receiver, and Stop returns
// only after every entered receiver returned; none enters after Stop
// returned.
func TestGate_ConcurrentEntryAndStop(t *testing.T) {
	const (
		rounds   = 200
		requests = 8
	)
	deps := stubDeps(t, "")
	for round := range rounds {
		synctest.Test(t, func(t *testing.T) {
			var (
				inside      atomic.Int64
				stopped     atomic.Bool
				lateEntries atomic.Int64
			)
			g := newGateRig(deps, func(w http.ResponseWriter, _ *http.Request) {
				if stopped.Load() {
					lateEntries.Add(1)
				}
				inside.Add(1)
				time.Sleep(time.Millisecond)
				inside.Add(-1)
				w.WriteHeader(http.StatusOK)
			})
			codes := make(chan int, requests)
			var wg sync.WaitGroup
			start := make(chan struct{})
			for range requests {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					codes <- g.get(context.Background())
				}()
			}
			result := make(chan StopResult, 1)
			go func() {
				<-start
				res := Stop(expiredCtx(t), barrierStopper{shutdown: expiredShutdown}, g.gate)
				stopped.Store(true)
				if n := inside.Load(); n != 0 {
					t.Errorf("round %d: Stop returned with %d receivers running", round, n)
				}
				result <- res
			}()
			close(start)
			wg.Wait()
			if res := <-result; res != Stopped {
				t.Errorf("round %d: Stop = %v, want Stopped", round, res)
			}
			close(codes)
			ok := 0
			for code := range codes {
				switch code {
				case http.StatusOK:
					ok++
				case http.StatusServiceUnavailable:
				default:
					t.Errorf("round %d: a request got %d, want 200 or 503", round, code)
				}
			}
			if entered := g.entered.Load(); int(entered) != ok {
				t.Errorf("round %d: %d receivers entered, %d requests got 200", round, entered, ok)
			}
			if n := lateEntries.Load(); n != 0 {
				t.Errorf("round %d: %d receivers entered after Stop returned", round, n)
			}
		})
	}
}

// TestGate_CancellationAfterClose — matrix row 25: a receiver that returns
// when its context is cancelled by Close lets Stop report Stopped; one that
// ignores the cancellation past the grace leaves Stop with HandlersRunning.
func TestGate_CancellationAfterClose(t *testing.T) {
	deps := stubDeps(t, "")
	t.Run("receiver leaves on cancellation", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			admitted := make(chan struct{})
			g := newGateRig(deps, func(_ http.ResponseWriter, r *http.Request) {
				close(admitted)
				<-r.Context().Done()
			})
			reqCtx, cancelReq := context.WithCancel(context.Background())
			defer cancelReq()
			go g.get(reqCtx)
			<-admitted
			res := Stop(expiredCtx(t), barrierStopper{shutdown: expiredShutdown, onClose: cancelReq}, g.gate)
			if res != Stopped {
				t.Errorf("Stop = %v, want Stopped", res)
			}
		})
	})
	t.Run("receiver ignores cancellation", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			admitted, release := make(chan struct{}), make(chan struct{})
			g := newGateRig(deps, func(http.ResponseWriter, *http.Request) {
				close(admitted)
				<-release
			})
			reqCtx, cancelReq := context.WithCancel(context.Background())
			defer cancelReq()
			done := make(chan struct{})
			go func() { g.get(reqCtx); close(done) }()
			<-admitted
			ctx := expiredCtx(t)
			deadline, _ := ctx.Deadline()
			res := Stop(ctx, barrierStopper{shutdown: expiredShutdown, onClose: cancelReq}, g.gate)
			if res != HandlersRunning {
				t.Errorf("Stop = %v, want HandlersRunning", res)
			}
			if got := time.Now(); !got.Equal(deadline.Add(HandlerExitGrace)) {
				t.Errorf("Stop returned %v after the deadline, want the grace %v", got.Sub(deadline), HandlerExitGrace)
			}
			close(release)
			<-done
		})
	})
}

// TestGate_ClosedAfterACleanStop — matrix row 25: after a clean Stop the root
// answers 503 {"error":"service_unavailable"} as JSON, closing the
// connection.
func TestGate_ClosedAfterACleanStop(t *testing.T) {
	deps := stubDeps(t, "")
	synctest.Test(t, func(t *testing.T) {
		g := newGateRig(deps, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if res := Stop(ctx, barrierStopper{shutdown: cleanShutdown}, g.gate); res != Stopped {
			t.Fatalf("Stop = %v, want Stopped", res)
		}
		rec := g.serve(context.Background())
		if rec.Code != http.StatusServiceUnavailable || rec.Body.String() != `{"error":"service_unavailable"}` {
			t.Errorf("a request after Stop = %d %q, want 503 {\"error\":\"service_unavailable\"}", rec.Code, rec.Body.String())
		}
		if ct, conn := rec.Header().Get("Content-Type"), rec.Header().Get("Connection"); ct != "application/json" || conn != "close" {
			t.Errorf("the 503: Content-Type %q, Connection %q; want application/json and close", ct, conn)
		}
		if n := g.entered.Load(); n != 0 {
			t.Errorf("the receiver was reached %d times", n)
		}
	})
}

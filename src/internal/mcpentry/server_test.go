package mcpentry

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"skein-api/internal/mcp"
)

// pipeListener is a net.Listener over net.Pipe: Dial hands the server end
// to Accept and returns the client end. Inside a synctest bubble its
// blocking is durable, so virtual time moves while it waits.
type pipeListener struct {
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func newPipeListener() *pipeListener {
	return &pipeListener{conns: make(chan net.Conn), closed: make(chan struct{})}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *pipeListener) Addr() net.Addr { return pipeAddr{} }

func (l *pipeListener) dial(ctx context.Context, _, _ string) (net.Conn, error) {
	server, client := net.Pipe()
	select {
	case l.conns <- server:
		return client, nil
	case <-l.closed:
		return nil, net.ErrClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

type pipeAddr struct{}

func (pipeAddr) Network() string { return "pipe" }
func (pipeAddr) String() string  { return "pipe" }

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

// TestServer_GETStreamOutlivesAWriteLimitAndStopClosesIt — matrix row 24
// (INV-6, SC-006, US-4, INV-8), in a synctest bubble: the listener's server
// on a net.Pipe listener serves the MCP handler with a short heartbeat; the
// GET stream still gets heartbeats after virtual time passed a write limit
// of the public port's size, and the server has not closed it; then Stop with
// a free budget closes the stream on the client side and reports Stopped
// before the deadline, by the virtual clock.
func TestServer_GETStreamOutlivesAWriteLimitAndStopClosesIt(t *testing.T) {
	const (
		heartbeat        = time.Second
		publicWriteLimit = 30 * time.Second
		stopBudget       = 10 * time.Second
	)
	synctest.Test(t, func(t *testing.T) {
		handler, drain := mcp.Setup(nil, heartbeat, nil)
		srv := NewServer(handler, NewInflight())
		srv.HTTP.RegisterOnShutdown(drain)
		ln := newPipeListener()
		served := make(chan error, 1)
		go func() { served <- srv.HTTP.Serve(ln) }()
		tr := &http.Transport{DialContext: ln.dial}
		client := &http.Client{Transport: tr}
		defer tr.CloseIdleConnections()

		post := func(session, body string) *http.Response {
			t.Helper()
			req, err := http.NewRequest(http.MethodPost, "http://pipe/mcp", strings.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			if session != "" {
				req.Header.Set("Mcp-Session-Id", session)
			}
			resp, err := client.Do(req)
			if err != nil {
				t.Fatalf("POST: %v", err)
			}
			return resp
		}
		init := post("", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18",`+
			`"capabilities":{},"clientInfo":{"name":"server-test","version":"1"}}}`)
		_ = init.Body.Close()
		sid := init.Header.Get("Mcp-Session-Id")
		if init.StatusCode != http.StatusOK || sid == "" {
			t.Fatalf("initialize = %d, session %q", init.StatusCode, sid)
		}
		notified := post(sid, `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
		_ = notified.Body.Close()

		req, err := http.NewRequest(http.MethodGet, "http://pipe/mcp", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Accept", "text/event-stream")
		req.Header.Set("Mcp-Session-Id", sid)
		stream, err := client.Do(req)
		if err != nil {
			t.Fatalf("GET stream: %v", err)
		}
		if stream.StatusCode != http.StatusOK {
			t.Fatalf("GET stream = %d, want 200", stream.StatusCode)
		}
		start := time.Now()

		var (
			mu        sync.Mutex
			lastPing  time.Time
			streamEnd = make(chan struct{})
		)
		go func() {
			defer close(streamEnd)
			scanner := bufio.NewScanner(stream.Body)
			for scanner.Scan() {
				payload, ok := strings.CutPrefix(scanner.Text(), "data: ")
				if !ok {
					continue
				}
				var frame struct {
					Method string `json:"method"`
				}
				if json.Unmarshal([]byte(payload), &frame) == nil && frame.Method == "ping" {
					mu.Lock()
					lastPing = time.Now()
					mu.Unlock()
				}
			}
		}()

		time.Sleep(publicWriteLimit + 2*heartbeat)
		synctest.Wait()
		mu.Lock()
		got := lastPing
		mu.Unlock()
		if !got.After(start.Add(publicWriteLimit)) {
			t.Errorf("last heartbeat at %v after the stream opened, want after the write limit %v",
				got.Sub(start), publicWriteLimit)
		}
		select {
		case <-streamEnd:
			t.Fatalf("the server closed the GET stream before Stop")
		default:
		}

		ctx, cancel := context.WithTimeout(context.Background(), stopBudget)
		defer cancel()
		deadline, _ := ctx.Deadline()
		if res := srv.Stop(ctx); res != Stopped {
			t.Errorf("Stop = %v, want Stopped", res)
		}
		if !time.Now().Before(deadline) {
			t.Errorf("Stop returned at %v, not before its deadline %v", time.Now(), deadline)
		}
		synctest.Wait()
		select {
		case <-streamEnd:
		default:
			t.Errorf("the GET stream is still open on the client side after Stop")
		}
		_ = stream.Body.Close()
		if err := <-served; !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("Serve = %v, want http.ErrServerClosed", err)
		}
	})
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
	req := httptest.NewRequest(http.MethodGet, PathMonitorLoader, nil).WithContext(ctx)
	rec := httptest.NewRecorder()
	g.router.ServeHTTP(rec, req)
	return rec.Code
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
// answers 503.
func TestGate_ClosedAfterACleanStop(t *testing.T) {
	deps := stubDeps(t, "")
	synctest.Test(t, func(t *testing.T) {
		g := newGateRig(deps, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if res := Stop(ctx, barrierStopper{shutdown: cleanShutdown}, g.gate); res != Stopped {
			t.Fatalf("Stop = %v, want Stopped", res)
		}
		if code := g.get(context.Background()); code != http.StatusServiceUnavailable {
			t.Errorf("a request after Stop = %d, want 503", code)
		}
		if n := g.entered.Load(); n != 0 {
			t.Errorf("the receiver was reached %d times", n)
		}
	})
}

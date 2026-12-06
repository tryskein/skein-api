package main

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"

	"skein-api/internal/mcpentry"
)

// startLn is a net.Listener over net.Pipe for the start seam: dial hands the
// server end to Accept. acceptErr, when set, is what Accept returns once
// failAccept is closed.
type startLn struct {
	conns      chan net.Conn
	closed     chan struct{}
	once       sync.Once
	failAccept chan struct{}
	acceptErr  error
}

func newStartLn() *startLn {
	return &startLn{conns: make(chan net.Conn), closed: make(chan struct{})}
}

func (l *startLn) Accept() (net.Conn, error) {
	var fail chan struct{}
	if l.acceptErr != nil {
		fail = l.failAccept
	}
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	case <-fail:
		return nil, l.acceptErr
	}
}

func (l *startLn) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *startLn) Addr() net.Addr { return startAddr{} }

func (l *startLn) dial(ctx context.Context, _, _ string) (net.Conn, error) {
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

type startAddr struct{}

func (startAddr) Network() string { return "pipe" }
func (startAddr) String() string  { return "pipe" }

// startLog records the binds and the entries into Serve, in order.
type startLog struct {
	mu      sync.Mutex
	entries []string
}

func (s *startLog) add(e string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.entries = append(s.entries, e)
}

func (s *startLog) get() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.entries)
}

func (s *startLog) has(prefix string) bool {
	for _, e := range s.get() {
		if strings.HasPrefix(e, prefix) {
			return true
		}
	}
	return false
}

// recordingServe is a Serve stub: it records its entry, then returns err if
// set, else accepts until its listener closes.
type recordingServe struct {
	name string
	log  *startLog
	err  error
}

func (s recordingServe) Serve(l net.Listener) error {
	s.log.add("serve:" + s.name)
	if s.err != nil {
		return s.err
	}
	for {
		c, err := l.Accept()
		if err != nil {
			return err
		}
		_ = c.Close()
	}
}

// listenerServe is a Serve stub that hands its listener to the channel and
// accepts until it closes.
type listenerServe chan<- net.Listener

func (s listenerServe) Serve(l net.Listener) error {
	s <- l
	for {
		c, err := l.Accept()
		if err != nil {
			return err
		}
		_ = c.Close()
	}
}

// startRig is the start seam of a build with the MCP listener, the internal
// port, the operator API and the public API: an injected bind per port,
// pipe listeners, recording Serve stubs.
type startRig struct {
	log       *startLog
	listeners []*startLn
	mcpGate   chan struct{} // the MCP bind waits on it when not nil
	bindErr   map[string]error
	serveErr  map[string]error
}

func (r *startRig) bind(name string) bindFunc {
	return func(string) (net.Listener, error) {
		r.log.add("bind:" + name)
		if name == "mcp" && r.mcpGate != nil {
			<-r.mcpGate
		}
		if err := r.bindErr[name]; err != nil {
			return nil, err
		}
		ln := newStartLn()
		r.listeners = append(r.listeners, ln)
		return ln, nil
	}
}

func (r *startRig) server(name, label string) servedServer {
	return servedServer{name: label, addr: ":" + name, srv: recordingServe{name: name, log: r.log, err: r.serveErr[name]}, bind: r.bind(name)}
}

func (r *startRig) start() (<-chan error, error) {
	mcp := r.server("mcp", "MCP listener")
	return startServers(&mcp, r.server("internal", ""), r.server("operator", "operator API"), r.server("public", "public API"))
}

func (r *startRig) closeAll() {
	for _, ln := range r.listeners {
		_ = ln.Close()
	}
}

// TestStartServers_OrderAndOutcome — matrix row 49 (SC-009, INV-7, P-7), in
// a synctest bubble over the start seam: the start and wait functions main()
// calls, eight cases.
func TestStartServers_OrderAndOutcome(t *testing.T) {
	t.Run("order", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			logs := captureLogs(t)
			r := &startRig{log: &startLog{}, mcpGate: make(chan struct{})}
			done := make(chan error, 1)
			go func() { _, err := r.start(); done <- err }()
			synctest.Wait()
			if got := r.log.get(); !slices.Equal(got, []string{"bind:mcp"}) {
				t.Errorf("while the MCP bind waits: %v, want only bind:mcp", got)
			}
			close(r.mcpGate)
			if err := <-done; err != nil {
				t.Fatalf("startServers: %v", err)
			}
			synctest.Wait()
			got := r.log.get()
			for _, name := range []string{"internal", "operator", "public"} {
				if !slices.Contains(got, "bind:"+name) || !slices.Contains(got, "serve:"+name) {
					t.Errorf("after the MCP bind: %v lacks the bind or Serve of %s", got, name)
				}
			}
			if !slices.Contains(got, "serve:mcp") {
				t.Errorf("after the MCP bind: %v lacks the Serve of the MCP listener", got)
			}
			// Each server is named in its listening line; the internal port,
			// which has no name, as "HTTP server".
			for _, label := range []string{"MCP listener", "HTTP server", "operator API", "public API"} {
				if want := `msg="` + label + ` listening"`; !strings.Contains(logs(), want) {
					t.Errorf("no line %s in the log:\n%s", want, logs())
				}
			}
			r.closeAll()
		})
	})

	t.Run("MCP bind error", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			bindErr := errors.New("address already in use")
			r := &startRig{log: &startLog{}, bindErr: map[string]error{"mcp": bindErr}}
			_, err := r.start()
			if !errors.Is(err, bindErr) {
				t.Errorf("startServers = %v, want the MCP bind error", err)
			}
			if want := "MCP listener: listen :mcp: address already in use"; err == nil || err.Error() != want {
				t.Errorf("startServers error = %v, want %q", err, want)
			}
			synctest.Wait()
			if r.log.has("serve:") {
				t.Errorf("a Serve ran after the MCP bind failed: %v", r.log.get())
			}
			r.closeAll()
		})
	})

	// The error names the server; the internal port's keeps the bare text.
	for port, prefix := range map[string]string{"internal": "", "operator": "operator API: ", "public": "public API: "} {
		t.Run("bind error of the "+port+" port", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				bindErr := errors.New(port + ": address already in use")
				r := &startRig{log: &startLog{}, bindErr: map[string]error{port: bindErr}}
				_, err := r.start()
				if !errors.Is(err, bindErr) {
					t.Errorf("startServers = %v, want the %s bind error", err, port)
				}
				if want := prefix + "listen :" + port + ": " + bindErr.Error(); err == nil || err.Error() != want {
					t.Errorf("startServers error = %v, want %q", err, want)
				}
				synctest.Wait()
				if r.log.has("serve:") {
					t.Errorf("a Serve ran although the %s bind failed: %v", port, r.log.get())
				}
				if len(r.listeners) == 0 {
					t.Fatalf("no port was taken before the %s bind; the release is not observed", port)
				}
				for i, ln := range r.listeners {
					select {
					case <-ln.closed:
					default:
						t.Errorf("port %d taken before the %s bind is still held after the bind failed", i+1, port)
					}
				}
				r.closeAll()
			})
		})
	}

	t.Run("Serve error of the internal server", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			serveErr := errors.New("internal serve failed")
			r := &startRig{log: &startLog{}, serveErr: map[string]error{"internal": serveErr}}
			errs, err := r.start()
			if err != nil {
				t.Fatalf("startServers: %v", err)
			}
			out := waitOutcome(context.Background(), errs)
			if out.err == nil || !strings.Contains(out.err.Error(), serveErr.Error()) {
				t.Errorf("waitOutcome = %v, want the server error %q", out.err, serveErr)
			}
			r.closeAll()
		})
	})

	t.Run("signal", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r := &startRig{log: &startLog{}}
			errs, err := r.start()
			if err != nil {
				t.Fatalf("startServers: %v", err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			synctest.Wait()
			cancel()
			if out := waitOutcome(ctx, errs); out.err != nil {
				t.Errorf("waitOutcome after the signal = %v, want the signal outcome", out.err)
			}
			r.closeAll()
		})
	})

	t.Run("Serve ended by a shutdown is no error", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r := &startRig{log: &startLog{}, serveErr: map[string]error{
				"mcp": http.ErrServerClosed, "internal": http.ErrServerClosed,
				"operator": http.ErrServerClosed, "public": http.ErrServerClosed,
			}}
			errs, err := r.start()
			if err != nil {
				t.Fatalf("startServers: %v", err)
			}
			synctest.Wait()
			select {
			case err := <-errs:
				t.Errorf("the error channel got %v after every Serve returned http.ErrServerClosed, want nothing", err)
			default:
			}
			r.closeAll()
		})
	})

	t.Run("a server without a bind takes a TCP port", func(t *testing.T) {
		served := make(chan net.Listener, 1)
		_, err := startServers(nil, servedServer{name: "public API", addr: "127.0.0.1:0", srv: listenerServe(served)})
		if err != nil {
			t.Fatalf("startServers: %v", err)
		}
		ln := <-served
		defer func() { _ = ln.Close() }()
		if network := ln.Addr().Network(); network != "tcp" {
			t.Errorf("the listener's network = %q, want tcp", network)
		}
	})

	t.Run("Serve error of the MCP listener after its bind", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			acceptErr := errors.New("accept: too many open files")
			mcpLn := newStartLn()
			mcpLn.acceptErr, mcpLn.failAccept = acceptErr, make(chan struct{})
			internalLn := newStartLn()

			mcpSrv := mcpentry.NewServer(http.NotFoundHandler(), mcpentry.NewInflight())
			internalSrv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/healthz" {
					w.WriteHeader(http.StatusOK)
					return
				}
				http.NotFound(w, r)
			})}
			errs, err := startServers(
				&servedServer{name: "MCP listener", addr: ":mcp", srv: mcpSrv.HTTP,
					bind: func(string) (net.Listener, error) { return mcpLn, nil }},
				servedServer{addr: ":internal", srv: internalSrv,
					bind: func(string) (net.Listener, error) { return internalLn, nil }},
			)
			if err != nil {
				t.Fatalf("startServers: %v", err)
			}

			tr := &http.Transport{DialContext: internalLn.dial}
			resp, err := (&http.Client{Transport: tr}).Get("http://pipe/healthz")
			if err != nil {
				t.Fatalf("GET /healthz of the internal server: %v", err)
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Errorf("internal /healthz = %d, want 200 while the MCP listener serves", resp.StatusCode)
			}
			tr.CloseIdleConnections()

			close(mcpLn.failAccept)
			out := waitOutcome(context.Background(), errs)
			if out.err == nil || !errors.Is(out.err, acceptErr) || !strings.Contains(out.err.Error(), "MCP listener") {
				t.Errorf("waitOutcome = %v, want the server error of the MCP listener", out.err)
			}
			_ = internalSrv.Close()
			_ = mcpLn.Close()
		})
	})
}

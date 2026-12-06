package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
)

// servable is the start seam of an HTTP server; *http.Server satisfies it.
type servable interface {
	Serve(l net.Listener) error
}

// bindFunc takes a port: it returns a listener on addr or the error that
// prevented it.
type bindFunc func(addr string) (net.Listener, error)

// listenTCP is the bind of every port but the MCP listener's.
func listenTCP(addr string) (net.Listener, error) {
	return net.Listen("tcp", addr)
}

// servedServer is one server startServers runs.
type servedServer struct {
	// name prefixes the server's errors and names it in the log; empty
	// for the internal port, whose errors keep their bare text.
	name string
	addr string
	srv  servable
	// bind takes addr; nil means listenTCP.
	bind bindFunc
}

func (s servedServer) label() string {
	if s.name == "" {
		return "HTTP server"
	}
	return s.name
}

// startServers binds the ports and starts serving.
//
// Order: the MCP listener's port first (mcp, optional), then every other
// port in the order given; only after every bind succeeded does any server
// start Serve, each in its own goroutine. So the internal port — and its
// /ready — serves nothing until the MCP port is taken. A bind error is
// returned before any Serve starts; the ports already taken are released.
//
// An error of Serve of any server (other than the http.ErrServerClosed of a
// shutdown) goes to the returned channel. startServers owns it: it has room
// for one error per server, so no Serve goroutine ever blocks on it, and
// waitOutcome is its only reader.
func startServers(mcp *servedServer, others ...servedServer) (<-chan error, error) {
	servers := make([]servedServer, 0, len(others)+1)
	if mcp != nil {
		servers = append(servers, *mcp)
	}
	servers = append(servers, others...)

	listeners := make([]net.Listener, 0, len(servers))
	for _, s := range servers {
		bind := s.bind
		if bind == nil {
			bind = listenTCP
		}
		ln, err := bind(s.addr)
		if err != nil {
			for _, taken := range listeners {
				_ = taken.Close() // releasing a port nobody serves; the bind error is what matters
			}
			if s.name == "" {
				return nil, fmt.Errorf("listen %s: %w", s.addr, err)
			}
			return nil, fmt.Errorf("%s: listen %s: %w", s.name, s.addr, err)
		}
		listeners = append(listeners, ln)
	}

	errs := make(chan error, len(servers))
	for i, s := range servers {
		ln := listeners[i]
		slog.Info(s.label()+" listening", "addr", ln.Addr().String())
		go func() {
			if err := s.srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
				if s.name != "" {
					err = fmt.Errorf("%s: %w", s.name, err)
				}
				errs <- err
			}
		}()
	}
	return errs, nil
}

// runOutcome is what ended the serving phase: a stop signal (err nil) or the
// error of a server.
type runOutcome struct {
	err error
}

// waitOutcome waits for the stop signal (ctx done) or the first error of a
// server. It is the only reader of errs. An error already in errs wins over
// a signal that is ready at the same time: the process then exits for the
// failed server instead of stopping as if all were well.
func waitOutcome(ctx context.Context, errs <-chan error) runOutcome {
	select {
	case err := <-errs:
		return runOutcome{err: err}
	case <-ctx.Done():
		select {
		case err := <-errs:
			return runOutcome{err: err}
		default:
			return runOutcome{}
		}
	}
}

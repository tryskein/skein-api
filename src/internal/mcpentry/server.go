package mcpentry

import (
	"context"
	"net"
	"net/http"
	"time"
)

// Connection limits of the internal port and of the MCP listener: one
// definition, used by both servers.
//
// ReadTimeout bounds reading a request's headers and body only: net/http
// lifts the read deadline once the body is consumed (at once for a request
// without one), before a long-running response, so MCP SSE streams and
// monitor long-polls are not cut by it. IdleTimeout bounds a kept-alive
// connection between requests. The MCP listener has no WriteTimeout: it would
// cut those streams. The internal port has none either; the limits the two
// share are those of reading.
const (
	ReadHeaderTimeout = 10 * time.Second
	ReadTimeout       = 30 * time.Second
	IdleTimeout       = 120 * time.Second
)

// HandlerExitGrace is how long, after the shutdown deadline, Stop goes on
// waiting for the listener's handlers to return; closing the connections is
// spent inside it. It is carved out of the process's shutdown budget, not
// added to it: the HTTP servers get the budget minus this grace
// (cmd/api/shutdown.go).
const HandlerExitGrace = 5 * time.Second

// Stopper is the shutdown seam of a server; *http.Server satisfies it.
type Stopper interface {
	Shutdown(ctx context.Context) error
	Close() error
}

// StopResult is the outcome of Stop.
type StopResult int

const (
	// Stopped — the server is shut down, admission is closed and no
	// handler of the listener runs.
	Stopped StopResult = iota
	// HandlersRunning — handlers of the listener did not return within
	// HandlerExitGrace after their connections were closed. The process
	// must not tear down what they use (the database pool, the workers).
	HandlersRunning
)

// Server is the HTTP server of the MCP listener together with its admission
// gate.
type Server struct {
	HTTP     *http.Server
	Inflight *Inflight
}

// NewServer returns the server of the MCP listener. handler is the
// listener's router (NewRouter), built with the same inflight. The
// connection limits are the internal port's; there is no write limit, so a
// GET stream lives as long as the client keeps it.
// net/http's built-in answer to "OPTIONS *" is off: that request reaches
// handler like any other, so it passes the gate, is observed and is answered
// by the route table.
func NewServer(handler http.Handler, inflight *Inflight) *Server {
	if handler == nil {
		panic("mcpentry.NewServer: handler is nil")
	}
	if inflight == nil {
		panic("mcpentry.NewServer: inflight is nil")
	}
	return &Server{
		HTTP: &http.Server{
			Handler:                      handler,
			DisableGeneralOptionsHandler: true,
			ReadHeaderTimeout:            ReadHeaderTimeout,
			ReadTimeout:                  ReadTimeout,
			IdleTimeout:                  IdleTimeout,
		},
		Inflight: inflight,
	}
}

// Bind takes the listener's port synchronously. The caller binds it before
// any other server starts serving, so readiness of the internal port implies
// the MCP port is taken.
func Bind(addr string) (net.Listener, error) {
	return net.Listen("tcp", addr)
}

// Stop stops the server: srv.Shutdown(ctx), then admission is closed on
// either outcome. If Shutdown did not finish within ctx, admission is closed
// first, then srv.Close (closing the connections cancels the requests'
// contexts). On both outcomes Stop then waits for the count of active
// handlers to reach zero until HandlerExitGrace after ctx's deadline — an
// absolute moment, so the time Close takes is spent inside the grace. A ctx
// without a deadline gets the grace from the moment Shutdown returned.
//
// Close itself is not bounded here; a caller that must not outlive a
// deadline waits for Stop no longer than that (cmd/api/shutdown.go).
//
// The waits use only the standard library's contexts and timers.
func Stop(ctx context.Context, srv Stopper, gate *Inflight) StopResult {
	err := srv.Shutdown(ctx)
	exitBy, ok := ctx.Deadline()
	if !ok {
		exitBy = time.Now()
	}
	exitBy = exitBy.Add(HandlerExitGrace)
	gate.CloseAdmission()
	if err != nil {
		_ = srv.Close() // the result is the handlers' exit below, not this error
	}
	// After a clean Shutdown no connection is left, so the count is
	// already zero and the wait returns at once.
	grace, cancel := context.WithDeadline(context.Background(), exitBy)
	defer cancel()
	if gate.Wait(grace) != nil {
		return HandlersRunning
	}
	return Stopped
}

// Stop stops s; see the package function Stop.
func (s *Server) Stop(ctx context.Context) StopResult {
	return Stop(ctx, s.HTTP, s.Inflight)
}

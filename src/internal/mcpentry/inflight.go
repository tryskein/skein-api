package mcpentry

import (
	"context"
	"log/slog"
	"net/http"
	"sync"
)

// Inflight is the admission gate of the MCP listener and the count of its
// active handlers.
//
// A request's handler is active from the moment the gate admits it until its
// ServeHTTP returns. The gate takes one decision per request under one lock:
// either admission is open and the request is counted before the next link
// runs, or admission is closed and the request gets 503 without reaching any
// product link. There is no moment in which a request has entered the
// listener's router, admission is closed, and the request is neither counted
// nor refused — so once admission is closed and the count is zero, no handler
// of the listener runs or can start.
//
// net/http alone cannot give this: it checks its shutdown state before
// calling ServeHTTP, so a request accepted just before Close can still enter
// the handler afterwards, and a bare counter could read zero while such a
// request is on its way in.
//
// The zero value is not usable; build one with NewInflight.
type Inflight struct {
	mu     sync.Mutex
	closed bool
	active int
	// idle is closed while active is zero and replaced by an open channel
	// when the first handler is admitted; Wait selects on it, so waiting
	// needs no polling and no clock of its own.
	idle chan struct{}
}

// NewInflight returns an open gate with no active handlers.
func NewInflight() *Inflight {
	idle := make(chan struct{})
	close(idle)
	return &Inflight{idle: idle}
}

// admit decides one request: true — admission was open and the request is
// now counted; false — admission is closed and the request must be refused.
func (g *Inflight) admit() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return false
	}
	if g.active == 0 {
		g.idle = make(chan struct{})
	}
	g.active++
	return true
}

// release ends the count of one admitted request.
func (g *Inflight) release() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.active--
	if g.active == 0 {
		close(g.idle)
	}
}

// CloseAdmission closes the gate: every request that reaches it afterwards
// gets 503. Requests already admitted keep running and stay counted.
// Closing an already closed gate does nothing.
func (g *Inflight) CloseAdmission() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.closed = true
}

// Wait returns nil once no admitted handler is active, or ctx.Err() if ctx
// ends first. With admission still open a new request can be admitted right
// after Wait returns; the gate is meant to be closed first.
func (g *Inflight) Wait(ctx context.Context) error {
	g.mu.Lock()
	idle := g.idle
	g.mu.Unlock()
	select {
	case <-idle:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Gate is the middleware of the gate. It is the first link on the root of
// the listener's router, so a refused request reaches nothing else: not the
// metrics, not the log, not a handler.
func (g *Inflight) Gate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !g.admit() {
			writeShuttingDown(w)
			return
		}
		defer g.release()
		next.ServeHTTP(w, r)
	})
}

// writeShuttingDown is the 503 of a request that came after admission
// closed. The process is stopping; a client retries against another replica.
func writeShuttingDown(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Connection", "close")
	w.WriteHeader(http.StatusServiceUnavailable)
	if _, err := w.Write([]byte(`{"error":"service_unavailable"}`)); err != nil {
		slog.Debug("write mcp listener 503 failed", "error", err)
	}
}

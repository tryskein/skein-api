package mcpentry

import (
	"bufio"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"time"
)

// TestNewServer_OptionsAsteriskReachesTheRouter — "OPTIONS *" on the
// listener's connection is a request like any other: it reaches the handler
// the server was built with (the listener's router, with its gate, metrics
// and route table), not net/http's built-in answer, which replies 200 before
// any handler runs.
func TestNewServer_OptionsAsteriskReachesTheRouter(t *testing.T) {
	var seen atomic.Value
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen.Store(r.Method + " " + r.RequestURI)
		w.WriteHeader(http.StatusTeapot)
	})
	srv := NewServer(h, NewInflight())

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	go func() { _ = srv.HTTP.Serve(ln) }()
	t.Cleanup(func() { _ = srv.HTTP.Close() })

	conn, err := net.DialTimeout("tcp", ln.Addr().String(), 5*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := conn.Write([]byte("OPTIONS * HTTP/1.1\r\nHost: mcp.test\r\nConnection: close\r\n\r\n")); err != nil {
		t.Fatalf("write: %v", err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusTeapot {
		t.Errorf("OPTIONS * = %d, want the handler's %d", resp.StatusCode, http.StatusTeapot)
	}
	if got, _ := seen.Load().(string); got != "OPTIONS *" {
		t.Errorf("the handler saw %q, want %q", got, "OPTIONS *")
	}
}

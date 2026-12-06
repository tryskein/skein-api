package mcpentry

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"skein-api/internal/auth"
)

// TestRouterTable_KeyedMethodsReachTheMCPReceiver — matrix row 22 (US-8,
// P-9, US-1): with a valid key, PROPFIND (a method chi does not route) and
// PUT on /mcp and /mcp/ reach the MCP receiver of Deps with their own
// method, without Cookie, Authorization or any X-Skein-* but the key, and
// are counted under entry="mcp"; an initialize on /mcp/ reaches the receiver
// exactly as on /mcp. The observation is at the receiver: the SDK itself
// answers such methods with a 404 the router's own 404 cannot be told from.
func TestRouterTable_KeyedMethodsReachTheMCPReceiver(t *testing.T) {
	s := newStripRig(t, "https://edge.test")

	for _, tc := range []struct {
		method, path, series string
	}{
		{"PROPFIND", PathMCP, `http_requests_total{entry="mcp",method="other",path="unmatched",status="200"}`},
		{"PROPFIND", PathMCPSlash, `http_requests_total{entry="mcp",method="other",path="unmatched",status="200"}`},
		{http.MethodPut, PathMCP, `http_requests_total{entry="mcp",method="PUT",path="/mcp",status="200"}`},
		{http.MethodPut, PathMCPSlash, `http_requests_total{entry="mcp",method="PUT",path="/mcp/",status="200"}`},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			before := scrapeSeries(t, tc.series)
			rec := httptest.NewRecorder()
			s.router.ServeHTTP(rec, s.request(tc.method, tc.path, s.key))
			if rec.Code != http.StatusOK {
				t.Fatalf("%s %s with a valid key = %d, want the receiver's 200; body %s", tc.method, tc.path, rec.Code, rec.Body.String())
			}
			got, hits := s.mcp.take()
			if hits != 1 {
				t.Fatalf("the MCP receiver was reached %d times, want 1", hits)
			}
			s.mcp.mu.Lock()
			method := s.mcp.method
			s.mcp.mu.Unlock()
			if method != tc.method {
				t.Errorf("the receiver got method %q, want %q", method, tc.method)
			}
			for name := range got {
				lower := strings.ToLower(name)
				if lower == "cookie" || lower == "authorization" ||
					(strings.HasPrefix(lower, "x-skein-") && lower != strings.ToLower(auth.HeaderAPIKey)) {
					t.Errorf("%s reached the receiver", name)
				}
			}
			if v := scrapeSeries(t, tc.series) - before; v != 1 {
				t.Errorf("%s moved by %v, want 1", tc.series, v)
			}
		})
	}

	t.Run("initialize on /mcp/ as on /mcp", func(t *testing.T) {
		body := []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18",` +
			`"capabilities":{},"clientInfo":{"name":"router-integ","version":"1"}}}`)
		type seen struct {
			method string
			body   string
			header http.Header
		}
		observe := func(path string) seen {
			t.Helper()
			req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			req.Header.Set(auth.HeaderAPIKey, s.key)
			rec := httptest.NewRecorder()
			s.router.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("initialize on %s = %d", path, rec.Code)
			}
			got, hits := s.mcp.take()
			if hits != 1 {
				t.Fatalf("initialize on %s reached the receiver %d times", path, hits)
			}
			s.mcp.mu.Lock()
			defer s.mcp.mu.Unlock()
			return seen{method: s.mcp.method, body: string(s.mcp.body), header: got}
		}
		plain, slash := observe(PathMCP), observe(PathMCPSlash)
		if plain.method != slash.method || plain.body != slash.body {
			t.Errorf("/mcp/ got %s %q, /mcp got %s %q", slash.method, slash.body, plain.method, plain.body)
		}
		for _, name := range []string{"Content-Type", "Accept", auth.HeaderAPIKey} {
			if plain.header.Get(name) != slash.header.Get(name) {
				t.Errorf("%s differs: /mcp %q, /mcp/ %q", name, plain.header.Get(name), slash.header.Get(name))
			}
		}
	})
}

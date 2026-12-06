package handler

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"skein-api/internal/auth"
	mcptools "skein-api/internal/mcp/tools"
)

// A monitor token of the right shape; the loader reads no credential.
var loaderTestToken = auth.MonitorTokenTag + strings.Repeat("a", auth.MonitorTokenLen-len(auth.MonitorTokenTag))

func loaderGet(h http.Handler, path string, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// Matrix row #142 (R-10, INV-16): the body served is the loader, and the
// digest of the bytes actually written is the one the mint bakes into every
// start command.
func TestAgentLoader_ServesTheLoaderWithItsDigest(t *testing.T) {
	h := NewAgentLoaderHandler(mcptools.ServedLoader())
	rec := loaderGet(http.HandlerFunc(h.Loader), "/agent/v1/monitor-loader", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/x-python") {
		t.Errorf("Content-Type = %q, want text/x-python", ct)
	}
	body := rec.Body.Bytes()
	if string(body) != mcptools.ServedLoader() {
		t.Fatalf("served body (%d bytes) is not the loader (%d bytes)", len(body), len(mcptools.ServedLoader()))
	}
	sum := sha256.Sum256(body)
	if got := hex.EncodeToString(sum[:]); got != h.SHA256() {
		t.Fatalf("SHA-256 of the served bytes = %s, handler SHA256() = %s", got, h.SHA256())
	}
}

// Matrix row #142: two different callers — other user headers, with and
// without a monitor token — get the same bytes. The route's gates on the
// assembled MCP listener are tested in cmd/api (mcp_listener_integ_test.go).
func TestAgentLoader_SameBytesForEveryCaller(t *testing.T) {
	h := NewAgentLoaderHandler(mcptools.ServedLoader())
	r := http.HandlerFunc(h.Loader)
	first := loaderGet(r, "/agent/v1/monitor-loader", map[string]string{
		auth.HeaderUserID: "00000000-0000-0000-0000-000000000001",
	})
	second := loaderGet(r, "/agent/v1/monitor-loader", map[string]string{
		auth.HeaderUserID: "00000000-0000-0000-0000-000000000002",
		auth.HeaderAPIKey: loaderTestToken,
	})
	if first.Code != http.StatusOK || second.Code != http.StatusOK {
		t.Fatalf("statuses = %d, %d, want 200, 200", first.Code, second.Code)
	}
	if first.Body.String() != second.Body.String() {
		t.Fatalf("two callers got different bodies (%d and %d bytes)", first.Body.Len(), second.Body.Len())
	}
}

package mcp

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestJSONRPCSessionErrors_TextPlainOfAnotherStatusFlushesAtOnce: a
// text/plain POST answer whose status is not one of the session errors is
// not held back: what the handler wrote reaches the client when it flushes,
// before the handler returns.
func TestJSONRPCSessionErrors_TextPlainOfAnotherStatusFlushesAtOnce(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusInternalServerError} {
		rec := httptest.NewRecorder()
		next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(status)
			if _, err := w.Write([]byte("partial\n")); err != nil {
				t.Errorf("writing: %v", err)
				return
			}
			w.(http.Flusher).Flush()
			if !rec.Flushed || rec.Body.String() != "partial\n" {
				t.Errorf("status %d: after Flush the client has %q (flushed %v), want %q",
					status, rec.Body.String(), rec.Flushed, "partial\n")
			}
		})
		jsonRPCSessionErrors(next).ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/mcp", nil))
		if rec.Code != status {
			t.Errorf("status = %d, want %d", rec.Code, status)
		}
	}
}

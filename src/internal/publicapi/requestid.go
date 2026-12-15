package publicapi

// requestid.go — the id of a request of the public API. Every response
// carries it in X-Request-Id, every problem document in requestId, and every
// log line written while the request is served in the attribute requestId.

import (
	"context"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"

	"github.com/google/uuid"

	"skein-api/internal/apikeys"
)

// RequestIDHeader is the header of the request id, in the request (a client
// may propose one) and in every response.
const RequestIDHeader = "X-Request-Id"

// RequestIDAttr is the name of the request id in a problem document and in a
// log line.
const RequestIDAttr = "requestId"

// maxRequestIDLen is the longest request id a client may propose.
const maxRequestIDLen = 128

// requestScope is the request id of one request and whether its response
// has ended. Work the request started that goes on after the response (the
// continuation of an import after 202) still holds the context; its log
// lines no longer carry the request id.
type requestScope struct {
	id    string
	ended atomic.Bool
}

type requestScopeKey struct{}

// requestID assigns the request id before anything else of the request
// runs: the id the client proposed when it is acceptable (acceptRequestID),
// otherwise a new UUID. The response header is set before the next handler,
// so every response carries it, a panic's and a cut-off one's included.
func requestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, ok := acceptRequestID(r.Header.Values(RequestIDHeader))
		if !ok {
			id = uuid.NewString()
		}
		w.Header().Set(RequestIDHeader, id)
		scope := &requestScope{id: id}
		defer scope.ended.Store(true)
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), requestScopeKey{}, scope)))
	})
}

// acceptRequestID reports whether the X-Request-Id values of a request are
// one id the API takes over: 1..128 characters of A-Z a-z 0-9 . _ : -, not
// in the form of an API key or its prefix (apikeys.KeyTag, any case), which
// must not be echoed or logged. Anything else is ignored, not refused.
func acceptRequestID(values []string) (string, bool) {
	if len(values) != 1 {
		return "", false
	}
	v := values[0]
	if v == "" || len(v) > maxRequestIDLen {
		return "", false
	}
	if len(v) >= len(apikeys.KeyTag) && strings.EqualFold(v[:len(apikeys.KeyTag)], apikeys.KeyTag) {
		return "", false
	}
	for i := 0; i < len(v); i++ {
		c := v[i]
		switch {
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9',
			c == '.', c == '_', c == ':', c == '-':
		default:
			return "", false
		}
	}
	return v, true
}

// RequestIDFrom is the request id of ctx, "" outside a request of the public
// API.
func RequestIDFrom(ctx context.Context) string {
	if s, ok := ctx.Value(requestScopeKey{}).(*requestScope); ok {
		return s.id
	}
	return ""
}

// RequestIDAttrs is the log attribute of the request id of ctx while its
// response has not ended; nil outside a request or after its response.
func RequestIDAttrs(ctx context.Context) []slog.Attr {
	if s, ok := ctx.Value(requestScopeKey{}).(*requestScope); ok && !s.ended.Load() {
		return []slog.Attr{slog.String(RequestIDAttr, s.id)}
	}
	return nil
}

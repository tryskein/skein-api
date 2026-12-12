package mcp

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// mcpSessionErrorCode is the JSON-RPC error code jsonRPCSessionErrors uses
// for "the Mcp-Session-Id on this request does not identify a usable
// session" — missing, unknown, malformed, or explicitly terminated. It sits
// in the JSON-RPC 2.0 spec's "server error" reserved range (-32000..-32099,
// §5.1) and is not one of mcp-go's own assigned codes — checked against
// github.com/mark3labs/mcp-go/mcp@v1.8.0 mcp/types.go: PARSE_ERROR -32700,
// INVALID_REQUEST -32600, METHOD_NOT_FOUND -32601, INVALID_PARAMS -32602,
// INTERNAL_ERROR -32603, RESOURCE_NOT_FOUND -32002, HEADER_MISMATCH -32020,
// MISSING_REQUIRED_CLIENT_CAPABILITY -32021, UNSUPPORTED_PROTOCOL_VERSION
// -32022, URL_ELICITATION_REQUIRED -32042, REQUEST_INTERRUPTED -32800 — so a client
// that wants to special-case a dead session can match on this without
// colliding with the library's own set.
const mcpSessionErrorCode = -32001

// jsonRPCSessionErrors rewrites the session errors mcp-go's POST handler
// produces (knownSessionErrors, verified against v1.8.0) from a bare
// text/plain body into a JSON-RPC 2.0 error object, so an MCP client parses
// the failure as an answer to its call instead of an opaque transport error
// (sk-303.10): the dead-session 404s of handlePost ("Invalid session ID",
// "Session terminated") and of handleSamplingResponse, which handlePost
// dispatches into for a POST body shaped like a sampling response (the same
// two plus "No active session found for the given session ID"), and the 400
// handlePost answers a request other than initialize that carries no
// Mcp-Session-Id at all ("Missing session ID"; v1.5.0 answered it with the
// 404 "Invalid session ID").
//
// The STATUS is kept on purpose — 404 is the HTTP-level signal "this
// session no longer exists on this server", 400 the spec's answer to a
// request that names no session — and anything keying off status codes (a
// proxy, a metrics label) keeps working unchanged. Only the BODY shape
// changes. The original message text survives in error.data.detail so the
// "missing" vs "invalid id" vs "terminated" vs "no active session"
// distinction is not lost.
//
// Response id: the id of the request, when the POST body is a JSON-RPC
// request (a method and an id), as JSON-RPC 2.0 §5 asks, so a client that
// matches answers by id can tie the error to its call. mcp-go decodes that
// id too, but writes a plain-text body and does not hand the id to this
// wrapper, so the wrapper keeps its own copy of the body: bodyCapture
// records the bytes as mcp-go reads them, and the body mcp-go reads is
// the client's, unchanged. The id is null for anything else: a
// notification (no id), a client's response to a server request (its id
// names the server's request, not a call of the client's), a body that is
// not one JSON object, or a body longer than maxRequestBodyBytes, which
// mcp-go refuses itself before any session check.
//
// Scoped to POST only: a POST is a call that waits for a JSON-RPC answer.
// GET opens the notification stream and DELETE ends a session; neither
// carries a call to answer, so their session errors stay as mcp-go writes
// them — see Setup's doc comment ("Dead-session behaviour: POST vs GET").
//
// Scoped narrower than "any POST 400 or 404", too (sk-303.14 hardening): a
// response is only ever a REWRITE candidate when its status is one of
// knownSessionErrors and it is also text/plain (what mcp-go's
// writeHTTPError always sets) — see sessionErrorRewriter.WriteHeader — and
// even then flush() only rewrites it if the body is verbatim one of the
// messages knownSessionErrors lists for that status. Anything else — a JSON
// 404 from some future handler, a text/plain 400 about the content type, a
// text/plain 404 that says something we don't recognize — is forwarded
// byte-for-byte, headers included, untouched. Without this a route that
// starts returning an unrelated 400 or 404 on POST would be silently
// mislabelled as a session error.
func jsonRPCSessionErrors(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			next.ServeHTTP(w, r)
			return
		}
		rw := &sessionErrorRewriter{ResponseWriter: w}
		if r.Body != nil && r.Body != http.NoBody {
			rw.body = &bodyCapture{ReadCloser: r.Body, limit: maxRequestBodyBytes}
			r.Body = rw.body
		}
		next.ServeHTTP(rw, r)
		rw.flush()
	})
}

// maxRequestBodyBytes bounds the body of a POST to /mcp. Setup passes it to
// mcp-go (server.WithMaxRequestBodyBytes), which refuses a longer body with
// 413, and bodyCapture keeps at most this many bytes, so the copy a request
// holds is never larger than the body mcp-go accepts.
const maxRequestBodyBytes = server.DefaultMaxRequestBodyBytes

// bodyCapture is the request body as mcp-go reads it, with a copy of the
// bytes read kept for sessionErrorRewriter: it passes every Read through
// unchanged and only records what went by. A body longer than limit is not
// kept (overflow): mcp-go answers it with 413 before any session check.
//
// mcp-go reads the whole body in ServeHTTP before it handles the request,
// and the rewriter reads the copy only after next.ServeHTTP has returned,
// so the two never run at the same time.
type bodyCapture struct {
	io.ReadCloser
	limit    int64
	buf      bytes.Buffer
	overflow bool
}

func (c *bodyCapture) Read(p []byte) (int, error) {
	n, err := c.ReadCloser.Read(p)
	if n > 0 && !c.overflow {
		if int64(c.buf.Len()+n) > c.limit {
			c.overflow = true
			c.buf = bytes.Buffer{}
		} else {
			c.buf.Write(p[:n])
		}
	}
	return n, err
}

// requestID is the id of the JSON-RPC request in the captured body, or the
// null id when there is none to echo: see jsonRPCSessionErrors' doc comment
// ("Response id"). It decodes the id as mcp-go does (mcp.RequestId: a
// string or a number).
func (c *bodyCapture) requestID() mcp.RequestId {
	if c == nil || c.overflow {
		return mcp.NewRequestId(nil)
	}
	var msg struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
	}
	if err := json.Unmarshal(c.buf.Bytes(), &msg); err != nil || msg.Method == "" || len(msg.ID) == 0 {
		return mcp.NewRequestId(nil)
	}
	var id mcp.RequestId
	if err := json.Unmarshal(msg.ID, &id); err != nil {
		return mcp.NewRequestId(nil)
	}
	return id
}

// knownSessionErrors is the exact, closed set of text/plain error bodies,
// by status, that mcp-go v1.8.0's POST path (server/streamable_http.go,
// written by writeHTTPError, which sets the same text/plain content type and
// trailing newline as http.Error) uses for "this request does not identify
// a usable session": handlePost's own session-ID validation ("Missing
// session ID" with 400; "Invalid session ID", "Session terminated" with 404)
// and handleSamplingResponse's dead-session 404s, which handlePost also
// dispatches into for a POST body shaped like a sampling response (the same
// two 404 messages, plus "No active session found for the given session
// ID"). flush() only rewrites a buffered body that is verbatim one of the
// messages listed for its status — anything else that happens to 400 or 404
// on POST (a bad content type, a future mcp-go error, a route we haven't
// imagined yet) is forwarded untouched rather than mislabelled as a session
// error. handleSamplingResponse's own 400s ("Missing session ID for sampling
// response", "Invalid request ID in sampling response", …) are left out:
// they describe a malformed sampling response, not a session.
var knownSessionErrors = map[int]map[string]bool{
	http.StatusBadRequest: {
		"Missing session ID": true,
	},
	http.StatusNotFound: {
		"Invalid session ID": true,
		"Session terminated": true,
		"No active session found for the given session ID": true,
	},
}

// isTextPlainContentType reports whether contentType is the (case-
// insensitive) "text/plain" media type http.Error always sets — the only
// content type any of knownSessionErrors is ever served under, and the
// cheap first-pass filter WriteHeader uses to decide whether a 400 or 404 is
// even a rewrite CANDIDATE before buffering its body. A prefix check is
// enough here: this only ever needs to recognize http.Error's own fixed
// "text/plain; charset=utf-8", not parse an arbitrary caller-supplied media
// type per RFC 7231.
func isTextPlainContentType(contentType string) bool {
	return strings.HasPrefix(strings.ToLower(contentType), "text/plain")
}

// sessionErrorRewriter holds back a candidate response body (a status
// knownSessionErrors lists, text/plain) instead of forwarding it
// immediately, so jsonRPCSessionErrors can replace it with a JSON-RPC error
// object once the wrapped handler is done writing AND the body turns out to
// actually be one of the messages listed for that status. Every other
// status/content-type/body combination passes straight through untouched.
//
// It forwards http.Flusher and http.Hijacker to the underlying
// ResponseWriter and implements Unwrap (sk-303.14): embedding the bare
// http.ResponseWriter INTERFACE only promotes the three methods that
// interface itself declares (Header/Write/WriteHeader) — Go does not
// promote Flush/Hijack through an embedded interface field even though the
// concrete value stored in it supports them. Without the explicit methods
// below, `w.(http.Flusher)` on a *sessionErrorRewriter always fails, and
// mcp-go's handlePost silently stops flushing mid-call SSE notifications on
// every POST — not just the ones that end up 404ing.
type sessionErrorRewriter struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
	intercept   bool
	buf         bytes.Buffer
	// body is the request body mcp-go reads; nil for a POST without one.
	body *bodyCapture
}

// Compile-time guarantee that the interface-promotion gap above can't
// silently come back: if a future edit again embeds a bare interface
// instead of forwarding these methods, the package fails to build.
var (
	_ http.Flusher  = (*sessionErrorRewriter)(nil)
	_ http.Hijacker = (*sessionErrorRewriter)(nil)
)

func (w *sessionErrorRewriter) WriteHeader(status int) {
	if w.wroteHeader {
		return
	}
	w.wroteHeader = true
	w.status = status
	if knownSessionErrors[status] != nil && isTextPlainContentType(w.Header().Get("Content-Type")) {
		// Held back — flush() rewrites it once next.ServeHTTP has returned,
		// the full body is known, AND that body actually matches one of
		// the messages knownSessionErrors lists for this status; otherwise
		// flush() forwards it untouched. Gating on status and content type
		// here means any other response (e.g. a hypothetical JSON 404)
		// skips buffering entirely and is written straight through below.
		w.intercept = true
		return
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *sessionErrorRewriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	if w.intercept {
		return w.buf.Write(p)
	}
	return w.ResponseWriter.Write(p)
}

// Flush implements http.Flusher by delegating to the underlying
// ResponseWriter — see the type doc comment for why this has to be spelled
// out explicitly. mcp-go's handlePost (server/streamable_http.go, the
// notification-drain goroutine and the post-HandleMessage drain loop)
// flushes after every notification it writes onto a POST response upgraded
// to SSE; a no-op Flush doesn't error, it just silently defeats timely
// delivery.
//
// While a candidate body is still held back for the knownSessionErrors
// decision (w.intercept), Flush is a deliberate no-op: nothing has reached
// the real ResponseWriter yet, and flushing here would either panic
// (WriteHeader was never actually called on it) or leak the held-back
// buffer to the client before flush() has decided whether to rewrite it —
// breaking the interception this type exists to do.
func (w *sessionErrorRewriter) Flush() {
	if w.intercept {
		return
	}
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Hijack implements http.Hijacker by delegating to the underlying
// ResponseWriter, for the same interface-promotion reason as Flush.
// mcp-go's POST path does not hijack the connection today, but a wrapper
// that silently downgrades an optional capability of the writer it wraps
// is exactly the class of bug this file exists to eliminate.
func (w *sessionErrorRewriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	h, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, http.ErrNotSupported
	}
	return h.Hijack()
}

// Unwrap exposes the underlying ResponseWriter per net/http's documented
// wrapping convention — http.ResponseController's doc comment: "The
// ResponseWriter should be the original value passed to the
// Handler.ServeHTTP method, or have an Unwrap method returning the
// original ResponseWriter." Flush/Hijack above already satisfy a direct
// type assertion on their own (which is what mcp-go actually uses), but
// Unwrap keeps this type well-behaved for anything that walks the wrapper
// chain via http.NewResponseController instead.
func (w *sessionErrorRewriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

// flush emits the rewritten body once the wrapped handler has returned. A
// no-op unless intercept was set, i.e. unless the wrapped handler actually
// wrote a status knownSessionErrors lists with a text/plain content type —
// every other status/content type was already forwarded live by Write.
func (w *sessionErrorRewriter) flush() {
	if !w.intercept {
		return
	}

	detail := strings.TrimSpace(w.buf.String())

	if !knownSessionErrors[w.status][detail] {
		// WriteHeader's status and content-type check made this a
		// CANDIDATE, but the body isn't one of mcp-go's known session
		// messages for this status — forward the original response exactly
		// as the wrapped handler wrote it (headers included: WriteHeader
		// never touched them, so whatever the handler set on w.Header() is
		// still there untouched) rather than mislabel an unrelated 400 or
		// 404 as a session error.
		w.ResponseWriter.WriteHeader(w.status)
		_, _ = w.ResponseWriter.Write(w.buf.Bytes())
		return
	}

	errResp := mcp.NewJSONRPCError(
		w.body.requestID(),
		mcpSessionErrorCode,
		"mcp session error: "+detail,
		map[string]string{"detail": detail},
	)
	body, err := json.Marshal(errResp)
	if err != nil {
		// mcp.JSONRPCError's fields are all plain strings/ints/maps —
		// Marshal cannot fail on it in practice. Fall back to the original
		// plain-text body rather than lose the response entirely if it
		// somehow does.
		w.ResponseWriter.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.ResponseWriter.WriteHeader(w.status)
		_, _ = w.ResponseWriter.Write(w.buf.Bytes())
		return
	}

	// http.Error() already set Content-Type: text/plain and
	// X-Content-Type-Options: nosniff on this same (still-open, since we
	// never called the real WriteHeader) header map — overwrite both so the
	// client's JSON-RPC decoder is not told to distrust its own content
	// type.
	h := w.ResponseWriter.Header()
	h.Set("Content-Type", "application/json")
	h.Del("X-Content-Type-Options")
	w.ResponseWriter.WriteHeader(w.status)
	_, _ = w.ResponseWriter.Write(body)
}

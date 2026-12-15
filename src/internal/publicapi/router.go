package publicapi

// router.go — the router of the public API, built from a route table passed
// as a parameter (plan D-1): the product passes ProductRoutes, a test passes a
// table of its own.
//
// The router serves only the paths of its table, all under /api/v1/ (INV-10):
// nothing of the internal API, /mcp, /agent/v1, /metrics or the health
// probes. It answers no CORS headers (browsers of other origins are not
// supported) and does not take the client address from forwarding headers
// (no middleware.RealIP).

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"runtime/debug"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"skein-api/internal/errcode"
	"skein-api/internal/handler"
	"skein-api/internal/imports"
	"skein-api/internal/issueops"
	"skein-api/internal/issues"
	"skein-api/internal/textvalidate"
)

// MaxBodyBytes is the largest request body the public API accepts (1 MiB,
// spec "Limits"); a larger one gets 413 payload_too_large.
const MaxBodyBytes = 1 << 20

// jsonMediaType is the media type of a request body; the import route
// (BodyImport) also takes multipartMediaType (INV-27).
const jsonMediaType = "application/json"

// multipartMediaType is the media type of an import that sends its file in
// the request (INV-27): a JSON part of parameters, then the file.
const multipartMediaType = "multipart/form-data"

// MultipartEnvelopeBytes is the budget of a multipart import body beyond
// its file (FR-012): the JSON part of parameters, the part headers and the
// boundaries.
const MultipartEnvelopeBytes = 64 << 10

// MaxImportBodyBytes is the largest multipart import body: the file limit
// plus the envelope; a larger body gets 413 payload_too_large. A file past
// its own limit inside this body is import_too_large.
const MaxImportBodyBytes = imports.MaxManifestBytes + MultipartEnvelopeBytes

// BodyKind is how a route reads its request and how long it may take.
type BodyKind uint8

// The body kinds.
const (
	// BodyJSON — a JSON body of at most MaxBodyBytes within the server's
	// read timeout; the operation runs under OperationTimeout. Every route
	// but the import ones.
	BodyJSON BodyKind = iota
	// BodyImport — the import (INV-27): a multipart body of at most
	// MaxImportBodyBytes read within ImportReadLimit, read by the
	// operation itself, or a JSON body as BodyJSON; the operation waits
	// for the outcome within the operation window ω (INV-19).
	BodyImport
	// BodyImportWait — a JSON body as BodyJSON, read within the server's
	// read timeout; the operation waits for an outcome within ω.
	BodyImportWait
	// BodyImportUpload — a JSON body as BodyJSON, read within the server's
	// read timeout under the operation's usual budget, refused as an
	// import's: a body still unread at the read deadline is 400
	// request_body_timeout, and a refusal before the body is read closes
	// the connection.
	BodyImportUpload
)

// waits tells that an operation of the kind waits for an import within the
// window ω.
func (k BodyKind) waits() bool { return k == BodyImport || k == BodyImportWait }

// RouterOptions configures a router.
type RouterOptions struct {
	// OperationTimeout is the deadline of one operation
	// (SKEIN_PUBLIC_API_WRITE_TIMEOUT): the context the handler runs with
	// ends after it, so a transaction still open by then is rolled back.
	// Must be > 0.
	OperationTimeout time.Duration
	// Chain is put in front of the handler of every route (the request
	// chain of the public entry, Chain.Wrap); nil leaves the handlers bare.
	Chain RouteWrapper
	// Versions reads the current version of the resource of a route that
	// checks If-Match. Required when the table has such a route.
	Versions VersionProvider
	// Idempotency wraps the operation of every route that accepts
	// Idempotency-Key (idempotency.Middleware in production): it runs after
	// the request chain and the body checks, before If-Match and Prefer, so
	// a repeat answered from the stored outcome is not held to the business
	// preconditions again (US-7). Required when the table has such a route.
	Idempotency RouteWrapper
	// ImportReadLimit is the time from the start of a request of a
	// BodyImport route to the end of its multipart body
	// (imports.MultipartReadLimit in production); a JSON body keeps
	// ReadTimeout. Required when the table has such a route.
	ImportReadLimit time.Duration
	// ReadTimeout is the read timeout of the server the router runs on
	// (ReadTimeout in production): an import route with a JSON body counts
	// its write deadline from it. Required when the table has a BodyImport or
	// BodyImportWait route.
	ReadTimeout time.Duration
}

// IdempotencyKeyHeader names the key of a request that may be repeated
// (US-7).
const IdempotencyKeyHeader = "Idempotency-Key"

// RouteWrapper wraps the handler of a route.
type RouteWrapper interface {
	Wrap(rt Route, next http.Handler) http.Handler
}

// routeContextKey carries the route of the request.
type routeContextKey struct{}

// RouteFromContext returns the route serving the request, set by the router
// before the route's handler runs.
func RouteFromContext(ctx context.Context) (Route, bool) {
	rt, ok := ctx.Value(routeContextKey{}).(Route)
	return rt, ok
}

// candidateMethods are the methods a 405 answer may list in Allow.
var candidateMethods = []string{
	http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut,
	http.MethodPatch, http.MethodDelete, http.MethodOptions,
}

// NewRouter builds the router of routes. It panics on a defective table (a
// row without operationId, method, handler or authentication mode, a path
// outside /api/v1/, the same method and path twice) or on a non-positive
// operation timeout: both are programmer errors that must stop the binary at
// start.
func NewRouter(opts RouterOptions, routes []Route) http.Handler {
	if opts.OperationTimeout <= 0 {
		panic("publicapi: operation timeout must be > 0")
	}
	mux := chi.NewRouter()
	// Outside the panic recovery, as on the internal router: a panicking
	// operation is counted as the 500 the client received.
	// The request id comes first: every response, the metrics' and the
	// recovered panic's included, carries it.
	mux.Use(requestID, handler.PublicHTTPMetrics, noStore, recoverProblem)
	mux.NotFound(func(w http.ResponseWriter, _ *http.Request) {
		WriteProblem(w, Problem{Code: errcode.RouteNotFound, Origin: OriginPath})
	})
	mux.MethodNotAllowed(func(w http.ResponseWriter, r *http.Request) {
		if allow := allowedMethods(mux, r.URL.Path); allow != "" {
			w.Header().Set("Allow", allow)
		}
		WriteProblem(w, Problem{Code: errcode.MethodNotAllowed, Origin: OriginParse})
	})

	seen := map[string]string{}
	for _, rt := range routes {
		if defect := validRoute(rt); defect != "" {
			panic("publicapi: " + defect)
		}
		if rt.IfMatch != IfMatchNone && opts.Versions == nil {
			panic("publicapi: " + rt.OperationID + " checks If-Match but the router has no version provider")
		}
		if rt.Idempotent && opts.Idempotency == nil {
			panic("publicapi: " + rt.OperationID + " accepts Idempotency-Key but the router has no Idempotency middleware")
		}
		if rt.Body.waits() && opts.ReadTimeout <= 0 {
			panic("publicapi: " + rt.OperationID + " waits for an import but the router has no read timeout")
		}
		if rt.Body == BodyImport && opts.ImportReadLimit <= 0 {
			panic("publicapi: " + rt.OperationID + " reads an import body but the router has no import read limit")
		}
		key := rt.Method + " " + rt.Path
		if other, dup := seen[key]; dup {
			panic(fmt.Sprintf("publicapi: %s and %s both route %s", other, rt.OperationID, key))
		}
		seen[key] = rt.OperationID
		mux.Method(rt.Method, rt.Path, routeHandler(opts, rt))
	}
	return mux
}

// noStore marks every response of the public API, problems and 404/405
// included, as not to be stored by a shared or private cache and not to be
// content-sniffed: the answers carry the data of the key's owner, and a cache
// does not treat X-Skein-Api-Key as it treats Authorization.
func noStore(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Cache-Control", "no-store")
		h.Set("X-Content-Type-Options", "nosniff")
		next.ServeHTTP(w, r)
	})
}

// routeHandler wraps the handler of rt: the operation runs under its
// deadline with the route in its context; the request chain comes first,
// then Idempotency-Key is refused on a route that does not accept it, then
// the body is checked (media type, size), then U+0000 is refused anywhere in
// the request (refuseNUL), then the request rules of the
// route — fields=, Idempotency, If-Match, Prefer — all before the
// operation.
func routeHandler(opts RouterOptions, rt Route) http.Handler {
	var op http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r, ok := checkIfMatch(w, r, rt, opts.Versions)
		if !ok {
			return
		}
		rt.Handler.ServeHTTP(w, applyPrefer(r, rt))
	})
	if rt.Idempotent {
		op = opts.Idempotency.Wrap(rt, op)
	}
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, sent := r.Header[IdempotencyKeyHeader]; sent && !rt.Idempotent {
			WriteProblem(w, Problem{Code: errcode.IdempotencyNotSupported, Origin: OriginParse,
				Detail: rt.OperationID + " does not accept " + IdempotencyKeyHeader})
			return
		}
		if rt.Body == BodyImport && isMultipart(r.Header.Get("Content-Type")) {
			// The operation reads the parts itself: the parameters, its
			// admission, then the file (INV-27). Full duplex lets it answer
			// a refusal before the file is read.
			if r.ContentLength > MaxImportBodyBytes {
				WriteProblem(w, Problem{Code: errcode.PayloadTooLarge, Origin: OriginParse})
				return
			}
			if err := http.NewResponseController(w).EnableFullDuplex(); err != nil && !errors.Is(err, http.ErrNotSupported) {
				slog.ErrorContext(r.Context(), "public API: full duplex could not be enabled on an import",
					"operationId", rt.OperationID, "error", err.Error())
			}
			r.Body = http.MaxBytesReader(w, r.Body, MaxImportBodyBytes)
			if err := textvalidate.FindNULInURL(r.URL); err != nil {
				writeNULProblem(w, err)
				return
			}
			r, ok := checkFields(w, r, rt)
			if !ok {
				return
			}
			op.ServeHTTP(w, r)
			return
		}
		if hasBody(r) {
			if !isJSON(r.Header.Get("Content-Type")) {
				WriteProblem(w, Problem{Code: errcode.UnsupportedMediaType, Origin: OriginParse})
				return
			}
			if r.ContentLength > MaxBodyBytes {
				WriteProblem(w, Problem{Code: errcode.PayloadTooLarge, Origin: OriginParse})
				return
			}
			r.Body = http.MaxBytesReader(w, r.Body, MaxBodyBytes)
		}
		r, ok := refuseNUL(w, r, rt)
		if !ok {
			return
		}
		r, ok = checkFields(w, r, rt)
		if !ok {
			return
		}
		op.ServeHTTP(w, r)
	})
	var chained http.Handler = inner
	if opts.Chain != nil {
		chained = opts.Chain.Wrap(rt, inner)
	}
	// A 5xx of a request its client cancelled is answered request_cancelled
	// (retryable): the failure is the cancellation's, not the service's. The
	// operation's own deadline is a DeadlineExceeded and stays a 5xx.
	cancelAware := handler.AnswerCancelled(func(w http.ResponseWriter) {
		WriteProblem(w, Problem{Code: errcode.RequestCancelled, Origin: OriginDomain,
			Detail: "the request was cancelled by the client while it was being served"})
	})(chained)
	window := imports.OperationWindow(opts.OperationTimeout)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		budget := opts.OperationTimeout
		if rt.Body.waits() {
			read := importDeadlines(w, r, rt, opts, window)
			// The operation's own context, ω and the link after it, starts
			// once the body is read (OperationContext); this one bounds the
			// whole request up to there.
			budget = read + window + issues.ReadBackTimeout
			r = r.WithContext(context.WithValue(r.Context(), windowContextKey{}, window))
		}
		if rt.Body != BodyJSON && hasBody(r) {
			w, r = closeOnUnreadRefusal(w, r)
		}
		ctx, cancel := context.WithTimeout(r.Context(), budget)
		defer cancel()
		ctx = context.WithValue(ctx, routeContextKey{}, rt)
		// The issue operations log their lines as public API ones.
		ctx = issueops.WithPublicAPI(ctx)
		cancelAware.ServeHTTP(w, r.WithContext(ctx))
	})
}

// closeOnUnreadRefusal wraps the writer and the body of a request of an
// import route: a refusal (a status of 400 or more) written before the body
// was read to its end carries Connection: close — the authentication, an
// Idempotency-Key, the admission of a multipart call before its part file,
// whichever layer refuses. Without it the server would read up to 256 KiB
// of the unread body within the read deadline before or after the answer,
// or close the connection without saying so.
func closeOnUnreadRefusal(w http.ResponseWriter, r *http.Request) (http.ResponseWriter, *http.Request) {
	body := &endTracker{ReadCloser: r.Body}
	r.Body = body
	return &unreadRefusalWriter{ResponseWriter: w, ctx: r.Context(), body: body}, r
}

// endTracker records whether its body was read to the end.
type endTracker struct {
	io.ReadCloser
	ended bool
}

func (b *endTracker) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if errors.Is(err, io.EOF) {
		b.ended = true
	}
	return n, err
}

// unreadRefusalWriter sets Connection: close on a refusal written while its
// body is unread. Unwrap keeps http.NewResponseController (full duplex,
// deadlines, flush) reaching the server's writer.
type unreadRefusalWriter struct {
	http.ResponseWriter
	// ctx is the context of the request, for the log line of a failed
	// flush.
	ctx     context.Context
	body    *endTracker
	decided bool
}

func (u *unreadRefusalWriter) WriteHeader(status int) {
	if status >= http.StatusOK {
		u.decide(status)
	}
	u.ResponseWriter.WriteHeader(status)
}

func (u *unreadRefusalWriter) Write(p []byte) (int, error) {
	u.decide(http.StatusOK)
	return u.ResponseWriter.Write(p)
}

// Flush passes a flush on (a writer above may assert http.Flusher); a
// flush before the status sends 200.
func (u *unreadRefusalWriter) Flush() {
	u.decide(http.StatusOK)
	if err := http.NewResponseController(u.ResponseWriter).Flush(); err != nil && !errors.Is(err, http.ErrNotSupported) {
		slog.DebugContext(u.ctx, "public API: a flush of an import response failed", "error", err.Error())
	}
}

func (u *unreadRefusalWriter) Unwrap() http.ResponseWriter { return u.ResponseWriter }

func (u *unreadRefusalWriter) decide(status int) {
	if u.decided {
		return
	}
	u.decided = true
	if status >= http.StatusBadRequest && !u.body.ended {
		u.Header().Set("Connection", "close")
	}
}

// windowContextKey carries the operation window ω of an import route.
type windowContextKey struct{}

// importDeadlines sets the deadlines of the connection for a request of an
// import route, before its body is read (INV-19, INV-27): the read deadline
// of a multipart body of a BodyImport route is the start plus
// ImportReadLimit; a JSON body, of either import route, keeps the server's
// read timeout, as on every other route. The write deadline of both
// is the end of that read time plus the window ω, the read that follows a
// committed write and the time to write the response — so a slow body
// within the route's limit, the named refusal of a read past it and the
// outcome after ω all get their response out. It returns the read time.
func importDeadlines(w http.ResponseWriter, r *http.Request, rt Route, opts RouterOptions, window time.Duration) time.Duration {
	start := time.Now()
	read := opts.ReadTimeout
	rc := http.NewResponseController(w)
	if rt.Body == BodyImport && isMultipart(r.Header.Get("Content-Type")) {
		read = opts.ImportReadLimit
		if err := rc.SetReadDeadline(start.Add(read)); err != nil && !errors.Is(err, http.ErrNotSupported) {
			slog.ErrorContext(r.Context(), "public API: the read deadline of an import could not be set",
				"operationId", rt.OperationID, "error", err.Error())
		}
	}
	writeUntil := start.Add(read + window + issues.ReadBackTimeout + ResponseWriteMargin)
	if err := rc.SetWriteDeadline(writeUntil); err != nil && !errors.Is(err, http.ErrNotSupported) {
		slog.ErrorContext(r.Context(), "public API: the write deadline of an import could not be set",
			"operationId", rt.OperationID, "error", err.Error())
	}
	return read
}

// OperationContext is the context of the operation of an import route once
// its request is read: the window ω the operation waits for the outcome in
// (the window itself runs on the import's clock), plus the read that
// issues the link of the outcome. The window counts from the end of the
// body (INV-19), so the operation calls it after reading the body. It
// returns the window too.
func OperationContext(r *http.Request) (context.Context, context.CancelFunc, time.Duration) {
	window, _ := r.Context().Value(windowContextKey{}).(time.Duration)
	ctx, cancel := context.WithTimeout(r.Context(), window+issues.ReadBackTimeout)
	return ctx, cancel, window
}

// refuseNUL answers 422 validation_error (validation nul_character, field
// naming where) when the path, a query parameter or a string of the JSON
// body carries U+0000, which the database cannot store
// (textvalidate.ScanJSONForNUL). It runs before every operation, so no
// operation reaches the store with one. The body is read here, within
// MaxBodyBytes, and handed on unchanged; a body that is not valid JSON is
// left to the decoder of the operation, which answers it. The status is the
// domain's 422, not the parsing layer's 400: the request is well-formed and
// the value is refused because it cannot be stored. On an import route, a
// body still unread when the read deadline passes is answered 400
// request_body_timeout, the connection closed.
func refuseNUL(w http.ResponseWriter, r *http.Request, rt Route) (*http.Request, bool) {
	if err := textvalidate.FindNULInURL(r.URL); err != nil {
		writeNULProblem(w, err)
		return r, false
	}
	if !hasBody(r) {
		return r, true
	}
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		if IsBodyTooLarge(err) {
			WriteProblem(w, Problem{Code: errcode.PayloadTooLarge, Origin: OriginParse})
			return r, false
		}
		if rt.Body != BodyJSON && isReadTimeout(err) {
			writeBodyTimeout(w)
			return r, false
		}
		WriteParseError(w, errors.New("the request body could not be read"))
		return r, false
	}
	r.Body = io.NopCloser(bytes.NewReader(raw))
	var nulErr *textvalidate.NULError
	if err := textvalidate.ScanJSONForNUL(raw); errors.As(err, &nulErr) {
		writeNULProblem(w, nulErr)
		return r, false
	}
	return r, true
}

// writeNULProblem answers a refused U+0000.
func writeNULProblem(w http.ResponseWriter, err error) {
	ext := map[string]any{"validation": textvalidate.NULCode}
	var nulErr *textvalidate.NULError
	if errors.As(err, &nulErr) && nulErr.Field != "" {
		ext["field"] = nulErr.Field
	}
	WriteProblem(w, Problem{Code: errcode.ValidationError, Origin: OriginDomain, Detail: err.Error(), Extensions: ext})
}

// IsBodyTooLarge reports whether err is the failure of reading a body past
// MaxBodyBytes; a decoder answers it with 413 payload_too_large.
func IsBodyTooLarge(err error) bool {
	var tooLarge *http.MaxBytesError
	return errors.As(err, &tooLarge)
}

// hasBody reports whether the request carries a body: a positive declared
// length or a body of unknown length (chunked).
func hasBody(r *http.Request) bool {
	return r.ContentLength > 0 || (r.ContentLength < 0 && r.Body != nil && r.Body != http.NoBody)
}

// isMultipart reports whether the media type of contentType, read before
// its parameters, is multipart/form-data. A body of that type without a
// boundary, or with a malformed parameter, is a malformed multipart body,
// which the operation refuses as such (400), not a type it does not take
// (415).
func isMultipart(contentType string) bool {
	mediaType, _, _ := strings.Cut(contentType, ";")
	return strings.EqualFold(strings.TrimSpace(mediaType), multipartMediaType)
}

// isJSON reports whether contentType is application/json (parameters such as
// charset allowed).
func isJSON(contentType string) bool {
	mediaType, _, err := mime.ParseMediaType(contentType)
	return err == nil && strings.EqualFold(mediaType, jsonMediaType)
}

// allowedMethods lists the methods the router serves on path, for the Allow
// header of a 405 answer (RFC 9110, section 15.5.6).
func allowedMethods(mux *chi.Mux, path string) string {
	var allow []string
	for _, m := range candidateMethods {
		if mux.Match(chi.NewRouteContext(), m, path) {
			allow = append(allow, m)
		}
	}
	return strings.Join(allow, ", ")
}

// recoverProblem answers a panicking handler with 500 internal_error in the
// problem format, after logging the panic with its stack.
func recoverProblem(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			rec := recover()
			if rec == nil {
				return
			}
			if rec == http.ErrAbortHandler {
				panic(rec)
			}
			slog.ErrorContext(r.Context(), "public API: handler panicked",
				"method", r.Method, "path", r.URL.Path,
				"error", fmt.Sprint(rec), "stackTrace", string(debug.Stack()))
			WriteProblem(w, Problem{Code: errcode.InternalError, Origin: OriginDomain})
		}()
		next.ServeHTTP(w, r)
	})
}

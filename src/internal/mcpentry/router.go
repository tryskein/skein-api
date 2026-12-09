// Package mcpentry is the MCP listener of skein-api: the port programmatic
// clients reach directly (SKEIN_MCP_PORT). It serves the MCP endpoint, the
// task-monitor routes, the documents of the import format and the OAuth
// protected-resource documents, and nothing else.
package mcpentry

import (
	"net/http"
	"net/url"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/jackc/pgx/v5/pgxpool"

	"skein-api/internal/auth"
	"skein-api/internal/authz"
	"skein-api/internal/handler"
	"skein-api/internal/oauthmeta"
)

// Paths of the listener's table.
const (
	PathMCP               = "/mcp"
	PathMCPSlash          = "/mcp/"
	PathMonitorLoader     = "/agent/v1/monitor-loader"
	PathMonitorScript     = "/agent/v1/monitor-script"
	PathNotificationsPoll = "/agent/v1/notifications/poll"
	monitorAllowedOn      = http.MethodGet

	PathImportManifestSchema = "/agent/v1/schemas/skein-import/v1/manifest.schema.json"
	PathImportExample        = "/agent/v1/schemas/skein-import/v1/example.json"
	PathImportErrors         = "/agent/v1/schemas/skein-import/errors.json"

	PathImportUpload = "/agent/v1/import-upload"
	PathImportResult = "/agent/v1/import-result"
	PathImportHelper = "/agent/v1/import-helper"
)

// Deps are the components the listener's router routes to. The router builds
// none of the handlers itself: one instance of each is built once per process
// and shared with whatever else uses it (the MCP handler, the monitor token
// store behind MonitorToken).
type Deps struct {
	// Pool and BcryptCost build the API key check of /mcp
	// (auth.RequireMCPKey).
	Pool       *pgxpool.Pool
	BcryptCost int
	// MCP is the handler of the MCP endpoint; it gets only requests with an
	// authenticated key.
	MCP http.Handler
	// MonitorToken is the monitor token check of the monitor script and
	// poll routes (auth.RequireMonitorToken with the poll audience).
	MonitorToken func(http.Handler) http.Handler
	// MonitorLoader, MonitorScript and MonitorPoll are the handlers of the
	// three monitor routes. The loader is public.
	MonitorLoader http.Handler
	MonitorScript http.Handler
	MonitorPoll   http.Handler
	// ImportUpload and ImportResult are the handlers of the upload form and
	// of the result file of an import. Each reads its own token from the
	// import token header, the only routes that header reaches.
	ImportUpload http.Handler
	ImportResult http.Handler
	// OAuth is the protected-resource descriptor; nil when OAuth discovery
	// is off, and then no document is served and a 401 carries no challenge.
	OAuth *oauthmeta.Descriptor
	// OAuthDocument is the handler that writes the document (the next link
	// of the listener's document wrapper); required when OAuth is set.
	OAuthDocument http.Handler
	// Inflight is the admission gate and active-handler count; the same
	// instance goes to the listener's server, whose stop closes it.
	Inflight *Inflight
}

// NewRouter returns the router of the MCP listener.
//
// Route table (anything else is 404):
//
//   - /mcp and /mcp/, every method: auth.RequireMCPKey, then Deps.MCP.
//   - the root OAuth protected-resource document and the computed
//     path-aware one (only with Deps.OAuth): every method reaches the
//     document wrapper, which serves GET and answers 404 otherwise. The
//     computed one is matched by computedDocument, not by a chi route.
//   - /agent/v1/monitor-loader (public), /agent/v1/monitor-script and
//     /agent/v1/notifications/poll (monitor token): GET only, any other
//     method is 405. Authorization is removed on these routes at once.
//   - the three documents of the import format (manifest schema, example,
//     catalogue of codes), public: GET only, any other method is 405;
//     Authorization is removed as on the monitor routes. Their handlers are
//     stateless functions of internal/handler serving embedded files, so
//     Deps carries none of them.
//   - /agent/v1/import-upload and /agent/v1/import-result (import token):
//     GET only, any other method is 405; Authorization is removed as on the
//     monitor routes. They are the only routes the import token header
//     (imports.TokenHeader) reaches; stripInbound removes it everywhere
//     else.
//
// Root middleware, in order: the admission gate (Deps.Inflight), RequestID,
// HTTP metrics with entry="mcp", Recoverer, authz.RequestCache, removal of
// service headers and cookies, the computed OAuth document
// (computedDocument, only with Deps.OAuth and a path other than the root
// one), and last the fork for methods chi does not route (methodOutsideChi).
func NewRouter(d Deps) http.Handler {
	switch {
	case d.Pool == nil:
		panic("mcpentry.NewRouter: Pool is nil")
	case d.MCP == nil:
		panic("mcpentry.NewRouter: MCP is nil")
	case d.MonitorToken == nil:
		panic("mcpentry.NewRouter: MonitorToken is nil")
	case d.MonitorLoader == nil || d.MonitorScript == nil || d.MonitorPoll == nil:
		panic("mcpentry.NewRouter: a monitor handler is nil")
	case d.ImportUpload == nil || d.ImportResult == nil:
		panic("mcpentry.NewRouter: an import handler is nil")
	case d.Inflight == nil:
		panic("mcpentry.NewRouter: Inflight is nil")
	case d.OAuth != nil && d.OAuthDocument == nil:
		panic("mcpentry.NewRouter: OAuth is set without OAuthDocument")
	}

	var challenge string
	if d.OAuth != nil {
		challenge = d.OAuth.Challenge
	}
	mcp := auth.RequireMCPKey(d.Pool, d.BcryptCost, challenge)(d.MCP)

	r := chi.NewRouter()
	r.Use(d.Inflight.Gate)
	r.Use(middleware.RequestID)
	// Outside Recoverer, as on the internal router: a panic is observed with
	// the status the client received.
	r.Use(handler.MCPHTTPMetrics)
	r.Use(middleware.Recoverer)
	r.Use(authz.RequestCache)
	r.Use(stripInbound)
	if d.OAuth != nil && d.OAuth.WellKnownPath != oauthmeta.WellKnownRootPath {
		r.Use(computedDocument(d.OAuth.WellKnownPath, oauthDocument(d.OAuthDocument)))
	}
	r.Use(methodOutsideChi(mcp))

	r.Handle(PathMCP, mcp)
	r.Handle(PathMCPSlash, mcp)

	if d.OAuth != nil {
		r.Handle(oauthmeta.WellKnownRootPath, oauthDocument(d.OAuthDocument))
	}

	monitor := r.With(stripAuthorization)
	monitor.Method(monitorAllowedOn, PathMonitorLoader, d.MonitorLoader)
	monitor.With(d.MonitorToken).Method(monitorAllowedOn, PathMonitorScript, d.MonitorScript)
	monitor.With(d.MonitorToken).Method(monitorAllowedOn, PathNotificationsPoll, d.MonitorPoll)
	monitor.Method(monitorAllowedOn, PathImportManifestSchema, http.HandlerFunc(handler.AgentImportManifestSchema))
	monitor.Method(monitorAllowedOn, PathImportExample, http.HandlerFunc(handler.AgentImportExample))
	monitor.Method(monitorAllowedOn, PathImportErrors, http.HandlerFunc(handler.AgentImportErrors))
	monitor.Method(monitorAllowedOn, PathImportHelper, http.HandlerFunc(handler.AgentImportHelper))
	monitor.Method(monitorAllowedOn, PathImportUpload, d.ImportUpload)
	monitor.Method(monitorAllowedOn, PathImportResult, d.ImportResult)

	return r
}

// chiMethods are the methods chi v5.5.0 routes (tree.go#methodMap). chi
// answers any other method with 405 before it looks at the path
// (mux.go#routeHTTP), which would bypass the key check of /mcp and the 404 of
// the documents and unknown paths. TestChiMethods_MatchWhatChiRoutes compares
// the set with the methods chi actually routes, so an update of chi or a
// chi.RegisterMethod that changes them turns it red.
var chiMethods = map[string]struct{}{
	http.MethodConnect: {},
	http.MethodDelete:  {},
	http.MethodGet:     {},
	http.MethodHead:    {},
	http.MethodOptions: {},
	http.MethodPatch:   {},
	http.MethodPost:    {},
	http.MethodPut:     {},
	"QUERY":            {},
	http.MethodTrace:   {},
}

// methodOutsideChi is the last root middleware: for a method chi routes it
// passes the request on to chi; for any other method it applies the route
// table itself, so such a request is answered as the table says and has
// passed the whole common layer (gate, metrics, log, header removal) like any
// other:
//
//   - /mcp and /mcp/ — the same key check and MCP handler, with the
//     request's own method;
//   - a monitor route, a document of the import format or an import token
//     route — 405;
//   - an OAuth document or any other path — 404.
//
// The metrics record such a request with path "unmatched": chi found no
// route pattern for it.
func methodOutsideChi(mcp http.Handler) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if _, routed := chiMethods[r.Method]; routed {
				next.ServeHTTP(w, r)
				return
			}
			switch routingPath(r) {
			case PathMCP, PathMCPSlash:
				mcp.ServeHTTP(w, r)
			case PathMonitorLoader, PathMonitorScript, PathNotificationsPoll,
				PathImportManifestSchema, PathImportExample, PathImportErrors,
				PathImportHelper, PathImportUpload, PathImportResult:
				w.Header().Set("Allow", monitorAllowedOn)
				w.WriteHeader(http.StatusMethodNotAllowed)
			default:
				http.NotFound(w, r)
			}
		})
	}
}

// computedDocument serves the path-aware OAuth document at escaped, the
// descriptor's path, for every method (doc answers 404 to all but GET).
//
// The path is matched here and not by a chi route: the base path in it is
// the operator's, and its routing form (routingForm) can hold what a chi
// pattern cannot — a space splits "METHOD path", "{" opens a parameter, "*"
// is a wildcard. A matched request is labelled in the metrics with escaped,
// the one value this path ever takes.
func computedDocument(escaped string, doc http.Handler) func(http.Handler) http.Handler {
	key := routingForm(escaped)
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if routingPath(r) != key {
				next.ServeHTTP(w, r)
				return
			}
			if rctx := chi.RouteContext(r.Context()); rctx != nil {
				rctx.RoutePatterns = append(rctx.RoutePatterns, escaped)
			}
			doc.ServeHTTP(w, r)
		})
	}
}

// routingForm returns the path a request for the escaped path escaped is
// routed by (routingPath): the decoded path when escaped is the default
// encoding of it, the escaped path as written otherwise. The descriptor's
// path keeps the operator's percent-encoding (the challenge names it so), but
// Go decodes a request's path before routing whenever the encoding is the
// default one, as for "%20" or the bytes of a non-ASCII letter; matching the
// escaped form would leave that document unreachable.
func routingForm(escaped string) string {
	u, err := url.Parse(escaped)
	if err != nil {
		// The descriptor validated the path (oauthmeta.Describe); a path it
		// accepted that does not parse is a wiring defect.
		panic("mcpentry: unparsable OAuth document path " + escaped + ": " + err.Error())
	}
	return routingPath(&http.Request{URL: u})
}

// routingPath is the path chi routes by: the raw path when the URL has one,
// otherwise the decoded path, "/" when empty (mux.go#routeHTTP).
func routingPath(r *http.Request) string {
	if r.URL.RawPath != "" {
		return r.URL.RawPath
	}
	if r.URL.Path == "" {
		return "/"
	}
	return r.URL.Path
}

// Package mcpentry is the MCP listener of skein-api: the port programmatic
// clients reach directly (SKEIN_MCP_PORT). It serves the MCP endpoint, the
// task-monitor routes and the OAuth protected-resource documents, and nothing
// else.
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
//     document wrapper, which serves GET and answers 404 otherwise.
//   - /agent/v1/monitor-loader (public), /agent/v1/monitor-script and
//     /agent/v1/notifications/poll (monitor token): GET only, any other
//     method is 405. Authorization is removed on these routes at once.
//
// Root middleware, in order: the admission gate (Deps.Inflight), RequestID,
// HTTP metrics with entry="mcp", Recoverer, authz.RequestCache, removal of
// service headers and cookies, and last the fork for methods chi does not
// route (methodOutsideChi).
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
	case d.Inflight == nil:
		panic("mcpentry.NewRouter: Inflight is nil")
	case d.OAuth != nil && d.OAuthDocument == nil:
		panic("mcpentry.NewRouter: OAuth is set without OAuthDocument")
	}

	var challenge string
	var docPaths []string
	if d.OAuth != nil {
		challenge = d.OAuth.Challenge
		docPaths = append(docPaths, oauthmeta.WellKnownRootPath)
		if d.OAuth.WellKnownPath != oauthmeta.WellKnownRootPath {
			docPaths = append(docPaths, routingForm(d.OAuth.WellKnownPath))
		}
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
	r.Use(methodOutsideChi(mcp))

	r.Handle(PathMCP, mcp)
	r.Handle(PathMCPSlash, mcp)

	if d.OAuth != nil {
		doc := oauthDocument(d.OAuthDocument)
		for _, p := range docPaths {
			r.Handle(p, doc)
		}
	}

	monitor := r.With(stripAuthorization)
	monitor.Method(monitorAllowedOn, PathMonitorLoader, d.MonitorLoader)
	monitor.With(d.MonitorToken).Method(monitorAllowedOn, PathMonitorScript, d.MonitorScript)
	monitor.With(d.MonitorToken).Method(monitorAllowedOn, PathNotificationsPoll, d.MonitorPoll)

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
//   - a monitor route — 405;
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
			case PathMonitorLoader, PathMonitorScript, PathNotificationsPoll:
				w.Header().Set("Allow", monitorAllowedOn)
				w.WriteHeader(http.StatusMethodNotAllowed)
			default:
				http.NotFound(w, r)
			}
		})
	}
}

// routingForm returns the path a request for the escaped path escaped is
// routed by (routingPath): the decoded path when escaped is the default
// encoding of it, the escaped path as written otherwise. The descriptor's
// path keeps the operator's percent-encoding (the challenge names it so), but
// Go decodes a request's path before routing whenever the encoding is the
// default one, as for "%20" or the bytes of a non-ASCII letter; registering
// the escaped form would leave that document unreachable.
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

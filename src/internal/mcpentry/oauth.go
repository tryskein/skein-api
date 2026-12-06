package mcpentry

import (
	"log/slog"
	"net/http"

	"github.com/go-chi/chi/v5/middleware"

	"skein-api/internal/auth"
)

// Log attribute names of the listener's Information lines. They are the
// names auth.RequireMCPKey writes on /mcp, so the lines of both points read
// alike; they stay clear of the log sanitizer's secret words
// (internal/logging/handler.go#secretKeyTokens), so the values stay readable.
const (
	logAttrAuthOutcome          = "authOutcome"
	logAttrForeignBearerDropped = "foreignBearerDropped"
)

// oauthDocument wraps the handler of an OAuth protected-resource document
// (RFC 9728) on the listener.
//
// The document is public: the credentials of the request are classified
// (auth.ClassifyMCPCredentials) only for the log, and no outcome refuses it —
// a conflict and every repeat get the document too. Authorization is removed
// before next, so the document handler never sees it. A method other than GET
// gets the same 404 as a path outside the listener's table: on this listener
// "method not allowed" belongs to the monitor routes only.
//
// Each served document writes one Information line with the method, path,
// status, the classification outcome and whether a foreign Authorization was
// dropped. The line carries no credential value, no key mask and no session
// id.
func oauthDocument(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.NotFound(w, r)
			return
		}
		creds := auth.ClassifyMCPCredentials(r.Header)
		ww := middleware.NewWrapResponseWriter(w, r.ProtoMajor)
		next.ServeHTTP(ww, withoutHeaders(r, isAuthorization))
		status := ww.Status()
		if status == 0 {
			status = http.StatusOK
		}
		slog.InfoContext(r.Context(), "oauth protected resource metadata served",
			"method", r.Method,
			"path", r.URL.Path,
			"status", status,
			logAttrAuthOutcome, string(creds.Outcome),
			logAttrForeignBearerDropped, creds.ForeignBearerDropped,
		)
	})
}

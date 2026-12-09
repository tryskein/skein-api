package mcpentry

import (
	"net/http"
	"strings"

	"skein-api/internal/auth"
	"skein-api/internal/imports"
)

// The listener faces clients directly, without the BFF and its channel
// secret. Identity, role, surface, service-call marker, client IP and session
// epoch come only from skein-api's own logic, so the headers that carried
// them between the BFF and the internal port never reach a handler here.

// skeinHeaderPrefix is the prefix of the service headers skein-api's own
// channels use (X-Skein-User-Id, X-Skein-Internal-Secret, …).
const skeinHeaderPrefix = "X-Skein-"

const (
	headerCookie        = "Cookie"
	headerAuthorization = "Authorization"
)

// stripInbound removes, before any other processing of the listener's
// routes, every X-Skein-* header except X-Skein-Api-Key and every Cookie.
// The import token header (imports.TokenHeader) is kept only on the two
// routes that read it, PathImportUpload and PathImportResult, matched by
// the path chi routes by; every other route never sees it. Names are
// matched without regard to case, so a header map built by hand with a
// non-canonical key is stripped too. The request's header map is cloned,
// never mutated: the caller's map stays as it was.
//
// Authorization is not removed here: on /mcp and the OAuth documents it is
// classified first (auth.ClassifyMCPCredentials) and removed after that, on
// /agent/v1 it is removed by stripAuthorization.
func stripInbound(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		drop := dropInbound
		switch routingPath(r) {
		case PathImportUpload, PathImportResult:
			drop = dropInboundKeepImportToken
		}
		next.ServeHTTP(w, withoutHeaders(r, drop))
	})
}

// dropInboundKeepImportToken is dropInbound on the import token routes: the
// import token header stays.
func dropInboundKeepImportToken(name string) bool {
	return !strings.EqualFold(name, imports.TokenHeader) && dropInbound(name)
}

// stripAuthorization removes Authorization. It guards the monitor routes,
// where only the monitor token in X-Skein-Api-Key is a credential.
func stripAuthorization(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, withoutHeaders(r, isAuthorization))
	})
}

// dropInbound reports whether stripInbound removes the header named name.
func dropInbound(name string) bool {
	if strings.EqualFold(name, headerCookie) {
		return true
	}
	if len(name) < len(skeinHeaderPrefix) || !strings.EqualFold(name[:len(skeinHeaderPrefix)], skeinHeaderPrefix) {
		return false
	}
	return !strings.EqualFold(name, auth.HeaderAPIKey)
}

func isAuthorization(name string) bool {
	return strings.EqualFold(name, headerAuthorization)
}

// withoutHeaders returns r unchanged when no header matches drop, and
// otherwise a shallow copy of r with a header map that lacks them.
func withoutHeaders(r *http.Request, drop func(name string) bool) *http.Request {
	matched := false
	for name := range r.Header {
		if drop(name) {
			matched = true
			break
		}
	}
	if !matched {
		return r
	}
	h := make(http.Header, len(r.Header))
	for name, values := range r.Header {
		if !drop(name) {
			h[name] = values
		}
	}
	out := r.WithContext(r.Context())
	out.Header = h
	return out
}

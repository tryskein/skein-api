package main

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"skein-api/internal/auth"
	"skein-api/internal/oauthmeta"
)

// TestInternalRouter_ServesNoListenerRoute — matrix row 21 (INV-3, SC-005 on
// the internal port, US-7, INV-7): the internal router of the production
// build, asked with a valid channel secret (without it the secret gate's 401
// would hide a route left behind), answers 404 to every method of chi's map
// on /mcp and its sub-paths, the monitor routes, both OAuth documents and the
// computed document path of a build with a base path; /ui/v1 next to them is
// not 404. A method outside chi's map gets chi's 405 there, as anywhere on
// that port — the listener's fork for such methods is not on this router.
// /healthz of the same build is 200 although no listener is bound.
func TestInternalRouter_ServesNoListenerRoute(t *testing.T) {
	const publicURL = "https://skein-mcp.test/edge/gw"
	desc, err := oauthmeta.Describe(publicURL, []string{"https://iden.test/realms/skein"})
	if err != nil {
		t.Fatal(err)
	}
	internal := buildListenerRouters(t, lazyPool(t), publicURL, []string{"https://iden.test/realms/skein"}).internal

	serve := func(method, path string, secret bool) int {
		req := httptest.NewRequest(method, path, nil)
		if secret {
			req.Header.Set(auth.HeaderInternalSecret, "router-test-internal-secret")
		}
		rec := httptest.NewRecorder()
		internal.ServeHTTP(rec, req)
		return rec.Code
	}

	paths := []string{
		"/mcp", "/mcp/", "/mcp/x",
		"/agent/v1", "/agent/v1/monitor-loader", "/agent/v1/monitor-script", "/agent/v1/notifications/poll",
		"/agent/v1/schemas/skein-import/v1/manifest.schema.json",
		"/agent/v1/schemas/skein-import/v1/example.json",
		"/agent/v1/schemas/skein-import/errors.json",
		// Row 95a: the upload form and the result file of the import.
		"/agent/v1/import-upload", "/agent/v1/import-result",
		// Row 95c: the upload helper of the import.
		"/agent/v1/import-helper",
		oauthmeta.WellKnownRootPath, oauthmeta.WellKnownMCPPath, desc.WellKnownPath,
	}
	methods := []string{
		http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch,
		http.MethodDelete, http.MethodHead, http.MethodOptions,
		http.MethodConnect, http.MethodTrace, "QUERY",
	}
	for _, path := range paths {
		for _, method := range methods {
			if got := serve(method, path, true); got != http.StatusNotFound {
				t.Errorf("internal %s %s with the channel secret = %d, want 404", method, path, got)
			}
		}
	}
	if got := serve(http.MethodGet, "/ui/v1/projects", true); got == http.StatusNotFound {
		t.Errorf("internal GET /ui/v1/projects with the channel secret = 404; the 404s above prove nothing")
	}
	for _, path := range []string{"/mcp", "/agent/v1/monitor-loader"} {
		if got := serve("PROPFIND", path, true); got != http.StatusMethodNotAllowed {
			t.Errorf("internal PROPFIND %s = %d, want chi's 405", path, got)
		}
	}
	if got := serve(http.MethodGet, "/healthz", false); got != http.StatusOK {
		t.Errorf("internal GET /healthz = %d, want 200 with no listener bound", got)
	}
}

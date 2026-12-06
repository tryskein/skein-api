package mcpentry

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
)

// TestChiMethods_MatchWhatChiRoutes — chiMethods must be exactly the methods
// chi routes in this process: a method chi routes but chiMethods lacks would
// skip chi's 405 of the monitor routes, and a method chiMethods has but chi
// does not route would reach chi and get its 405 before the key check of
// /mcp. The check is behavioural: a bare chi router with a route for every
// method answers a method it routes with the route and any other with 405.
// It turns red when an update of chi or a chi.RegisterMethod in the process
// changes the set, for every method in the candidate list.
func TestChiMethods_MatchWhatChiRoutes(t *testing.T) {
	r := chi.NewRouter()
	r.Handle("/probe", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))

	candidates := []string{
		// RFC 9110 and PATCH (RFC 5789), QUERY.
		http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodDelete,
		http.MethodConnect, http.MethodOptions, http.MethodTrace, http.MethodPatch, "QUERY",
		// WebDAV, CalDAV and other registered methods.
		"PROPFIND", "PROPPATCH", "MKCOL", "COPY", "MOVE", "LOCK", "UNLOCK", "SEARCH",
		"REPORT", "MKCALENDAR", "MKACTIVITY", "CHECKOUT", "MERGE", "ACL", "BIND",
		"UNBIND", "REBIND", "LINK", "UNLINK", "ORDERPATCH", "UPDATE", "LABEL",
		"BASELINE-CONTROL", "VERSION-CONTROL", "MKWORKSPACE", "UPDATEREDIRECTREF", "PRI",
		// Unregistered tokens and lower case.
		"PURGE", "BREW", "get", "post",
	}
	for _, m := range candidates {
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(m, "/probe", nil))
		routed := rec.Code == http.StatusNoContent
		if !routed && rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("%s /probe = %d, want 204 (routed) or 405 (not routed)", m, rec.Code)
		}
		if _, listed := chiMethods[m]; listed != routed {
			t.Errorf("%s: chi routes it = %v, chiMethods lists it = %v", m, routed, listed)
		}
	}
	// Every listed method is among the candidates, so none goes unchecked.
	for m := range chiMethods {
		found := false
		for _, c := range candidates {
			found = found || c == m
		}
		if !found {
			t.Errorf("chiMethods lists %s, which the candidate list does not check", m)
		}
	}
}

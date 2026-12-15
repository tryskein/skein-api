package publicapi_test

// requestid_test.go — the request id of the public API: which proposed
// X-Request-Id is taken over (row 6), and that the id is assigned first in
// the router, so the router's own answers and a recovered panic carry it,
// and that its log scope ends with the response (row 7).

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"skein-api/internal/authz"
	"skein-api/internal/publicapi"
)

// idRouter is a router of two routes without a key: one answers 204 and
// hands the request context to seen, the other panics before writing.
func idRouter(seen func(context.Context)) http.Handler {
	return publicapi.NewRouter(publicapi.RouterOptions{OperationTimeout: 30 * time.Second}, []publicapi.Route{
		{
			OperationID: "testSeeID", Method: http.MethodGet, Path: "/api/v1/test-ids",
			Auth: publicapi.AuthNone, Key: authz.KeyRequirement{Right: authz.KeyRightNone},
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if seen != nil {
					seen(r.Context())
				}
				w.WriteHeader(http.StatusNoContent)
			}),
		},
		{
			OperationID: "testPanic", Method: http.MethodGet, Path: "/api/v1/test-panics",
			Auth: publicapi.AuthNone, Key: authz.KeyRequirement{Right: authz.KeyRightNone},
			Handler: http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("the test panics") }),
		},
	})
}

func serveWithIDs(h http.Handler, method, path string, ids ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	for _, id := range ids {
		req.Header.Add(publicapi.RequestIDHeader, id)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// TestRequestID_Acceptance — row 6 (US-8, INV-12): one X-Request-Id of 1 to
// 128 characters of [A-Za-z0-9._:-] is taken over and returned; anything
// else — empty, 129 characters, a character outside the set, two headers, a
// value in the form of a key or its prefix in any case, a whole key — gets a
// new UUIDv4 and the proposed value is not echoed; two requests without the
// header get different ids.
func TestRequestID_Acceptance(t *testing.T) {
	h := idRouter(nil)
	key := "ska_" + strings.Repeat("Ab1", 14) + "x"
	for _, c := range []struct {
		name string
		ids  []string
		take bool
	}{
		{"one character", []string{"a"}, true},
		{"128 characters", []string{strings.Repeat("aB3._:-x", 16)}, true},
		{"every allowed character", []string{"AZaz09._:-"}, true},
		{"a UUID", []string{uuid.NewString()}, true},
		{"empty", []string{""}, false},
		{"129 characters", []string{strings.Repeat("a", 129)}, false},
		{"a space", []string{"a b"}, false},
		{"a slash", []string{"a/b"}, false},
		{"a non-ASCII letter", []string{"идент"}, false},
		{"two headers", []string{"one", "two"}, false},
		{"the same value twice", []string{"same", "same"}, false},
		{"the key tag", []string{"ska_"}, false},
		{"a key prefix, lower case", []string{"ska_abcd1234"}, false},
		{"a key prefix, upper case", []string{"SKA_ABCD1234"}, false},
		{"a key prefix, mixed case", []string{"sKa_abcd1234"}, false},
		{"a whole key", []string{key}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			rec := serveWithIDs(h, http.MethodGet, "/api/v1/test-ids", c.ids...)
			if rec.Code != http.StatusNoContent {
				t.Fatalf("status %d %s", rec.Code, rec.Body.String())
			}
			got := rec.Header().Values(publicapi.RequestIDHeader)
			if len(got) != 1 {
				t.Fatalf("X-Request-Id values %q, want one", got)
			}
			if c.take {
				if got[0] != c.ids[0] {
					t.Errorf("X-Request-Id %q, want the proposed %q", got[0], c.ids[0])
				}
				return
			}
			if u, err := uuid.Parse(got[0]); err != nil || u.Version() != 4 || got[0] != u.String() {
				t.Errorf("X-Request-Id %q, want a new UUIDv4", got[0])
			}
			for _, id := range c.ids {
				if id != "" && strings.Contains(got[0], id) {
					t.Errorf("X-Request-Id %q echoes the proposed %q", got[0], id)
				}
			}
		})
	}
	t.Run("two requests without the header", func(t *testing.T) {
		a := serveWithIDs(h, http.MethodGet, "/api/v1/test-ids").Header().Get(publicapi.RequestIDHeader)
		b := serveWithIDs(h, http.MethodGet, "/api/v1/test-ids").Header().Get(publicapi.RequestIDHeader)
		if a == "" || a == b {
			t.Errorf("ids %q and %q, want two different ids", a, b)
		}
	})
}

// TestRequestID_FirstInTheRouter — row 7 (US-8, R-9): the 404 of an unknown
// route, the 405 of a wrong method and the 500 of a handler that panicked
// before its headers carry X-Request-Id, and the requestId of their problem
// equals it.
func TestRequestID_FirstInTheRouter(t *testing.T) {
	h := idRouter(nil)
	for _, c := range []struct {
		name, method, path string
		status             int
		code               string
	}{
		{"unknown route", http.MethodGet, "/api/v1/nowhere", http.StatusNotFound, "route_not_found"},
		{"wrong method", http.MethodDelete, "/api/v1/test-ids", http.StatusMethodNotAllowed, "method_not_allowed"},
		{"panic", http.MethodGet, "/api/v1/test-panics", http.StatusInternalServerError, "internal_error"},
	} {
		for _, proposed := range []string{"", "proposed-" + c.code} {
			t.Run(c.name+" "+proposed, func(t *testing.T) {
				var ids []string
				if proposed != "" {
					ids = []string{proposed}
				}
				rec := serveWithIDs(h, c.method, c.path, ids...)
				if rec.Code != c.status {
					t.Fatalf("status %d %s, want %d", rec.Code, rec.Body.String(), c.status)
				}
				id := rec.Header().Get(publicapi.RequestIDHeader)
				if id == "" || proposed != "" && id != proposed {
					t.Errorf("X-Request-Id %q (proposed %q)", id, proposed)
				}
				var body map[string]any
				if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
					t.Fatalf("decode %s: %v", rec.Body.String(), err)
				}
				if body["code"] != c.code {
					t.Errorf("code %v, want %s", body["code"], c.code)
				}
				if body["requestId"] != id {
					t.Errorf("requestId %v, want the X-Request-Id %q", body["requestId"], id)
				}
			})
		}
	}
}

// TestRequestID_ScopeEndsWithTheResponse — row 7: while the handler runs,
// the context carries the id (RequestIDFrom) and its log attribute
// (RequestIDAttrs); once the router has returned, the attribute is gone and
// the id stays; outside a request both are empty.
func TestRequestID_ScopeEndsWithTheResponse(t *testing.T) {
	var ctx context.Context
	var during []string
	h := idRouter(func(c context.Context) {
		ctx = c
		for _, a := range publicapi.RequestIDAttrs(c) {
			during = append(during, a.Key+"="+a.Value.String())
		}
	})
	rec := serveWithIDs(h, http.MethodGet, "/api/v1/test-ids", "scope-1")
	if ctx == nil {
		t.Fatal("the handler did not run")
	}
	if got := rec.Header().Get(publicapi.RequestIDHeader); got != "scope-1" {
		t.Fatalf("X-Request-Id %q", got)
	}
	if len(during) != 1 || during[0] != "requestId=scope-1" {
		t.Errorf("log attributes while serving %v, want [requestId=scope-1]", during)
	}
	if attrs := publicapi.RequestIDAttrs(ctx); len(attrs) != 0 {
		t.Errorf("log attributes after the response %v, want none", attrs)
	}
	if got := publicapi.RequestIDFrom(ctx); got != "scope-1" {
		t.Errorf("RequestIDFrom after the response %q, want scope-1", got)
	}
	if got, attrs := publicapi.RequestIDFrom(context.Background()), publicapi.RequestIDAttrs(context.Background()); got != "" || len(attrs) != 0 {
		t.Errorf("outside a request: id %q, attributes %v", got, attrs)
	}
}

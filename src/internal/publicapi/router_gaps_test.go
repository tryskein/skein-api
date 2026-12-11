package publicapi_test

// router_gaps_test.go — the edges of the router for the import routes
// (router.go): the read timeouts the builder requires, the connection of a
// refusal of a request without a body, and the budgets of an import route,
// which run from the end of the read rather than from the operation timeout.

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"skein-api/internal/auth"
	"skein-api/internal/authz"
	"skein-api/internal/imports"
	"skein-api/internal/publicapi"
)

// TestRouterGaps_ImportTimeoutsRequired: the builder refuses (panics on) a
// route that waits for an import without a positive read timeout, and a
// route that reads an import body without a positive import read limit; the
// least positive value is taken.
func TestRouterGaps_ImportTimeoutsRequired(t *testing.T) {
	route := func(body publicapi.BodyKind) []publicapi.Route {
		return []publicapi.Route{{
			OperationID: "testImport", Method: http.MethodPost, Path: "/api/v1/test-imports",
			Auth: publicapi.AuthNone, Key: authz.KeyRequirement{Right: authz.KeyRightNone}, Body: body,
			Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }),
		}}
	}
	builds := func(opts publicapi.RouterOptions, body publicapi.BodyKind) (refused bool) {
		defer func() { refused = recover() != nil }()
		publicapi.NewRouter(opts, route(body))
		return false
	}
	for _, c := range []struct {
		name    string
		body    publicapi.BodyKind
		read    time.Duration
		limit   time.Duration
		refused bool
	}{
		{"a waiting route without a read timeout", publicapi.BodyImportWait, 0, 0, true},
		{"a waiting route with a negative read timeout", publicapi.BodyImportWait, -time.Nanosecond, 0, true},
		{"a waiting route with a read timeout of 1ns", publicapi.BodyImportWait, time.Nanosecond, 0, false},
		{"an import route without an import read limit", publicapi.BodyImport, time.Second, 0, true},
		{"an import route with a negative import read limit", publicapi.BodyImport, time.Second, -time.Nanosecond, true},
		{"an import route with an import read limit of 1ns", publicapi.BodyImport, time.Second, time.Nanosecond, false},
	} {
		opts := publicapi.RouterOptions{OperationTimeout: 30 * time.Second, ReadTimeout: c.read, ImportReadLimit: c.limit}
		if got := builds(opts, c.body); got != c.refused {
			t.Errorf("%s: refused %v, want %v", c.name, got, c.refused)
		}
	}
}

// TestRouterGaps_RefusalWithoutBodyKeepsConnection: a refusal of an import
// route answered to a request without a body leaves the connection open:
// there is nothing unread.
func TestRouterGaps_RefusalWithoutBodyKeepsConnection(t *testing.T) {
	h := productRouter(t)
	for _, path := range []string{"/api/v1/imports", "/api/v1/imports/retry", "/api/v1/imports/uploads"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path+"?unknown=1", nil))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400 (%s)", path, rec.Code, rec.Body)
			continue
		}
		if got := rec.Header().Get("Connection"); got != "" {
			t.Errorf("%s: Connection %q, want no header", path, got)
		}
	}
}

// impStillClock is a clock whose timers never fire: the window of an import
// call does not end by itself.
type impStillClock struct{ imports.SystemClock }

func (impStillClock) NewTimer(time.Duration) imports.Timer { return impManualTimer{} }

// TestRouterGaps_ImportBudgetsAfterTheRead: the context of a request of an
// import route, the context of its operation and the write deadline of its
// connection all go beyond the window ω by the read that issues the link
// and the margin of the response: with an operation timeout of 1ns (so ω is
// 1ns too, its end held by the clock), a repeat over a live connection is
// still answered — import_not_found for an importId without anything.
func TestRouterGaps_ImportBudgetsAfterTheRead(t *testing.T) {
	rg := newImportRig(t)
	in := *rg.intake
	in.Clock = impStillClock{}
	imp := rg.imp
	imp.Intake = &in
	srv := httptest.NewServer(rg.routerWith(publicapi.RouterOptions{OperationTimeout: time.Nanosecond,
		ReadTimeout: time.Nanosecond, ImportReadLimit: time.Minute}, imp))
	t.Cleanup(srv.Close)

	raw, err := json.Marshal(map[string]any{"project": rg.project.String(), "importId": "tiny-budget"})
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/api/v1/imports/retry", bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(auth.HeaderAPIKey, rg.key)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("the repeat got no answer: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading the answer: %v", err)
	}
	wantProblem(t, "a repeat under a 1ns operation timeout", restCall{status: resp.StatusCode, header: resp.Header, body: body},
		http.StatusUnprocessableEntity, "import_not_found")
}

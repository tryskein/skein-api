package main

// ui_prefix_mount_test.go — the internal API of the frontend moves from
// /api/v1 to /ui/v1, and for one transitional release skein-api accepts both
// prefixes on its internal port, so skein-api and skein-web can be rolled out
// in any order (US-11, R-2, edge "transitional release"). /mcp and /agent/v1
// keep their paths, are not part of the move (US-11 "Unchanged") and are
// served by the MCP listener.
//
// The tests go through the PRODUCTION router (buildRouter over config.Load):
// the defect they guard against is a route registered under one prefix only,
// or a door swallowed into or duplicated under a prefix.

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"

	"skein-api/internal/auth"
	"skein-api/internal/dependencies"
	"skein-api/internal/handler"
	"skein-api/internal/issues"
	"skein-api/internal/projects"
	"skein-api/internal/search"
)

// newPrefixStack is newWiringStack with the handlers the mount points under
// test reach: authH (the OIDC provision route) and meH (a route of the user
// group).
func newPrefixStack(t *testing.T) *wiringStack {
	t.Helper()
	s := newWiringStack(t)

	authH, err := handler.NewAuthHandler(s.pool, s.cfg.BcryptCost, "local", "", nil)
	if err != nil {
		t.Fatalf("NewAuthHandler: %v", err)
	}
	issuesStore := issues.NewStore(s.pool)
	notifStore, meH := newNotificationReads(s.pool, s.cfg, issuesStore)
	searchSvc, err := search.NewService(nil, nil, 0)
	if err != nil {
		t.Fatalf("search.NewService: %v", err)
	}
	routers := buildRouter(
		s.pool, s.cfg,
		authH,                                                                // authH — the OIDC provision route
		nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, // REST handlers projectsH…dashboardH
		nil,                               // usersStore
		issuesStore,                       // issuesStore
		dependencies.NewStore(s.pool),     // depsStore
		projects.NewStore(s.pool),         // projectsStore
		notifStore,                        // notifStore
		nil,                               // remindersStore
		searchSvc,                         // searchSvc
		nil,                               // s3Client
		nil,                               // attachmentsH
		meH,                               // meH — a route of the user group
		nil, nil, nil, nil, nil, nil, nil, // themesH…pushH
	)
	s.router = routers.internal
	s.mcpRouter = routers.mcp
	return s
}

// serve sends one request to the stack's internal router.
func (s *wiringStack) serve(method, path string, body []byte, headers map[string]string) *httptest.ResponseRecorder {
	s.t.Helper()
	return s.serveVia(s.router, method, path, body, headers)
}

// serveVia sends one request to h, one of the stack's routers.
func (s *wiringStack) serveVia(h http.Handler, method, path string, body []byte, headers map[string]string) *httptest.ResponseRecorder {
	s.t.Helper()
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// TestUIPrefix_MountPointsAnswerAlikeUnderBothPrefixes — matrix row 1: one
// request per mount point of the internal API under /ui/v1 and under /api/v1
// gets the same status and the same body, and that status is the route's own
// answer, not a 404 of an unmounted path. The mount points are the user group
// (ParseUserHeaders) and each route registered outside it.
func TestUIPrefix_MountPointsAnswerAlikeUnderBothPrefixes(t *testing.T) {
	s := newPrefixStack(t)

	// The service routes are reached by skein-web's own calls: the secret and
	// the service-call marker X-Skein-Service-Call: 1 (sk-998 US-2).
	service := map[string]string{
		auth.HeaderInternalSecret: wiringInternalSecret,
		"X-Skein-Service-Call":    "1",
	}
	user := map[string]string{
		auth.HeaderInternalSecret: wiringInternalSecret,
		auth.HeaderUserID:         s.owner.String(),
		auth.HeaderSessionEpoch:   wiringSessionEpoch,
		auth.HeaderUserRole:       "user",
	}
	access, err := json.Marshal(projects.ProjectAccessRequest{Users: []projects.ProjectAccessQuery{
		{UserID: s.owner, ProjectIDs: []uuid.UUID{s.project}},
	}})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	cases := []struct {
		name       string
		method     string
		path       string // relative to the prefix
		body       []byte
		headers    map[string]string
		wantStatus int
	}{
		// The user group: the caller's header counts.
		{"user group", http.MethodGet, "/me/notification-counts", nil, user, http.StatusOK},
		// Service routes outside the group: the secret and the marker.
		{"internal/instance-config", http.MethodGet, "/internal/instance-config", nil, service, http.StatusOK},
		{"hub/project-access", http.MethodPost, "/hub/project-access", access, service, http.StatusOK},
		// No OIDC provisioner is wired: the route answers 410 oidc_disabled.
		{"auth/oidc/provision", http.MethodPost, "/auth/oidc/provision", []byte(`{}`), service, http.StatusGone},
		// The account routes of a visitor; registration is closed by
		// default: 422 signup_disabled.
		{"auth account routes", http.MethodGet, "/auth/username-suggestions?email=prefix-mount@example.test", nil, service, http.StatusUnprocessableEntity},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ui := s.serve(tc.method, internalAPIPrefixUnderTest+tc.path, tc.body, tc.headers)
			old := s.serve(tc.method, transitionalPrefixUnderTest+tc.path, tc.body, tc.headers)

			if ui.Code != tc.wantStatus {
				t.Fatalf("%s %s%s = %d, want %d; body %s",
					tc.method, internalAPIPrefixUnderTest, tc.path, ui.Code, tc.wantStatus, ui.Body.String())
			}
			if old.Code != ui.Code {
				t.Errorf("%s %s%s = %d, but %s%s = %d; body %s",
					tc.method, transitionalPrefixUnderTest, tc.path, old.Code,
					internalAPIPrefixUnderTest, tc.path, ui.Code, old.Body.String())
			}
			if old.Body.String() != ui.Body.String() {
				t.Errorf("bodies differ between the prefixes:\n%s: %s\n%s: %s",
					internalAPIPrefixUnderTest, ui.Body.String(), transitionalPrefixUnderTest, old.Body.String())
			}
		})
	}
}

// TestUIPrefix_MCPAndAgentStayOutsidePrefixes — matrix row 2: /mcp and
// /agent/v1 answer as before the move on the MCP listener, and neither exists
// under a prefix of the internal API on the internal port.
func TestUIPrefix_MCPAndAgentStayOutsidePrefixes(t *testing.T) {
	s := newPrefixStack(t)

	// /mcp: initialize with the key (wiringStack.rpc fails on anything but 200).
	session := s.initialize()

	// /agent/v1: a poll with a monitor token minted through /mcp.
	minted := s.callTool(session, "skein_get_monitor_script", map[string]any{"id": s.root})
	var mint struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal([]byte(minted[0]), &mint); err != nil || mint.Token == "" {
		t.Fatalf("mint response: %v\n%s", err, minted[0])
	}
	monitor := map[string]string{auth.HeaderAPIKey: mint.Token}
	if rec := s.serveVia(s.mcpRouter, http.MethodGet, "/agent/v1/notifications/poll", nil, monitor); rec.Code != http.StatusOK {
		t.Fatalf("GET /agent/v1/notifications/poll = %d, want 200; body %s", rec.Code, rec.Body.String())
	}

	// Neither door is mounted under a prefix of the internal API. The
	// requests carry the internal secret, so a 404 is the path's answer and
	// not the secret's refusal.
	mcp := map[string]string{
		auth.HeaderInternalSecret: wiringInternalSecret,
		auth.HeaderAPIKey:         s.key,
		"Accept":                  "application/json, text/event-stream",
	}
	prefixedMonitor := map[string]string{
		auth.HeaderInternalSecret: wiringInternalSecret,
		auth.HeaderAPIKey:         mint.Token,
	}
	initialize := []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"prefix-test","version":"1"}}}`)
	for _, prefix := range []string{internalAPIPrefixUnderTest, transitionalPrefixUnderTest} {
		if rec := s.serve(http.MethodPost, prefix+"/mcp", initialize, mcp); rec.Code != http.StatusNotFound {
			t.Errorf("POST %s/mcp = %d, want 404; body %s", prefix, rec.Code, rec.Body.String())
		}
		if rec := s.serve(http.MethodGet, prefix+"/agent/v1/notifications/poll", nil, prefixedMonitor); rec.Code != http.StatusNotFound {
			t.Errorf("GET %s/agent/v1/notifications/poll = %d, want 404; body %s", prefix, rec.Code, rec.Body.String())
		}
	}
}

// The prefixes are spelled out here, not taken from the product constants: the
// contract with skein-web is the literal path.
const (
	internalAPIPrefixUnderTest  = "/ui/v1"
	transitionalPrefixUnderTest = "/api/v1"
)

// TestUIPrefix_SecretGuardsTheWholePrefix — the internal secret is the
// channel-auth boundary of the internal API: under both prefixes a request
// without it is refused with 401 whether or not the path is a route and
// whether or not the method is the route's, so a caller without the secret
// cannot tell existing routes from missing ones. With the secret, an unknown
// path is a plain 404. Needs no database: no request reaches a handler.
func TestUIPrefix_SecretGuardsTheWholePrefix(t *testing.T) {
	r := newRouterUnderTest(t)

	for _, prefix := range []string{internalAPIPrefixUnderTest, transitionalPrefixUnderTest} {
		for _, tc := range []struct {
			name, method, path string
		}{
			{"unknown path", http.MethodGet, "/no-such-route"},
			{"route with a wrong method", http.MethodPut, "/auth/signup"},
			{"service route", http.MethodGet, "/internal/instance-config"},
			{"user group route", http.MethodGet, "/me/notification-counts"},
		} {
			t.Run(prefix+" "+tc.name, func(t *testing.T) {
				rec := httptest.NewRecorder()
				r.ServeHTTP(rec, httptest.NewRequest(tc.method, prefix+tc.path, nil))
				if rec.Code != http.StatusUnauthorized {
					t.Fatalf("%s %s%s without the secret = %d, want 401; body %s",
						tc.method, prefix, tc.path, rec.Code, rec.Body.String())
				}
			})
		}

		t.Run(prefix+" unknown path with the secret", func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, prefix+"/no-such-route", nil)
			req.Header.Set(auth.HeaderInternalSecret, routerInternalSec)
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, req)
			if rec.Code != http.StatusNotFound {
				t.Fatalf("GET %s/no-such-route with the secret = %d, want 404; body %s",
					prefix, rec.Code, rec.Body.String())
			}
		})
	}
}

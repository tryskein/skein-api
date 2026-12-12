package handler

// issues_all_cursor_test.go — sk-1227. GET /ui/v1/issues refuses a cursor it
// cannot continue with 400 invalid_cursor, on the plain path and on the
// search path, instead of 500 internal_error.

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"skein-api/internal/auth"
	"skein-api/internal/issues"
	"skein-api/internal/testsupport"
)

func TestIssuesAllREST_InvalidCursor(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	owner, _ := testsupport.SeedUser(t, pool, "user")
	p, pref := testsupport.SeedProject(t, pool, owner, "iacur")
	testsupport.SeedIssue(t, pool, p, owner, pref+"-1", "wombatcursor row", "open", 2)

	h := NewIssuesAllHandler(pool, issues.NewStore(pool), nil)
	b64 := func(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }

	for _, tc := range []struct {
		name, query, cursor string
	}{
		{"plain path, not base64", "", "%%%"},
		{"plain path, not JSON", "", b64("not json")},
		{"search, not base64", "q=wombatcursor", "%%%"},
		{"search, unknown walk mode", "q=wombatcursor", b64(`{"t":"1970-01-01T00:00:00.5Z","i":"a-1","m":"bogus","k":0.5}`)},
		{"search, position of the wrong type", "q=wombatcursor", b64(`{"t":"1970-01-01T00:00:00.5Z","i":"a-1","m":"fts","k":"x"}`)},
		{"search, semantic row in a full-text walk", "q=wombatcursor", b64(`{"t":"1970-01-01T00:00:00.5Z","i":"a-1","m":"fts","k":0.5,"s":true}`)},
		// similarity 0.75 − 2: a semantic row of a cursor from before the walk mode.
		{"search, legacy semantic cursor", "q=wombatcursor", issues.EncodeCursor(time.Unix(0, -1_250_000_000).UTC(), "a-1")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := url.Values{}
			if tc.query != "" {
				q, _ := url.ParseQuery(tc.query)
				v = q
			}
			v.Set("cursor", tc.cursor)
			req := httptest.NewRequest(http.MethodGet, "/ui/v1/issues?"+v.Encode(), nil)
			rctx := auth.WithUserRole(auth.WithUserID(req.Context(), owner), "user")
			rec := httptest.NewRecorder()
			h.List(rec, req.WithContext(rctx))
			var body map[string]any
			_ = json.Unmarshal(rec.Body.Bytes(), &body)
			if rec.Code != http.StatusBadRequest || body["error"] != "invalid_cursor" {
				t.Fatalf("status %d body %v, want 400 invalid_cursor", rec.Code, body)
			}
		})
	}
}

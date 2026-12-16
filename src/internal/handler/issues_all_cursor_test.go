package handler

// issues_all_cursor_test.go — sk-1227. GET /ui/v1/issues refuses a cursor it
// cannot continue with 400 invalid_cursor, on the plain path and on the
// search path, instead of 500 internal_error.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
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
		{"plain path, time missing", "", b64(`{"i":"a-1"}`)},
		{"plain path, time null", "", b64(`{"t":null,"i":"a-1"}`)},
		{"search, not base64", "q=wombatcursor", "%%%"},
		{"search, unknown walk mode", "q=wombatcursor", b64(`{"t":"1970-01-01T00:00:00.5Z","i":"a-1","m":"bogus","k":0.5}`)},
		{"search, position of the wrong type", "q=wombatcursor", b64(`{"t":"1970-01-01T00:00:00.5Z","i":"a-1","m":"fts","k":"x"}`)},
		{"search, semantic row in a full-text walk", "q=wombatcursor", b64(`{"t":"1970-01-01T00:00:00.5Z","i":"a-1","m":"fts","k":0.5,"s":true}`)},
		// similarity 0.75 − 2: a semantic row of a cursor from before the walk mode.
		{"search, legacy semantic cursor", "q=wombatcursor", b64(`{"t":"1969-12-31T23:59:58.75Z","i":"a-1"}`)},
		// A cursor of the list without q does not continue a search.
		{"search, list cursor", "q=wombatcursor", b64(`{"t":"2026-12-16T10:00:00Z","i":"a-1","sb":"updated","ob":"desc"}`)},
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

// unavailableEmbedder is a configured embedder that reports itself
// unavailable, as when the embedding service is down.
type unavailableEmbedder struct{}

func (unavailableEmbedder) EmbedSingle(context.Context, string) ([]float32, error) {
	return nil, errors.New("the embedder is not available")
}
func (unavailableEmbedder) Available() bool { return false }

// TestIssuesAllREST_LegacyFullTextCursorWithoutEmbedder: a search cursor
// written before the walk mode (t and i only) that points into the
// full-text rows continues as a full-text walk while the configured
// embedder is unavailable: 200 with the remaining full-text row. Before the
// fix the thin match set made it require the semantic layer, and the page
// was refused with 503 semantic_search_unavailable.
func TestIssuesAllREST_LegacyFullTextCursorWithoutEmbedder(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	owner, _ := testsupport.SeedUser(t, pool, "user")
	p, pref := testsupport.SeedProject(t, pool, owner, "ialeg")
	const word = "pangolinbeacon"
	testsupport.SeedIssue(t, pool, p, owner, pref+"-1", word+" row one", "open", 2)
	testsupport.SeedIssue(t, pool, p, owner, pref+"-2", word+" row two", "open", 2)

	h := NewIssuesAllHandler(pool, issues.NewStore(pool), unavailableEmbedder{})
	get := func(cursor string) (int, issues.ListResult, string) {
		v := url.Values{"q": {word}, "limit": {"1"}}
		if cursor != "" {
			v.Set("cursor", cursor)
		}
		req := httptest.NewRequest(http.MethodGet, "/ui/v1/issues?"+v.Encode(), nil)
		rctx := auth.WithUserRole(auth.WithUserID(req.Context(), owner), "user")
		rec := httptest.NewRecorder()
		h.List(rec, req.WithContext(rctx))
		var res issues.ListResult
		_ = json.Unmarshal(rec.Body.Bytes(), &res)
		return rec.Code, res, rec.Body.String()
	}

	code, first, body := get("")
	if code != http.StatusOK || len(first.Items) != 1 || first.NextCursor == nil {
		t.Fatalf("first page: %d %s, want 200 with one row and a cursor", code, body)
	}
	// The legacy form of the same position: the t and i fields alone.
	raw, err := base64.RawURLEncoding.DecodeString(*first.NextCursor)
	if err != nil {
		t.Fatalf("cursor: %v", err)
	}
	var pos struct {
		T time.Time `json:"t"`
		I string    `json:"i"`
	}
	if err := json.Unmarshal(raw, &pos); err != nil {
		t.Fatalf("cursor: %v", err)
	}
	legacyRaw, _ := json.Marshal(pos)
	legacy := base64.RawURLEncoding.EncodeToString(legacyRaw)

	code, next, body := get(legacy)
	if code != http.StatusOK {
		t.Fatalf("legacy cursor: %d %s, want 200", code, body)
	}
	if len(next.Items) != 1 || next.Items[0].ID == first.Items[0].ID || next.Total != 2 || next.HasMore {
		t.Errorf("legacy cursor: %s, want the other full-text row of 2", body)
	}
}

// TestIssuesAllREST_CursorPairNotChecked: the internal API does not check
// the sort pair of a cursor (only the public API does). On the plain path
// a cursor in the form written before the pair existed, a cursor of the
// current form and a cursor naming another pair at the same position all
// continue the walk the request names, with the same rows.
func TestIssuesAllREST_CursorPairNotChecked(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	owner, _ := testsupport.SeedUser(t, pool, "user")
	p, pref := testsupport.SeedProject(t, pool, owner, "iapair")
	for i := 1; i <= 3; i++ {
		testsupport.SeedIssue(t, pool, p, owner, pref+"-"+string(rune('0'+i)), "pair row", "open", 2)
	}

	h := NewIssuesAllHandler(pool, issues.NewStore(pool), nil)
	get := func(cursor string) (int, issues.ListResult, string) {
		v := url.Values{"limit": {"1"}}
		if cursor != "" {
			v.Set("cursor", cursor)
		}
		req := httptest.NewRequest(http.MethodGet, "/ui/v1/issues?"+v.Encode(), nil)
		rctx := auth.WithUserRole(auth.WithUserID(req.Context(), owner), "user")
		rec := httptest.NewRecorder()
		h.List(rec, req.WithContext(rctx))
		var res issues.ListResult
		_ = json.Unmarshal(rec.Body.Bytes(), &res)
		return rec.Code, res, rec.Body.String()
	}

	code, first, body := get("")
	if code != http.StatusOK || len(first.Items) != 1 || first.NextCursor == nil {
		t.Fatalf("first page: %d %s, want 200 with one row and a cursor", code, body)
	}
	pos, err := issues.DecodeCursorPosition(*first.NextCursor)
	if err != nil {
		t.Fatalf("cursor: %v", err)
	}
	legacyRaw, _ := json.Marshal(struct {
		T time.Time `json:"t"`
		I string    `json:"i"`
	}{T: pos.Time, I: pos.ID})

	_, want, _ := get(*first.NextCursor)
	if len(want.Items) != 1 || want.Items[0].ID == first.Items[0].ID {
		t.Fatalf("current cursor: %+v, want the next row", want.Items)
	}
	for _, tc := range []struct{ name, cursor string }{
		{"legacy form", base64.RawURLEncoding.EncodeToString(legacyRaw)},
		{"another pair", issues.EncodeCursor(pos.Time, pos.ID, issues.SortCreated, issues.OrderAsc)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, got, body := get(tc.cursor)
			if code != http.StatusOK {
				t.Fatalf("%d %s, want 200", code, body)
			}
			if len(got.Items) != 1 || got.Items[0].ID != want.Items[0].ID {
				t.Errorf("rows %+v, want %+v", got.Items, want.Items)
			}
		})
	}
}

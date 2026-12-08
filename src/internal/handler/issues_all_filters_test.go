package handler

// issues_all_filters_test.go — sk-807. GET /ui/v1/issues (every project the
// caller sees) takes priority, label, parentId and pinned in the format of
// GET /projects/{id}/issues, and refuses text instead of ignoring it. The
// expected ids are fixed by the seed.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"sort"
	"testing"

	"github.com/google/uuid"

	"skein-api/internal/auth"
	"skein-api/internal/issues"
	"skein-api/internal/testsupport"
)

func TestIssuesAllREST_SharedFilters(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	ctx := context.Background()
	owner, _ := testsupport.SeedUser(t, pool, "user")
	pa, prefA := testsupport.SeedProject(t, pool, owner, "iafa")
	pb, prefB := testsupport.SeedProject(t, pool, owner, "iafb")

	a1, a2, b1, b2 := prefA+"-1", prefA+"-2", prefB+"-1", prefB+"-2"
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("seed: %v (%s)", err, sql)
		}
	}
	for _, r := range []struct {
		id       string
		project  uuid.UUID
		priority int
		pinned   bool
		labels   []string
	}{
		{a1, pa, 0, true, []string{"red"}},
		{a2, pa, 3, false, []string{"blue"}},
		{b1, pb, 0, false, []string{"red", "blue"}},
		{b2, pb, 1, false, nil},
	} {
		testsupport.SeedIssue(t, pool, r.project, owner, r.id, "row "+r.id, "open", r.priority)
		exec(`UPDATE issues SET pinned = $2 WHERE id = $1`, r.id, r.pinned)
		for _, l := range r.labels {
			exec(`INSERT INTO issue_labels (issue_id, label) VALUES ($1, $2)`, r.id, l)
		}
	}
	// b1 is a child of a1 from another project of the same space.
	exec(`INSERT INTO dependencies (from_id, to_id, type, metadata, version, created_by, created_at)
VALUES ($1, $2, 'parent-child', '{}'::jsonb, 1, $3, now())`, b1, a1, owner)
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM dependencies WHERE to_id = $1`, a1)
	})

	h := NewIssuesAllHandler(pool, issues.NewStore(pool), nil)
	call := func(t *testing.T, query string) (int, map[string]any) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/ui/v1/issues?"+query, nil)
		rctx := auth.WithUserRole(auth.WithUserID(req.Context(), owner), "user")
		rec := httptest.NewRecorder()
		h.List(rec, req.WithContext(rctx))
		var body map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		return rec.Code, body
	}
	sorted := func(ids ...string) []string {
		out := append([]string{}, ids...)
		sort.Strings(out)
		return out
	}

	for _, tc := range []struct {
		name  string
		query string
		want  []string
	}{
		{"priority set", "priority=0,3", sorted(a1, a2, b1)},
		{"priority 0", "priority=0", sorted(a1, b1)},
		{"repeated labels", "label=red&label=blue", sorted(a1, a2, b1)},
		{"comma-separated labels", "label=red,blue", sorted(a1, a2, b1)},
		{"parentId across projects", "parentId=" + url.QueryEscape(a1), sorted(b1)},
		{"pinned false", "pinned=false", sorted(a2, b1, b2)},
		{"empty text is no filter", "text=", sorted(a1, a2, b1, b2)},
		{"blank single filters are no filter", "priority=%20&pinned=%20&parentId=%20", sorted(a1, a2, b1, b2)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, body := call(t, tc.query)
			if code != http.StatusOK {
				t.Fatalf("status %d, want 200: %v", code, body)
			}
			raw, _ := body["items"].([]any)
			got := []string{}
			for _, it := range raw {
				m, _ := it.(map[string]any)
				id, _ := m["id"].(string)
				got = append(got, id)
			}
			sort.Strings(got)
			if !slices.Equal(got, tc.want) {
				t.Errorf("items %v, want %v", got, tc.want)
			}
			if body["total"] != float64(len(tc.want)) {
				t.Errorf("total %v, want %d", body["total"], len(tc.want))
			}
		})
	}

	for _, tc := range []struct {
		name, query, code, field string
	}{
		{"text is refused", "text=row", "validation_error", "text"},
		{"text after an empty one is refused", "text=&text=row", "validation_error", "text"},
		{"repeated priority", "priority=&priority=0", "validation_error", "priority"},
		{"repeated pinned", "pinned=&pinned=true", "validation_error", "pinned"},
		{"repeated parentId", "parentId=&parentId=" + url.QueryEscape(a1), "validation_error", "parentId"},
		{"pinned outside its set", "pinned=yes", "invalid_pinned", ""},
		{"priority not an integer", "priority=high", "invalid_priority", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, body := call(t, tc.query)
			if code != http.StatusBadRequest || body["error"] != tc.code {
				t.Fatalf("%d %v, want 400 %s", code, body, tc.code)
			}
			if tc.field != "" && body["field"] != tc.field {
				t.Errorf("field %v, want %s", body["field"], tc.field)
			}
		})
	}
}

package handler

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"skein-api/internal/issues"
)

// sk-966 — the 422 of both tree endpoints names the part of the answer that
// is over the limit: no `exceeded` key when the walk itself is (every answer
// before sk-966 had this shape), `exceeded: "links"` when a tree anchored at
// rootId fits but its link rows do not.
func TestWriteTreeTooLarge(t *testing.T) {
	cases := []struct {
		name         string
		err          error
		wantExceeded any // nil: the key must be absent
	}{
		{"walk over the limit", &issues.ErrTreeTooLarge{Limit: 1000}, nil},
		{"link rows over the limit", &issues.ErrTreeTooLarge{Limit: 1000, Exceeded: issues.TreeExceededLinks}, "links"},
		{"wrapped", fmt.Errorf("walking: %w", &issues.ErrTreeTooLarge{Limit: 7, Exceeded: issues.TreeExceededLinks}), "links"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			if !writeTreeTooLarge(rec, tc.err) {
				t.Fatalf("writeTreeTooLarge(%v) = false, want the 422 written", tc.err)
			}
			if rec.Code != http.StatusUnprocessableEntity {
				t.Fatalf("status = %d, want 422", rec.Code)
			}
			var body map[string]any
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("decode body %q: %v", rec.Body.String(), err)
			}
			if body["error"] != "tree_too_large" {
				t.Errorf("error = %v, want tree_too_large", body["error"])
			}
			var tl *issues.ErrTreeTooLarge
			errors.As(tc.err, &tl)
			if body["limit"] != float64(tl.Limit) {
				t.Errorf("limit = %v, want %d", body["limit"], tl.Limit)
			}
			got, present := body["exceeded"]
			switch {
			case tc.wantExceeded == nil && present:
				t.Errorf("exceeded = %v, want the key absent", got)
			case tc.wantExceeded != nil && got != tc.wantExceeded:
				t.Errorf("exceeded = %v (present %v), want %v", got, present, tc.wantExceeded)
			}
		})
	}

	t.Run("other errors are not written", func(t *testing.T) {
		rec := httptest.NewRecorder()
		if writeTreeTooLarge(rec, errors.New("boom")) {
			t.Fatalf("writeTreeTooLarge(boom) = true, want false")
		}
		if rec.Body.Len() != 0 {
			t.Fatalf("body = %q, want nothing written", rec.Body.String())
		}
	})
}

// sk-966 — the same contract through both endpoints with a real request: an
// epic whose subtree fits (the epic and one child) but which has more
// outgoing related links than the default limit answers 422
// tree_too_large with exceeded "links" on the project route and on the
// cross-project route alike; with the link type switched off, the same
// subtree answers 200.
func TestTree_AnchoredLinksOverDefaultLimit_422OnBothRoutes(t *testing.T) {
	env := newListEnv(t)
	root, child := env.prefix+"-1", env.prefix+"-1.1"
	seedListIssue(t, env.pool, env.projectID, env.owner, root, "human", env.ownerName, nil)
	seedListIssue(t, env.pool, env.projectID, env.owner, child, "human", env.ownerName, nil)
	treeSeedDep(t, env.pool, child, root, "parent-child", env.owner)

	links := issues.IssueTreeDefaultMaxNodes + 1
	if _, err := env.pool.Exec(t.Context(), `
INSERT INTO issues (id, project_id, parent_id, version, title, description, type, priority, status, pinned,
                    source, design, acceptance_criteria, notes, created_by, created_at, updated_at, metadata)
SELECT $1 || '-' || (1000 + g), $2, NULL, 1, 'linked', '', 'task', 2, 'open', false,
       'human', '', '', '', $3, now(), now(), '{}'::jsonb
  FROM generate_series(1, $4::int) g`, env.prefix, env.projectID, env.owner, links); err != nil {
		t.Fatalf("seed %d linked issues: %v", links, err)
	}
	if _, err := env.pool.Exec(t.Context(), `
INSERT INTO dependencies (from_id, to_id, type, metadata, version, created_by, created_at)
SELECT $1, $2 || '-' || (1000 + g), 'related', '{}'::jsonb, 1, $3, now()
  FROM generate_series(1, $4::int) g`, root, env.prefix, env.owner, links); err != nil {
		t.Fatalf("seed %d related links: %v", links, err)
	}

	routes := []struct {
		name string
		call func(query string) (*http.Response, map[string]any)
	}{
		{"project", func(q string) (*http.Response, map[string]any) {
			return callProjectTree(t, env, env.owner, "user", q)
		}},
		{"cross-project", func(q string) (*http.Response, map[string]any) {
			return callAllTree(t, env.pool, env.owner, "user", false, q)
		}},
	}
	for _, rt := range routes {
		t.Run(rt.name, func(t *testing.T) {
			res, body := rt.call("rootId=" + root + "&types=parent-child&types=related")
			if res.StatusCode != http.StatusUnprocessableEntity {
				t.Fatalf("status = %d, want 422; body=%v", res.StatusCode, body)
			}
			if body["error"] != "tree_too_large" || body["exceeded"] != issues.TreeExceededLinks ||
				body["limit"] != float64(issues.IssueTreeDefaultMaxNodes) {
				t.Fatalf("body = %v, want error tree_too_large, exceeded %q, limit %d",
					body, issues.TreeExceededLinks, issues.IssueTreeDefaultMaxNodes)
			}

			res, body = rt.call("rootId=" + root + "&types=parent-child")
			if res.StatusCode != http.StatusOK {
				t.Fatalf("parent-child only: status = %d, want 200; body=%v", res.StatusCode, body)
			}
			if rows := parseTreeRows(t, body); len(rows) != 2 {
				t.Fatalf("parent-child only: rows = %+v, want the epic and its child", rows)
			}
		})
	}
}

package main

// public_api_classes_activity_test.go — the history operations beyond the
// common classes: the key's scope bounds the object of the path and the
// reader's feed, limit, cursor and fields are refused when repeated, and the
// served document declares the range of limit.

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/google/uuid"

	"skein-api/internal/apikeys"
)

// historyOps are the three history operations with the path the class
// world's owner reads them by.
func historyOps(w *classWorld) []struct{ id, path string } {
	return []struct{ id, path string }{
		{"listIssueActivity", "/api/v1/issues/" + w.issue + "/activity"},
		{"listProjectActivity", "/api/v1/projects/" + w.p.String() + "/activity"},
		{"listMyActivity", "/api/v1/me/activity"},
	}
}

// historyIDs reads the event ids of a 200 page.
func historyIDs(t *testing.T, what string, a answer) []int64 {
	t.Helper()
	if a.status != http.StatusOK {
		t.Fatalf("%s: %d %s, want 200", what, a.status, a.body)
	}
	var page struct {
		Items []struct {
			ID int64 `json:"id"`
		} `json:"items"`
	}
	if err := json.Unmarshal(a.body, &page); err != nil {
		t.Fatalf("%s: not a page: %s", what, a.body)
	}
	ids := make([]int64, 0, len(page.Items))
	for _, it := range page.Items {
		ids = append(ids, it.ID)
	}
	return ids
}

func TestPublicAPIClasses_ActivityKeyScope(t *testing.T) {
	w := newClassWorld(t)
	var qEvent int64
	if err := w.pool.QueryRow(context.Background(), `
INSERT INTO events (type, actor, actor_user_id, actor_type, entity_type, entity_id, project_id)
VALUES ('issue.created', 'owner', $1, 'human', 'issue', $2, $3) RETURNING id`, w.owner, w.qIssue, w.q).Scan(&qEvent); err != nil {
		t.Fatalf("seed an event of Q: %v", err)
	}
	t.Cleanup(func() { _, _ = w.pool.Exec(context.Background(), `DELETE FROM events WHERE id = $1`, qEvent) })
	scoped := w.key(w.owner, apikeys.Grant{Level: apikeys.LevelRead, Scope: apikeys.Scope{Mode: apikeys.ScopeProjects, Projects: []uuid.UUID{w.p}}})
	all := w.key(w.owner, levelKey(apikeys.LevelRead))
	get := func(key, path string) answer {
		return w.do(key, opCall{http.MethodGet, path + "?limit=100", nil, nil}, "", nil)
	}

	// The object of the path out of the key's scope is a missing one.
	if a := get(scoped, "/api/v1/issues/"+w.qIssue+"/activity"); a.status != http.StatusNotFound || a.code() != "issue_not_found" {
		t.Errorf("the P key, the history of an issue of Q: %d %s, want 404 issue_not_found", a.status, a.body)
	}
	if a := get(scoped, "/api/v1/projects/"+w.q.String()+"/activity"); a.status != http.StatusNotFound || a.code() != "project_not_found" {
		t.Errorf("the P key, the history of Q: %d %s, want 404 project_not_found", a.status, a.body)
	}
	if ids := historyIDs(t, "all key, history of Q", get(all, "/api/v1/projects/"+w.q.String()+"/activity")); !containsID(ids, qEvent) {
		t.Errorf("the base line does not see the event %d of Q: %v", qEvent, ids)
	}

	// The reader's feed holds no event of a project out of the key's scope.
	mine := historyIDs(t, "P key, my history", get(scoped, "/api/v1/me/activity"))
	if containsID(mine, qEvent) {
		t.Errorf("the P key's own history holds the event %d of Q: %v", qEvent, mine)
	}
	if len(mine) == 0 {
		t.Error("the P key's own history is empty: the world's event of P is missing")
	}
	if ids := historyIDs(t, "all key, my history", get(all, "/api/v1/me/activity")); !containsID(ids, qEvent) {
		t.Errorf("the base line's own history does not hold the event %d of Q", qEvent)
	}
}

func containsID(ids []int64, id int64) bool {
	for _, x := range ids {
		if x == id {
			return true
		}
	}
	return false
}

func TestPublicAPIClasses_ActivityRepeatedParameter(t *testing.T) {
	w := newClassWorld(t)
	key := w.key(w.owner, levelKey(apikeys.LevelRead))
	for _, op := range historyOps(w) {
		for _, q := range []string{"limit=10&limit=10", "cursor=x&cursor=x", "fields=type&fields=type"} {
			t.Run(op.id+"/"+q, func(t *testing.T) {
				a := w.do(key, opCall{http.MethodGet, op.path + "?" + q, nil, nil}, "", nil)
				if a.status != http.StatusBadRequest || a.code() != "validation_error" {
					t.Errorf("%s: %d %s, want 400 validation_error", q, a.status, a.body)
				}
			})
		}
	}
}

func TestPublicAPIClasses_ActivityDocument(t *testing.T) {
	w := newClassWorld(t)
	doc := servedDocument(t, w.h)
	for _, path := range []string{"/api/v1/issues/{issue}/activity", "/api/v1/projects/{project}/activity", "/api/v1/me/activity"} {
		op := documentOperation(doc, http.MethodGet, path)
		if op == nil {
			t.Errorf("%s is not in the served document", path)
			continue
		}
		var limit *openapi3.Schema
		for _, p := range op.Parameters {
			if p.Value != nil && p.Value.In == openapi3.ParameterInQuery && p.Value.Name == "limit" && p.Value.Schema != nil {
				limit = p.Value.Schema.Value
			}
		}
		if limit == nil {
			t.Errorf("%s does not declare limit", path)
			continue
		}
		if limit.Min == nil || *limit.Min != 1 || limit.Max == nil || *limit.Max != 100 {
			t.Errorf("%s: limit range %v..%v, want 1..100", path, limit.Min, limit.Max)
		}
		if d, ok := limit.Default.(float64); !ok || d != 50 {
			t.Errorf("%s: limit default %#v, want 50", path, limit.Default)
		}
	}
}

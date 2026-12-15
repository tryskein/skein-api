package main

// public_api_classes_watchers_test.go — listIssueWatchers and
// listProjectWatchers beyond the common classes: an object out of the key's
// scope is missing, while the key's scope does not narrow the watchers of
// an object within reach; limit and cursor given twice are refused; the
// served document declares limit 1..100, 50 by default.

import (
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"testing"

	"github.com/google/uuid"

	"skein-api/internal/apikeys"
	"skein-api/internal/testsupport"
)

// watcherPaths are the two watcher lists of the class world: of the issue
// of P and of the project P.
func watcherPaths(w *classWorld) []string {
	return []string{
		"/api/v1/issues/" + w.issue + "/watchers",
		"/api/v1/projects/" + w.p.String() + "/watchers",
	}
}

// TestPublicAPIClasses_WatchersKeyScope — row 44: the issue of Q and the
// project Q are missing to a key of P (404 issue_not_found,
// project_not_found); a watcher of P who works only in Q is listed to the
// key of P as to the key of all projects.
func TestPublicAPIClasses_WatchersKeyScope(t *testing.T) {
	w := newClassWorld(t)
	scoped := w.key(w.owner, apikeys.Grant{Level: apikeys.LevelRead, Scope: apikeys.Scope{Mode: apikeys.ScopeProjects, Projects: []uuid.UUID{w.p}}})
	all := w.key(w.owner, levelKey(apikeys.LevelRead))

	for _, c := range []struct{ path, code string }{
		{"/api/v1/issues/" + w.qIssue + "/watchers", "issue_not_found"},
		{"/api/v1/projects/" + w.q.String() + "/watchers", "project_not_found"},
	} {
		if a := w.do(scoped, opCall{http.MethodGet, c.path, nil, nil}, "", nil); a.status != http.StatusNotFound || a.code() != c.code {
			t.Errorf("the P key, %s: %d %s, want 404 %s", c.path, a.status, a.body, c.code)
		}
		if a := w.do(all, opCall{http.MethodGet, c.path, nil, nil}, "", nil); a.status != http.StatusOK {
			t.Errorf("the all key, %s: %d %s, want 200", c.path, a.status, a.body)
		}
	}

	// A watcher of the issue and the project P who is a member of Q only.
	qOnly, _ := testsupport.SeedUser(t, w.pool, "")
	testsupport.AddProjectMember(t, w.pool, w.q, qOnly, "member")
	w.exec(`INSERT INTO issue_watchers (issue_id, user_id, reasons, since) VALUES ($1, $2, ARRAY['manual']::text[], now())`, w.issue, qOnly)
	w.exec(`INSERT INTO project_watchers (project_id, user_id, reasons, since) VALUES ($1, $2, ARRAY['manual']::text[], now())`, w.p, qOnly)
	for _, path := range watcherPaths(w) {
		narrow := watchersOf(t, w.do(scoped, opCall{http.MethodGet, path + "?limit=100", nil, nil}, "", nil))
		wide := watchersOf(t, w.do(all, opCall{http.MethodGet, path + "?limit=100", nil, nil}, "", nil))
		if !slices.Equal(narrow, wide) || !slices.Contains(narrow, qOnly) {
			t.Errorf("%s: the P key lists %v, the all key %v; want the same, with %s", path, narrow, wide, qOnly)
		}
	}
}

// watchersOf reads the user ids of a 200 answer of a watcher list.
func watchersOf(t *testing.T, a answer) []uuid.UUID {
	t.Helper()
	if a.status != http.StatusOK {
		t.Fatalf("watchers: %d %s, want 200", a.status, a.body)
	}
	var page struct {
		Items []struct {
			UserID uuid.UUID `json:"userId"`
		} `json:"items"`
		HasMore bool `json:"hasMore"`
	}
	if err := json.Unmarshal(a.body, &page); err != nil {
		t.Fatalf("not a list of watchers: %s", a.body)
	}
	if page.HasMore {
		t.Fatalf("the watchers do not fit one page of 100: %s", a.body)
	}
	out := make([]uuid.UUID, 0, len(page.Items))
	for _, it := range page.Items {
		out = append(out, it.UserID)
	}
	return out
}

// TestPublicAPIClasses_WatchersRepeatedParameters — row 44: limit given
// twice is 400 validation_error; the list's own cursor is served once and
// refused twice (400 validation_error, field cursor), so the refusal is the
// repeat, not the value.
func TestPublicAPIClasses_WatchersRepeatedParameters(t *testing.T) {
	w := newClassWorld(t)
	key := w.key(w.owner, levelKey(apikeys.LevelRead))
	// Two watchers of each list, so limit=1 leaves a next page.
	for range 2 {
		u, _ := testsupport.SeedUser(t, w.pool, "")
		w.exec(`INSERT INTO issue_watchers (issue_id, user_id, reasons, since) VALUES ($1, $2, ARRAY['manual']::text[], now())`, w.issue, u)
		w.exec(`INSERT INTO project_watchers (project_id, user_id, reasons, since) VALUES ($1, $2, ARRAY['manual']::text[], now())`, w.p, u)
	}
	for _, path := range watcherPaths(w) {
		a := w.do(key, opCall{http.MethodGet, path + "?limit=10&limit=10", nil, nil}, "", nil)
		if a.status != http.StatusBadRequest || a.code() != "validation_error" {
			t.Errorf("%s?limit twice: %d %s, want 400 validation_error", path, a.status, a.body)
		}

		first := w.do(key, opCall{http.MethodGet, path + "?limit=1", nil, nil}, "", nil)
		if first.status != http.StatusOK {
			t.Fatalf("%s?limit=1: %d %s, want 200", path, first.status, first.body)
		}
		next, _ := first.object(t)["nextCursor"].(string)
		if next == "" {
			t.Fatalf("%s?limit=1: no nextCursor with two watchers: %s", path, first.body)
		}
		cursor := "cursor=" + url.QueryEscape(next)
		if once := w.do(key, opCall{http.MethodGet, path + "?limit=1&" + cursor, nil, nil}, "", nil); once.status != http.StatusOK {
			t.Errorf("%s with its own cursor once: %d %s, want 200", path, once.status, once.body)
		}
		twice := w.do(key, opCall{http.MethodGet, path + "?limit=1&" + cursor + "&" + cursor, nil, nil}, "", nil)
		if twice.status != http.StatusBadRequest || twice.code() != "validation_error" || twice.object(t)["field"] != "cursor" {
			t.Errorf("%s with its own cursor twice: %d %s, want 400 validation_error with field cursor", path, twice.status, twice.body)
		}
	}
}

// TestPublicAPIClasses_WatchersDocument — row 44: the served document
// declares limit of both operations as 1..100, 50 by default.
func TestPublicAPIClasses_WatchersDocument(t *testing.T) {
	w := newClassWorld(t)
	doc := servedDocument(t, w.h)
	for _, path := range []string{"/api/v1/issues/{issue}/watchers", "/api/v1/projects/{project}/watchers"} {
		op := documentOperation(doc, http.MethodGet, path)
		if op == nil {
			t.Fatalf("%s is not in the served document", path)
		}
		p := op.Parameters.GetByInAndName("query", "limit")
		if p == nil || p.Schema == nil || p.Schema.Value == nil {
			t.Fatalf("%s declares no limit", path)
		}
		s := p.Schema.Value
		if s.Min == nil || *s.Min != 1 || s.Max == nil || *s.Max != 100 {
			t.Errorf("%s: limit range %v..%v, want 1..100", path, s.Min, s.Max)
		}
		if d, ok := s.Default.(float64); !ok || d != 50 {
			t.Errorf("%s: limit default %v, want 50", path, s.Default)
		}
	}
}

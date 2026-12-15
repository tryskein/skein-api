package main

// public_api_classes_count_test.go — countIssues beyond the common classes:
// the key's scope narrows the count as it narrows the list, every filter is
// refused when repeated, and the served document declares the filters of the
// count and none of the walk's parameters or q.

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/google/uuid"

	"skein-api/internal/apikeys"
)

// countFilters are the query parameters countIssues takes.
var countFilters = []string{"project", "space", "type", "statuses", "priority", "assignee", "createdBy",
	"acceptedAt", "origin", "parentId", "pinned", "source", "text", "labels", "isBlocked",
	"ids", "updatedSince", "updatedBefore", "createdSince", "createdBefore"}

// countOfAnswer reads the count of a 200 answer.
func countOfAnswer(t *testing.T, what string, a answer) int {
	t.Helper()
	if a.status != http.StatusOK {
		t.Fatalf("%s: %d %s, want 200", what, a.status, a.body)
	}
	var c struct {
		Count *int `json:"count"`
	}
	if err := json.Unmarshal(a.body, &c); err != nil || c.Count == nil {
		t.Fatalf("%s: not a count: %s", what, a.body)
	}
	return *c.Count
}

func TestPublicAPIClasses_CountKeyScope(t *testing.T) {
	w := newClassWorld(t)
	scoped := w.key(w.owner, apikeys.Grant{Level: apikeys.LevelRead, Scope: apikeys.Scope{Mode: apikeys.ScopeProjects, Projects: []uuid.UUID{w.p}}})
	all := w.key(w.owner, levelKey(apikeys.LevelRead))
	count := func(key, query string) answer {
		return w.do(key, opCall{http.MethodGet, "/api/v1/issues/count?" + query, nil, nil}, "", nil)
	}
	inDB := func(p uuid.UUID) int {
		var n int
		if err := w.pool.QueryRow(context.Background(), `SELECT count(*) FROM issues WHERE project_id = $1`, p).Scan(&n); err != nil {
			t.Fatalf("count the issues of %s: %v", p, err)
		}
		return n
	}
	inP, inQ := inDB(w.p), inDB(w.q)
	if inP == 0 || inQ == 0 {
		t.Fatalf("the world has %d issues in P and %d in Q: both must be non-empty", inP, inQ)
	}

	// Without project: the key of P counts P alone; the key of every project
	// counts Q as well.
	if got := countOfAnswer(t, "P key, every project", count(scoped, "")); got != inP {
		t.Errorf("the P key counts %d issues across projects, want %d (those of P)", got, inP)
	}
	if got := countOfAnswer(t, "P key, Q issue by id", count(scoped, "ids="+w.qIssue)); got != 0 {
		t.Errorf("the P key counts the issue %s of Q: %d", w.qIssue, got)
	}
	if got := countOfAnswer(t, "all key, Q issue by id", count(all, "ids="+w.qIssue)); got != 1 {
		t.Errorf("the base line does not count the issue %s of Q: %d", w.qIssue, got)
	}
	// With project: Q is out of the P key's reach, as a missing project.
	if a := count(scoped, "project="+w.q.String()); a.status != http.StatusUnprocessableEntity || a.code() != "project_not_found" {
		t.Errorf("the P key with project Q: %d %s, want 422 project_not_found", a.status, a.body)
	}
	if got := countOfAnswer(t, "all key, project Q", count(all, "project="+w.q.String())); got != inQ {
		t.Errorf("the base line counts %d issues of Q, want %d", got, inQ)
	}
	if got := countOfAnswer(t, "P key, project P", count(scoped, "project="+w.p.String())); got != inP {
		t.Errorf("the P key counts %d issues of P, want %d", got, inP)
	}
}

func TestPublicAPIClasses_CountRepeatedFilter(t *testing.T) {
	w := newClassWorld(t)
	key := w.key(w.owner, levelKey(apikeys.LevelRead))
	for _, p := range countFilters {
		t.Run(p, func(t *testing.T) {
			a := w.do(key, opCall{http.MethodGet, "/api/v1/issues/count?" + p + "=x&" + p + "=x", nil, nil}, "", nil)
			if a.status != http.StatusBadRequest || a.code() != "validation_error" {
				t.Errorf("%s twice: %d %s, want 400 validation_error", p, a.status, a.body)
			}
		})
	}
}

func TestPublicAPIClasses_CountDocument(t *testing.T) {
	w := newClassWorld(t)
	doc := servedDocument(t, w.h)
	op := documentOperation(doc, http.MethodGet, "/api/v1/issues/count")
	if op == nil {
		t.Fatal("countIssues is not in the served document")
	}
	var declared []string
	for _, p := range op.Parameters {
		if p.Value != nil && p.Value.In == openapi3.ParameterInQuery {
			declared = append(declared, p.Value.Name)
		}
	}
	for _, want := range countFilters {
		if !slices.Contains(declared, want) {
			t.Errorf("the document does not declare the filter %s", want)
		}
	}
	for _, not := range []string{"cursor", "limit", "fields", "sortBy", "order", "q"} {
		if slices.Contains(declared, not) {
			t.Errorf("the document declares %s, which a count refuses", not)
		}
	}
	if len(declared) != len(countFilters) {
		t.Errorf("the document declares %v, want exactly %v", declared, countFilters)
	}
}

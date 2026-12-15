package main

// public_api_classes_labels_test.go — listProjectLabels beyond the common
// classes: the key's scope bounds the project of the path, the list takes no
// limit or cursor, a repeated fields is refused, and the served document
// declares the bounded list {items, hasMore} without a cursor.

import (
	"encoding/json"
	"net/http"
	"slices"
	"testing"

	"github.com/google/uuid"

	"skein-api/internal/apikeys"
)

// TestPublicAPIClasses_LabelsKeyScope — row 43: a project out of the key's
// scope is a missing project (404 project_not_found), while a key of all
// projects of the same owner reads its labels.
func TestPublicAPIClasses_LabelsKeyScope(t *testing.T) {
	w := newClassWorld(t)
	w.exec(`INSERT INTO issue_labels (issue_id, label) VALUES ($1, 'q-only')`, w.qIssue)
	scoped := w.key(w.owner, apikeys.Grant{Level: apikeys.LevelRead, Scope: apikeys.Scope{Mode: apikeys.ScopeProjects, Projects: []uuid.UUID{w.p}}})
	all := w.key(w.owner, levelKey(apikeys.LevelRead))
	path := "/api/v1/projects/" + w.q.String() + "/labels"

	if a := w.do(scoped, opCall{http.MethodGet, path, nil, nil}, "", nil); a.status != http.StatusNotFound || a.code() != "project_not_found" {
		t.Errorf("the P key, the labels of Q: %d %s, want 404 project_not_found", a.status, a.body)
	}
	a := w.do(all, opCall{http.MethodGet, path, nil, nil}, "", nil)
	if a.status != http.StatusOK {
		t.Fatalf("the all key, the labels of Q: %d %s, want 200", a.status, a.body)
	}
	if !slices.Contains(labelsOf(t, a), "q-only") {
		t.Errorf("the base line does not see the label of Q: %s", a.body)
	}
}

// labelsOf reads the labels of a 200 answer of listProjectLabels.
func labelsOf(t *testing.T, a answer) []string {
	t.Helper()
	var page struct {
		Items []struct {
			Label string `json:"label"`
		} `json:"items"`
	}
	if err := json.Unmarshal(a.body, &page); err != nil {
		t.Fatalf("not a list of labels: %s", a.body)
	}
	out := make([]string, 0, len(page.Items))
	for _, it := range page.Items {
		out = append(out, it.Label)
	}
	return out
}

// TestPublicAPIClasses_LabelsRefusedParameters — row 43: the bounded list
// takes no limit and no cursor, and fields given twice is refused.
func TestPublicAPIClasses_LabelsRefusedParameters(t *testing.T) {
	w := newClassWorld(t)
	key := w.key(w.owner, levelKey(apikeys.LevelRead))
	path := "/api/v1/projects/" + w.p.String() + "/labels"
	for _, q := range []string{"limit=10", "cursor=x", "fields=label&fields=label"} {
		t.Run(q, func(t *testing.T) {
			a := w.do(key, opCall{http.MethodGet, path + "?" + q, nil, nil}, "", nil)
			if a.status != http.StatusBadRequest || a.code() != "validation_error" {
				t.Errorf("%s: %d %s, want 400 validation_error", q, a.status, a.body)
			}
		})
	}
}

// TestPublicAPIClasses_LabelsDocument — row 43: the served document
// declares the answer as {items, hasMore}, without nextCursor, and the
// operation without limit and cursor.
func TestPublicAPIClasses_LabelsDocument(t *testing.T) {
	w := newClassWorld(t)
	doc := servedDocument(t, w.h)
	op := documentOperation(doc, http.MethodGet, "/api/v1/projects/{project}/labels")
	if op == nil {
		t.Fatal("listProjectLabels is not in the served document")
	}
	for _, p := range op.Parameters {
		if p.Value != nil && (p.Value.Name == "limit" || p.Value.Name == "cursor") {
			t.Errorf("the operation declares %s", p.Value.Name)
		}
	}
	resp := op.Responses.Status(http.StatusOK)
	if resp == nil || resp.Value == nil {
		t.Fatal("no 200 response")
	}
	mt := resp.Value.Content.Get("application/json")
	if mt == nil || mt.Schema == nil || mt.Schema.Value == nil {
		t.Fatal("the 200 response has no JSON schema")
	}
	var members []string
	for name := range mt.Schema.Value.Properties {
		members = append(members, name)
	}
	slices.Sort(members)
	if !slices.Equal(members, []string{"hasMore", "items"}) {
		t.Errorf("the 200 members %v, want [hasMore items]", members)
	}
}

package main

// public_api_classes_agenda_test.go — matrix row 39 (SC-001, SC-002, INV-3):
// getAgenda beyond the shared walk of the classes — the key's scope over
// every section and the scope echo, a repeated parameter, and the
// parameters the served document declares with their bounds.

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"

	"skein-api/internal/apikeys"
	"skein-api/internal/testsupport"
)

// TestPublicAPIClasses_AgendaKeyScope — a key of scope «project P» sees
// nothing of Q, another project of the same owner, in any section, the
// activity included; the key of scope «all» of the same owner sees Q's
// issue (base line). Red when the key of P sees Q.
func TestPublicAPIClasses_AgendaKeyScope(t *testing.T) {
	w := newClassWorld(t)
	owner := testsupport.Username(t, w.pool, w.owner)
	inQ := w.freshIssue(w.q)
	testsupport.SetAssignee(t, w.pool, inQ, owner)
	testsupport.SetStatus(t, w.pool, inQ, "in_progress")
	readyQ := w.freshIssue(w.q)
	testsupport.SetAssignee(t, w.pool, readyQ, owner)
	w.exec(`INSERT INTO events (type, actor, actor_user_id, actor_type, entity_type, entity_id, project_id)
VALUES ('issue.updated', 'owner', $1, 'human', 'issue', $2, $3)`, w.owner, inQ, w.q)
	t.Cleanup(func() { w.exec(`DELETE FROM events WHERE entity_id = $1`, inQ) })

	scoped := w.key(w.owner, apikeys.Grant{Level: apikeys.LevelRead, Scope: apikeys.Scope{Mode: apikeys.ScopeProjects, Projects: []uuid.UUID{w.p}}})
	all := w.key(w.owner, levelKey(apikeys.LevelRead))
	get := func(key string) answer {
		return w.do(key, opCall{http.MethodGet, "/api/v1/me/agenda?limit=25", nil, nil}, "", nil)
	}
	s, a := get(scoped), get(all)
	if s.status != http.StatusOK || a.status != http.StatusOK {
		t.Fatalf("answers %d %s / %d %s", s.status, s.body, a.status, a.body)
	}
	for _, of := range []string{inQ, readyQ, w.qIssue, w.q.String()} {
		if strings.Contains(string(s.body), `"`+of+`"`) {
			t.Errorf("the answer to the key of P carries %s of Q: %s", of, s.body)
		}
	}
	for _, of := range []string{inQ, readyQ} {
		if !strings.Contains(string(a.body), `"`+of+`"`) {
			t.Errorf("the answer to the key of all lacks %s: the base line does not hold", of)
		}
	}
	// The project of Q, named to the key of P, is a missing project.
	if q := w.do(scoped, opCall{http.MethodGet, "/api/v1/me/agenda?project=" + w.qPrefix, nil, nil}, "", nil); q.status != http.StatusUnprocessableEntity {
		t.Errorf("project Q with the key of P: %d %s, want 422 project_not_found", q.status, q.body)
	}
}

// TestPublicAPIClasses_AgendaParameters — each parameter given twice is
// 400; the document served by getOpenApi declares project, component and
// limit, limit with minimum 1, maximum 25 and default 10. Red when the
// document does not declare a parameter with its bounds.
func TestPublicAPIClasses_AgendaParameters(t *testing.T) {
	w := newClassWorld(t)
	key := w.key(w.owner, levelKey(apikeys.LevelRead))
	comp := w.component(w.p).String()
	for _, q := range []string{"limit=5&limit=5", "project=" + w.pPrefix + "&project=" + w.pPrefix,
		"component=" + comp + "&component=" + comp} {
		if a := w.do(key, opCall{http.MethodGet, "/api/v1/me/agenda?" + q, nil, nil}, "", nil); a.status != http.StatusBadRequest {
			t.Errorf("%s: %d %s, want 400", q, a.status, a.body)
		}
	}

	doc := w.do("", opCall{http.MethodGet, "/api/v1/openapi.json", nil, nil}, "", nil)
	if doc.status != http.StatusOK {
		t.Fatalf("getOpenApi: %d", doc.status)
	}
	var spec struct {
		Paths map[string]map[string]struct {
			Parameters []struct {
				Name   string `json:"name"`
				In     string `json:"in"`
				Schema struct {
					Minimum *float64 `json:"minimum"`
					Maximum *float64 `json:"maximum"`
					Default any      `json:"default"`
				} `json:"schema"`
			} `json:"parameters"`
		} `json:"paths"`
	}
	if err := json.Unmarshal(doc.body, &spec); err != nil {
		t.Fatalf("the document is not JSON: %v", err)
	}
	op, ok := spec.Paths["/api/v1/me/agenda"]["get"]
	if !ok {
		t.Fatal("the document has no GET /api/v1/me/agenda")
	}
	declared := map[string]bool{}
	for _, p := range op.Parameters {
		if p.In != "query" {
			continue
		}
		declared[p.Name] = true
		if p.Name == "limit" {
			s := p.Schema
			if s.Minimum == nil || *s.Minimum != 1 || s.Maximum == nil || *s.Maximum != 25 || s.Default != float64(10) {
				t.Errorf("limit declares minimum %v, maximum %v, default %v; want 1, 25, 10", s.Minimum, s.Maximum, s.Default)
			}
		}
	}
	for _, name := range []string{"project", "component", "limit"} {
		if !declared[name] {
			t.Errorf("the document does not declare the query parameter %s", name)
		}
	}
}

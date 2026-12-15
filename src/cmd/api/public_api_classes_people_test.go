package main

// public_api_classes_people_test.go — listPeople beyond the common classes:
// the key's scope does not narrow the people; q and limit given twice are
// refused; the served document declares q (maxLength 128) and limit
// (1..100, 50 by default).

import (
	"encoding/json"
	"net/http"
	"slices"
	"testing"

	"github.com/google/uuid"

	"skein-api/internal/apikeys"
	"skein-api/internal/testsupport"
)

// TestPublicAPIClasses_PeopleKeyScope — row 45: a key of P and a key of
// all projects of the same owner list the same people, a person who works
// only in Q included.
func TestPublicAPIClasses_PeopleKeyScope(t *testing.T) {
	w := newClassWorld(t)
	qOnly, _ := testsupport.SeedUser(t, w.pool, "")
	testsupport.AddProjectMember(t, w.pool, w.q, qOnly, "member")
	qName := testsupport.Username(t, w.pool, qOnly)
	scoped := w.key(w.owner, apikeys.Grant{Level: apikeys.LevelRead, Scope: apikeys.Scope{Mode: apikeys.ScopeProjects, Projects: []uuid.UUID{w.p}}})
	all := w.key(w.owner, levelKey(apikeys.LevelRead))

	// Searched by the person's own username, so the bound of the list
	// cannot hide them from either key.
	path := "/api/v1/people?limit=100&q=" + qName
	narrow := peopleOf(t, w.do(scoped, opCall{http.MethodGet, path, nil, nil}, "", nil))
	wide := peopleOf(t, w.do(all, opCall{http.MethodGet, path, nil, nil}, "", nil))
	if !slices.Equal(narrow, wide) || !slices.Contains(narrow, qOnly) {
		t.Errorf("the P key lists %v, the all key %v; want the same, with %s", narrow, wide, qOnly)
	}
	// Without q: the same first page to both keys.
	narrow = peopleOf(t, w.do(scoped, opCall{http.MethodGet, "/api/v1/people?limit=100", nil, nil}, "", nil))
	wide = peopleOf(t, w.do(all, opCall{http.MethodGet, "/api/v1/people?limit=100", nil, nil}, "", nil))
	if !slices.Equal(narrow, wide) || len(narrow) == 0 {
		t.Errorf("without q the P key lists %v, the all key %v; want the same, not empty", narrow, wide)
	}
}

// peopleOf reads the ids of a 200 answer of listPeople.
func peopleOf(t *testing.T, a answer) []uuid.UUID {
	t.Helper()
	if a.status != http.StatusOK {
		t.Fatalf("people: %d %s, want 200", a.status, a.body)
	}
	var page struct {
		Items []struct {
			ID uuid.UUID `json:"id"`
		} `json:"items"`
	}
	if err := json.Unmarshal(a.body, &page); err != nil {
		t.Fatalf("not a list of people: %s", a.body)
	}
	out := make([]uuid.UUID, 0, len(page.Items))
	for _, it := range page.Items {
		out = append(out, it.ID)
	}
	return out
}

// TestPublicAPIClasses_PeopleRepeatedParameters — row 45: q and limit
// given twice are 400 validation_error.
func TestPublicAPIClasses_PeopleRepeatedParameters(t *testing.T) {
	w := newClassWorld(t)
	key := w.key(w.owner, levelKey(apikeys.LevelRead))
	for _, q := range []string{"q=ab&q=ab", "limit=10&limit=10"} {
		a := w.do(key, opCall{http.MethodGet, "/api/v1/people?" + q, nil, nil}, "", nil)
		if a.status != http.StatusBadRequest || a.code() != "validation_error" {
			t.Errorf("%s: %d %s, want 400 validation_error", q, a.status, a.body)
		}
	}
}

// TestPublicAPIClasses_PeopleDocument — row 45: the served document
// declares q with maxLength 128 and limit 1..100, 50 by default.
func TestPublicAPIClasses_PeopleDocument(t *testing.T) {
	w := newClassWorld(t)
	op := documentOperation(servedDocument(t, w.h), http.MethodGet, "/api/v1/people")
	if op == nil {
		t.Fatal("listPeople is not in the served document")
	}
	q := op.Parameters.GetByInAndName("query", "q")
	if q == nil || q.Schema == nil || q.Schema.Value == nil || q.Schema.Value.MaxLength == nil || *q.Schema.Value.MaxLength != 128 {
		t.Errorf("q is not declared with maxLength 128: %+v", q)
	}
	limit := op.Parameters.GetByInAndName("query", "limit")
	if limit == nil || limit.Schema == nil || limit.Schema.Value == nil {
		t.Fatal("limit is not declared")
	}
	s := limit.Schema.Value
	if s.Min == nil || *s.Min != 1 || s.Max == nil || *s.Max != 100 {
		t.Errorf("limit range %v..%v, want 1..100", s.Min, s.Max)
	}
	if d, ok := s.Default.(float64); !ok || d != 50 {
		t.Errorf("limit default %v, want 50", s.Default)
	}
}

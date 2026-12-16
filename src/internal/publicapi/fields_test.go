package publicapi_test

import (
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"skein-api/internal/authz"
	"skein-api/internal/publicapi"
)

// thing is the resource of the fields= test routes.
type thing struct {
	ID string `json:"id"`
	A  string `json:"a"`
	B  string `json:"b"`
	C  string `json:"c"`
}

// fieldsRouter serves a read of one thing, a read of a list of two things
// (more pages follow) and a write answering a thing; called reports whether
// the write ran.
func fieldsRouter(called *bool) http.Handler {
	one := thing{ID: "t1", A: "a1", B: "b1", C: "c1"}
	next := "page-2"
	list := publicapi.List[thing]{
		Items:      []thing{one, {ID: "t2", A: "a2", B: "b2", C: "c2"}},
		NextCursor: &next,
		HasMore:    true,
	}
	route := func(id, method, path string, h http.HandlerFunc) publicapi.Route {
		return publicapi.Route{
			OperationID: id, Method: method, Path: path,
			Auth: publicapi.AuthKey, Key: authz.KeyRequirement{Right: authz.KeyRightRead}, Handler: h,
		}
	}
	return publicapi.NewRouter(publicapi.RouterOptions{OperationTimeout: 30 * time.Second}, []publicapi.Route{
		route("testGetThing", http.MethodGet, "/api/v1/things/{thing}", func(w http.ResponseWriter, r *http.Request) {
			publicapi.WriteJSON(w, r, http.StatusOK, one)
		}),
		route("testListThings", http.MethodGet, "/api/v1/things", func(w http.ResponseWriter, r *http.Request) {
			publicapi.WriteJSON(w, r, http.StatusOK, list)
		}),
		route("testUpdateThing", http.MethodPatch, "/api/v1/things/{thing}", func(w http.ResponseWriter, r *http.Request) {
			*called = true
			publicapi.WriteJSON(w, r, http.StatusOK, one)
		}),
	})
}

func getJSON(t *testing.T, h http.Handler, method, target string) (*httptest.ResponseRecorder, map[string]json.RawMessage) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, target, nil))
	if rec.Code != http.StatusOK {
		return rec, nil
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &obj); err != nil {
		t.Fatalf("body is not a JSON object: %v (%q)", err, rec.Body.String())
	}
	return rec, obj
}

func keysOf(m map[string]json.RawMessage) string {
	return strings.Join(slices.Sorted(maps.Keys(m)), ",")
}

// TestFields_Projection — row 70 (US-8, SC-008, edge "unknown fields",
// "fields on a write"). fields=a,b on a read answers a, b and id only;
// without fields= the response is whole. A field the resource does not have
// is 400; fields= on a write is 400 and the write does not run. On a list
// the items are projected and the envelope — nextCursor, hasMore — stays.
func TestFields_Projection(t *testing.T) {
	var called bool
	h := fieldsRouter(&called)

	t.Run("read with fields=a,b keeps a, b and id", func(t *testing.T) {
		rec, obj := getJSON(t, h, http.MethodGet, "/api/v1/things/t1?fields=a,b")
		if obj == nil {
			t.Fatalf("status %d, want 200 (body %q)", rec.Code, rec.Body.String())
		}
		if got := keysOf(obj); got != "a,b,id" {
			t.Errorf("members %s, want a,b,id", got)
		}
		if string(obj["id"]) != `"t1"` || string(obj["a"]) != `"a1"` || string(obj["b"]) != `"b1"` {
			t.Errorf("values %s, want id t1, a a1, b b1", rec.Body.String())
		}
	})

	t.Run("read without fields is whole", func(t *testing.T) {
		rec, obj := getJSON(t, h, http.MethodGet, "/api/v1/things/t1")
		if obj == nil {
			t.Fatalf("status %d, want 200", rec.Code)
		}
		if got := keysOf(obj); got != "a,b,c,id" {
			t.Errorf("members %s, want a,b,c,id", got)
		}
	})

	t.Run("unknown field: 400", func(t *testing.T) {
		rec, _ := getJSON(t, h, http.MethodGet, "/api/v1/things/t1?fields=a,nope")
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status %d, want 400", rec.Code)
		}
		if code := problemCode(t, rec); code != "validation_error" {
			t.Errorf("code %q, want validation_error", code)
		}
	})

	t.Run("fields on a write: 400, the write does not run", func(t *testing.T) {
		called = false
		rec, _ := getJSON(t, h, http.MethodPatch, "/api/v1/things/t1?fields=a")
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status %d, want 400", rec.Code)
		}
		if code := problemCode(t, rec); code != "validation_error" {
			t.Errorf("code %q, want validation_error", code)
		}
		if called {
			t.Error("the write ran")
		}
	})

	t.Run("list: items projected, envelope kept", func(t *testing.T) {
		rec, env := getJSON(t, h, http.MethodGet, "/api/v1/things?fields=a")
		if env == nil {
			t.Fatalf("status %d, want 200 (body %q)", rec.Code, rec.Body.String())
		}
		if got := keysOf(env); got != "hasMore,items,nextCursor" {
			t.Errorf("envelope members %s, want hasMore,items,nextCursor", got)
		}
		if string(env["nextCursor"]) != `"page-2"` || string(env["hasMore"]) != "true" {
			t.Errorf("nextCursor %s, hasMore %s; want \"page-2\", true", env["nextCursor"], env["hasMore"])
		}
		var items []map[string]json.RawMessage
		if err := json.Unmarshal(env["items"], &items); err != nil {
			t.Fatalf("items: %v", err)
		}
		if len(items) != 2 {
			t.Fatalf("%d items, want 2", len(items))
		}
		for i, it := range items {
			if got := keysOf(it); got != "a,id" {
				t.Errorf("item %d members %s, want a,id", i, got)
			}
		}
	})
}

// TestFields_WireFormAndSyntax — the HTTP boundary of fields= (US-8): every
// successful read, whole or projected, single or list, answers with the JSON
// Content-Type; the names of fields= may carry spaces around them; a repeated
// fields parameter or an empty name in the list is 400 validation_error
// (parseFields: one parameter, a comma-separated list of non-empty names).
func TestFields_WireFormAndSyntax(t *testing.T) {
	var called bool
	h := fieldsRouter(&called)

	t.Run("successful reads answer application/json", func(t *testing.T) {
		for _, target := range []string{
			"/api/v1/things/t1",
			"/api/v1/things/t1?fields=a",
			"/api/v1/things",
			"/api/v1/things?fields=a",
		} {
			rec, obj := getJSON(t, h, http.MethodGet, target)
			if obj == nil {
				t.Errorf("GET %s: status %d, want 200 (body %q)", target, rec.Code, rec.Body.String())
				continue
			}
			if ct := rec.Result().Header.Get("Content-Type"); ct != "application/json" {
				t.Errorf("GET %s: Content-Type %q, want application/json", target, ct)
			}
		}
	})

	t.Run("spaces around the names are not part of them", func(t *testing.T) {
		rec, obj := getJSON(t, h, http.MethodGet, "/api/v1/things/t1?fields=%20a%20,%20b%20")
		if obj == nil {
			t.Fatalf("status %d, want 200 (body %q)", rec.Code, rec.Body.String())
		}
		if got := keysOf(obj); got != "a,b,id" {
			t.Errorf("members %s, want a,b,id", got)
		}
		if string(obj["a"]) != `"a1"` || string(obj["b"]) != `"b1"` {
			t.Errorf("values %s, want a a1, b b1", rec.Body.String())
		}
	})

	for _, tc := range []struct{ name, query string }{
		{"a repeated fields parameter", "fields=a&fields=b"},
		{"an empty name between two commas", "fields=a,,b"},
		{"a trailing comma", "fields=a,"},
		{"a name of spaces only", "fields=a,%20%20"},
		{"an empty list", "fields="},
	} {
		t.Run(tc.name+": 400", func(t *testing.T) {
			rec, _ := getJSON(t, h, http.MethodGet, "/api/v1/things/t1?"+tc.query)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status %d, want 400 (body %q)", rec.Code, rec.Body.String())
			}
			if code := problemCode(t, rec); code != "validation_error" {
				t.Errorf("code %q, want validation_error", code)
			}
		})
	}
}

// sectionRow is the row of the test summary; tagged has labels, the other
// rows do not.
type sectionRow struct {
	ID     string   `json:"id"`
	Title  string   `json:"title"`
	Status string   `json:"status"`
	Labels []string `json:"labels,omitempty"`
}

// summary is a response with two sections of rows and members of its own.
type summary struct {
	Title    string       `json:"title"`
	Total    int          `json:"total"`
	Overdue  []sectionRow `json:"overdue"`
	Upcoming []sectionRow `json:"upcoming"`
	Empty    []sectionRow `json:"empty"`
}

func (summary) SectionRowType() reflect.Type { return reflect.TypeFor[sectionRow]() }
func (summary) SectionNames() []string       { return []string{"overdue", "upcoming", "empty"} }

// TestFields_Sections — row 22 (US-1 "Section rows"): fields= on a
// response with sections projects the rows of every named section keeping
// id; the members of the response itself stay whole; a member a row does
// not have is not added; a name the row type does not have is 400.
func TestFields_Sections(t *testing.T) {
	v := summary{
		Title: "today", Total: 3,
		Overdue:  []sectionRow{{ID: "s1", Title: "one", Status: "open", Labels: []string{"x"}}},
		Upcoming: []sectionRow{{ID: "s2", Title: "two", Status: "open"}, {ID: "s3", Title: "three", Status: "closed"}},
	}
	h := publicapi.NewRouter(publicapi.RouterOptions{OperationTimeout: 30 * time.Second}, []publicapi.Route{{
		OperationID: "testSummary", Method: http.MethodGet, Path: "/api/v1/summary",
		Auth: publicapi.AuthKey, Key: authz.KeyRequirement{Right: authz.KeyRightRead},
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { publicapi.WriteJSON(w, r, http.StatusOK, v) }),
	}})

	_, obj := getJSON(t, h, http.MethodGet, "/api/v1/summary?fields=title,labels")
	if obj == nil {
		t.Fatal("fields=title,labels did not answer 200")
	}
	if got := keysOf(obj); got != "empty,overdue,title,total,upcoming" {
		t.Errorf("top-level members %s, want every member of the response", got)
	}
	if string(obj["title"]) != `"today"` || string(obj["total"]) != "3" {
		t.Errorf("the members of the response changed: title %s, total %s", obj["title"], obj["total"])
	}
	rows := func(name string) []map[string]json.RawMessage {
		var r []map[string]json.RawMessage
		if err := json.Unmarshal(obj[name], &r); err != nil {
			t.Fatalf("%s: %v (%s)", name, err, obj[name])
		}
		return r
	}
	overdue, upcoming := rows("overdue"), rows("upcoming")
	if len(overdue) != 1 || keysOf(overdue[0]) != "id,labels,title" {
		t.Errorf("overdue rows %v, want one with id, labels, title", overdue)
	}
	if len(upcoming) != 2 {
		t.Fatalf("upcoming rows %v, want two", upcoming)
	}
	for _, r := range upcoming {
		if keysOf(r) != "id,title" {
			t.Errorf("upcoming row %v: members %s, want id,title (labels it lacks is not added)", r, keysOf(r))
		}
	}
	if string(obj["empty"]) != "null" {
		t.Errorf("an empty section %s, want it as the response wrote it", obj["empty"])
	}

	rec, _ := getJSON(t, h, http.MethodGet, "/api/v1/summary?fields=total")
	if rec.Code != http.StatusBadRequest || problemCode(t, rec) != "validation_error" {
		t.Errorf("fields=total (a member of the response, not of a row): %d %s, want 400 validation_error", rec.Code, rec.Body.String())
	}
	rec, _ = getJSON(t, h, http.MethodGet, "/api/v1/summary?fields=nope")
	if rec.Code != http.StatusBadRequest || problemCode(t, rec) != "validation_error" {
		t.Errorf("fields=nope: %d %s, want 400 validation_error", rec.Code, rec.Body.String())
	}
}

// sparseSummary is a response whose first section is never written (absent)
// and whose second is null, both before a section with rows.
type sparseSummary struct {
	Missing []sectionRow `json:"missing,omitempty"`
	Empty   []sectionRow `json:"empty"`
	Rows    []sectionRow `json:"rows"`
}

func (sparseSummary) SectionRowType() reflect.Type { return reflect.TypeFor[sectionRow]() }
func (sparseSummary) SectionNames() []string       { return []string{"missing", "empty", "rows"} }

// TestFields_SectionsAbsentOrNull — a section that is absent stays absent and
// a null one stays null, and neither stops the projection of the sections
// named after them.
func TestFields_SectionsAbsentOrNull(t *testing.T) {
	v := sparseSummary{Rows: []sectionRow{{ID: "s1", Title: "one", Status: "open"}}}
	h := publicapi.NewRouter(publicapi.RouterOptions{OperationTimeout: 30 * time.Second}, []publicapi.Route{{
		OperationID: "testSparseSummary", Method: http.MethodGet, Path: "/api/v1/sparse",
		Auth: publicapi.AuthKey, Key: authz.KeyRequirement{Right: authz.KeyRightRead},
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { publicapi.WriteJSON(w, r, http.StatusOK, v) }),
	}})

	rec, obj := getJSON(t, h, http.MethodGet, "/api/v1/sparse?fields=title")
	if obj == nil {
		t.Fatalf("fields=title: %d %s, want 200", rec.Code, rec.Body.String())
	}
	if got := keysOf(obj); got != "empty,rows" {
		t.Errorf("top-level members %s, want empty and rows (the absent section stays absent)", got)
	}
	if string(obj["empty"]) != "null" {
		t.Errorf("the null section %s, want null", obj["empty"])
	}
	var rows []map[string]json.RawMessage
	if err := json.Unmarshal(obj["rows"], &rows); err != nil {
		t.Fatalf("rows: %v (%s)", err, obj["rows"])
	}
	if len(rows) != 1 || keysOf(rows[0]) != "id,title" {
		t.Errorf("rows %s, want one row with id and title only", obj["rows"])
	}
}

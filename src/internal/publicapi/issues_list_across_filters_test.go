package publicapi_test

// issues_list_across_filters_test.go — sk-807. Without a project, the list of
// issues (MCP skein_list crossProject, public GET /api/v1/issues) filters by
// labels, priority, pinned, source and parentId exactly as it does with one,
// and refuses text instead of dropping it. The expected ids are fixed by the
// seed below, not read back from the code.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/google/uuid"

	"skein-api/internal/apikeys"
	"skein-api/internal/testsupport"
)

// acrossWorld is the corpus: the owner's projects P, T and Q of one space and
// X of another; the scoped key reaches P, T and X, not Q.
//
//	p1 P  priority 0  labels red, blue  pinned   human             — the parent
//	p2 P  priority 2  label red                  agent_autonomous  child of q1 (a parent out of the scoped key)
//	p3 P  priority 2                             agent_directed    child of p1
//	t1 T  priority 0  label blue                 api               child of p1 (another project)
//	q1 Q  priority 1  label red                  human             child of p1 (out of the scoped key)
//	x1 X  priority 4  label green     pinned     human
type acrossWorld struct {
	all, scoped            string
	p1, p2, p3, t1, q1, x1 string
}

func seedAcrossWorld(t *testing.T) (acrossWorld, *resourceRig) {
	t.Helper()
	pool := testsupport.NewTestPool(t)
	rg := newResourceRig(t, pool)
	ctx := context.Background()
	owner, _ := testsupport.SeedUser(t, pool, "")
	space, _ := seedOwnSpace(t, pool, owner)
	other, _ := seedOwnSpace(t, pool, owner)
	p, pp := seedProject(t, pool, owner, space, "afp")
	tp, tpp := seedProject(t, pool, owner, space, "aft")
	q, qp := seedProject(t, pool, owner, space, "afq")
	x, xp := seedProject(t, pool, owner, other, "afx")

	type row struct {
		id       *string
		project  uuid.UUID
		idStr    string
		priority int
		labels   []string
		pinned   bool
		source   string
		child    bool
	}
	var w acrossWorld
	rows := []row{
		{&w.p1, p, pp + "-1", 0, []string{"red", "blue"}, true, "human", false},
		{&w.p2, p, pp + "-2", 2, []string{"red"}, false, "agent_autonomous", false},
		{&w.p3, p, pp + "-3", 2, nil, false, "agent_directed", true},
		{&w.t1, tp, tpp + "-1", 0, []string{"blue"}, false, "api", true},
		{&w.q1, q, qp + "-1", 1, []string{"red"}, false, "human", true},
		{&w.x1, x, xp + "-1", 4, []string{"green"}, true, "human", false},
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("seed: %v (%s)", err, sql)
		}
	}
	for _, r := range rows {
		*r.id = testsupport.SeedIssue(t, pool, r.project, owner, r.idStr, "across "+r.idStr, "open", r.priority)
		exec(`UPDATE issues SET pinned = $2, source = $3 WHERE id = $1`, r.idStr, r.pinned, r.source)
		for _, l := range r.labels {
			exec(`INSERT INTO issue_labels (issue_id, label) VALUES ($1, $2)`, r.idStr, l)
		}
	}
	for _, r := range rows {
		if r.child {
			exec(`INSERT INTO dependencies (from_id, to_id, type, metadata, version, created_by, created_at)
VALUES ($1, $2, 'parent-child', '{}'::jsonb, 1, $3, now())`, r.idStr, w.p1, owner)
		}
	}
	// p2 (in P) is a child of q1 (in Q, outside the scoped key).
	exec(`INSERT INTO dependencies (from_id, to_id, type, metadata, version, created_by, created_at)
VALUES ($1, $2, 'parent-child', '{}'::jsonb, 1, $3, now())`, w.p2, w.q1, owner)
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM dependencies WHERE to_id = ANY($1)`, []string{w.p1, w.q1})
	})
	w.all = projectsKey(t, pool, owner, apikeys.LevelRead)
	w.scoped = projectsKey(t, pool, owner, apikeys.LevelRead, p, tp, x)
	return w, rg
}

func sorted(ids ...string) []string {
	out := append([]string{}, ids...)
	sort.Strings(out)
	return out
}

// TestListIssuesAcross_SharedFilters — every filter of the project mode but
// text narrows the list across projects, in REST and in MCP alike.
func TestListIssuesAcross_SharedFilters(t *testing.T) {
	w, rg := seedAcrossWorld(t)

	for _, tc := range []struct {
		name string
		key  string
		rest string
		mcp  map[string]any
		want []string
	}{
		// any-of; p1 carries both labels and is listed once.
		{"labels any of", w.all, "labels=red,blue", map[string]any{"labels": []any{"red", "blue"}},
			sorted(w.p1, w.p2, w.t1, w.q1)},
		// 0 is a priority, not "no filter".
		{"priority 0", w.all, "priority=0", map[string]any{"priority": 0}, sorted(w.p1, w.t1)},
		// false is a filter, not "absent".
		{"pinned false", w.all, "pinned=false", map[string]any{"pinned": false}, sorted(w.p2, w.p3, w.t1, w.q1)},
		{"pinned true", w.all, "pinned=true", map[string]any{"pinned": true}, sorted(w.p1, w.x1)},
		{"source within its origin", w.all, "source=agent_directed&origin=human-driven",
			map[string]any{"source": "agent_directed", "origin": "human-driven"}, sorted(w.p3)},
		{"source outside its origin", w.all, "source=human&origin=agent-autonomous",
			map[string]any{"source": "human", "origin": "agent-autonomous"}, []string{}},
		// children in the parent's project and in another project of its space.
		{"parentId", w.all, "parentId=" + w.p1, map[string]any{"parentId": w.p1}, sorted(w.p3, w.t1, w.q1)},
		// the scoped key does not see Q: neither its child nor its label.
		{"parentId with a scoped key", w.scoped, "parentId=" + w.p1, map[string]any{"parentId": w.p1}, sorted(w.p3, w.t1)},
		// a parent the scoped key cannot see lists nothing, as a missing one
		// does: the child in P would disclose the edge to the hidden q1.
		{"hidden parent with a scoped key", w.scoped, "parentId=" + w.q1, map[string]any{"parentId": w.q1}, []string{}},
		{"visible parent of the same child", w.all, "parentId=" + w.q1, map[string]any{"parentId": w.q1}, sorted(w.p2)},
		{"labels with a scoped key", w.scoped, "labels=red", map[string]any{"labels": []any{"red"}}, sorted(w.p1, w.p2)},
		// the exact-id boost of q obeys the filters too.
		{"q with an exact id and a matching label", w.all, "q=" + url.QueryEscape(w.p1) + "&labels=blue",
			map[string]any{"q": w.p1, "labels": []any{"blue"}}, sorted(w.p1)},
		{"q with an exact id and a foreign label", w.all, "q=" + url.QueryEscape(w.p2) + "&labels=blue",
			map[string]any{"q": w.p2, "labels": []any{"blue"}}, []string{}},
		// empty values are no filter.
		{"empty values", w.all, "labels=&text=&source=&parentId=&priority=&pinned=",
			map[string]any{"labels": []any{}, "text": "", "source": "", "parentId": "", "priority": nil, "pinned": nil},
			sorted(w.p1, w.p2, w.p3, w.t1, w.q1, w.x1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rest := rg.rest(tc.key, http.MethodGet, "/api/v1/issues?limit=100&"+tc.rest, nil, nil)
			args := map[string]any{"crossProject": true, "limit": 100}
			for k, v := range tc.mcp {
				args[k] = v
			}
			mcp := rg.tool(tc.key, "skein_list", args)
			parity(t, tc.name, rest, mcp, "")
			if t.Failed() {
				return
			}
			if got := stringsOf(t, rest.json(t)["items"], "id"); !slices.Equal(got, tc.want) {
				t.Errorf("REST %v, want %v", got, tc.want)
			}
			body := mcp.json(t)
			if got := stringsOf(t, body["items"], "id"); !slices.Equal(got, tc.want) {
				t.Errorf("MCP %v, want %v", got, tc.want)
			}
			if body["total"] != float64(len(tc.want)) {
				t.Errorf("MCP total %v, want %d", body["total"], len(tc.want))
			}
		})
	}
}

// TestListIssuesAcross_SecondPage — a filtered list pages without losing or
// repeating a row, and every page reports the filtered total.
func TestListIssuesAcross_SecondPage(t *testing.T) {
	w, rg := seedAcrossWorld(t)
	want := sorted(w.p1, w.p2, w.t1, w.q1)

	var got []string
	cursor := ""
	for page := 0; page < len(want); page++ {
		args := map[string]any{"crossProject": true, "limit": 2, "labels": []any{"red", "blue"}}
		if cursor != "" {
			args["cursor"] = cursor
		}
		body := rg.tool(w.all, "skein_list", args).json(t)
		if body["total"] != float64(len(want)) {
			t.Errorf("page %d: total %v, want %d", page, body["total"], len(want))
		}
		got = append(got, ids(t, body["items"], "id")...)
		next, _ := body["nextCursor"].(string)
		if next == "" {
			break
		}
		cursor = next
	}
	sort.Strings(got)
	if !slices.Equal(got, want) {
		t.Errorf("paged %v, want %v", got, want)
	}

	var restGot []string
	path := "/api/v1/issues?limit=2&labels=red,blue"
	for page := 0; page < len(want); page++ {
		a := rg.rest(w.all, http.MethodGet, path, nil, nil)
		wantOK(t, "listIssues page", a, http.StatusOK)
		body := a.json(t)
		restGot = append(restGot, ids(t, body["items"], "id")...)
		next, _ := body["nextCursor"].(string)
		if next == "" {
			break
		}
		path = "/api/v1/issues?limit=2&labels=red,blue&cursor=" + url.QueryEscape(next)
	}
	sort.Strings(restGot)
	if !slices.Equal(restGot, want) {
		t.Errorf("REST paged %v, want %v", restGot, want)
	}
}

// TestListIssuesAcross_Refusals — text is refused across projects with the
// parameter named, an unknown type is refused, and a value of the wrong type
// is refused, never coerced.
func TestListIssuesAcross_Refusals(t *testing.T) {
	w, rg := seedAcrossWorld(t)

	rest := rg.rest(w.all, http.MethodGet, "/api/v1/issues?text=across", nil, nil)
	mcp := rg.tool(w.all, "skein_list", map[string]any{"crossProject": true, "text": "across"})
	parity(t, "text across projects", rest, mcp, "validation_error")
	if rest.status != http.StatusBadRequest || rest.json(t)["field"] != "text" {
		t.Errorf("REST %d %s, want 400 with field text", rest.status, rest.body)
	}
	if mcpField(t, mcp) != "text" {
		t.Errorf("MCP %s, want field text", mcp.text)
	}
	if c := rg.rest(w.all, http.MethodGet, "/api/v1/issues?type=nope", nil, nil); c.status != http.StatusBadRequest || c.code() != "validation_error" {
		t.Errorf("type=nope across projects: %d %s, want 400 validation_error", c.status, c.body)
	}

	for _, tc := range []struct {
		field string
		value any
	}{
		{"priority", 1.5},
		{"priority", "1"},
		{"priority", 5},
		{"pinned", "true"},
		{"labels", "red"},
		{"labels", []any{1}},
		{"parentId", 5},
		{"parentId", "nodash"},
		{"source", "robot"},
		{"text", 7},
	} {
		a := rg.tool(w.all, "skein_list", map[string]any{"crossProject": true, tc.field: tc.value})
		if a.code != "validation_error" || mcpField(t, a) != tc.field {
			t.Errorf("%s=%v: MCP %q %s, want validation_error with field %s", tc.field, tc.value, a.code, a.text, tc.field)
		}
	}
}

// TestListIssues_NoMatchIsAnEmptyArray — a list the store answered with no
// issue (a status no issue has, not an unknown author) carries items as an
// empty array, never null, with project and without.
func TestListIssues_NoMatchIsAnEmptyArray(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	rg := newResourceRig(t, pool)
	owner, _ := testsupport.SeedUser(t, pool, "")
	space, _ := seedOwnSpace(t, pool, owner)
	p, pp := seedProject(t, pool, owner, space, "afe")
	testsupport.SeedIssue(t, pool, p, owner, pp+"-1", "empty page task", "open", 2)
	key := projectsKey(t, pool, owner, apikeys.LevelRead)

	for _, path := range []string{
		"/api/v1/issues?project=" + p.String() + "&statuses=closed",
		"/api/v1/issues?statuses=closed",
	} {
		c := rg.rest(key, http.MethodGet, path, nil, nil)
		if c.status != http.StatusOK {
			t.Errorf("%s: %d %s, want 200", path, c.status, c.body)
			continue
		}
		var body map[string]json.RawMessage
		if err := json.Unmarshal(c.body, &body); err != nil {
			t.Fatalf("%s: %v (%s)", path, err, c.body)
		}
		if string(body["items"]) != "[]" {
			t.Errorf("%s: items %s, want []", path, body["items"])
		}
	}
}

// mcpField is the field member of an MCP error answer.
func mcpField(t *testing.T, a toolAnswer) string {
	t.Helper()
	if !strings.HasPrefix(strings.TrimSpace(a.text), "{") {
		return ""
	}
	f, _ := a.json(t)["field"].(string)
	return f
}

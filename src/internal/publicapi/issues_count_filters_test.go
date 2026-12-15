package publicapi_test

// issues_count_filters_test.go — countIssues on the assembled product router
// with the filters of listIssues: each of the four time bounds carried from
// HTTP to the count in both modes, the object filters, ids of every family
// the generators make, the mode matrix, the key's scope and fields.
// Expected numbers are counted by the test from the marks of its world.

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"skein-api/internal/testsupport"
)

// countModes are the two modes of countIssues for the world (q has no
// count).
func (w *lsWorld) countModes() []struct {
	name, query string
	project     uuid.UUID
} {
	return []struct {
		name, query string
		project     uuid.UUID
	}{
		{"with project", "project=" + w.p.String(), w.p},
		{"without project", "", uuid.Nil},
	}
}

// count is the count answered for query and key, which must be 200.
func (w *lsWorld) count(t *testing.T, key, query string) int {
	t.Helper()
	return countOf(t, w.rg, key, query)
}

// TestCountIssuesFilters_Bounds: the product router serves the count; each
// of the four bounds, on a mark and a nanosecond past it (rounded up to the
// next microsecond), in both modes, counts the rows the marks give — the
// neighbouring microsecond changes the number, so a bound lost or shifted on
// its way is seen. Since after Before is 400; a non-empty window shorter
// than a microsecond counts 0.
func TestCountIssuesFilters_Bounds(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	w := seedLSWorld(t, newCountRig(t, pool), pool)

	bounds := []struct {
		name  string
		mark  time.Time
		value func(id string) time.Time
		since bool
	}{
		{"updatedSince", w.b, func(id string) time.Time { return w.upd[id] }, true},
		{"updatedBefore", w.b, func(id string) time.Time { return w.upd[id] }, false},
		{"createdSince", w.c, func(id string) time.Time { return w.crt[id] }, true},
		{"createdBefore", w.c, func(id string) time.Time { return w.crt[id] }, false},
	}
	for _, m := range w.countModes() {
		for _, b := range bounds {
			counts := map[time.Duration]int{}
			for _, off := range []time.Duration{0, time.Nanosecond} {
				at := b.mark.Add(off)
				// The stored times are whole microseconds; they are
				// compared with the bound as sent, nanoseconds and all.
				want := len(w.want(m.project, func(id string) bool {
					if b.since {
						return !b.value(id).Before(at)
					}
					return b.value(id).Before(at)
				}))
				counts[off] = want
				t.Run(fmt.Sprintf("%s/%s at mark+%v", m.name, b.name, off), func(t *testing.T) {
					if got := w.count(t, w.key, lsJoin(m.query, b.name+"="+url.QueryEscape(at.Format(time.RFC3339Nano)))); got != want {
						t.Errorf("count %d, want %d by the marks", got, want)
					}
				})
			}
			if counts[0] == counts[time.Nanosecond] {
				t.Fatalf("%s/%s: the world does not tell the mark from the next microsecond", m.name, b.name)
			}
		}
	}

	f := func(t time.Time) string { return url.QueryEscape(t.Format(time.RFC3339Nano)) }
	for _, pair := range [][2]string{{"updatedSince", "updatedBefore"}, {"createdSince", "createdBefore"}} {
		name := pair[0] + " after " + pair[1]
		c := w.rg.rest(w.key, http.MethodGet, "/api/v1/issues/count?"+pair[0]+"="+f(w.b.Add(time.Second))+"&"+pair[1]+"="+f(w.b), nil, nil)
		wantProblem(t, name, c, http.StatusBadRequest, "validation_error")
		wantField(t, name, c, pair[1])
		since, before := "2025-04-01T10:00:00.000000001Z", "2025-04-01T10:00:00.000000002Z"
		for _, m := range w.countModes() {
			if got := w.count(t, w.key, lsJoin(m.query, pair[0]+"="+since, pair[1]+"="+before)); got != 0 {
				t.Errorf("%s %s sub-microsecond window: %d, want 0", m.name, pair[0], got)
			}
		}
	}
}

// TestCountIssuesFilters_ObjectFilters: parentId in both branches, a space
// without matches, a project out of reach, issues out of the key's scope.
func TestCountIssuesFilters_ObjectFilters(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	w := seedLSWorld(t, newCountRig(t, pool), pool)
	parent, child := w.qp+"-1", w.pp+"-1"
	testsupport.SeedDep(t, pool, child, parent, "parent-child", w.owner)

	if got := w.count(t, w.keyP, "parentId="+parent); got != 0 {
		t.Errorf("parentId out of the key's scope, without project: %d, want 0", got)
	}
	if got := w.count(t, w.key, "parentId="+parent); got != 1 {
		t.Errorf("parentId within reach, without project: %d, want 1", got)
	}
	if got := w.count(t, w.keyP, "project="+w.p.String()+"&parentId="+parent); got != 1 {
		t.Errorf("with project, parent out of the key's scope: %d, want the visible child counted", got)
	}
	if got := w.count(t, w.key, "space=zzzzzzzz"); got != 0 {
		t.Errorf("a space without matches: %d, want 0", got)
	}
	c := w.rg.rest(w.key, http.MethodGet, "/api/v1/issues/count?project="+uuid.NewString(), nil, nil)
	wantProblem(t, "project out of reach", c, http.StatusUnprocessableEntity, "project_not_found")

	// The key's scope: the key of P counts P alone, the key of every
	// project counts Q too.
	inP := len(w.want(w.p, func(string) bool { return true }))
	if got := w.count(t, w.keyP, ""); got != inP {
		t.Errorf("the key of P counts %d across projects, want %d (those of P)", got, inP)
	}
	if got := w.count(t, w.key, ""); got != len(w.all) {
		t.Errorf("the key of every project counts %d, want %d", got, len(w.all))
	}
	c = w.rg.rest(w.keyP, http.MethodGet, "/api/v1/issues/count?project="+w.q.String(), nil, nil)
	wantProblem(t, "the key of P with project Q", c, http.StatusUnprocessableEntity, "project_not_found")
}

// TestCountIssuesFilters_IDs: an issue of every family the id generators
// make is counted by ids; a well-formed id naming nothing is not; 100 ids
// are accepted and 101 refused; a malformed element among valid ones is 400
// with field ids.
func TestCountIssuesFilters_IDs(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	w := seedLSWorld(t, newCountRig(t, pool), pool)
	hyphen, hp := seedProject(t, pool, w.owner, w.space, "cntfr")
	hprefix := hp + "-sub"
	setPrefix(t, pool, hyphen, hprefix)

	base := time.Date(2025, 5, 1, 0, 0, 0, 0, time.UTC)
	family := []struct {
		project uuid.UUID
		id      string
	}{
		{w.p, w.pp + "-42"},            // counter
		{w.p, w.pp + "-k7x2m9"},        // hash
		{w.p, w.pp + "-migration-0_4"}, // custom suffix
		{w.p, w.pp + "-42.1"},          // child
		{w.p, w.pp + "-42.5.1"},        // grandchild
		{hyphen, hprefix + "-7"},       // prefix with a hyphen
	}
	var ids []string
	for i, f := range family {
		lsSeedID(t, pool, f.project, w.owner, f.id, base.Add(time.Duration(i)*time.Minute))
		ids = append(ids, f.id)
	}
	// A custom root ending with a dot and the child of a root with a
	// 500-character suffix, as the product creates them, both in P.
	dotRoot, longChild := lsCreateEdgeFamilies(t, pool, w.p, w.pp, w.owner, w.ownerName, base.Add(time.Hour))
	ids = append(ids, dotRoot, longChild)
	family = append(family, struct {
		project uuid.UUID
		id      string
	}{w.p, dotRoot}, struct {
		project uuid.UUID
		id      string
	}{w.p, longChild})
	ghost := w.pp + "-999999"
	named := url.QueryEscape(strings.Join(append(append([]string{}, ids...), ghost), ","))
	if got := w.count(t, w.key, "ids="+named); got != len(ids) {
		t.Errorf("every family plus an unknown id: %d, want %d", got, len(ids))
	}
	inP := 0
	for _, f := range family {
		if f.project == w.p {
			inP++
		}
	}
	if got := w.count(t, w.key, "project="+w.p.String()+"&ids="+named); got != inP {
		t.Errorf("with project P: %d, want %d (the other project's id not counted)", got, inP)
	}
	if got := w.count(t, w.key, "ids="+ghost); got != 0 {
		t.Errorf("a well-formed unknown id: %d, want 0", got)
	}

	hundred := make([]string, 0, 101)
	for i := 1; i <= 100; i++ {
		hundred = append(hundred, fmt.Sprintf("%s-%d", w.pp, 1000+i))
	}
	if got := w.count(t, w.key, "ids="+strings.Join(hundred, ",")); got != 0 {
		t.Errorf("100 unknown ids: %d, want 0", got)
	}
	c := w.rg.rest(w.key, http.MethodGet, "/api/v1/issues/count?ids="+strings.Join(append(hundred, w.pp+"-1"), ","), nil, nil)
	wantProblem(t, "101 ids", c, http.StatusBadRequest, "validation_error")
	wantField(t, "101 ids", c, "ids")

	for _, bad := range []string{"demo-", "-42", "demo-_42", "demo -42", "demo- 42"} {
		q := "ids=" + url.QueryEscape(ids[0]+","+bad+","+ids[1])
		c := w.rg.rest(w.key, http.MethodGet, "/api/v1/issues/count?"+q, nil, nil)
		wantProblem(t, fmt.Sprintf("ids with %q", bad), c, http.StatusBadRequest, "validation_error")
		wantField(t, fmt.Sprintf("ids with %q", bad), c, "ids")
	}
}

// TestCountIssuesFilters_ModeMatrix: the filters of the other mode are
// refused as in listIssues, createdBy applies in both modes, and fields is
// refused even after the route is registered.
func TestCountIssuesFilters_ModeMatrix(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	w := seedLSWorld(t, newCountRig(t, pool), pool)
	get := func(query string) restCall {
		return w.rg.rest(w.key, http.MethodGet, "/api/v1/issues/count?"+query, nil, nil)
	}

	for _, m := range w.countModes() {
		want := len(w.want(m.project, func(id string) bool { return w.author[id] == w.other }))
		if got := w.count(t, w.key, lsJoin(m.query, "createdBy="+strings.ToUpper(w.otherName))); got != want {
			t.Errorf("%s createdBy: %d, want %d", m.name, got, want)
		}
	}
	c := get("text=row")
	wantProblem(t, "text without project", c, http.StatusBadRequest, "validation_error")
	wantField(t, "text without project", c, "text")
	for _, tc := range []struct{ name, query string }{
		{"space with project", lsJoin("project="+w.p.String(), "space=abc")},
		{"type with project", lsJoin("project="+w.p.String(), "type=task")},
		{"two statuses without project", "statuses=open,closed"},
		{"q", "q=" + w.word},
	} {
		wantProblem(t, tc.name, get(tc.query), http.StatusBadRequest, "validation_error")
	}
	for _, q := range []string{"fields=count", lsJoin("project="+w.p.String(), "fields=count")} {
		c := get(q)
		wantProblem(t, q, c, http.StatusBadRequest, "validation_error")
		wantField(t, q, c, "fields")
	}
}

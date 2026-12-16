package publicapi_test

// issues_count_test.go — the count of issues (GET /api/v1/issues/count):
// the number equals the one the test counts from the stamps of its world
// and the length of a full walk of listIssues with the same filters; the
// refusals are those of listIssues, plus the walk's parameters, q and
// fields.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"skein-api/internal/apikeys"
	"skein-api/internal/testsupport"
)

// countOf is the count answered for query, which must be 200.
func countOf(t *testing.T, rg *resourceRig, key, query string) int {
	t.Helper()
	c := rg.rest(key, http.MethodGet, "/api/v1/issues/count?"+query, nil, nil)
	if c.status != http.StatusOK {
		t.Fatalf("count %s: %d %.400s", query, c.status, c.body)
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(c.body, &body); err != nil {
		t.Fatalf("count body: %v", err)
	}
	if len(body) != 1 {
		t.Fatalf("count %s answers %s, want only count", query, c.body)
	}
	var n int
	if err := json.Unmarshal(body["count"], &n); err != nil {
		t.Fatalf("count member: %v", err)
	}
	return n
}

// walkLen is the number of issues a full walk of listIssues with query
// delivers, page by page until hasMore is false.
func walkLen(t *testing.T, rg *resourceRig, key, query string) int {
	t.Helper()
	n, cursor := 0, ""
	for page := 0; page < 100; page++ {
		q := lsJoin(query, "limit=2")
		if cursor != "" {
			q = lsJoin(q, "cursor="+url.QueryEscape(cursor))
		}
		c := rg.rest(key, http.MethodGet, "/api/v1/issues?"+q, nil, nil)
		if c.status != http.StatusOK {
			t.Fatalf("list %s: %d %.400s", q, c.status, c.body)
		}
		var body struct {
			Items      []json.RawMessage `json:"items"`
			NextCursor *string           `json:"nextCursor"`
			HasMore    bool              `json:"hasMore"`
		}
		if err := json.Unmarshal(c.body, &body); err != nil {
			t.Fatalf("list body: %v", err)
		}
		n += len(body.Items)
		if !body.HasMore {
			return n
		}
		cursor = *body.NextCursor
	}
	t.Fatalf("the walk of %s did not end", query)
	return 0
}

// TestCountIssues_MatchesList: for each filter the count equals the number
// the test counts from its world and the length of the full walk of
// listIssues, with project and without, with the bounds of a pass —
// including bounds a microsecond either side of an issue's updatedAt.
func TestCountIssues_MatchesList(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	rg := newCountRig(t, pool)
	owner, _ := testsupport.SeedUser(t, pool, "user")
	other, otherName := testsupport.SeedUser(t, pool, "user")
	space, _ := seedOwnSpace(t, pool, owner)
	a, ap := seedProject(t, pool, owner, space, "cnta")
	b, bp := seedProject(t, pool, owner, space, "cntb")
	// A project the key's owner cannot see.
	foreignSpace, _ := seedOwnSpace(t, pool, other)
	f, fp := seedProject(t, pool, other, foreignSpace, "cntf")
	key := projectsKey(t, pool, owner, apikeys.LevelRead)

	base := time.Now().UTC().Truncate(time.Microsecond).Add(-time.Hour)
	type row struct {
		id      string
		project uuid.UUID
		updated time.Time
		closed  bool
	}
	var world []row
	add := func(project uuid.UUID, prefix string, n int, minute int, closed bool) {
		id := fmt.Sprintf("%s-%d", prefix, n)
		testsupport.SeedIssue(t, pool, project, owner, id, "count "+id, "open", 2)
		at := base.Add(time.Duration(minute) * time.Minute)
		lsSetTimes(t, pool, id, base.Add(-time.Hour), at)
		if closed {
			testsupport.SetStatus(t, pool, id, "closed")
			lsSetTimes(t, pool, id, base.Add(-time.Hour), at)
		}
		world = append(world, row{id: id, project: project, updated: at, closed: closed})
	}
	for i := 1; i <= 5; i++ {
		add(a, ap, i, i, i%2 == 0)
	}
	for i := 1; i <= 3; i++ {
		add(b, bp, i, 10+i, false)
	}
	testsupport.SeedIssue(t, pool, f, other, fp+"-1", "foreign", "open", 2)
	// The edge issue: a microsecond either side of its updatedAt decides.
	edge := base.Add(3 * time.Minute)

	expect := func(project *uuid.UUID, since, before *time.Time, open bool) int {
		n := 0
		for _, r := range world {
			if project != nil && r.project != *project {
				continue
			}
			if since != nil && r.updated.Before(*since) {
				continue
			}
			if before != nil && !r.updated.Before(*before) {
				continue
			}
			if open && r.closed {
				continue
			}
			n++
		}
		return n
	}
	tp := func(t time.Time) *time.Time { return &t }
	ts := func(t time.Time) string { return url.QueryEscape(t.Format(time.RFC3339Nano)) }
	cases := []struct {
		name          string
		query         string
		project       *uuid.UUID
		since, before *time.Time
		open          bool
	}{
		{"every project", "", nil, nil, nil, false},
		{"one project", "project=" + a.String(), &a, nil, nil, false},
		{"open of one project", "project=" + a.String() + "&statuses=open", &a, nil, nil, true},
		{"open everywhere", "statuses=open", nil, nil, nil, true},
		{"since the edge", "updatedSince=" + ts(edge), nil, tp(edge), nil, false},
		{"since a microsecond after the edge", "updatedSince=" + ts(edge.Add(time.Microsecond)), nil, tp(edge.Add(time.Microsecond)), nil, false},
		{"before the edge", "project=" + a.String() + "&updatedBefore=" + ts(edge), &a, nil, tp(edge), false},
		{"before a nanosecond after the edge (rounded up)", "project=" + a.String() + "&updatedBefore=" + ts(edge.Add(time.Nanosecond)), &a, nil, tp(edge.Add(time.Microsecond)), false},
		{"a pass window", "updatedSince=" + ts(base.Add(2*time.Minute)) + "&updatedBefore=" + ts(base.Add(12*time.Minute)), nil, tp(base.Add(2 * time.Minute)), tp(base.Add(12 * time.Minute)), false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			want := expect(c.project, c.since, c.before, c.open)
			if got := countOf(t, rg, key, c.query); got != want {
				t.Errorf("count %q = %d, want %d by the world", c.query, got, want)
			}
			if got := walkLen(t, rg, key, c.query); got != want {
				t.Errorf("the walk of %q has %d issues, want %d by the world", c.query, got, want)
			}
		})
	}
	// The edge cases differ, or they prove nothing.
	if expect(nil, tp(edge), nil, false) == expect(nil, tp(edge.Add(time.Microsecond)), nil, false) {
		t.Fatal("the world does not tell the bounds a microsecond apart")
	}

	t.Run("author", func(t *testing.T) {
		if got := countOf(t, rg, key, "project="+a.String()+"&createdBy="+otherName); got != 0 {
			t.Errorf("an author with no issues in the project: %d, want 0", got)
		}
		if got := countOf(t, rg, key, "project="+a.String()+"&createdBy=nobody-"+uuid.NewString()[:8]); got != 0 {
			t.Errorf("an unknown author: %d, want 0", got)
		}
		c := rg.rest(key, http.MethodGet, "/api/v1/issues/count?project="+f.String()+"&createdBy=nobody-"+uuid.NewString()[:8], nil, nil)
		wantProblem(t, "unreachable project, unknown author", c, http.StatusUnprocessableEntity, "project_not_found")
	})
}

// TestCountIssues_Refusals: the parameters of the walk, q and fields are
// refused; a key below read is 403.
func TestCountIssues_Refusals(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	rg := newCountRig(t, pool)
	owner, _ := testsupport.SeedUser(t, pool, "user")
	space, _ := seedOwnSpace(t, pool, owner)
	a, _ := seedProject(t, pool, owner, space, "cntr")
	key := projectsKey(t, pool, owner, apikeys.LevelRead)

	for _, q := range []string{"cursor=x", "limit=10", "sortBy=updated", "order=asc", "q=word", "project=" + a.String() + "&q=word"} {
		c := rg.rest(key, http.MethodGet, "/api/v1/issues/count?"+q, nil, nil)
		wantProblem(t, q, c, http.StatusBadRequest, "validation_error")
	}
	for _, q := range []string{"fields=count", "fields=id", "project=" + a.String() + "&fields=count"} {
		c := rg.rest(key, http.MethodGet, "/api/v1/issues/count?"+q, nil, nil)
		wantProblem(t, q, c, http.StatusBadRequest, "validation_error")
		wantField(t, q, c, "fields")
	}
	// An empty fields is refused by the router's reading of fields on every
	// read, before the operation: 400 as well.
	c := rg.rest(key, http.MethodGet, "/api/v1/issues/count?fields=", nil, nil)
	wantProblem(t, "fields=", c, http.StatusBadRequest, "validation_error")

	// sk-1250: text without project is refused with field text and a
	// detail for the client; the way a count takes a title fragment — the
	// same text with project — is answered. The wording of the detail is
	// not a contract (TEST_GUIDELINES §5) and is not asserted.
	c = rg.rest(key, http.MethodGet, "/api/v1/issues/count?text=word", nil, nil)
	wantProblem(t, "text without project", c, http.StatusBadRequest, "validation_error")
	wantField(t, "text without project", c, "text")
	if detail, _ := c.json(t)["detail"].(string); strings.TrimSpace(detail) == "" {
		t.Errorf("text without project: no detail in %s", c.body)
	}
	if n := countOf(t, rg, key, "project="+a.String()+"&text=word"); n != 0 {
		t.Errorf("text with project: count %d, want 0 in an empty project", n)
	}

	admin, _ := testsupport.SeedUser(t, pool, "admin")
	noLevel := rigKey(t, pool, admin, apikeys.Grant{Admin: true, Scope: apikeys.Scope{Mode: apikeys.ScopeAll}})
	c = rg.rest(noLevel, http.MethodGet, "/api/v1/issues/count", nil, nil)
	wantProblem(t, "a key below read", c, http.StatusForbidden, "insufficient_scope")
}

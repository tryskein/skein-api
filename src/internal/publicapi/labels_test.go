package publicapi_test

// labels_test.go — listProjectLabels (row 96): the labels of a project's
// issues with the number of issues carrying each, most used first and then
// by label, at most 500 with hasMore past the bound, no cursor; fields
// projects the items; a project out of visibility or out of the key's scope
// is project_not_found; the statements of a request do not grow with the
// labels.

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"os"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"skein-api/internal/apikeys"
	"skein-api/internal/testsupport"
)

// labelsWorld is a reader who is a member of a and x, an owner's project h
// the reader does not see, and three issues of a.
type labelsWorld struct {
	t             *testing.T
	pool          *pgxpool.Pool
	owner, reader uuid.UUID
	a, x, h       uuid.UUID
	a1, a2, a3    string
	key           string
}

func newLabelsWorld(t *testing.T, pool *pgxpool.Pool) *labelsWorld {
	t.Helper()
	w := &labelsWorld{t: t, pool: pool}
	w.owner, _ = testsupport.SeedUser(t, pool, "user")
	w.reader, _ = testsupport.SeedUser(t, pool, "user")
	var aPre, hPre string
	w.a, aPre = testsupport.SeedProject(t, pool, w.owner, "lba")
	w.x, _ = testsupport.SeedProject(t, pool, w.owner, "lbx")
	w.h, hPre = testsupport.SeedProject(t, pool, w.owner, "lbh")
	testsupport.AddProjectMember(t, pool, w.a, w.reader, "member")
	testsupport.AddProjectMember(t, pool, w.x, w.reader, "member")
	w.a1 = testsupport.SeedIssue(t, pool, w.a, w.owner, aPre+"-1", "one", "open", 2)
	w.a2 = testsupport.SeedIssue(t, pool, w.a, w.owner, aPre+"-2", "two", "open", 2)
	w.a3 = testsupport.SeedIssue(t, pool, w.a, w.owner, aPre+"-3", "three", "open", 2)
	h1 := testsupport.SeedIssue(t, pool, w.h, w.owner, hPre+"-1", "hidden", "open", 2)
	w.label(h1, "hidden-label")
	w.key = projectsKey(t, pool, w.reader, apikeys.LevelRead)
	return w
}

// label sets label on issue.
func (w *labelsWorld) label(issue, label string) {
	w.t.Helper()
	if _, err := w.pool.Exec(context.Background(), `INSERT INTO issue_labels (issue_id, label) VALUES ($1, $2)`, issue, label); err != nil {
		w.t.Fatalf("label %s: %v", issue, err)
	}
}

// labels sets n labels l000, l001, … on issue, one issue each.
func (w *labelsWorld) labels(issue string, n int) {
	w.t.Helper()
	if _, err := w.pool.Exec(context.Background(), `
INSERT INTO issue_labels (issue_id, label)
SELECT $1, 'l' || lpad(g::text, 3, '0') FROM generate_series(0, $2 - 1) AS g`, issue, n); err != nil {
		w.t.Fatalf("labels of %s: %v", issue, err)
	}
}

func (w *labelsWorld) path(p uuid.UUID) string { return "/api/v1/projects/" + p.String() + "/labels" }

// labelStat is one item of the answer.
type labelStat struct {
	Label string `json:"label"`
	Count int    `json:"count"`
}

// labelsPage reads a 200 answer: its items and hasMore, after checking the
// members of the envelope and of each item.
func labelsPage(t *testing.T, c restCall, itemMembers []string) ([]labelStat, bool) {
	t.Helper()
	if c.status != http.StatusOK {
		t.Fatalf("listProjectLabels: %d %s, want 200", c.status, c.body)
	}
	var env map[string]json.RawMessage
	if err := json.Unmarshal(c.body, &env); err != nil {
		t.Fatalf("not an object: %s", c.body)
	}
	if got := slices.Sorted(maps.Keys(env)); !slices.Equal(got, []string{"hasMore", "items"}) {
		t.Errorf("envelope members %v, want [hasMore items]", got)
	}
	var raw []map[string]json.RawMessage
	if err := json.Unmarshal(env["items"], &raw); err != nil {
		t.Fatalf("items is not an array of objects: %s", env["items"])
	}
	for _, it := range raw {
		if got := slices.Sorted(maps.Keys(it)); !slices.Equal(got, itemMembers) {
			t.Fatalf("item members %v, want %v", got, itemMembers)
		}
	}
	var page struct {
		Items   []labelStat `json:"items"`
		HasMore *bool       `json:"hasMore"`
	}
	if err := json.Unmarshal(c.body, &page); err != nil || page.HasMore == nil {
		t.Fatalf("not a bounded list: %s", c.body)
	}
	return page.Items, *page.HasMore
}

// TestListProjectLabels_Order — row 96: each label with the number of the
// project's issues that carry it, most used first, then by label; a label
// of another project does not count.
func TestListProjectLabels_Order(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	rg := newResourceRig(t, pool)
	w := newLabelsWorld(t, pool)
	for _, l := range []struct {
		label  string
		issues []string
	}{
		{"delta", []string{w.a1}},
		{"gamma", []string{w.a1, w.a2}},
		{"beta", []string{w.a1, w.a2, w.a3}},
		{"alpha", []string{w.a2, w.a3}},
	} {
		for _, id := range l.issues {
			w.label(id, l.label)
		}
	}
	items, more := labelsPage(t, rg.rest(w.key, http.MethodGet, w.path(w.a), nil, nil), []string{"count", "label"})
	want := []labelStat{{"beta", 3}, {"alpha", 2}, {"gamma", 2}, {"delta", 1}}
	if !slices.Equal(items, want) {
		t.Errorf("items %v, want %v", items, want)
	}
	if more {
		t.Error("hasMore is true for four labels")
	}

	// fields projects the items and keeps hasMore.
	items, more = labelsPage(t, rg.rest(w.key, http.MethodGet, w.path(w.a)+"?fields=label", nil, nil), []string{"label"})
	if len(items) != 4 || items[0].Label != "beta" || more {
		t.Errorf("fields=label: %v hasMore %v", items, more)
	}

	// A project without labels answers an empty array.
	if items, more := labelsPage(t, rg.rest(w.key, http.MethodGet, w.path(w.x), nil, nil), []string{}); len(items) != 0 || more {
		t.Errorf("a project without labels: %v hasMore %v", items, more)
	}
}

// TestListProjectLabels_Bound — row 96: 501 labels answer the first 500 and
// hasMore true; 500 labels answer all of them and hasMore false.
func TestListProjectLabels_Bound(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	rg := newResourceRig(t, pool)
	for _, c := range []struct {
		n    int
		more bool
	}{{501, true}, {500, false}} {
		t.Run(fmt.Sprint(c.n), func(t *testing.T) {
			w := newLabelsWorld(t, pool)
			w.labels(w.a1, c.n)
			items, more := labelsPage(t, rg.rest(w.key, http.MethodGet, w.path(w.a), nil, nil), []string{"count", "label"})
			if len(items) != 500 {
				t.Fatalf("%d items, want 500", len(items))
			}
			if more != c.more {
				t.Errorf("hasMore %v, want %v", more, c.more)
			}
			// All carry one issue: the order is by label, l000 … l499.
			if items[0].Label != "l000" || items[499].Label != "l499" {
				t.Errorf("first %q, last %q, want l000 and l499", items[0].Label, items[499].Label)
			}
		})
	}
}

// TestListProjectLabels_NotFound — row 96: a project out of the caller's
// visibility, out of the key's scope, or missing, is 404 project_not_found.
func TestListProjectLabels_NotFound(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	rg := newResourceRig(t, pool)
	w := newLabelsWorld(t, pool)
	w.label(w.a1, "seen")
	scoped := projectsKey(t, pool, w.reader, apikeys.LevelRead, w.a)
	for _, c := range []struct {
		name, key string
		project   uuid.UUID
	}{
		{"out of visibility", w.key, w.h},
		{"out of scope", scoped, w.x},
		{"missing", w.key, uuid.New()},
	} {
		t.Run(c.name, func(t *testing.T) {
			wantProblem(t, c.name, rg.rest(c.key, http.MethodGet, w.path(c.project), nil, nil), http.StatusNotFound, "project_not_found")
		})
	}
	// The scoped key reads the project in its scope.
	if items, _ := labelsPage(t, rg.rest(scoped, http.MethodGet, w.path(w.a), nil, nil), []string{"count", "label"}); len(items) != 1 {
		t.Errorf("the scoped key in its scope: %v", items)
	}
}

// TestListProjectLabels_NoPaging — row 96: limit and cursor are refused.
func TestListProjectLabels_NoPaging(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	rg := newResourceRig(t, pool)
	w := newLabelsWorld(t, pool)
	for _, q := range []string{"limit=10", "limit=500", "cursor=x"} {
		t.Run(q, func(t *testing.T) {
			wantProblem(t, q, rg.rest(w.key, http.MethodGet, w.path(w.a)+"?"+q, nil, nil), http.StatusBadRequest, "validation_error")
		})
	}
}

// TestListProjectLabels_StatementsDoNotGrow — row 96: one request runs the
// same number of SQL statements at 5 and at 500 labels.
func TestListProjectLabels_StatementsDoNotGrow(t *testing.T) {
	dsn := os.Getenv(testsupport.TestDatabaseURL)
	if dsn == "" {
		t.Skipf("set %s to run DB-backed tests", testsupport.TestDatabaseURL)
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse config: %v", err)
	}
	counter := &statementCounter{}
	cfg.ConnConfig.Tracer = counter
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(pool.Close)
	rg := newResourceRig(t, pool)
	inner := rg.restH
	rg.restH = http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		inner.ServeHTTP(rw, r.WithContext(context.WithValue(r.Context(), countedRequest{}, true)))
	})
	count := func(n int) int {
		w := newLabelsWorld(t, pool)
		w.labels(w.a1, n)
		counter.mu.Lock()
		counter.n = 0
		counter.mu.Unlock()
		items, _ := labelsPage(t, rg.rest(w.key, http.MethodGet, w.path(w.a), nil, nil), []string{"count", "label"})
		if len(items) != n {
			t.Fatalf("%d labels, want %d", len(items), n)
		}
		counter.mu.Lock()
		defer counter.mu.Unlock()
		return counter.n
	}
	five := count(5)
	if five == 0 {
		t.Fatal("no statement counted: the tracer does not see the request")
	}
	if many := count(500); many != five {
		t.Errorf("statements: %d at 5 labels, %d at 500", five, many)
	}
}

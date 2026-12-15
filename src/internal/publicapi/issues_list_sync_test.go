package publicapi_test

// issues_list_sync_test.go — the parameters of listIssues that keep a copy
// of the list up to date: the time window, order, ids and createdBy by
// username, the cursor that carries its sort pair, and the channels whose
// writes the next list shows at once.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"skein-api/internal/apikeys"
	"skein-api/internal/auth"
	"skein-api/internal/dependencies"
	"skein-api/internal/handler"
	"skein-api/internal/issues"
	"skein-api/internal/projects"
	"skein-api/internal/testsupport"
)

// lsWorld is a key owner with two projects, P and Q, in his space, rows
// whose times sit on microsecond marks around two moments (B for
// updated_at, C for created_at), and a second user who created some rows.
type lsWorld struct {
	pool                 *pgxpool.Pool
	rg                   *resourceRig
	owner, other         uuid.UUID
	ownerName, otherName string
	space                uuid.UUID
	p, q                 uuid.UUID
	pp, qp               string
	key, keyP            string
	word                 string
	b, c                 time.Time
	upd, crt             map[string]time.Time
	proj                 map[string]uuid.UUID
	author               map[string]uuid.UUID
	all                  []string
}

// lsSetTimes gives id its created_at and updated_at.
func lsSetTimes(t *testing.T, pool *pgxpool.Pool, id string, created, updated time.Time) {
	t.Helper()
	if _, err := pool.Exec(context.Background(),
		`UPDATE issues SET created_at = $2, updated_at = $3 WHERE id = $1`, id, created, updated); err != nil {
		t.Fatalf("set the times of %s: %v", id, err)
	}
}

func seedLSWorld(t *testing.T, rg *resourceRig, pool *pgxpool.Pool) *lsWorld {
	t.Helper()
	owner, ownerName := testsupport.SeedUser(t, pool, "user")
	other, otherName := testsupport.SeedUser(t, pool, "user")
	space, _ := seedOwnSpace(t, pool, owner)
	p, pp := seedProject(t, pool, owner, space, "lsyncp")
	q, qp := seedProject(t, pool, owner, space, "lsyncq")
	w := &lsWorld{pool: pool, rg: rg, owner: owner, other: other, ownerName: ownerName, otherName: otherName,
		space: space, p: p, q: q, pp: pp, qp: qp, word: "okapiledger",
		// Each with a full microsecond part.
		b:   time.Date(2025, 4, 1, 10, 0, 0, 500001000, time.UTC),
		c:   time.Date(2025, 3, 1, 10, 0, 0, 250001000, time.UTC),
		upd: map[string]time.Time{}, crt: map[string]time.Time{}, proj: map[string]uuid.UUID{}, author: map[string]uuid.UUID{},
	}
	w.key = projectsKey(t, pool, owner, apikeys.LevelRead)
	w.keyP = projectsKey(t, pool, owner, apikeys.LevelRead, p)
	us := time.Microsecond
	for _, r := range []struct {
		project uuid.UUID
		id      string
		author  uuid.UUID
		du, dc  time.Duration
	}{
		{p, pp + "-1", owner, -us, -us},
		{p, pp + "-2", owner, 0, 0},
		{p, pp + "-3", other, us, us},
		{p, pp + "-4", owner, us, 2 * time.Second},
		{q, qp + "-1", owner, time.Second, time.Second},
		{q, qp + "-2", other, -time.Second, -time.Second},
	} {
		testsupport.SeedIssue(t, pool, r.project, r.author, r.id, w.word+" row "+r.id, "open", 2)
		w.upd[r.id], w.crt[r.id] = w.b.Add(r.du), w.c.Add(r.dc)
		lsSetTimes(t, pool, r.id, w.crt[r.id], w.upd[r.id])
		w.proj[r.id], w.author[r.id] = r.project, r.author
		w.all = append(w.all, r.id)
	}
	return w
}

// get lists with query and key.
func (w *lsWorld) get(key, query string) restCall {
	return w.rg.rest(key, http.MethodGet, "/api/v1/issues?"+query, nil, nil)
}

// lsIDs is the ids of the items of a 200 list answer, in order.
func lsIDs(t *testing.T, c restCall) []string {
	t.Helper()
	if c.status != http.StatusOK {
		t.Fatalf("list: %d %.400s, want 200", c.status, c.body)
	}
	var body struct {
		Items []struct {
			ID string `json:"id"`
		} `json:"items"`
	}
	if err := json.Unmarshal(c.body, &body); err != nil {
		t.Fatalf("list body: %v", err)
	}
	out := []string{}
	for _, it := range body.Items {
		out = append(out, it.ID)
	}
	return out
}

// want is the sorted ids of the world in project (uuid.Nil — every
// project) for which keep holds: the expected set, read from the marks of
// the rows, not from any builder.
func (w *lsWorld) want(project uuid.UUID, keep func(id string) bool) []string {
	out := []string{}
	for _, id := range w.all {
		if (project == uuid.Nil || w.proj[id] == project) && keep(id) {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return out
}

func lsSorted(ids []string) []string {
	out := slices.Clone(ids)
	slices.Sort(out)
	return out
}

// lsModes are the three modes of listIssues for the world.
func (w *lsWorld) modes() []struct {
	name, query string
	project     uuid.UUID
} {
	return []struct {
		name, query string
		project     uuid.UUID
	}{
		{"with project", "project=" + w.p.String(), w.p},
		{"without project", "", uuid.Nil},
		{"with q", "q=" + w.word, uuid.Nil},
	}
}

func lsJoin(parts ...string) string {
	var out []string
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, "&")
}

// TestListIssuesSync_ModeMatrix: the time bounds and createdBy=<username>
// apply in all three modes, each bound carried from HTTP to the query on its
// own: for each of the four bounds, on a mark and a nanosecond past it, the
// rows are the ones the marks give. order=asc and ids refuse q; an explicit
// order=desc is the default; the earlier refusals of the modes stand.
func TestListIssuesSync_ModeMatrix(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	rg := newResourceRig(t, pool)
	w := seedLSWorld(t, rg, pool)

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
	for _, m := range w.modes() {
		for _, b := range bounds {
			for _, off := range []time.Duration{0, time.Nanosecond} {
				at := b.mark.Add(off)
				name := fmt.Sprintf("%s/%s at mark+%v", m.name, b.name, off)
				t.Run(name, func(t *testing.T) {
					c := w.get(w.key, lsJoin(m.query, b.name+"="+url.QueryEscape(at.Format(time.RFC3339Nano)), "limit=500"))
					// The stored times are whole microseconds; they are
					// compared with the bound as sent, nanoseconds and all.
					want := w.want(m.project, func(id string) bool {
						if b.since {
							return !b.value(id).Before(at)
						}
						return b.value(id).Before(at)
					})
					if got := lsSorted(lsIDs(t, c)); !slices.Equal(got, want) {
						t.Errorf("rows %v, want %v", got, want)
					}
				})
			}
		}
		t.Run(m.name+"/createdBy username", func(t *testing.T) {
			c := w.get(w.key, lsJoin(m.query, "createdBy="+strings.ToUpper(w.otherName), "limit=500"))
			want := w.want(m.project, func(id string) bool { return w.author[id] == w.other })
			if got := lsSorted(lsIDs(t, c)); !slices.Equal(got, want) {
				t.Errorf("rows %v, want %v", got, want)
			}
		})
		t.Run(m.name+"/explicit desc is the default", func(t *testing.T) {
			def := lsIDs(t, w.get(w.key, lsJoin(m.query, "limit=500")))
			desc := lsIDs(t, w.get(w.key, lsJoin(m.query, "order=desc", "limit=500")))
			if !slices.Equal(def, desc) || len(def) == 0 {
				t.Errorf("order=desc %v, default %v; want the same non-empty rows", desc, def)
			}
		})
	}

	q := "q=" + w.word
	for _, tc := range []struct {
		name, query, field string
	}{
		{"order=asc with q", lsJoin(q, "order=asc"), "order"},
		{"ids with q", lsJoin(q, "ids="+w.pp+"-1"), "ids"},
		{"text without project", "text=row", "text"},
	} {
		c := w.get(w.key, tc.query)
		wantProblem(t, tc.name, c, http.StatusBadRequest, "validation_error")
		wantField(t, tc.name, c, tc.field)
	}
	for _, tc := range []struct{ name, query string }{
		{"q with project", lsJoin("project="+w.p.String(), q)},
		{"space with project", lsJoin("project="+w.p.String(), "space=abc")},
		{"type with project", lsJoin("project="+w.p.String(), "type=task")},
		{"two statuses without project", "statuses=open,closed"},
	} {
		wantProblem(t, tc.name, w.get(w.key, tc.query), http.StatusBadRequest, "validation_error")
	}
}

// TestListIssuesSync_Refusals: what the new parameters refuse, and the
// edges that are not refusals.
func TestListIssuesSync_Refusals(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	rg := newResourceRig(t, pool)
	w := seedLSWorld(t, rg, pool)
	f := func(t time.Time) string { return url.QueryEscape(t.Format(time.RFC3339Nano)) }

	for _, name := range []string{"updatedSince", "updatedBefore", "createdSince", "createdBefore"} {
		for _, v := range []string{"yesterday", "2025-04-01", "2025-04-01 10:00:00Z", "2025-04-01T10:00:00", ""} {
			c := w.get(w.key, name+"="+url.QueryEscape(v))
			wantProblem(t, name+"="+v, c, http.StatusBadRequest, "validation_error")
			wantField(t, name+"="+v, c, name)
		}
		c := w.get(w.key, name+"="+f(w.b)+"&"+name+"="+f(w.b))
		wantProblem(t, name+" twice", c, http.StatusBadRequest, "validation_error")
	}
	for _, pair := range [][2]string{{"updatedSince", "updatedBefore"}, {"createdSince", "createdBefore"}} {
		for _, d := range []time.Duration{0, time.Second, time.Nanosecond} {
			name := fmt.Sprintf("%s %v after %s", pair[0], d, pair[1])
			c := w.get(w.key, pair[0]+"="+f(w.b.Add(d))+"&"+pair[1]+"="+f(w.b))
			wantProblem(t, name, c, http.StatusBadRequest, "validation_error")
			wantField(t, name, c, pair[1])
		}
		// Less than a microsecond, not empty: both round to one moment.
		since, before := "2025-04-01T10:00:00.000000001Z", "2025-04-01T10:00:00.000000002Z"
		c := w.get(w.key, pair[0]+"="+since+"&"+pair[1]+"="+before)
		if got := lsIDs(t, c); len(got) != 0 {
			t.Errorf("%s sub-microsecond window: %v, want an empty page", pair[0], got)
		}
	}
	if got := lsIDs(t, w.get(w.key, "updatedSince="+f(time.Now().Add(time.Hour)))); len(got) != 0 {
		t.Errorf("updatedSince in the future: %v, want an empty page", got)
	}

	wantProblem(t, "order=up", w.get(w.key, "order=up"), http.StatusBadRequest, "validation_error")
	wantProblem(t, "order twice", w.get(w.key, "order=asc&order=asc"), http.StatusBadRequest, "validation_error")
	wantProblem(t, "ids twice", w.get(w.key, "ids="+w.pp+"-1&ids="+w.pp+"-2"), http.StatusBadRequest, "validation_error")
	wantProblem(t, "createdBy twice", w.get(w.key, "createdBy=me&createdBy=me"), http.StatusBadRequest, "validation_error")

	hundred := make([]string, 0, 101)
	for i := 1; i <= 100; i++ {
		hundred = append(hundred, fmt.Sprintf("%s-%d", w.pp, 1000+i))
	}
	if c := w.get(w.key, "ids="+strings.Join(hundred, ",")); c.status != http.StatusOK {
		t.Errorf("100 ids: %d %.300s, want 200", c.status, c.body)
	}
	c := w.get(w.key, "ids="+strings.Join(append(hundred, w.pp+"-1"), ","))
	wantProblem(t, "101 ids", c, http.StatusBadRequest, "validation_error")
	wantField(t, "101 ids", c, "ids")

	valid := w.pp + "-1"
	for _, bad := range []string{"", "-", "demo-", "-42", "1demo-42", "demo-_42", "demo-4/2", `demo-"42`, "demo-'42",
		" demo-42", "demo-42 ", "demo -42", "demo- 42", "demo-42 .1", "demo-42. 1", "demo-42\t"} {
		q := "ids=" + url.QueryEscape(valid+","+bad+","+w.qp+"-1")
		c := w.get(w.key, q)
		wantProblem(t, fmt.Sprintf("ids with %q", bad), c, http.StatusBadRequest, "validation_error")
		wantField(t, fmt.Sprintf("ids with %q", bad), c, "ids")
	}
	// White space at the start or the end of the whole value, and around a
	// single id, is refused as well: the value is not trimmed before the
	// split, in the list and in the count.
	for _, v := range []string{" " + valid, "\t" + valid, valid + "," + w.qp + "-1 ", valid + "," + w.qp + "-1\t",
		" " + valid + " ", valid + "\t", valid + " "} {
		for _, op := range []struct{ name, path string }{
			{"listIssues", "/api/v1/issues?"},
			{"countIssues", "/api/v1/issues/count?"},
		} {
			c := w.rg.rest(w.key, http.MethodGet, op.path+"ids="+url.QueryEscape(v), nil, nil)
			name := fmt.Sprintf("%s ids=%q", op.name, v)
			wantProblem(t, name, c, http.StatusBadRequest, "validation_error")
			wantField(t, name, c, "ids")
		}
	}

	// Every query value is trimmed before it is read, so "me " is me and
	// is not among the refusals.
	for _, bad := range []string{"x", "a b", "user!", "-abc", strings.Repeat("a", 31), "ME"} {
		c := w.get(w.key, "createdBy="+url.QueryEscape(bad))
		wantProblem(t, "createdBy="+bad, c, http.StatusBadRequest, "validation_error")
	}
}

// lsSeedID makes an issue with the given id in project, as a product id of
// its family, at time at.
func lsSeedID(t *testing.T, pool *pgxpool.Pool, project, owner uuid.UUID, id string, at time.Time) {
	t.Helper()
	testsupport.SeedIssue(t, pool, project, owner, id, "family "+id[:min(len(id), 40)], "open", 2)
	lsSetTimes(t, pool, id, at, at)
}

// lsCreateEdgeFamilies creates, through the product's issue creation, the
// two id families a fixture cannot be trusted to spell: a custom root that
// ends with a dot, and the child of a root whose suffix has the maximum
// 500 characters. It checks that the product made exactly those forms and
// returns the ids it gave, each at its own time from at on.
func lsCreateEdgeFamilies(t *testing.T, pool *pgxpool.Pool, project uuid.UUID, prefix string, owner uuid.UUID, ownerName string, at time.Time) (dotRoot, longChild string) {
	t.Helper()
	ctx := context.Background()
	store := issues.NewStore(pool)
	actor := issues.HumanActor(owner, ownerName)
	create := func(mode string, in issues.CreateIssueInput) string {
		t.Helper()
		in.Type, in.Priority = "task", 2
		dto, err := store.CreateIssue(ctx, project, prefix, mode, in, owner, actor)
		if err != nil {
			t.Fatalf("create %q (parent %v): %v", in.ID, in.ParentID, err)
		}
		return dto.ID
	}
	dotRoot = create("custom", issues.CreateIssueInput{ID: prefix + "-43.", Title: "family root ending with a dot"})
	if dotRoot != prefix+"-43." {
		t.Fatalf("the custom root ending with a dot was created as %q", dotRoot)
	}
	longRoot := create("custom", issues.CreateIssueInput{ID: prefix + "-" + strings.Repeat("a", 500), Title: "family root of 500 characters"})
	if longRoot != prefix+"-"+strings.Repeat("a", 500) {
		t.Fatalf("the root of 500 characters was created as %.60q…", longRoot)
	}
	longChild = create("counter", issues.CreateIssueInput{ParentID: &longRoot, Title: "family child of the longest root"})
	if longChild != longRoot+".1" {
		t.Fatalf("the child of the longest root was created as %.60q…, want the root with .1", longChild)
	}
	// The long root itself stays: every query of these tests names its ids.
	lsSetTimes(t, pool, dotRoot, at, at)
	lsSetTimes(t, pool, longChild, at.Add(time.Minute), at.Add(time.Minute))
	return dotRoot, longChild
}

// TestListIssuesSync_IDs: an issue of each form the id generators make is
// found by ids; repeats count once; a well-formed id that names nothing, an
// issue out of the key's scope and an issue of another project with project
// are absent; the order follows sortBy and order.
func TestListIssuesSync_IDs(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	rg := newResourceRig(t, pool)
	w := seedLSWorld(t, rg, pool)
	hyphen, hp := seedProject(t, pool, w.owner, w.space, "lsyncr")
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
	// 500-character suffix, as the product creates them.
	dotRoot, longChild := lsCreateEdgeFamilies(t, pool, w.p, w.pp, w.owner, w.ownerName, base.Add(time.Hour))
	ids = append(ids, dotRoot, longChild)
	ghost := w.pp + "-999999"
	other := w.qp + "-1"

	named := append(slices.Clone(ids), ids[0], strings.ToUpper(ids[1]), ghost, other)
	query := "ids=" + url.QueryEscape(strings.Join(named, ",")) + "&limit=500"

	got := lsIDs(t, w.get(w.key, query))
	want := append(slices.Clone(ids), other)
	if !slices.Equal(lsSorted(got), lsSorted(want)) {
		t.Errorf("every project: %v, want %v", got, want)
	}
	// Newest change first by default: the family rows in reverse, the Q row
	// (updated after B) sorts by its own time.
	asc := lsIDs(t, w.get(w.key, query+"&order=asc"))
	if !slices.IsSortedFunc(asc, func(a, b string) int { return w.timeOf(pool, t, a).Compare(w.timeOf(pool, t, b)) }) {
		t.Errorf("order=asc: %v is not oldest first", asc)
	}
	desc := lsIDs(t, w.get(w.key, query))
	if !slices.Equal(desc, reversed(asc)) {
		t.Errorf("default order %v, want the reverse of asc %v", desc, asc)
	}

	if got := lsIDs(t, w.get(w.keyP, query)); slices.Contains(got, other) || slices.Contains(got, hprefix+"-7") {
		t.Errorf("key of P: %v lists an issue out of its scope", got)
	}
	if got := lsIDs(t, w.get(w.key, query+"&project="+w.p.String())); slices.Contains(got, other) || slices.Contains(got, hprefix+"-7") {
		t.Errorf("project P: %v lists an issue of another project", got)
	}
}

// timeOf is the stored updated_at of id.
func (w *lsWorld) timeOf(pool *pgxpool.Pool, t *testing.T, id string) time.Time {
	t.Helper()
	var at time.Time
	if err := pool.QueryRow(context.Background(), `SELECT updated_at FROM issues WHERE id = $1`, id).Scan(&at); err != nil {
		t.Fatalf("updated_at of %s: %v", id, err)
	}
	return at
}

func reversed(s []string) []string {
	out := slices.Clone(s)
	slices.Reverse(out)
	return out
}

// TestListIssuesSync_CreatedBy: me and not-me keep their meaning; a
// username (any case) is that user's issues; an unknown one is an empty
// list, but a project out of reach is still 422 first; a user named not-me
// is not selected by name.
func TestListIssuesSync_CreatedBy(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	rg := newResourceRig(t, pool)
	w := seedLSWorld(t, rg, pool)

	for _, m := range w.modes()[:2] {
		mine := w.want(m.project, func(id string) bool { return w.author[id] == w.owner })
		notMine := w.want(m.project, func(id string) bool { return w.author[id] != w.owner })
		for _, tc := range []struct {
			name, value string
			want        []string
		}{
			{"me", "me", mine},
			{"not-me", "not-me", notMine},
			{"own name, upper case", strings.ToUpper(w.ownerName), mine},
			{"other's name", w.otherName, notMine},
			{"unknown name", "nosuchauthor42", []string{}},
		} {
			got := lsSorted(lsIDs(t, w.get(w.key, lsJoin(m.query, "createdBy="+tc.value, "limit=500"))))
			if !slices.Equal(got, tc.want) {
				t.Errorf("%s, createdBy %s: %v, want %v", m.name, tc.name, got, tc.want)
			}
		}
	}

	// A user named not-me: the selector wins.
	named, _ := testsupport.SeedUser(t, pool, "user")
	if _, err := pool.Exec(context.Background(), `UPDATE users SET username = 'not-me' WHERE id = $1`, named); err != nil {
		t.Fatalf("name a user not-me: %v", err)
	}
	byNamed := testsupport.SeedIssue(t, pool, w.p, named, w.pp+"-77", "by the user named not-me", "open", 2)
	// The username not-me is one value for the whole database, so the user
	// must not outlive the test. issues.created_by is ON DELETE RESTRICT and
	// the project's cleanup, which reaps this issue, runs after the user's
	// (cleanups run last-registered first): the user's delete would fail and
	// leave not-me taken for the next run on the same database. Registered
	// after the user's cleanup, this one runs before it.
	t.Cleanup(func() {
		if _, err := pool.Exec(context.Background(), `DELETE FROM issues WHERE id = $1`, byNamed); err != nil {
			t.Errorf("cleanup: delete %s, the issue of the user named not-me: %v", byNamed, err)
		}
	})
	got := lsIDs(t, w.get(w.key, "project="+w.p.String()+"&createdBy=not-me&limit=500"))
	if !slices.Contains(got, w.pp+"-3") || !slices.Contains(got, w.pp+"-77") {
		t.Errorf("createdBy=not-me: %v, want every issue the caller did not create, not that user's alone", got)
	}
	// Another spelling of a selector is refused before any user is looked
	// up: it neither selects the caller nor names the user called not-me,
	// in the list and in the count.
	for _, v := range []string{"NOT-ME", "Not-Me", "not-ME", "ME", "Me"} {
		for _, op := range []struct{ name, path string }{
			{"listIssues", "/api/v1/issues?"},
			{"countIssues", "/api/v1/issues/count?"},
		} {
			c := w.rg.rest(w.key, http.MethodGet, op.path+"project="+w.p.String()+"&createdBy="+v, nil, nil)
			name := op.name + " createdBy=" + v
			wantProblem(t, name, c, http.StatusBadRequest, "validation_error")
			wantField(t, name, c, "createdBy")
		}
	}

	c := w.get(w.key, "project="+uuid.NewString()+"&createdBy=nosuchauthor42")
	wantProblem(t, "unreachable project, unknown author", c, http.StatusUnprocessableEntity, "project_not_found")
	if got := lsIDs(t, w.get(w.key, "project="+w.p.String()+"&createdBy=nosuchauthor42")); len(got) != 0 {
		t.Errorf("reachable project, unknown author: %v, want an empty list", got)
	}
}

// lsLegacyCursor is a list cursor of the form issued before the sort pair:
// t and i alone.
func lsLegacyCursor(at time.Time, id string) string {
	b, _ := json.Marshal(struct {
		T time.Time `json:"t"`
		I string    `json:"i"`
	}{at.UTC(), id})
	return base64.RawURLEncoding.EncodeToString(b)
}

// lsNext is the nextCursor of a 200 list answer.
func lsNext(t *testing.T, c restCall) string {
	t.Helper()
	if c.status != http.StatusOK {
		t.Fatalf("list: %d %.400s", c.status, c.body)
	}
	s, _ := c.json(t)["nextCursor"].(string)
	return s
}

// TestListIssuesSync_CursorPair: with project and without, in both
// directions, a cursor of the request's pair continues, a cursor of another
// pair is 400, and a cursor issued before the pair continues only the
// descending walk. A full ascending walk over ties lists each issue once. A
// search continues after a semantic row by the cursor it issued and by the
// same position in the form search cursors had, without the pair check.
func TestListIssuesSync_CursorPair(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	embedder := &switchEmbedder{}
	rg := newResourceRigWith(t, pool, rigStorage{}, embedder)
	w := seedLSWorld(t, rg, pool)

	for _, m := range w.modes()[:2] {
		for _, order := range []string{"asc", "desc"} {
			name := m.name + "/" + order
			t.Run(name, func(t *testing.T) {
				base := lsJoin(m.query, "limit=1")
				first := w.get(w.key, lsJoin(base, "order="+order))
				next := lsNext(t, first)
				pos, err := issues.DecodeCursorPosition(next)
				if err != nil || !pos.HasPair {
					t.Fatalf("the cursor %q: %+v, %v; want one with its pair", next, pos, err)
				}
				cur := func(c string) string { return "cursor=" + url.QueryEscape(c) }
				if c := w.get(w.key, lsJoin(base, "order="+order, cur(next))); c.status != http.StatusOK {
					t.Errorf("same pair: %d %s, want 200", c.status, c.body)
				}
				flip := map[string]string{"asc": "desc", "desc": "asc"}[order]
				wantProblem(t, "other order", w.get(w.key, lsJoin(base, "order="+flip, cur(next))),
					http.StatusBadRequest, "validation_error")
				wantProblem(t, "other column", w.get(w.key, lsJoin(base, "order="+order, "sortBy=created", cur(next))),
					http.StatusBadRequest, "validation_error")
				legacy := lsLegacyCursor(pos.Time, pos.ID)
				c := w.get(w.key, lsJoin(base, "order="+order, cur(legacy)))
				if order == "desc" {
					if c.status != http.StatusOK {
						t.Errorf("legacy cursor with desc: %d %s, want 200", c.status, c.body)
					}
					if d := w.get(w.key, lsJoin(base, cur(legacy))); d.status != http.StatusOK {
						t.Errorf("legacy cursor with the default order: %d %s, want 200", d.status, d.body)
					}
				} else {
					wantProblem(t, "legacy cursor with asc", c, http.StatusBadRequest, "validation_error")
				}
			})
		}
		t.Run(m.name+"/full ascending walk", func(t *testing.T) {
			var seen []string
			query := lsJoin(m.query, "order=asc", "limit=1")
			c := w.get(w.key, query)
			for i := 0; i < 50; i++ {
				seen = append(seen, lsIDs(t, c)...)
				next := lsNext(t, c)
				if next == "" {
					break
				}
				c = w.get(w.key, lsJoin(query, "cursor="+url.QueryEscape(next)))
			}
			want := w.want(m.project, func(string) bool { return true })
			if !slices.Equal(lsSorted(seen), want) {
				t.Errorf("the walk %v, want each of %v once", seen, want)
			}
			if !slices.IsSortedFunc(seen, func(a, b string) int { return w.upd[a].Compare(w.upd[b]) }) {
				t.Errorf("the walk %v is not oldest first", seen)
			}
		})
	}

	t.Run("search after a semantic row", func(t *testing.T) {
		unit := "[1" + strings.Repeat(",0", 1023) + "]"
		for n := 10; n <= 12; n++ {
			id := fmt.Sprintf("%s-%d", w.pp, n)
			testsupport.SeedIssue(t, pool, w.p, w.owner, id, "unrelated wording "+fmt.Sprint(n), "open", 2)
			if _, err := pool.Exec(context.Background(), `UPDATE issues SET embedding = $1::halfvec WHERE id = $2`, unit, id); err != nil {
				t.Fatalf("seed embedding: %v", err)
			}
		}
		// The six full-text rows, then the first semantic row.
		first := w.get(w.key, "q="+w.word+"&limit=7")
		next := lsNext(t, first)
		raw, err := base64.RawURLEncoding.DecodeString(next)
		if err != nil {
			t.Fatalf("cursor: %v", err)
		}
		var p map[string]any
		if err := json.Unmarshal(raw, &p); err != nil || p["s"] != true {
			t.Fatalf("the cursor %s is not after a semantic row", raw)
		}
		// The same position written field by field, as search cursors were
		// written before the pair existed.
		old, _ := json.Marshal(map[string]any{"t": p["t"], "i": p["i"], "m": p["m"], "k": p["k"], "s": true})
		byNew := lsIDs(t, w.get(w.key, "q="+w.word+"&limit=50&cursor="+url.QueryEscape(next)))
		byOld := lsIDs(t, w.get(w.key, "q="+w.word+"&limit=50&cursor="+url.QueryEscape(base64.RawURLEncoding.EncodeToString(old))))
		if len(byNew) == 0 || !slices.Equal(byNew, byOld) {
			t.Errorf("after the semantic row: by the issued cursor %v, by the old form %v; want the same rows", byNew, byOld)
		}
	})
}

// TestListIssuesSync_ObjectFilters: parentId without project reaches only
// through the key's scope; with project the child is listed even when its
// parent in another project is out of scope; an unknown space is an empty
// list; a project out of reach is 422.
func TestListIssuesSync_ObjectFilters(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	rg := newResourceRig(t, pool)
	w := seedLSWorld(t, rg, pool)
	parent, child := w.qp+"-1", w.pp+"-1"
	testsupport.SeedDep(t, pool, child, parent, "parent-child", w.owner)

	if got := lsIDs(t, w.get(w.keyP, "parentId="+parent)); len(got) != 0 {
		t.Errorf("parentId out of the key's scope, without project: %v, want an empty list", got)
	}
	if got := lsIDs(t, w.get(w.key, "parentId="+parent)); !slices.Equal(got, []string{child}) {
		t.Errorf("parentId within reach, without project: %v, want [%s]", got, child)
	}
	if got := lsIDs(t, w.get(w.keyP, "project="+w.p.String()+"&parentId="+parent)); !slices.Equal(got, []string{child}) {
		t.Errorf("with project, parent out of the key's scope: %v, want the visible child [%s]", got, child)
	}
	if got := lsIDs(t, w.get(w.key, "space=zzzzzzzz")); len(got) != 0 {
		t.Errorf("unknown space: %v, want an empty list", got)
	}
	wantProblem(t, "project out of reach", w.get(w.key, "project="+uuid.NewString()), http.StatusUnprocessableEntity, "project_not_found")
}

// TestListIssuesSync_WritesOfEveryChannel: a write confirmed to its client
// — through the public API, the MCP tool, the internal API of the web UI
// and a finished import — is in the very next listIssues without q whose
// updatedSince is not later than its updatedAt.
func TestListIssuesSync_WritesOfEveryChannel(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	rg := newResourceRig(t, pool)
	w := seedLSWorld(t, rg, pool)
	writer := projectsKey(t, pool, w.owner, apikeys.LevelWrite)

	// The row's updatedAt as the next list without q reads it, by id.
	listedSince := func(t *testing.T, id string, since time.Time) bool {
		t.Helper()
		got := lsIDs(t, w.get(w.key, "ids="+url.QueryEscape(id)+"&updatedSince="+url.QueryEscape(since.Format(time.RFC3339Nano))))
		return slices.Contains(got, id)
	}
	updatedAt := func(t *testing.T, id string) time.Time { return w.timeOf(pool, t, id) }

	t.Run("public API", func(t *testing.T) {
		id := w.pp + "-1"
		c := rg.rest(writer, http.MethodPatch, "/api/v1/issues/"+id, map[string]any{"labelsAdd": []string{"rest-sync"}},
			map[string]string{"If-Match": `"1"`})
		if c.status/100 != 2 {
			t.Fatalf("updateIssue: %d %s", c.status, c.body)
		}
		if at := updatedAt(t, id); !at.After(w.upd[id]) || !listedSince(t, id, at) {
			t.Errorf("after the REST write (updatedAt %v): not listed updated since it", at)
		}
	})
	t.Run("MCP", func(t *testing.T) {
		id := w.pp + "-2"
		a := rg.tool(writer, "skein_update", map[string]any{"id": id, "expectedVersion": 1, "labelsAdd": []string{"mcp-sync"}})
		if a.code != "" {
			t.Fatalf("skein_update: %s", a.text)
		}
		if at := updatedAt(t, id); !at.After(w.upd[id]) || !listedSince(t, id, at) {
			t.Errorf("after the MCP write (updatedAt %v): not listed updated since it", at)
		}
	})
	t.Run("internal API", func(t *testing.T) {
		id := w.pp + "-4"
		h := handler.NewIssuesHandler(pool, projects.NewStore(pool), dependencies.NewStore(pool))
		r := chi.NewRouter()
		r.Post("/ui/v1/projects/{projectID}/issues/{issueID}/labels", h.AddLabel)
		body, _ := json.Marshal(map[string]any{"label": "ui-sync"})
		req := httptest.NewRequest(http.MethodPost, "/ui/v1/projects/"+w.p.String()+"/issues/"+id+"/labels", strings.NewReader(string(body)))
		req.Header.Set("Content-Type", "application/json")
		req = req.WithContext(auth.WithUserRole(auth.WithUserID(req.Context(), w.owner), "user"))
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if rec.Code/100 != 2 {
			t.Fatalf("internal add label: %d %s", rec.Code, rec.Body.String())
		}
		if at := updatedAt(t, id); !at.After(w.upd[id]) || !listedSince(t, id, at) {
			t.Errorf("after the internal API write (updatedAt %v): not listed updated since it", at)
		}
	})
	t.Run("import", func(t *testing.T) {
		ir := newImportRig(t)
		// The lower bound comes from the clock that writes updated_at: the
		// database's, read before the import starts.
		var started time.Time
		if err := ir.pool.QueryRow(context.Background(), `SELECT now()`).Scan(&started); err != nil {
			t.Fatalf("read the database clock: %v", err)
		}
		done := ir.multipartImport(ir.key, nil, ir.manifest("sync-channel", []string{impItem("a", "")}, nil))
		a := decodeImp(t, done)
		if done.status != http.StatusOK || len(a.Items) != 1 {
			t.Fatalf("import: %d %s; want 200 succeeded with one item", done.status, done.body)
		}
		id := a.Items[0].ID
		at := w.timeOf(ir.pool, t, id)
		if at.Before(started) {
			t.Fatalf("the imported issue's updatedAt %v is before the import started", at)
		}
		c := ir.send(ir.key, http.MethodGet, "/api/v1/issues?ids="+url.QueryEscape(id)+"&updatedSince="+
			url.QueryEscape(at.Format(time.RFC3339Nano)), "", nil, nil)
		if got := lsIDs(t, c); !slices.Equal(got, []string{id}) {
			t.Errorf("after the import (updatedAt %v): %v, want [%s]", at, got, id)
		}
	})
}

// TestListIssuesSync_OpenAPI: the document served by getOpenApi declares the
// new parameters of listIssues.
func TestListIssuesSync_OpenAPI(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	rg := newResourceRig(t, pool)
	c := rg.rest("", http.MethodGet, "/api/v1/openapi.json", nil, nil)
	if c.status != http.StatusOK {
		t.Fatalf("getOpenApi: %d %.300s", c.status, c.body)
	}
	var doc struct {
		Paths map[string]map[string]struct {
			Parameters []struct {
				Name    string         `json:"name"`
				In      string         `json:"in"`
				Explode *bool          `json:"explode"`
				Schema  map[string]any `json:"schema"`
			} `json:"parameters"`
		} `json:"paths"`
	}
	if err := json.Unmarshal(c.body, &doc); err != nil {
		t.Fatalf("the document: %v", err)
	}
	params := map[string]map[string]any{}
	explode := map[string]*bool{}
	for _, p := range doc.Paths["/api/v1/issues"]["get"].Parameters {
		params[p.Name], explode[p.Name] = p.Schema, p.Explode
	}
	for _, name := range []string{"updatedSince", "updatedBefore", "createdSince", "createdBefore"} {
		if s := params[name]; s == nil || s["type"] != "string" || s["format"] != "date-time" {
			t.Errorf("%s: %v, want a date-time string", name, s)
		}
	}
	if s := params["order"]; s == nil || s["default"] != "desc" || fmt.Sprint(s["enum"]) != "[asc desc]" {
		t.Errorf("order: %v, want enum asc, desc with default desc", s)
	}
	if s := params["ids"]; s == nil || s["type"] != "array" || s["maxItems"] != float64(100) || explode["ids"] == nil || *explode["ids"] {
		t.Errorf("ids: %v (explode %v), want a comma-separated array of at most 100", s, explode["ids"])
	}
	if s := params["createdBy"]; s == nil || s["type"] != "string" {
		t.Errorf("createdBy: %v, want a string", s)
	}
}

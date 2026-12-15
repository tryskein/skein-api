package publicapi_test

// watchers_test.go — listIssueWatchers and listProjectWatchers (row 98):
// the list envelope {items, nextCursor, hasMore}; limit 1..100, 50 by
// default, refused outside; a pass by cursor gives the list the web UI
// shows to the same user; a cursor of another list, or a broken one, is
// refused; an object out of visibility or out of the key's scope is
// missing, while the key's scope never narrows the watchers of an object
// within reach; each watcher carries its person marks; fields projects the
// items; the statements of a page do not grow with the watchers.

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"skein-api/internal/apikeys"
	"skein-api/internal/notifications"
	"skein-api/internal/testsupport"
)

// watchersWorld is a reader who is a member of a and x, an owner's project
// h the reader does not see, and one issue in each.
type watchersWorld struct {
	t             *testing.T
	pool          *pgxpool.Pool
	owner, reader uuid.UUID
	a, x, h       uuid.UUID
	a1, x1, h1    string
	key           string
}

func newWatchersWorld(t *testing.T, pool *pgxpool.Pool) *watchersWorld {
	t.Helper()
	w := &watchersWorld{t: t, pool: pool}
	w.owner, _ = testsupport.SeedUser(t, pool, "user")
	w.reader, _ = testsupport.SeedUser(t, pool, "user")
	var aPre, xPre, hPre string
	w.a, aPre = testsupport.SeedProject(t, pool, w.owner, "wta")
	w.x, xPre = testsupport.SeedProject(t, pool, w.owner, "wtx")
	w.h, hPre = testsupport.SeedProject(t, pool, w.owner, "wth")
	testsupport.AddProjectMember(t, pool, w.a, w.reader, "member")
	testsupport.AddProjectMember(t, pool, w.x, w.reader, "member")
	w.a1 = testsupport.SeedIssue(t, pool, w.a, w.owner, aPre+"-1", "watched", "open", 2)
	w.x1 = testsupport.SeedIssue(t, pool, w.x, w.owner, xPre+"-1", "other", "open", 2)
	w.h1 = testsupport.SeedIssue(t, pool, w.h, w.owner, hPre+"-1", "hidden", "open", 2)
	w.key = projectsKey(t, pool, w.reader, apikeys.LevelRead)
	return w
}

// watch makes n fresh users watch the issue and the project, three by three
// at the same moment, and returns them.
func (w *watchersWorld) watch(issue string, project uuid.UUID, n int) []uuid.UUID {
	w.t.Helper()
	base := time.Date(2026, 4, 1, 9, 0, 0, 0, time.UTC)
	out := make([]uuid.UUID, 0, n)
	for i := range n {
		u, _ := testsupport.SeedUser(w.t, w.pool, "user")
		w.subscribe(issue, project, u, base.Add(time.Duration(i/3)*time.Second))
		out = append(out, u)
	}
	return out
}

// subscribe makes u watch the issue and the project since at.
func (w *watchersWorld) subscribe(issue string, project uuid.UUID, u uuid.UUID, at time.Time) {
	w.t.Helper()
	ctx := context.Background()
	if _, err := w.pool.Exec(ctx, `INSERT INTO issue_watchers (issue_id, user_id, reasons, since) VALUES ($1, $2, ARRAY['manual']::text[], $3)`,
		issue, u, at); err != nil {
		w.t.Fatalf("watch the issue: %v", err)
	}
	if _, err := w.pool.Exec(ctx, `INSERT INTO project_watchers (project_id, user_id, reasons, since) VALUES ($1, $2, ARRAY['manual']::text[], $3)`,
		project, u, at); err != nil {
		w.t.Fatalf("watch the project: %v", err)
	}
}

func (w *watchersWorld) issuePath(id string) string { return "/api/v1/issues/" + id + "/watchers" }

func (w *watchersWorld) projectPath(id uuid.UUID) string {
	return "/api/v1/projects/" + id.String() + "/watchers"
}

// watcherItem is one item of a page, its marks included.
type watcherItem struct {
	UserID    uuid.UUID `json:"userId"`
	Reasons   []string  `json:"reasons"`
	Since     time.Time `json:"since"`
	Departed  bool      `json:"departed"`
	Deleted   bool      `json:"deleted"`
	Pseudonym *string   `json:"pseudonym"`
}

// watcherPage reads a 200 page: its items, nextCursor and hasMore, after
// checking the members of the envelope.
func watcherPage(t *testing.T, c restCall) ([]watcherItem, *string, bool) {
	t.Helper()
	if c.status != http.StatusOK {
		t.Fatalf("watchers: %d %s, want 200", c.status, c.body)
	}
	var env map[string]json.RawMessage
	if err := json.Unmarshal(c.body, &env); err != nil {
		t.Fatalf("not an object: %s", c.body)
	}
	if got := slices.Sorted(maps.Keys(env)); !slices.Equal(got, []string{"hasMore", "items", "nextCursor"}) {
		t.Fatalf("envelope members %v, want [hasMore items nextCursor]", got)
	}
	var page struct {
		Items      []watcherItem `json:"items"`
		NextCursor *string       `json:"nextCursor"`
		HasMore    bool          `json:"hasMore"`
	}
	if err := json.Unmarshal(c.body, &page); err != nil {
		t.Fatalf("not a page: %s", c.body)
	}
	if page.HasMore != (page.NextCursor != nil) {
		t.Fatalf("hasMore %v with nextCursor %v", page.HasMore, page.NextCursor)
	}
	return page.Items, page.NextCursor, page.HasMore
}

// pass reads every page of path at limit with key.
func pass(t *testing.T, rg *resourceRig, key, path string, limit int) []watcherItem {
	t.Helper()
	var out []watcherItem
	q := fmt.Sprintf("?limit=%d", limit)
	for pages := 0; ; pages++ {
		if pages > 100 {
			t.Fatal("the pages do not end")
		}
		items, next, more := watcherPage(t, rg.rest(key, http.MethodGet, path+q, nil, nil))
		out = append(out, items...)
		if !more {
			return out
		}
		q = fmt.Sprintf("?limit=%d&cursor=%s", limit, url.QueryEscape(*next))
	}
}

// watcherIDs are the user ids of items, in order.
func watcherIDs(items []watcherItem) []uuid.UUID {
	out := make([]uuid.UUID, 0, len(items))
	for _, it := range items {
		out = append(out, it.UserID)
	}
	return out
}

// TestListWatchers_DefaultLimitAndRange — row 98: without limit a list of
// more than 50 watchers answers exactly 50 and hasMore; limit 0 and 101 are
// refused.
func TestListWatchers_DefaultLimitAndRange(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	rg := newResourceRig(t, pool)
	w := newWatchersWorld(t, pool)
	w.watch(w.a1, w.a, 51)
	for _, path := range []string{w.issuePath(w.a1), w.projectPath(w.a)} {
		items, next, more := watcherPage(t, rg.rest(w.key, http.MethodGet, path, nil, nil))
		if len(items) != 50 || !more || next == nil {
			t.Errorf("%s: %d items, hasMore %v, want 50 and true", path, len(items), more)
		}
		for _, q := range []string{"limit=0", "limit=101"} {
			wantProblem(t, path+"?"+q, rg.rest(w.key, http.MethodGet, path+"?"+q, nil, nil), http.StatusBadRequest, "validation_error")
		}
	}
}

// TestListWatchers_PassEqualsTheUIList — row 98: a pass by cursor, at a
// page size that splits watchers of one moment, gives every watcher of the
// list the web UI shows once, ordered by since and then user id, with the
// reasons of a seeded subscription.
func TestListWatchers_PassEqualsTheUIList(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	rg := newResourceRig(t, pool)
	w := newWatchersWorld(t, pool)
	known := w.watch(w.a1, w.a, 11)[0]
	// One subscription with several reasons, checked against what was
	// seeded rather than against the web UI list, which reads the same
	// statement.
	if _, err := pool.Exec(context.Background(), `UPDATE issue_watchers SET reasons = ARRAY['creator', 'manual']::text[] WHERE issue_id = $1 AND user_id = $2`,
		w.a1, known); err != nil {
		t.Fatalf("set the reasons of a subscription: %v", err)
	}
	store := notifications.NewStore(pool)
	issueUI, err := store.ListIssueWatchers(context.Background(), w.a1)
	if err != nil {
		t.Fatalf("ListIssueWatchers: %v", err)
	}
	projectUI, err := store.ListProjectWatchers(context.Background(), w.a)
	if err != nil {
		t.Fatalf("ListProjectWatchers: %v", err)
	}
	for _, c := range []struct {
		path    string
		ui      []notifications.WatcherDTO
		reasons []string
	}{
		{w.issuePath(w.a1), issueUI, []string{"creator", "manual"}},
		{w.projectPath(w.a), projectUI, []string{"manual"}},
	} {
		got := pass(t, rg, w.key, c.path, 2)
		if len(got) != len(c.ui) || len(got) != 11 {
			t.Fatalf("%s: %d watchers over the pages, the UI lists %d, want 11", c.path, len(got), len(c.ui))
		}
		i := slices.IndexFunc(got, func(it watcherItem) bool { return it.UserID == known })
		if i < 0 || !slices.Equal(slices.Sorted(slices.Values(got[i].Reasons)), c.reasons) {
			t.Errorf("%s: the seeded subscription of %s is missing or has other reasons than %v: %+v", c.path, known, c.reasons, got)
		}
		uiIDs := make([]uuid.UUID, 0, len(c.ui))
		for _, u := range c.ui {
			uiIDs = append(uiIDs, u.UserID)
		}
		gotIDs := watcherIDs(got)
		if !slices.Equal(slices.SortedFunc(slices.Values(gotIDs), uuidCompare), slices.SortedFunc(slices.Values(uiIDs), uuidCompare)) {
			t.Errorf("%s: the pass %v is not the UI list %v", c.path, gotIDs, uiIDs)
		}
		for i := 1; i < len(got); i++ {
			prev, cur := got[i-1], got[i]
			if prev.Since.After(cur.Since) || (prev.Since.Equal(cur.Since) && uuidCompare(prev.UserID, cur.UserID) >= 0) {
				t.Errorf("%s: watcher %d (%s %s) after %s %s", c.path, i, cur.Since, cur.UserID, prev.Since, prev.UserID)
			}
		}
	}
}

func uuidCompare(a, b uuid.UUID) int {
	for i := range a {
		if a[i] != b[i] {
			if a[i] < b[i] {
				return -1
			}
			return 1
		}
	}
	return 0
}

// TestListWatchers_ForeignAndBrokenCursor — row 98: the cursor of another
// issue's or project's list, and a cursor this API did not issue, are 400.
func TestListWatchers_ForeignAndBrokenCursor(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	rg := newResourceRig(t, pool)
	w := newWatchersWorld(t, pool)
	w.watch(w.a1, w.a, 3)
	w.watch(w.x1, w.x, 3)
	cursorOf := func(path string) string {
		_, next, more := watcherPage(t, rg.rest(w.key, http.MethodGet, path+"?limit=1", nil, nil))
		if !more {
			t.Fatalf("%s: one page holds every watcher", path)
		}
		return *next
	}
	issueCur, projectCur := cursorOf(w.issuePath(w.a1)), cursorOf(w.projectPath(w.a))
	for _, c := range []struct{ name, path, cursor string }{
		{"another issue's cursor", w.issuePath(w.x1), issueCur},
		{"a project cursor on an issue", w.issuePath(w.a1), projectCur},
		{"another project's cursor", w.projectPath(w.x), projectCur},
		{"an issue cursor on a project", w.projectPath(w.a), issueCur},
		{"a broken cursor", w.issuePath(w.a1), "x"},
	} {
		t.Run(c.name, func(t *testing.T) {
			wantProblem(t, c.name, rg.rest(w.key, http.MethodGet, c.path+"?cursor="+url.QueryEscape(c.cursor), nil, nil),
				http.StatusBadRequest, "validation_error")
		})
	}
	// The list's own cursor continues it.
	if c := rg.rest(w.key, http.MethodGet, w.issuePath(w.a1)+"?cursor="+url.QueryEscape(issueCur), nil, nil); c.status != http.StatusOK {
		t.Errorf("the list's own cursor: %d %s", c.status, c.body)
	}
}

// TestListWatchers_NotFoundAndScope — row 98: an object out of visibility
// or out of the key's scope is missing; the key's scope does not narrow the
// watchers of an object within reach, a watcher out of the key's scope
// included.
func TestListWatchers_NotFoundAndScope(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	rg := newResourceRig(t, pool)
	w := newWatchersWorld(t, pool)
	w.watch(w.a1, w.a, 2)
	// A watcher who belongs to x only.
	only, _ := testsupport.SeedUser(t, pool, "user")
	testsupport.AddProjectMember(t, pool, w.x, only, "member")
	w.subscribe(w.a1, w.a, only, time.Date(2026, 4, 2, 9, 0, 0, 0, time.UTC))
	scoped := projectsKey(t, pool, w.reader, apikeys.LevelRead, w.a)
	for _, c := range []struct{ name, key, path, code string }{
		{"issue out of visibility", w.key, w.issuePath(w.h1), "issue_not_found"},
		{"issue out of scope", scoped, w.issuePath(w.x1), "issue_not_found"},
		{"project out of visibility", w.key, w.projectPath(w.h), "project_not_found"},
		{"project out of scope", scoped, w.projectPath(w.x), "project_not_found"},
	} {
		t.Run(c.name, func(t *testing.T) {
			wantProblem(t, c.name, rg.rest(c.key, http.MethodGet, c.path, nil, nil), http.StatusNotFound, c.code)
		})
	}
	for _, path := range []string{w.issuePath(w.a1), w.projectPath(w.a)} {
		all := watcherIDs(pass(t, rg, w.key, path, 100))
		narrow := watcherIDs(pass(t, rg, scoped, path, 100))
		if !slices.Equal(all, narrow) || len(all) != 3 || !slices.Contains(narrow, only) {
			t.Errorf("%s: the scoped key lists %v, the key of all %v; want the same three with %s", path, narrow, all, only)
		}
	}
}

// TestListWatchers_PersonMarks — row 98: a watcher out of the project's
// space is departed; a deleted account is deleted with its pseudonym.
func TestListWatchers_PersonMarks(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	rg := newResourceRig(t, pool)
	w := newWatchersWorld(t, pool)
	at := time.Date(2026, 4, 3, 9, 0, 0, 0, time.UTC)
	outsider, _ := testsupport.SeedUser(t, pool, "user")
	gone, _ := testsupport.SeedUser(t, pool, "user")
	w.subscribe(w.a1, w.a, outsider, at)
	w.subscribe(w.a1, w.a, gone, at)
	var pseudonym string
	if err := pool.QueryRow(context.Background(), `
UPDATE users SET deleted_at = now(), pseudonym = 'deleted-' || substr(md5(id::text), 1, 8) WHERE id = $1 RETURNING pseudonym`, gone).Scan(&pseudonym); err != nil {
		t.Fatalf("delete an account: %v", err)
	}
	for _, path := range []string{w.issuePath(w.a1), w.projectPath(w.a)} {
		items := pass(t, rg, w.key, path, 100)
		byID := map[uuid.UUID]watcherItem{}
		for _, it := range items {
			byID[it.UserID] = it
		}
		if o, ok := byID[outsider]; !ok || !o.Departed || o.Deleted {
			t.Errorf("%s: the outsider %+v, want departed", path, o)
		}
		if g, ok := byID[gone]; !ok || !g.Deleted || g.Pseudonym == nil || *g.Pseudonym != pseudonym {
			t.Errorf("%s: the deleted account %+v, want deleted with pseudonym %s", path, g, pseudonym)
		}
	}
}

// TestListWatchers_Fields — row 98: fields projects the items and keeps
// nextCursor and hasMore.
func TestListWatchers_Fields(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	rg := newResourceRig(t, pool)
	w := newWatchersWorld(t, pool)
	w.watch(w.a1, w.a, 3)
	for _, path := range []string{w.issuePath(w.a1), w.projectPath(w.a)} {
		c := rg.rest(w.key, http.MethodGet, path+"?limit=2&fields=userId", nil, nil)
		items, _, more := watcherPage(t, c)
		if len(items) != 2 || !more {
			t.Fatalf("%s: %d items, hasMore %v", path, len(items), more)
		}
		var raw struct {
			Items []map[string]json.RawMessage `json:"items"`
		}
		if err := json.Unmarshal(c.body, &raw); err != nil {
			t.Fatalf("not a page: %s", c.body)
		}
		for _, it := range raw.Items {
			if got := slices.Sorted(maps.Keys(it)); !slices.Equal(got, []string{"userId"}) {
				t.Errorf("%s: item members %v, want [userId]", path, got)
			}
		}
	}
}

// TestListWatchers_StatementsDoNotGrow — row 98: one page runs the same
// number of SQL statements at 5 and at 50 watchers.
func TestListWatchers_StatementsDoNotGrow(t *testing.T) {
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
	count := func(n int, project bool) int {
		w := newWatchersWorld(t, pool)
		w.watch(w.a1, w.a, n)
		path := w.issuePath(w.a1)
		if project {
			path = w.projectPath(w.a)
		}
		counter.mu.Lock()
		counter.n = 0
		counter.mu.Unlock()
		items, _, _ := watcherPage(t, rg.rest(w.key, http.MethodGet, path+"?limit=100", nil, nil))
		if len(items) != n {
			t.Fatalf("%d watchers, want %d", len(items), n)
		}
		counter.mu.Lock()
		defer counter.mu.Unlock()
		return counter.n
	}
	for _, project := range []bool{false, true} {
		five := count(5, project)
		if five == 0 {
			t.Fatal("no statement counted: the tracer does not see the request")
		}
		if fifty := count(50, project); fifty != five {
			t.Errorf("project %v: statements %d at 5 watchers, %d at 50", project, five, fifty)
		}
	}
}

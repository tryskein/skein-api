package publicapi_test

// activity_test.go — the history operations over REST
// (listIssueActivity, listProjectActivity, listMyActivity): the envelope,
// limit, the cursor bound to its feed, the 404 of an object out of reach, a
// full walk, the key's scope, a statement count that does not grow with the
// page, and fields= projecting records already masked.
//
// The world: the reader R is a member of projects A and X, not of H; the
// owner O of the projects is visible to R through the shared space; ghost
// shares no space with R. Issue a1 of A has a creation naming ghost as
// assignee and acceptedBy, a claim from ghost to O, a change of assignee to
// ghost, a link to x1 of X by O, a link to a2 by ghost (actor and creator),
// and an incoming link from h1 of H created by ghost and removed by O.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"skein-api/internal/apikeys"
	"skein-api/internal/publicapi"
	"skein-api/internal/testsupport"
)

// The contract literals of the history (the spec), not the constants of the
// code under test.
const (
	histHidden = "<hidden>"
)

type histWorld struct {
	rg                          *resourceRig
	pool                        *pgxpool.Pool
	owner, reader, ghost        uuid.UUID
	ownerName, ghostName        string
	a, x, h                     uuid.UUID
	aPre, xPre, hPre            string
	a1, a2, x1, h1              string
	key                         string // read key of R, scope all
	keyID                       uuid.UUID
	created, claimed, updated   int64
	linkOut, linkGhost          int64
	linkInCreated, linkInRemove int64
	eventOfX                    int64
}

// histEvent writes an event as the product's writers shape it and returns
// its id; the row is removed at cleanup.
func histEvent(t *testing.T, pool *pgxpool.Pool, actor uuid.UUID, actorName, typ, entityType, entityID string, project uuid.UUID, oldData, newData, payload any) int64 {
	t.Helper()
	enc := func(v any) []byte {
		if v == nil {
			return nil
		}
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		return b
	}
	p := enc(payload)
	if p == nil {
		p = []byte(`{}`)
	}
	var id int64
	if err := pool.QueryRow(context.Background(), `
INSERT INTO events (occurred_at, type, actor, actor_user_id, actor_type, entity_type, entity_id, project_id, old_data, new_data, payload)
VALUES (now(), $1, $2, $3, 'human', $4, $5, $6, $7::jsonb, $8::jsonb, $9::jsonb) RETURNING id`,
		typ, actorName, actor, entityType, entityID, project, enc(oldData), enc(newData), p).Scan(&id); err != nil {
		t.Fatalf("seed %s: %v", typ, err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM events WHERE id = $1`, id) })
	return id
}

func histLink(from, to string, fromP, toP uuid.UUID, by uuid.UUID) map[string]any {
	return map[string]any{"fromId": from, "toId": to, "type": "blocks", "metadata": map[string]any{"note": "kept"},
		"createdBy": by.String(), "version": 1, "createdAt": "2030-01-01T00:00:00Z",
		"fromProjectId": fromP.String(), "toProjectId": toP.String()}
}

func newHistWorld(t *testing.T, pool *pgxpool.Pool, rg *resourceRig) *histWorld {
	t.Helper()
	w := &histWorld{rg: rg, pool: pool}
	w.owner, w.ownerName = testsupport.SeedUser(t, pool, "user")
	w.reader, _ = testsupport.SeedUser(t, pool, "user")
	w.ghost, w.ghostName = testsupport.SeedUser(t, pool, "user")
	w.a, w.aPre = testsupport.SeedProject(t, pool, w.owner, "hsa")
	w.x, w.xPre = testsupport.SeedProject(t, pool, w.owner, "hsx")
	w.h, w.hPre = testsupport.SeedProject(t, pool, w.owner, "hsh")
	testsupport.AddProjectMember(t, pool, w.a, w.reader, "member")
	testsupport.AddProjectMember(t, pool, w.x, w.reader, "member")
	w.a1 = testsupport.SeedIssue(t, pool, w.a, w.owner, w.aPre+"-1", "history issue", "open", 2)
	w.a2 = testsupport.SeedIssue(t, pool, w.a, w.owner, w.aPre+"-2", "a sibling", "open", 2)
	w.x1 = testsupport.SeedIssue(t, pool, w.x, w.owner, w.xPre+"-1", "other project", "open", 2)
	w.h1 = testsupport.SeedIssue(t, pool, w.h, w.owner, w.hPre+"-1", "hidden project", "open", 2)
	w.key, w.keyID = mintKey(t, pool, w.reader, apikeys.Grant{Level: apikeys.LevelRead, Scope: apikeys.Scope{Mode: apikeys.ScopeAll}})

	ev := func(actor uuid.UUID, name, typ, et, eid string, p uuid.UUID, o, n, pl any) int64 {
		return histEvent(t, pool, actor, name, typ, et, eid, p, o, n, pl)
	}
	w.created = ev(w.owner, w.ownerName, "issue.created", "issue", w.a1, w.a, nil,
		map[string]any{"id": w.a1, "projectId": w.a.String(), "title": "history issue", "assignee": w.ghostName, "acceptedBy": w.ghost.String()}, nil)
	w.claimed = ev(w.owner, w.ownerName, "issue.claimed", "issue", w.a1, w.a,
		map[string]any{"assignee": w.ghostName, "lockedBy": nil}, map[string]any{"assignee": w.ownerName, "lockedBy": "s-1"}, nil)
	w.updated = ev(w.owner, w.ownerName, "issue.updated", "issue", w.a1, w.a, nil, nil,
		map[string]any{"changes": []map[string]any{{"field": "assignee", "oldValue": w.ownerName, "newValue": w.ghostName}}})
	w.linkOut = ev(w.owner, w.ownerName, "dependency.created", "dep", w.a1+"::"+w.x1+"::blocks", w.a, nil,
		histLink(w.a1, w.x1, w.a, w.x, w.owner), nil)
	w.linkGhost = ev(w.ghost, w.ghostName, "dependency.created", "dep", w.a1+"::"+w.a2+"::blocks", w.a, nil,
		histLink(w.a1, w.a2, w.a, w.a, w.ghost), nil)
	w.linkInCreated = ev(w.ghost, w.ghostName, "dependency.created", "dep", w.h1+"::"+w.a1+"::blocks", w.h, nil,
		histLink(w.h1, w.a1, w.h, w.a, w.ghost), nil)
	w.linkInRemove = ev(w.owner, w.ownerName, "dependency.deleted", "dep", w.h1+"::"+w.a1+"::blocks", w.h,
		histLink(w.h1, w.a1, w.h, w.a, w.ghost), nil, nil)
	w.eventOfX = ev(w.owner, w.ownerName, "issue.updated", "issue", w.x1, w.x, nil, nil,
		map[string]any{"changes": []map[string]any{{"field": "title", "oldValue": "a", "newValue": "other project"}}})
	return w
}

func (w *histWorld) issuePath() string { return "/api/v1/issues/" + w.a1 + "/activity" }

type histPage struct {
	Items      []map[string]any `json:"items"`
	NextCursor *string          `json:"nextCursor"`
	HasMore    bool             `json:"hasMore"`
	raw        []byte
}

func histGet(t *testing.T, rg *resourceRig, key, path, query string) histPage {
	t.Helper()
	c := rg.rest(key, http.MethodGet, path+"?"+query, nil, nil)
	if c.status != http.StatusOK {
		t.Fatalf("GET %s?%s: %d %.400s", path, query, c.status, c.body)
	}
	var env map[string]json.RawMessage
	if err := json.Unmarshal(c.body, &env); err != nil {
		t.Fatalf("not an object: %s", c.body)
	}
	for _, m := range []string{"items", "nextCursor", "hasMore"} {
		if _, ok := env[m]; !ok {
			t.Fatalf("GET %s: the envelope has no %s: %.300s", path, m, c.body)
		}
	}
	var p histPage
	if err := json.Unmarshal(c.body, &p); err != nil {
		t.Fatalf("page: %v", err)
	}
	p.raw = c.body
	return p
}

// histWalk walks a whole feed page by page and fails on a repeated record.
func histWalk(t *testing.T, rg *resourceRig, key, path, query string) []map[string]any {
	t.Helper()
	var all []map[string]any
	seen := map[float64]bool{}
	cursor := ""
	for page := 0; page < 200; page++ {
		q := query
		if cursor != "" {
			q += "&cursor=" + url.QueryEscape(cursor)
		}
		p := histGet(t, rg, key, path, q)
		for _, it := range p.Items {
			id := it["id"].(float64)
			if seen[id] {
				t.Fatalf("the event %v is on two pages", id)
			}
			seen[id] = true
		}
		all = append(all, p.Items...)
		if !p.HasMore {
			if p.NextCursor != nil {
				t.Fatalf("the last page has a cursor")
			}
			return all
		}
		cursor = *p.NextCursor
	}
	t.Fatal("the walk did not end")
	return nil
}

func histIDs(items []map[string]any) []int64 {
	out := []int64{}
	for _, it := range items {
		out = append(out, int64(it["id"].(float64)))
	}
	return out
}

func newestFirst(ids ...int64) []int64 {
	out := slices.Clone(ids)
	slices.Sort(out)
	slices.Reverse(out)
	return out
}

func histItem(t *testing.T, items []map[string]any, id int64) map[string]any {
	t.Helper()
	for _, it := range items {
		if int64(it["id"].(float64)) == id {
			return it
		}
	}
	t.Fatalf("event %d is not in the page", id)
	return nil
}

// TestListActivity_Envelope — row 80: the three operations answer
// {items, nextCursor, hasMore}; a full walk at limit=1 matches the feed's
// bounds without a loss or a repeat; the reader's feed holds no event of a
// project out of the key's scope.
func TestListActivity_Envelope(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	rg := newResourceRig(t, pool)
	w := newHistWorld(t, pool, rg)

	issueFeed := histWalk(t, rg, w.key, w.issuePath(), "limit=1")
	want := newestFirst(w.created, w.claimed, w.updated, w.linkOut, w.linkGhost, w.linkInCreated, w.linkInRemove)
	if got := histIDs(issueFeed); !slices.Equal(got, want) {
		t.Errorf("issue history %v, want %v", got, want)
	}
	projectFeed := histWalk(t, rg, w.key, "/api/v1/projects/"+w.a.String()+"/activity", "limit=1")
	if got, want := histIDs(projectFeed), newestFirst(w.created, w.claimed, w.updated, w.linkOut, w.linkGhost); !slices.Equal(got, want) {
		t.Errorf("project history %v, want %v", got, want)
	}

	scoped := projectsKey(t, pool, w.reader, apikeys.LevelRead, w.a)
	mine := histIDs(histWalk(t, rg, scoped, "/api/v1/me/activity", "limit=100"))
	if slices.Contains(mine, w.eventOfX) || slices.Contains(mine, w.linkInCreated) {
		t.Errorf("the history of a key of A holds an event of X or H: %v", mine)
	}
	if !slices.Contains(mine, w.created) {
		t.Errorf("the history of a key of A lacks the events of A: %v", mine)
	}
	wide := histIDs(histWalk(t, rg, w.key, "/api/v1/me/activity", "limit=100"))
	if !slices.Contains(wide, w.eventOfX) || slices.Contains(wide, w.linkInCreated) {
		t.Errorf("the history of a key of every project: X in it %v, H in it %v; want X only",
			slices.Contains(wide, w.eventOfX), slices.Contains(wide, w.linkInCreated))
	}
}

// TestListActivity_Limit — row 80: limit 0 and 101 are 400; without limit
// a feed of more than 50 events answers exactly 50.
func TestListActivity_Limit(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	rg := newResourceRig(t, pool)
	w := newHistWorld(t, pool, rg)
	for i := 0; i < 55; i++ {
		histEvent(t, pool, w.owner, w.ownerName, "issue.updated", "issue", w.a2, w.a, nil, nil,
			map[string]any{"changes": []map[string]any{{"field": "title", "oldValue": "a", "newValue": fmt.Sprint(i)}}})
	}
	paths := []string{w.issuePath(), "/api/v1/projects/" + w.a.String() + "/activity", "/api/v1/me/activity"}
	for _, p := range paths {
		for _, l := range []string{"0", "101", "x"} {
			c := rg.rest(w.key, http.MethodGet, p+"?limit="+l, nil, nil)
			wantProblem(t, p+" limit="+l, c, http.StatusBadRequest, "validation_error")
		}
	}
	for _, p := range paths[1:] {
		page := histGet(t, rg, w.key, p, "")
		if len(page.Items) != 50 || !page.HasMore {
			t.Errorf("%s without limit: %d items, hasMore %v; want 50 and more", p, len(page.Items), page.HasMore)
		}
	}
}

// TestListActivity_ForeignCursor — row 80: a cursor of another issue,
// another project, of the reader's feed for a project, and a malformed one
// are 400 validation_error; so are a position this API never issues — before
// missing, null, not positive, or with an unknown member — and a cursor sent
// twice. A position of before one is a page, not a refusal.
func TestListActivity_ForeignCursor(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	rg := newResourceRig(t, pool)
	w := newHistWorld(t, pool, rg)
	histEvent(t, pool, w.owner, w.ownerName, "issue.created", "issue", w.a2, w.a, nil, map[string]any{"id": w.a2}, nil)
	histEvent(t, pool, w.owner, w.ownerName, "issue.created", "issue", w.a2, w.a, nil, map[string]any{"id": w.a2}, nil)
	cursorOf := func(path string) string {
		p := histGet(t, rg, w.key, path, "limit=1")
		if p.NextCursor == nil {
			t.Fatalf("%s has one page: no cursor", path)
		}
		return *p.NextCursor
	}
	issueA2 := cursorOf("/api/v1/issues/" + w.a2 + "/activity")
	projectX := "/api/v1/projects/" + w.x.String() + "/activity"
	histEvent(t, pool, w.owner, w.ownerName, "issue.created", "issue", w.x1, w.x, nil, map[string]any{"id": w.x1}, nil)
	projX := cursorOf(projectX)
	me := cursorOf("/api/v1/me/activity")
	projectA := "/api/v1/projects/" + w.a.String() + "/activity"
	for _, c := range []struct{ name, path, cursor string }{
		{"another issue's", w.issuePath(), issueA2},
		{"another project's", projectA, projX},
		{"the reader feed's, for a project", projectA, me},
		{"a project's, for the reader feed", "/api/v1/me/activity", projX},
		{"an issue's, for a project", projectA, issueA2},
		{"malformed", w.issuePath(), "not-a-cursor"},
		{"empty", w.issuePath(), ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			a := rg.rest(w.key, http.MethodGet, c.path+"?cursor="+url.QueryEscape(c.cursor), nil, nil)
			wantProblem(t, c.name, a, http.StatusBadRequest, "validation_error")
		})
	}
	// The cursor of a feed continues that feed.
	if a := rg.rest(w.key, http.MethodGet, projectX+"?cursor="+url.QueryEscape(projX), nil, nil); a.status != http.StatusOK {
		t.Errorf("the feed's own cursor: %d %s", a.status, a.body)
	}
	// The right owner with a position this API never issues: before
	// missing, null, zero or negative.
	for _, c := range []struct{ name, position string }{
		{"before missing", `{}`},
		{"before null", `{"before":null}`},
		{"before zero", `{"before":0}`},
		{"before negative", `{"before":-1}`},
		// The position decodes its before before it meets the unknown
		// member: the refusal of the decoding is what stops it.
		{"a positive before with an unknown member", `{"before":5,"x":1}`},
	} {
		cur, err := publicapi.EncodeOwnedCursor("me", json.RawMessage(c.position))
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		a := rg.rest(w.key, http.MethodGet, "/api/v1/me/activity?cursor="+url.QueryEscape(cur), nil, nil)
		wantProblem(t, c.name, a, http.StatusBadRequest, "validation_error")
	}
	// A cursor the feed issued continues it.
	if a := rg.rest(w.key, http.MethodGet, "/api/v1/me/activity?cursor="+url.QueryEscape(me), nil, nil); a.status != http.StatusOK {
		t.Errorf("the reader feed's own cursor: %d %s", a.status, a.body)
	}
	// The smallest positive position is one: an empty page, not a refusal.
	one, err := publicapi.EncodeOwnedCursor("me", json.RawMessage(`{"before":1}`))
	if err != nil {
		t.Fatal(err)
	}
	if a := rg.rest(w.key, http.MethodGet, "/api/v1/me/activity?cursor="+url.QueryEscape(one), nil, nil); a.status != http.StatusOK {
		t.Errorf("before one: %d %s, want 200", a.status, a.body)
	}
	// A cursor sent twice, even the feed's own, is refused.
	for _, c := range []struct{ path, cursor string }{{"/api/v1/me/activity", me}, {projectX, projX}} {
		q := url.QueryEscape(c.cursor)
		a := rg.rest(w.key, http.MethodGet, c.path+"?cursor="+q+"&cursor="+q, nil, nil)
		wantProblem(t, c.path+" cursor twice", a, http.StatusBadRequest, "validation_error")
	}
}

// TestListActivity_NotFound — row 80: an issue or project out of the
// caller's visibility or out of the key's scope is 404.
func TestListActivity_NotFound(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	rg := newResourceRig(t, pool)
	w := newHistWorld(t, pool, rg)
	scoped := projectsKey(t, pool, w.reader, apikeys.LevelRead, w.a)
	for _, c := range []struct {
		name, key, path, code string
	}{
		{"issue out of visibility", w.key, "/api/v1/issues/" + w.h1 + "/activity", "issue_not_found"},
		{"issue out of scope", scoped, "/api/v1/issues/" + w.x1 + "/activity", "issue_not_found"},
		{"missing issue", w.key, "/api/v1/issues/" + w.aPre + "-999/activity", "issue_not_found"},
		{"project out of visibility", w.key, "/api/v1/projects/" + w.h.String() + "/activity", "project_not_found"},
		{"project out of scope", scoped, "/api/v1/projects/" + w.x.String() + "/activity", "project_not_found"},
	} {
		t.Run(c.name, func(t *testing.T) {
			wantProblem(t, c.name, rg.rest(c.key, http.MethodGet, c.path, nil, nil), http.StatusNotFound, c.code)
		})
	}
}

// TestListActivity_StatementsDoNotGrow — row 80: the SQL statements of one
// page request are the same at 5 and at 50 records by different people.
func TestListActivity_StatementsDoNotGrow(t *testing.T) {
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
	owner, _ := testsupport.SeedUser(t, pool, "user")
	reader, _ := testsupport.SeedUser(t, pool, "user")
	count := func(n int) int {
		p, pre := testsupport.SeedProject(t, pool, owner, "hsc")
		testsupport.AddProjectMember(t, pool, p, reader, "member")
		id := testsupport.SeedIssue(t, pool, p, owner, pre+"-1", "row", "open", 2)
		for i := 0; i < n; i++ {
			// A different person per record: half in the reader's space,
			// half invisible to him.
			u, name := testsupport.SeedUser(t, pool, "user")
			if i%2 == 0 {
				testsupport.JoinProjectSpace(t, pool, p, u)
			}
			histEvent(t, pool, u, name, "issue.updated", "issue", id, p, nil, nil,
				map[string]any{"changes": []map[string]any{{"field": "assignee", "oldValue": name, "newValue": owner.String()}}})
		}
		key := rigKey(t, pool, reader, apikeys.Grant{Level: apikeys.LevelRead, Scope: apikeys.Scope{Mode: apikeys.ScopeAll}})
		counter.mu.Lock()
		counter.n = 0
		counter.mu.Unlock()
		page := histGet(t, rg, key, "/api/v1/projects/"+p.String()+"/activity", "limit=100")
		if len(page.Items) != n {
			t.Fatalf("a page of %d records, want %d", len(page.Items), n)
		}
		counter.mu.Lock()
		defer counter.mu.Unlock()
		return counter.n
	}
	five := count(5)
	if five == 0 {
		t.Fatal("no statement counted: the tracer does not see the request")
	}
	if fifty := count(50); fifty != five {
		t.Errorf("a page of 50 records ran %d statements, a page of 5 ran %d", fifty, five)
	}
}

// TestListActivity_FieldsAfterMasking — row 81: fields= projects records
// already masked: a hidden person is null and neither his name nor his id
// is in the body; the members absent from an event of a project out of
// reach stay absent; id stays; an unknown name is 400; a projected record
// agrees with the full one.
func TestListActivity_FieldsAfterMasking(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	rg := newResourceRig(t, pool)
	w := newHistWorld(t, pool, rg)
	full := histGet(t, rg, w.key, w.issuePath(), "limit=100")
	assertNoGhost := func(label string, body []byte) {
		t.Helper()
		for _, leak := range []string{w.ghost.String(), w.ghostName, w.h.String(), w.hPre} {
			if strings.Contains(string(body), leak) {
				t.Errorf("%s: the body names %q", label, leak)
			}
		}
	}
	assertNoGhost("full", full.raw)

	for _, fields := range []string{"actor,summary,oldValue,newValue", "oldValue,newValue,changes", "changes", "newValue", "oldValue,newValue,field,changes"} {
		t.Run(fields, func(t *testing.T) {
			proj := histGet(t, rg, w.key, w.issuePath(), "limit=100&fields="+fields)
			assertNoGhost(fields, proj.raw)
			want := append(strings.Split(fields, ","), "id")
			if len(proj.Items) != len(full.Items) {
				t.Fatalf("%d records with fields, %d without", len(proj.Items), len(full.Items))
			}
			for i, it := range proj.Items {
				whole := full.Items[i]
				if it["id"] != whole["id"] {
					t.Fatalf("record %d: id %v, the full record's %v", i, it["id"], whole["id"])
				}
				for k, v := range it {
					if !slices.Contains(want, k) {
						t.Errorf("record %v carries %s, not asked for", it["id"], k)
					}
					wv, has := whole[k]
					if !has {
						t.Errorf("record %v: %s is in the projection but absent from the full record", it["id"], k)
					}
					a, _ := json.Marshal(v)
					b, _ := json.Marshal(wv)
					if string(a) != string(b) {
						t.Errorf("record %v: %s = %s projected, %s in full", it["id"], k, a, b)
					}
				}
				for _, k := range want {
					if _, has := whole[k]; has {
						if _, kept := it[k]; !kept {
							t.Errorf("record %v: the projection dropped %s", it["id"], k)
						}
					}
				}
			}
		})
	}

	// The masked values themselves.
	ghostLink := histItem(t, full.Items, w.linkGhost)
	if ghostLink["actor"] != nil || ghostLink["summary"] != nil {
		t.Errorf("a link by a hidden person: actor %v, summary %v; want null", ghostLink["actor"], ghostLink["summary"])
	}
	if nv := ghostLink["newValue"].(map[string]any); nv["createdBy"] != nil {
		t.Errorf("the hidden creator of a link: %v, want null", nv["createdBy"])
	}
	created := histItem(t, full.Items, w.created)["newValue"].(map[string]any)
	if created["assignee"] != nil || created["acceptedBy"] != nil {
		t.Errorf("creation snapshot: assignee %v, acceptedBy %v; want null", created["assignee"], created["acceptedBy"])
	}
	claimed := histItem(t, full.Items, w.claimed)
	if claimed["oldValue"].(map[string]any)["assignee"] != nil || claimed["newValue"].(map[string]any)["assignee"] != w.ownerName {
		t.Errorf("claim: %v → %v, want null → %s", claimed["oldValue"], claimed["newValue"], w.ownerName)
	}
	change := histItem(t, full.Items, w.updated)["changes"].([]any)[0].(map[string]any)
	if change["oldValue"] != w.ownerName || change["newValue"] != nil {
		t.Errorf("assignee change %v → %v, want %s → null", change["oldValue"], change["newValue"], w.ownerName)
	}
	for _, c := range []struct {
		id        int64
		has, lack string
	}{{w.linkInCreated, "newValue", "oldValue"}, {w.linkInRemove, "oldValue", "newValue"}} {
		it := histItem(t, full.Items, c.id)
		for _, k := range []string{c.lack, "field", "changes"} {
			if _, has := it[k]; has {
				t.Errorf("an event of a hidden project carries %s", k)
			}
		}
		for _, k := range []string{"projectId", "spaceId", "summary"} {
			if v, has := it[k]; !has || v != nil {
				t.Errorf("an event of a hidden project: %s = %v (present %v), want null", k, v, has)
			}
		}
		if v := it["entity"].(map[string]any)["projectIdPrefix"]; v != nil {
			t.Errorf("an event of a hidden project: projectIdPrefix %v", v)
		}
		val := it[c.has].(map[string]any)
		if len(val) != 3 || val["fromId"] != histHidden || val["toId"] != w.a1 || val["type"] != "blocks" {
			t.Errorf("an event of a hidden project: %s = %v, want {fromId <hidden>, toId %s, type blocks}", c.has, val, w.a1)
		}
	}
	if actor, _ := histItem(t, full.Items, w.linkInRemove)["actor"].(map[string]any); actor == nil {
		t.Error("the visible author of the removal is hidden")
	} else if _, has := actor["departed"]; has {
		t.Errorf("the author of an event of a hidden project carries departed: %v", actor)
	}

	c := rg.rest(w.key, http.MethodGet, w.issuePath()+"?fields=nosuchfield", nil, nil)
	wantProblem(t, "unknown field", c, http.StatusBadRequest, "validation_error")
}

// TestListActivity_ScopeNarrowedBetweenPages — row 81: the key's scope
// narrowed between two pages masks the next pages by the new scope.
func TestListActivity_ScopeNarrowedBetweenPages(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	rg := newResourceRig(t, pool)
	w := newHistWorld(t, pool, rg)
	first := histGet(t, rg, w.key, w.issuePath(), "limit=1")
	if first.NextCursor == nil {
		t.Fatal("one page only")
	}
	// The narrowed grant keeps the key's expiry: removing it would widen.
	var expires *time.Time
	if err := pool.QueryRow(context.Background(), `SELECT expires_at FROM api_keys WHERE id = $1`, w.keyID).Scan(&expires); err != nil {
		t.Fatalf("read the key's expiry: %v", err)
	}
	if err := apikeys.New(pool).Narrow(context.Background(), w.reader, w.keyID,
		apikeys.Grant{Level: apikeys.LevelRead, ExpiresAt: expires,
			Scope: apikeys.Scope{Mode: apikeys.ScopeProjects, Projects: []uuid.UUID{w.a}}}); err != nil {
		t.Fatalf("narrow the key: %v", err)
	}
	rest := histWalk(t, rg, w.key, w.issuePath(), "limit=100&cursor="+url.QueryEscape(*first.NextCursor))
	link := histItem(t, rest, w.linkOut)
	if want := w.a1 + "::" + histHidden + "::blocks"; link["entity"].(map[string]any)["id"] != want {
		t.Errorf("after narrowing the link to X is %v, want %s", link["entity"], want)
	}
	nv := link["newValue"].(map[string]any)
	if nv["toId"] != histHidden || nv["toProjectId"] != nil {
		t.Errorf("after narrowing the link's value %v names X", nv)
	}
	b, _ := json.Marshal(rest)
	if strings.Contains(string(b), w.x1) || strings.Contains(string(b), w.x.String()) {
		t.Errorf("the pages after narrowing name X: %s", b)
	}
}

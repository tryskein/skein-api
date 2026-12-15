package main

// public_agenda_parity_test.go — matrix row 38 (SC-004): getAgenda of the
// public API and the MCP tool skein_prime, asked by one user with one key
// and the same parameters on one world, give every section the same ids in
// the same order and the same summary. The shape of the rows is compared
// apart: the REST ready rows carry no labels.
//
// The world (owner me; each case below is written from the rules of US-1):
//
//	P1  older project
//	    a1 in_progress prio 2 min 10
//	    r1 open prio 1 min 4, labelled
//	    h0 open prio 0 min 3, blocked only by an issue of a hidden project
//	    s1 open prio 2 min 5, blocked by a visible standing issue (ready)
//	    s2 open prio 2 min 6, blocked by a hidden standing issue (ready)
//	    b1 open prio 2 min 7, blocked by an in_progress issue (blocked)
//	    b2 deferred prio 2 min 8, blocked by a deferred issue (blocked)
//	    c1 closed, blocked by a visible open issue (in no section)
//	    t1 standing, blocked by a visible open issue (in no section)
//	    a component holds a1 and r1
//	P2  fresher project: m1 open prio 4 min 20 (ready, the least urgent)
//	P3  only m3 in_progress min 15
//	events: a1 (min 50, the newest by id), a comment event on a1 newer
//	still, m1 (min 60, older id), so id order and time order differ.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"skein-api/internal/apikeys"
	"skein-api/internal/auth"
	"skein-api/internal/config"
	"skein-api/internal/testsupport"
)

var parityT0 = time.Date(2024, 7, 1, 0, 0, 0, 0, time.UTC)

type agendaParity struct {
	s      *parityStack
	rest   http.Handler
	key    *scopedKey
	me     uuid.UUID
	meName string
	comp   uuid.UUID
	p1     uuid.UUID
	a1, m1 string
}

func newAgendaParity(t *testing.T) *agendaParity {
	t.Helper()
	s := newParityStack(t)
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	srv, err := publicAPIServer(cfg, s.pool, classDeps(s.pool), slog.New(&recordingHandler{}))
	if err != nil || srv == nil {
		t.Fatalf("publicAPIServer: %v %v", srv, err)
	}
	ap := &agendaParity{s: s, rest: srv.Handler}
	ap.me, ap.meName = testsupport.SeedUser(t, s.pool, "user")
	plain, prefix, hash, err := auth.GenerateAPIKey(auth.MinBcryptCost)
	if err != nil {
		t.Fatalf("GenerateAPIKey: %v", err)
	}
	g := apikeys.Grant{Level: apikeys.LevelRead, Scope: apikeys.Scope{Mode: apikeys.ScopeAll}}
	c, err := apikeys.New(s.pool).Create(context.Background(), apikeys.NewKey{
		UserID: ap.me, Label: "agenda parity", Prefix: prefix, Hash: hash, Grant: g,
	}, testsupport.KeyTTLPolicy)
	if err != nil {
		t.Fatalf("create key: %v", err)
	}
	t.Cleanup(func() {
		_, _ = s.pool.Exec(context.Background(), `DELETE FROM agents WHERE api_key_id = $1`, c.ID)
		_, _ = s.pool.Exec(context.Background(), `DELETE FROM api_keys WHERE id = $1`, c.ID)
	})
	ap.key = &scopedKey{s: s, user: testsupport.TenancyUser{ID: ap.me, Username: ap.meName, Role: "user"},
		id: c.ID, plain: plain, grant: g}
	ap.key.sid = ap.key.initialize(t)
	ap.seed(t)
	return ap
}

func (ap *agendaParity) task(t *testing.T, project uuid.UUID, id, status string, prio, minute int, assignee string) string {
	t.Helper()
	testsupport.SeedIssue(t, ap.s.pool, project, ap.me, id, "parity "+id, status, prio)
	var a any
	if assignee != "" {
		a = assignee
	}
	if _, err := ap.s.pool.Exec(context.Background(), `UPDATE issues SET assignee = $2, updated_at = $3 WHERE id = $1`,
		id, a, parityT0.Add(time.Duration(minute)*time.Minute)); err != nil {
		t.Fatalf("set %s: %v", id, err)
	}
	return id
}

func (ap *agendaParity) event(t *testing.T, entityType, entityID string, project uuid.UUID, minute int) {
	t.Helper()
	if _, err := ap.s.pool.Exec(context.Background(), `
INSERT INTO events (occurred_at, type, actor, actor_user_id, actor_type, entity_type, entity_id, project_id)
VALUES ($1, 'issue.updated', $2, $3, 'human', $4, $5, $6)`,
		parityT0.Add(time.Duration(minute)*time.Minute), ap.meName, ap.me, entityType, entityID, project); err != nil {
		t.Fatalf("seed an event: %v", err)
	}
	t.Cleanup(func() {
		_, _ = ap.s.pool.Exec(context.Background(), `DELETE FROM events WHERE entity_id = $1`, entityID)
	})
}

func (ap *agendaParity) seed(t *testing.T) {
	t.Helper()
	pool, me := ap.s.pool, ap.meName
	other, _ := testsupport.SeedUser(t, pool, "user")
	hidden, hx := testsupport.SeedProjectInSpace(t, pool, other, testsupport.SeedSpace(t, pool, other), "aph")
	hidOpen := testsupport.SeedIssue(t, pool, hidden, other, hx+"-1", "hidden open", "open", 2)
	hidStanding := testsupport.SeedIssue(t, pool, hidden, other, hx+"-2", "hidden standing", "standing", 2)

	var p1x, p2x, p3x string
	ap.p1, p1x = testsupport.SeedProject(t, pool, ap.me, "app1")
	p2, p2x := testsupport.SeedProject(t, pool, ap.me, "app2")
	p3, p3x := testsupport.SeedProject(t, pool, ap.me, "app3")
	n := func(k int) string { return fmt.Sprintf("%s-%d", p1x, k) }
	dep := func(from, to string) { testsupport.SeedDep(t, pool, from, to, "blocks", ap.me) }

	a1 := ap.task(t, ap.p1, n(1), "in_progress", 2, 10, me)
	ap.a1 = a1
	r1 := ap.task(t, ap.p1, n(2), "open", 1, 4, me)
	if _, err := pool.Exec(context.Background(), `INSERT INTO issue_labels (issue_id, label) VALUES ($1, 'parity')`, r1); err != nil {
		t.Fatal(err)
	}
	dep(ap.task(t, ap.p1, n(3), "open", 0, 3, me), hidOpen)
	dep(ap.task(t, ap.p1, n(4), "open", 2, 5, me), ap.task(t, ap.p1, n(5), "standing", 2, 0, ""))
	dep(ap.task(t, ap.p1, n(6), "open", 2, 6, me), hidStanding)
	dep(ap.task(t, ap.p1, n(7), "open", 2, 7, me), ap.task(t, ap.p1, n(8), "in_progress", 2, 0, ""))
	dep(ap.task(t, ap.p1, n(9), "deferred", 2, 8, me), ap.task(t, ap.p1, n(10), "deferred", 2, 0, ""))
	dep(ap.task(t, ap.p1, n(11), "closed", 2, 9, me), ap.task(t, ap.p1, n(12), "open", 2, 0, ""))
	dep(ap.task(t, ap.p1, n(13), "standing", 2, 9, me), ap.task(t, ap.p1, n(14), "open", 2, 0, ""))
	ap.comp = testsupport.SeedComponent(t, pool, ap.p1, ap.me, "apcomp", "")
	for _, id := range []string{a1, r1} {
		if _, err := pool.Exec(context.Background(), `INSERT INTO issue_components (issue_id, component_id) VALUES ($1, $2)`, id, ap.comp); err != nil {
			t.Fatal(err)
		}
	}
	m1 := ap.task(t, p2, p2x+"-1", "open", 4, 20, me)
	ap.m1 = m1
	ap.task(t, p3, p3x+"-1", "in_progress", 2, 15, me)

	ap.event(t, "issue", m1, p2, 60)
	ap.event(t, "issue", a1, ap.p1, 50)
	ap.event(t, "comment", a1, ap.p1, 70)
}

// sections is one channel's answer: the ids of every section in order, and
// the summary.
type paritySections struct {
	ids     map[string][]string
	summary string
}

func readParitySections(t *testing.T, raw []byte) (paritySections, map[string]json.RawMessage) {
	t.Helper()
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		t.Fatalf("not a JSON object: %v (%s)", err, raw)
	}
	out := paritySections{ids: map[string][]string{}}
	for _, section := range []string{"myInProgress", "readyForMe", "blocked", "recentActivity"} {
		key := "id"
		if section == "recentActivity" {
			key = "issueId"
		}
		var rows []map[string]any
		if err := json.Unmarshal(top[section], &rows); err != nil {
			t.Fatalf("%s: %v", section, err)
		}
		out.ids[section] = []string{}
		for _, r := range rows {
			out.ids[section] = append(out.ids[section], fmt.Sprint(r[key]))
		}
	}
	_ = json.Unmarshal(top["summary"], &out.summary)
	return out, top
}

func (ap *agendaParity) restAgenda(t *testing.T, args map[string]any) (paritySections, map[string]json.RawMessage) {
	t.Helper()
	path := "/api/v1/me/agenda?"
	for k, v := range args {
		path += fmt.Sprintf("%s=%v&", k, v)
	}
	req := httptest.NewRequest(http.MethodGet, path, http.NoBody)
	req.Header.Set(auth.HeaderAPIKey, ap.key.plain)
	rec := httptest.NewRecorder()
	ap.rest.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("getAgenda %v: %d %s", args, rec.Code, rec.Body.Bytes())
	}
	return readParitySections(t, rec.Body.Bytes())
}

func (ap *agendaParity) mcpPrime(t *testing.T, args map[string]any) paritySections {
	t.Helper()
	res := ap.key.tool(t, "skein_prime", args)
	if res.isError {
		t.Fatalf("skein_prime %v: %s", args, res.text)
	}
	s, _ := readParitySections(t, bytes.TrimSpace([]byte(res.text)))
	return s
}

// TestPublicAgendaParity — matrix row 38 (SC-004).
func TestPublicAgendaParity(t *testing.T) {
	ap := newAgendaParity(t)
	for _, c := range []struct {
		name string
		args map[string]any
	}{
		{"no parameters", map[string]any{}},
		{"limit 1", map[string]any{"limit": 1}},
		{"one project", map[string]any{"project": ap.p1.String()}},
		{"component alone", map[string]any{"component": ap.comp.String()}},
		{"component, limit 1", map[string]any{"component": ap.comp.String(), "limit": 1}},
	} {
		t.Run(c.name, func(t *testing.T) {
			rest, top := ap.restAgenda(t, c.args)
			mcp := ap.mcpPrime(t, c.args)
			for _, section := range []string{"myInProgress", "readyForMe", "blocked", "recentActivity"} {
				if !slices.Equal(rest.ids[section], mcp.ids[section]) {
					t.Errorf("%s: REST %v, MCP %v", section, rest.ids[section], mcp.ids[section])
				}
			}
			if rest.summary != mcp.summary {
				t.Errorf("summary: REST %q, MCP %q", rest.summary, mcp.summary)
			}
			var ready []map[string]json.RawMessage
			_ = json.Unmarshal(top["readyForMe"], &ready)
			for _, row := range ready {
				if _, ok := row["labels"]; ok {
					t.Errorf("a REST readyForMe row carries labels")
				}
			}
		})
	}

	// The cases the world was built for, read from REST (MCP is equal to it
	// above).
	rest, _ := ap.restAgenda(t, map[string]any{"limit": 1})
	if got := rest.ids["readyForMe"]; !slices.Equal(got, []string{ap.m1}) {
		t.Errorf("limit 1: readyForMe = %v, want the issue of the fresher project, though least urgent", got)
	}
	if got := rest.ids["recentActivity"]; !slices.Equal(got, []string{ap.a1}) {
		t.Errorf("limit 1: recentActivity = %v, want the newest issue event by id (not the comment, not the newest by time)", got)
	}
	comp, _ := ap.restAgenda(t, map[string]any{"component": ap.comp.String()})
	if got := comp.ids["recentActivity"]; !slices.Equal(got, []string{ap.a1, ap.m1}) {
		t.Errorf("component: recentActivity = %v, want both issue events, the one of another project included", got)
	}
}

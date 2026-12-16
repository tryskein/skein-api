package publicapi_test

// agenda_test.go — getAgenda (US-1) through the public API: the refusals and
// the bounds of limit, the shape of the answer, the projection of fields=,
// a failed section failing the whole request (R-3), the cost in statements,
// and the ready rows read with their visibility in one statement (INV-2).
//
// The references are written from the spec against the fixtures here,
// never from the output of the operation.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"skein-api/internal/agenda"
	"skein-api/internal/apikeys"
	"skein-api/internal/authz"
	"skein-api/internal/dependencies"
	"skein-api/internal/issues"
	"skein-api/internal/publicapi"
	"skein-api/internal/testsupport"
)

var agendaT0 = time.Date(2024, 6, 1, 0, 0, 0, 0, time.UTC)

// agendaTask inserts an issue of project with status, assignee ("" — none)
// and change time (minutes after agendaT0).
func agendaTask(t *testing.T, pool *pgxpool.Pool, project, creator uuid.UUID, id, status, assignee string, minute int) string {
	t.Helper()
	testsupport.SeedIssue(t, pool, project, creator, id, "agenda "+id, status, 2)
	var a any
	if assignee != "" {
		a = assignee
	}
	if _, err := pool.Exec(context.Background(), `UPDATE issues SET assignee = $2, updated_at = $3 WHERE id = $1`,
		id, a, agendaT0.Add(time.Duration(minute)*time.Minute)); err != nil {
		t.Fatalf("set the assignee and the change time of %s: %v", id, err)
	}
	return id
}

// agendaEvent appends an event of issue in project done by actor.
func agendaEvent(t *testing.T, pool *pgxpool.Pool, project, actor uuid.UUID, actorName, issue string) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `
INSERT INTO events (type, actor, actor_user_id, actor_type, entity_type, entity_id, project_id)
VALUES ('issue.updated', $1, $2, 'human', 'issue', $3, $4)`, actorName, actor, issue, project); err != nil {
		t.Fatalf("seed an event of %s: %v", issue, err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM events WHERE entity_type = 'issue' AND entity_id = $1`, issue)
	})
}

// agendaOwner is a user with a project of his own and a read key of scope
// "all".
type agendaOwner struct {
	id     uuid.UUID
	name   string
	p      uuid.UUID
	px     string
	key    string
	keyID  uuid.UUID
	serial int
}

func newAgendaOwner(t *testing.T, pool *pgxpool.Pool, prefix string) *agendaOwner {
	t.Helper()
	o := &agendaOwner{}
	o.id, o.name = testsupport.SeedUser(t, pool, "user")
	o.p, o.px = testsupport.SeedProject(t, pool, o.id, prefix)
	o.key, o.keyID = mintKey(t, pool, o.id, apikeys.Grant{Level: apikeys.LevelRead, Scope: apikeys.Scope{Mode: apikeys.ScopeAll}})
	return o
}

// next is a fresh id of project prefix px.
func (o *agendaOwner) next(px string) string {
	o.serial++
	return fmt.Sprintf("%s-%d", px, o.serial)
}

// sections seeds n issues of the owner in each section in his project:
// in progress, ready, and blocked by one open issue without an assignee;
// and an event of each issue in progress, done by him.
func (o *agendaOwner) sections(t *testing.T, pool *pgxpool.Pool, n int) (inProgress, ready, blocked []string) {
	t.Helper()
	blocker := agendaTask(t, pool, o.p, o.id, o.next(o.px), "open", "", 0)
	for k := 0; k < n; k++ {
		inProgress = append(inProgress, agendaTask(t, pool, o.p, o.id, o.next(o.px), "in_progress", o.name, k))
		ready = append(ready, agendaTask(t, pool, o.p, o.id, o.next(o.px), "open", o.name, k))
		b := agendaTask(t, pool, o.p, o.id, o.next(o.px), "open", o.name, k)
		testsupport.SeedDep(t, pool, b, blocker, dependencies.DepBlocks, o.id)
		blocked = append(blocked, b)
		agendaEvent(t, pool, o.p, o.id, o.name, inProgress[k])
	}
	return inProgress, ready, blocked
}

// agendaSections is the decoded answer: the members of every section, as
// JSON objects.
type agendaSections map[string][]map[string]json.RawMessage

func decodeAgenda(t *testing.T, c restCall) (map[string]json.RawMessage, agendaSections) {
	t.Helper()
	if c.status != http.StatusOK {
		t.Fatalf("getAgenda: %d %.600s", c.status, c.body)
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(c.body, &top); err != nil {
		t.Fatalf("getAgenda answer is not a JSON object: %v", err)
	}
	s := agendaSections{}
	for _, name := range []string{"myInProgress", "readyForMe", "blocked", "recentActivity"} {
		var rows []map[string]json.RawMessage
		if err := json.Unmarshal(top[name], &rows); err != nil {
			t.Fatalf("%s is not an array of objects: %v (%s)", name, err, top[name])
		}
		s[name] = rows
	}
	return top, s
}

// ids are the ids of a section's rows (issueId of an activity entry).
func (s agendaSections) ids(t *testing.T, section string) []string {
	t.Helper()
	key := "id"
	if section == "recentActivity" {
		key = "issueId"
	}
	out := []string{}
	for _, row := range s[section] {
		var id string
		if err := json.Unmarshal(row[key], &id); err != nil {
			t.Fatalf("%s row without %s: %v", section, key, row)
		}
		out = append(out, id)
	}
	return out
}

func memberNames(row map[string]json.RawMessage) []string {
	out := make([]string, 0, len(row))
	for k := range row {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// TestGetAgenda_Refusals — matrix row 31 (US-1 «Refusals», INV-4).
func TestGetAgenda_Refusals(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	rg := newResourceRig(t, pool)
	o := newAgendaOwner(t, pool, "agr")
	o.sections(t, pool, 26)
	get := func(key, query string) restCall {
		return rg.rest(key, http.MethodGet, "/api/v1/me/agenda"+query, nil, nil)
	}

	t.Run("limit out of range", func(t *testing.T) {
		for _, q := range []string{"?limit=0", "?limit=26", "?limit=x"} {
			wantProblem(t, q, get(o.key, q), http.StatusBadRequest, "validation_error")
		}
	})
	t.Run("repeated parameter", func(t *testing.T) {
		comp := testsupport.SeedComponent(t, pool, o.p, o.id, "agrrep", "")
		for _, q := range []string{"?limit=5&limit=5", "?project=" + o.px + "&project=" + o.px,
			"?component=" + comp.String() + "&component=" + comp.String()} {
			wantProblem(t, q, get(o.key, q), http.StatusBadRequest, "validation_error")
		}
	})
	t.Run("default and maximum", func(t *testing.T) {
		for _, c := range []struct {
			query string
			want  int
		}{{"", 10}, {"?limit=25", 25}} {
			_, s := decodeAgenda(t, get(o.key, c.query))
			for _, section := range []string{"myInProgress", "readyForMe", "blocked", "recentActivity"} {
				if got := len(s[section]); got != c.want {
					t.Errorf("%q: %s holds %d rows, want %d", c.query, section, got, c.want)
				}
			}
		}
	})
	t.Run("component not a UUID", func(t *testing.T) {
		c := get(o.key, "?component=not-a-uuid")
		wantProblem(t, "component not a UUID", c, http.StatusBadRequest, "validation_error")
		wantField(t, "component not a UUID", c, "component")
	})

	// The components that do not exist for the caller, each with a name and
	// a project the answer must not give away.
	other, _ := testsupport.SeedUser(t, pool, "user")
	hidden, _ := testsupport.SeedProjectInSpace(t, pool, other, testsupport.SeedSpace(t, pool, other), "agrh")
	mineOutOfKey, _ := testsupport.SeedProject(t, pool, o.id, "agrq")
	archived := testsupport.SeedComponent(t, pool, o.p, o.id, "agrarchivedcomp", "")
	if _, err := pool.Exec(context.Background(), `UPDATE components SET archived_at = now() WHERE id = $1`, archived); err != nil {
		t.Fatalf("archive: %v", err)
	}
	hiddenComp := testsupport.SeedComponent(t, pool, hidden, other, "agrhiddencomp", "")
	outOfKeyComp := testsupport.SeedComponent(t, pool, mineOutOfKey, o.id, "agroutofkeycomp", "")
	keyOfP := rigKey(t, pool, o.id, apikeys.Grant{Level: apikeys.LevelRead,
		Scope: apikeys.Scope{Mode: apikeys.ScopeProjects, Projects: []uuid.UUID{o.p}}})
	for _, c := range []struct {
		name, key string
		id        uuid.UUID
		secret    []string
	}{
		{"missing", o.key, uuid.New(), nil},
		{"archived", o.key, archived, []string{"agrarchivedcomp", o.p.String()}},
		{"out of the owner's reach", o.key, hiddenComp, []string{"agrhiddencomp", hidden.String()}},
		{"out of the key's scope", keyOfP, outOfKeyComp, []string{"agroutofkeycomp", mineOutOfKey.String()}},
	} {
		t.Run("component "+c.name, func(t *testing.T) {
			a := get(c.key, "?component="+c.id.String())
			wantProblem(t, c.name, a, http.StatusUnprocessableEntity, "component_not_found")
			for _, s := range c.secret {
				if strings.Contains(string(a.body), s) {
					t.Errorf("the refusal gives away %q: %s", s, a.body)
				}
			}
		})
	}
	t.Run("component of another project", func(t *testing.T) {
		c := get(o.key, "?project="+o.px+"&component="+outOfKeyComp.String())
		wantProblem(t, "component of another project", c, http.StatusBadRequest, "validation_error")
		wantField(t, "component of another project", c, "component")
	})
	t.Run("project", func(t *testing.T) {
		wantProblem(t, "missing project", get(o.key, "?project=agrnosuchproject"+uuid.NewString()[:6]),
			http.StatusUnprocessableEntity, "project_not_found")
		var name string
		if err := pool.QueryRow(context.Background(), `SELECT name FROM projects WHERE id = $1`, o.p).Scan(&name); err != nil {
			t.Fatal(err)
		}
		twin, _ := testsupport.SeedProjectInSpace(t, pool, o.id, testsupport.SeedSpace(t, pool, o.id), "agrtwin")
		if _, err := pool.Exec(context.Background(), `UPDATE projects SET name = $2 WHERE id = $1`, twin, name); err != nil {
			t.Fatal(err)
		}
		wantProblem(t, "ambiguous project", get(o.key, "?project="+name), http.StatusUnprocessableEntity, "ambiguous_project")
	})
}

// TestGetAgenda_Answer — matrix row 32 (US-1, INV-2): the members of the
// answer, the shapes of the rows of each section, and a key of one project
// that sees nothing of another project of the owner. user.isAdmin follows
// the role of the key's owner, and a component given, with or without its
// project, is echoed in scope with its id and name.
func TestGetAgenda_Answer(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	rg := newResourceRig(t, pool)
	o := newAgendaOwner(t, pool, "aga")
	inProgress, ready, _ := o.sections(t, pool, 2)
	for _, id := range []string{inProgress[0], ready[0]} {
		if _, err := pool.Exec(context.Background(), `INSERT INTO issue_labels (issue_id, label) VALUES ($1, 'agalabel')`, id); err != nil {
			t.Fatalf("label %s: %v", id, err)
		}
	}
	q, qx := testsupport.SeedProject(t, pool, o.id, "agaq")
	inQ := agendaTask(t, pool, q, o.id, qx+"-1", "in_progress", o.name, 30)
	readyQ := agendaTask(t, pool, q, o.id, qx+"-2", "open", o.name, 30)
	agendaEvent(t, pool, q, o.id, o.name, inQ)
	var email, userName string
	if err := pool.QueryRow(context.Background(), `SELECT email, name FROM users WHERE id = $1`, o.id).Scan(&email, &userName); err != nil {
		t.Fatal(err)
	}

	t.Run("identity and executor", func(t *testing.T) {
		top, _ := decodeAgenda(t, rg.rest(o.key, http.MethodGet, "/api/v1/me/agenda", nil, nil))
		var user map[string]any
		_ = json.Unmarshal(top["user"], &user)
		want := map[string]any{"id": o.id.String(), "name": userName, "email": email, "isAdmin": false}
		if fmt.Sprint(user) != fmt.Sprint(want) {
			t.Errorf("user = %v, want %v", user, want)
		}
		var executor map[string]any
		_ = json.Unmarshal(top["executor"], &executor)
		if executor["keyId"] != o.keyID.String() || executor["workerId"] != nil || len(executor) != 2 {
			t.Errorf("executor without a worker = %v, want keyId %s and workerId null", executor, o.keyID)
		}
		if string(top["scope"]) != "null" {
			t.Errorf("scope without parameters = %s, want null", top["scope"])
		}
		top, _ = decodeAgenda(t, rg.rest(o.key, http.MethodGet, "/api/v1/me/agenda?project="+o.px, nil,
			map[string]string{publicapi.WorkerIDHeader: "agaworker"}))
		_ = json.Unmarshal(top["executor"], &executor)
		if executor["workerId"] != "agaworker" {
			t.Errorf("executor.workerId = %v, want the header's agaworker", executor["workerId"])
		}
		var scope struct {
			Project   map[string]any `json:"project"`
			Component any            `json:"component"`
		}
		_ = json.Unmarshal(top["scope"], &scope)
		if scope.Project["id"] != o.p.String() || scope.Project["idPrefix"] != o.px || scope.Component != nil {
			t.Errorf("scope with project = %s, want the project %s and component null", top["scope"], o.px)
		}
	})
	t.Run("administrator", func(t *testing.T) {
		admin, _ := testsupport.SeedUser(t, pool, "admin")
		adminKey := rigKey(t, pool, admin, apikeys.Grant{Level: apikeys.LevelRead, Scope: apikeys.Scope{Mode: apikeys.ScopeAll}})
		top, _ := decodeAgenda(t, rg.rest(adminKey, http.MethodGet, "/api/v1/me/agenda", nil, nil))
		var user struct {
			ID      string `json:"id"`
			IsAdmin *bool  `json:"isAdmin"`
		}
		_ = json.Unmarshal(top["user"], &user)
		if user.ID != admin.String() || user.IsAdmin == nil || !*user.IsAdmin {
			t.Errorf("user of an administrator's key = %s, want id %s and isAdmin true", top["user"], admin)
		}
	})
	t.Run("scope of a component", func(t *testing.T) {
		comp := testsupport.SeedComponent(t, pool, o.p, o.id, "agascopecomp", "")
		var compName string
		if err := pool.QueryRow(context.Background(), `SELECT name FROM components WHERE id = $1`, comp).Scan(&compName); err != nil {
			t.Fatal(err)
		}
		for _, query := range []string{"?component=" + comp.String(), "?project=" + o.px + "&component=" + comp.String()} {
			top, _ := decodeAgenda(t, rg.rest(o.key, http.MethodGet, "/api/v1/me/agenda"+query, nil, nil))
			var scope struct {
				Project   map[string]any `json:"project"`
				Component map[string]any `json:"component"`
			}
			_ = json.Unmarshal(top["scope"], &scope)
			if scope.Project["id"] != o.p.String() {
				t.Errorf("%s: scope.project = %v, want the project %s of the component", query, scope.Project, o.px)
			}
			want := map[string]any{"id": comp.String(), "name": compName}
			if fmt.Sprint(scope.Component) != fmt.Sprint(want) {
				t.Errorf("%s: scope.component = %v, want %v", query, scope.Component, want)
			}
		}
	})
	t.Run("rows", func(t *testing.T) {
		_, s := decodeAgenda(t, rg.rest(o.key, http.MethodGet, "/api/v1/me/agenda?limit=3", nil, nil))
		for _, section := range []string{"myInProgress", "blocked"} {
			for _, row := range s[section] {
				if _, ok := row["labels"]; !ok {
					t.Errorf("a %s row has no labels member: %v", section, memberNames(row))
				}
			}
		}
		for _, row := range s["readyForMe"] {
			if _, ok := row["labels"]; ok {
				t.Errorf("a readyForMe row carries labels: %s", row["labels"])
			}
			if _, ok := row["title"]; !ok {
				t.Errorf("a readyForMe row is not an issue row: %v", memberNames(row))
			}
		}
		for _, row := range s["recentActivity"] {
			if got, want := memberNames(row), []string{"actor", "at", "issueId", "title", "type"}; !slices.Equal(got, want) {
				t.Errorf("a recentActivity entry has %v, want %v", got, want)
			}
		}
		for section, rows := range s {
			if len(rows) > 3 {
				t.Errorf("%s holds %d rows with limit 3", section, len(rows))
			}
		}
	})
	t.Run("key of one project", func(t *testing.T) {
		keyOfP := rigKey(t, pool, o.id, apikeys.Grant{Level: apikeys.LevelRead,
			Scope: apikeys.Scope{Mode: apikeys.ScopeProjects, Projects: []uuid.UUID{o.p}}})
		c := rg.rest(keyOfP, http.MethodGet, "/api/v1/me/agenda?limit=25", nil, nil)
		_, s := decodeAgenda(t, c)
		for _, of := range []string{inQ, readyQ, q.String()} {
			if strings.Contains(string(c.body), `"`+of+`"`) {
				t.Errorf("the answer to a key of %s carries %s of another project", o.px, of)
			}
		}
		if got := s.ids(t, "myInProgress"); len(got) != 2 {
			t.Errorf("myInProgress of the key of P = %v, want the two issues of P", got)
		}
	})
}

// TestGetAgenda_Fields — matrix row 33: fields= projects the rows of the
// three issue sections only.
func TestGetAgenda_Fields(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	rg := newResourceRig(t, pool)
	o := newAgendaOwner(t, pool, "agf")
	inProgress, ready, blocked := o.sections(t, pool, 1)
	for _, id := range []string{inProgress[0], ready[0], blocked[0]} {
		if _, err := pool.Exec(context.Background(), `INSERT INTO issue_labels (issue_id, label) VALUES ($1, 'agflabel')`, id); err != nil {
			t.Fatalf("label %s: %v", id, err)
		}
	}
	get := func(fields string) restCall {
		return rg.rest(o.key, http.MethodGet, "/api/v1/me/agenda?fields="+fields, nil, nil)
	}

	top, s := decodeAgenda(t, get("title"))
	for _, section := range []string{"myInProgress", "readyForMe", "blocked"} {
		if len(s[section]) != 1 {
			t.Fatalf("%s holds %d rows, want 1", section, len(s[section]))
		}
		if got := memberNames(s[section][0]); !slices.Equal(got, []string{"id", "title"}) {
			t.Errorf("fields=title: a %s row has %v, want id and title", section, got)
		}
	}
	if got := memberNames(s["recentActivity"][0]); !slices.Equal(got, []string{"actor", "at", "issueId", "title", "type"}) {
		t.Errorf("fields=title projected recentActivity: %v", got)
	}
	var user map[string]any
	_ = json.Unmarshal(top["user"], &user)
	if len(user) != 4 {
		t.Errorf("fields=title projected user: %v", user)
	}
	for _, m := range []string{"executor", "scope", "summary"} {
		if _, ok := top[m]; !ok {
			t.Errorf("fields=title dropped %s", m)
		}
	}

	_, s = decodeAgenda(t, get("labels"))
	for _, section := range []string{"myInProgress", "blocked"} {
		if got := memberNames(s[section][0]); !slices.Equal(got, []string{"id", "labels"}) {
			t.Errorf("fields=labels: a %s row has %v, want id and labels", section, got)
		}
	}
	if got := memberNames(s["readyForMe"][0]); !slices.Equal(got, []string{"id"}) {
		t.Errorf("fields=labels: a readyForMe row has %v, want id alone", got)
	}

	wantProblem(t, "unknown field", get("nosuchfield"), http.StatusBadRequest, "validation_error")
}

var errAgendaInjected = fmt.Errorf("injected failure")

// failingSection fails one section of real sources.
func failingSection(d agenda.Deps, s agenda.Section) agenda.Deps {
	switch s {
	case agenda.InProgress:
		d.Assigned = failAssignedSource{d.Assigned, false}
	case agenda.Blocked:
		d.Assigned = failAssignedSource{d.Assigned, true}
	case agenda.Ready:
		d.Ready = failReadySource{}
	case agenda.Activity:
		d.Events = failEventsSource{}
	}
	return d
}

type failAssignedSource struct {
	agenda.AssignedLister
	blocked bool
}

func (f failAssignedSource) ListIssues(ctx context.Context, args issues.ListIssuesArgs) (*issues.ListResult, error) {
	if (args.IsBlocked != nil) == f.blocked {
		return nil, errAgendaInjected
	}
	return f.AssignedLister.ListIssues(ctx, args)
}

type failReadySource struct{}

func (failReadySource) ListReadyRanked(context.Context, []uuid.UUID, dependencies.ReadyFilters, int) ([]dependencies.IssueSummary, error) {
	return nil, errAgendaInjected
}

type failEventsSource struct{}

func (failEventsSource) RecentEventsForUser(context.Context, uuid.UUID, authz.Scope, *uuid.UUID, int) ([]issues.UserEventDTO, error) {
	return nil, errAgendaInjected
}

// TestGetAgenda_FailedSectionFailsTheRequest — matrix row 34 (R-3, US-7). A
// source that fails exactly one section, the others real: the answer is 500
// internal_error whole — no section in the body — with the requestId of
// its header and the RateLimit-* headers of its own count. On the same
// world MCP answers that section empty (row 30): the channels differ on
// purpose. Red when REST answers an empty section.
func TestGetAgenda_FailedSectionFailsTheRequest(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	for _, section := range []agenda.Section{agenda.InProgress, agenda.Ready, agenda.Blocked, agenda.Activity} {
		t.Run(section.String(), func(t *testing.T) {
			rg := newResourceRigOf(t, pool, rigStorage{}, nil,
				failingSection(agenda.NewDeps(pool, issues.NewStore(pool), dependencies.NewStore(pool)), section))
			o := newAgendaOwner(t, pool, "agx")
			o.sections(t, pool, 1)
			c := rg.rest(o.key, http.MethodGet, "/api/v1/me/agenda", nil, nil)
			wantProblem(t, section.String(), c, http.StatusInternalServerError, "internal_error")
			body, _ := member(t, c, "requestId")
			var rid string
			_ = json.Unmarshal(body, &rid)
			if rid == "" || rid != c.header.Get(publicapi.RequestIDHeader) {
				t.Errorf("requestId %q, header %q: want the same id", rid, c.header.Get(publicapi.RequestIDHeader))
			}
			for _, h := range []string{"RateLimit-Limit", "RateLimit-Remaining", "RateLimit-Reset"} {
				if c.header.Get(h) == "" {
					t.Errorf("the 500 carries no %s", h)
				}
			}
			for _, m := range []string{"myInProgress", "readyForMe", "blocked", "recentActivity", "summary"} {
				if _, ok := member(t, c, m); ok {
					t.Errorf("the 500 carries the section %s", m)
				}
			}
		})
	}
}

// countedRequest marks the context of a request whose statements count.
type countedRequest struct{}

// statementCounter counts the statements of marked contexts: queries, and
// the queries of a batch (the sample: cmd/api key_scope_cost_test.go).
type statementCounter struct {
	mu sync.Mutex
	n  int
}

func (c *statementCounter) add(ctx context.Context, k int) {
	if on, _ := ctx.Value(countedRequest{}).(bool); on {
		c.mu.Lock()
		c.n += k
		c.mu.Unlock()
	}
}

func (c *statementCounter) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	c.add(ctx, 1)
	return ctx
}

func (c *statementCounter) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (c *statementCounter) TraceBatchStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceBatchStartData) context.Context {
	if d.Batch != nil {
		c.add(ctx, d.Batch.Len())
	}
	return ctx
}

func (c *statementCounter) TraceBatchQuery(context.Context, *pgx.Conn, pgx.TraceBatchQueryData) {}

func (c *statementCounter) TraceBatchEnd(context.Context, *pgx.Conn, pgx.TraceBatchEndData) {}

// TestGetAgenda_StatementsDoNotGrow — matrix row 35 (OST-3-10, «Limits»):
// the number of SQL statements of one getAgenda is the same with one ready
// row and with limit ready rows, and with one and with twenty projects the
// owner sees and works in. Red when the ready rows are read one by one or
// a section walks the projects. Whether a section evaluates the visibility
// fragment inside its own statement this count does not tell; the plans on
// the stand judge that.
func TestGetAgenda_StatementsDoNotGrow(t *testing.T) {
	url := os.Getenv(testsupport.TestDatabaseURL)
	if url == "" {
		t.Skipf("set %s to run DB-backed tests", testsupport.TestDatabaseURL)
	}
	cfg, err := pgxpool.ParseConfig(url)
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
	rg.restH = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		inner.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), countedRequest{}, true)))
	})

	const limit = 10
	count := func(name string, readyRows, projects int) int {
		o := newAgendaOwner(t, pool, "agn")
		for k := 0; k < readyRows; k++ {
			agendaTask(t, pool, o.p, o.id, o.next(o.px), "open", o.name, k)
		}
		for k := 1; k < projects; k++ {
			p, px := testsupport.SeedProject(t, pool, o.id, "agnp")
			agendaTask(t, pool, p, o.id, px+"-1", "in_progress", o.name, k)
		}
		counter.mu.Lock()
		counter.n = 0
		counter.mu.Unlock()
		_, s := decodeAgenda(t, rg.rest(o.key, http.MethodGet, fmt.Sprintf("/api/v1/me/agenda?limit=%d", limit), nil, nil))
		if got := len(s["readyForMe"]); got != readyRows {
			t.Fatalf("%s: readyForMe holds %d rows, want %d", name, got, readyRows)
		}
		counter.mu.Lock()
		defer counter.mu.Unlock()
		return counter.n
	}
	base := count("one ready row", 1, 1)
	if base == 0 {
		t.Fatal("no statement counted: the tracer does not see the request")
	}
	if n := count("limit ready rows", limit, 1); n != base {
		t.Errorf("getAgenda ran %d statements with %d ready rows and %d with one", n, limit, base)
	}
	if n := count("twenty projects", 1, 20); n != base {
		t.Errorf("getAgenda ran %d statements over twenty projects and %d over one", n, base)
	}
}

// revokingReady is the ready source of the real store that, in the request
// whose candidates it returns, confirms the project of gone is in the
// memoised horizon, revokes the reader's membership of it, and confirms the
// memo still holds it.
type revokingReady struct {
	t       *testing.T
	inner   agenda.ReadyLister
	pool    *pgxpool.Pool
	project uuid.UUID
	reader  uuid.UUID
	gone    string
	done    bool
}

func (r *revokingReady) ListReadyRanked(ctx context.Context, projects []uuid.UUID, f dependencies.ReadyFilters, limit int) ([]dependencies.IssueSummary, error) {
	rows, err := r.inner.ListReadyRanked(ctx, projects, f, limit)
	if err != nil || r.done {
		return rows, err
	}
	r.done = true
	holds := func() bool {
		_, visible, err := authz.FromContext(ctx).Bind(ctx, r.pool)
		if err != nil {
			r.t.Errorf("Bind: %v", err)
		}
		return slices.Contains(visible, r.project)
	}
	if !slices.ContainsFunc(rows, func(s dependencies.IssueSummary) bool { return s.ID == r.gone }) {
		r.t.Errorf("the candidates %v do not hold %s: the case does not exercise a revocation", rows, r.gone)
	}
	if !holds() {
		r.t.Error("before the revocation the horizon of the request does not hold the project")
	}
	if _, err := r.pool.Exec(context.Background(),
		`DELETE FROM project_members WHERE project_id = $1 AND user_id = $2`, r.project, r.reader); err != nil {
		r.t.Errorf("revoke: %v", err)
	}
	if !holds() {
		r.t.Error("after the revocation the memoised horizon no longer holds the project: the case does not exercise a stale set")
	}
	return rows, nil
}

// TestGetAgenda_ReadyRowRevokedAfterChoice — matrix row 106 (INV-2,
// OST-3-9): the request's context carries the memo of the visible set
// (authz.RequestCache in front of the router) through the choice of the
// candidates and the read of the rows; the reader's access to the project
// of a ready issue is revoked between them. The answer leaves that issue
// out, keeps the others in their order, and summary counts what was given
// out. Red when the rows are read with SummariesForIDs, with the memoised
// set, or summary is counted before the rows were read.
func TestGetAgenda_ReadyRowRevokedAfterChoice(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	owner, _ := testsupport.SeedUser(t, pool, "user")
	reader, readerName := testsupport.SeedUser(t, pool, "user")
	space := testsupport.SeedSpace(t, pool, owner)
	p1, p1x := testsupport.SeedProjectInSpace(t, pool, owner, space, "agvp")
	p2, p2x := testsupport.SeedProjectInSpace(t, pool, owner, space, "agvq")
	testsupport.AddProjectMember(t, pool, p1, reader, "member")
	testsupport.AddProjectMember(t, pool, p2, reader, "member")
	// Ready order: priority, then freshness, then id — all priority 2, so
	// freshness: b (min 9), gone (min 8), a (min 7).
	b := agendaTask(t, pool, p2, owner, p2x+"-1", "open", readerName, 9)
	gone := agendaTask(t, pool, p1, owner, p1x+"-1", "open", readerName, 8)
	a := agendaTask(t, pool, p2, owner, p2x+"-2", "open", readerName, 7)

	revoking := &revokingReady{t: t, pool: pool, project: p1, reader: reader, gone: gone}
	sections := agenda.NewDeps(pool, issues.NewStore(pool), dependencies.NewStore(pool))
	revoking.inner = sections.Ready
	sections.Ready = revoking
	rg := newResourceRigOf(t, pool, rigStorage{}, nil, sections)
	rg.restH = authz.RequestCache(rg.restH)
	key := rigKey(t, pool, reader, apikeys.Grant{Level: apikeys.LevelRead, Scope: apikeys.Scope{Mode: apikeys.ScopeAll}})

	top, s := decodeAgenda(t, rg.rest(key, http.MethodGet, "/api/v1/me/agenda", nil, nil))
	if !revoking.done {
		t.Fatal("the ready source was not asked")
	}
	if got, want := s.ids(t, "readyForMe"), []string{b, a}; !slices.Equal(got, want) {
		t.Errorf("readyForMe = %v, want %v", got, want)
	}
	// The summary counts the rows given out — the two ready rows, not the
	// three the source found — and names the latest event of the answer.
	var summary string
	var activity []issues.UserEventDTO
	_ = json.Unmarshal(top["summary"], &summary)
	if err := json.Unmarshal(top["recentActivity"], &activity); err != nil {
		t.Fatalf("recentActivity: %v", err)
	}
	if want := agenda.Summarize(len(s.ids(t, "myInProgress")), 2, len(s.ids(t, "blocked")), activity); summary != want {
		t.Errorf("summary = %q, want the summary of the rows given out %q", summary, want)
	}
}

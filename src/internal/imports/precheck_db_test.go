package imports

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"skein-api/internal/dependencies"
	"skein-api/internal/issueops"
	"skein-api/internal/projects"
	"skein-api/internal/testsupport"
)

// dbEnv: alice imports into her project p. carol owns hidden, in the same
// space, which alice does not see; alice is a member of far, a project of
// another space; bob is a member of p.
type dbEnv struct {
	t       *testing.T
	pool    *pgxpool.Pool
	checker DBChecker
	alice   uuid.UUID
	bob     uuid.UUID
	carol   uuid.UUID
	p       uuid.UUID
	pPrefix string
	hidden  uuid.UUID
	hPrefix string
	far     uuid.UUID
	fPrefix string
}

func newDBEnv(t *testing.T) *dbEnv {
	t.Helper()
	pool := testsupport.NewTestPool(t)
	e := &dbEnv{t: t, pool: pool}
	e.alice, _ = testsupport.SeedUser(t, pool, "")
	e.bob, _ = testsupport.SeedUser(t, pool, "")
	e.carol, _ = testsupport.SeedUser(t, pool, "")
	e.p, e.pPrefix = testsupport.SeedProject(t, pool, e.alice, "imp")
	testsupport.AddProjectMember(t, pool, e.p, e.bob, "member")
	e.hidden, e.hPrefix = testsupport.SeedProject(t, pool, e.carol, "imphid")
	space := testsupport.SeedSpace(t, pool, e.alice)
	e.far, e.fPrefix = testsupport.SeedProjectInSpace(t, pool, e.alice, space, "impfar")
	e.checker = DBChecker{Pool: pool, Projects: projects.NewStore(pool), Deps: dependencies.NewStore(pool)}
	// The rows of the imports that refer to the projects without a cascade
	// go before the projects (this cleanup runs before theirs): otherwise
	// a project stays behind in the shared test space.
	t.Cleanup(func() {
		ctx := context.Background()
		ids := []uuid.UUID{e.p, e.hidden, e.far}
		for _, q := range []string{
			`DELETE FROM import_attempts WHERE project_id = ANY($1::uuid[]) OR owner_project_id = ANY($1::uuid[])`,
			`DELETE FROM imports WHERE project_id = ANY($1::uuid[])`,
			`DELETE FROM import_uploads WHERE project_id = ANY($1::uuid[])`,
		} {
			if _, err := pool.Exec(ctx, q, ids); err != nil {
				t.Errorf("removing the imports of the test projects: %v", err)
			}
		}
	})
	return e
}

// issue seeds an issue of project with the next free suffix of prefix.
func (e *dbEnv) issue(project uuid.UUID, prefix, suffix, status string) string {
	e.t.Helper()
	return testsupport.SeedIssue(e.t, e.pool, project, e.alice, prefix+"-"+suffix, "Seeded "+suffix, status, 2)
}

func (e *dbEnv) exec(sql string, args ...any) {
	e.t.Helper()
	if _, err := e.pool.Exec(context.Background(), sql, args...); err != nil {
		e.t.Fatalf("%s: %v", sql, err)
	}
}

func (e *dbEnv) component(project uuid.UUID) uuid.UUID {
	e.t.Helper()
	id := uuid.Must(uuid.NewRandom())
	e.exec(`INSERT INTO components (id, project_id, name, description, created_by, created_at, updated_at)
VALUES ($1, $2, $3, '', $4, now(), now())`, id, project, "c"+id.String()[:8], e.alice)
	return id
}

// manifestFor builds a manifest addressed to project p by its UUID.
func (e *dbEnv) manifestFor(top string, items, edges []string) string {
	head := `"importId":"imp-db","project":"` + e.p.String() + `"`
	if top != "" {
		head += "," + top
	}
	return manifest(head, items, edges)
}

func (e *dbEnv) check(in string, opt CheckOptions) Precheck {
	e.t.Helper()
	m := parsed(e.t, in)
	if opt.UserID == uuid.Nil {
		opt.UserID = e.alice
	}
	p, f := e.checker.Check(context.Background(), m, opt)
	if f != nil {
		e.t.Fatalf("precheck refused the call: %s %s", f.Code, f.Message)
	}
	return p
}

// tableState is the number of rows and the newest xmin of a table: a write
// in any form moves one of them.
type tableState struct {
	rows int64
	xmin string
}

var watchedTables = []string{"issues", "dependencies", "events", "projects", "project_counters",
	"components", "issue_components", "notifications"}

func readTables(t *testing.T, pool *pgxpool.Pool) map[string]tableState {
	t.Helper()
	out := map[string]tableState{}
	for _, table := range watchedTables {
		var s tableState
		err := pool.QueryRow(context.Background(),
			`SELECT count(*), coalesce(max(xmin::text::bigint), 0)::text FROM `+table).Scan(&s.rows, &s.xmin)
		if err != nil {
			t.Fatalf("read %s: %v", table, err)
		}
		out[table] = s
	}
	return out
}

func reportBytes(t *testing.T, p Precheck) string {
	t.Helper()
	errs, count := ReportErrors(p.Diagnostics)
	warns, _ := ReportErrors(p.Warnings)
	raw, err := json.Marshal(map[string]any{"errors": errs, "errorCount": count, "warnings": warns})
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// TestPrecheckDB_OneSummaryNoWrites — matrix row 14 (R-6, INV-22): the
// precheck gives one summary of the defects of the manifest and of the
// database in the order of INV-22, writes nothing, and a second run gives
// the same bytes.
func TestPrecheckDB_OneSummaryNoWrites(t *testing.T) {
	e := newDBEnv(t)
	closed := e.issue(e.p, e.pPrefix, "1", "closed")
	e.exec(`UPDATE issues SET external_ref = 'EXT-7' WHERE id = $1`, closed)
	in := e.manifestFor(`"root":{"parentId":"`+closed+`"}`, []string{
		it("a", `"externalRef":"EXT-7"`),
		it("b", `"parent":"zz"`),
		it("c", `"closeTargetId":"`+e.pPrefix+`-999","status":"closed","closeOutcome":"duplicate"`),
	}, []string{
		edge(`"from":"a","toId":"` + e.pPrefix + `-998","type":"blocks"`),
		edge(`"from":"a","to":"a","type":"related"`),
	})

	before := readTables(t, e.pool)
	first := e.check(in, CheckOptions{DupCheck: true})
	second := e.check(in, CheckOptions{DupCheck: true})
	after := readTables(t, e.pool)
	if !reflect.DeepEqual(before, after) {
		t.Errorf("the precheck wrote: tables before %+v, after %+v", before, after)
	}

	sameFound(t, first.Diagnostics, []found{
		{"parent_closed", "root.parentId", ""},
		{"unknown_key", "items[1].parent", "b"},
		{"issue_not_found", "items[2].closeTargetId", "c"},
		{"issue_not_found", "edges[0].toId", "a"},
		{"dependency_self_reference", "edges[1].to", "a"},
	})
	if a, b := reportBytes(t, first), reportBytes(t, second); a != b {
		t.Errorf("two runs differ:\n%s\n%s", a, b)
	}
	var refWarn *Diagnostic
	for i := range first.Warnings {
		if first.Warnings[i].Code == WarningExternalRefDuplicate {
			refWarn = &first.Warnings[i]
		}
	}
	if refWarn == nil || !reflect.DeepEqual(refWarn.Existing, []string{closed}) || refWarn.Path != "items[0].externalRef" {
		t.Errorf("externalRef warning %+v, want items[0].externalRef naming %s", refWarn, closed)
	}
}

// TestPrecheckDB_UnreachableIsOneAnswer — matrix row 15 (the edge "not found
// or not visible", INV-29): for root.parentId, toId, closeTargetId and
// componentIds, a missing id, an id in a hidden project and an id in
// another space give the same code and fields, without the state or the id
// of the target.
func TestPrecheckDB_UnreachableIsOneAnswer(t *testing.T) {
	e := newDBEnv(t)
	hiddenIssue := e.issue(e.hidden, e.hPrefix, "1", "standing")
	farIssue := e.issue(e.far, e.fPrefix, "1", "closed")
	missing := e.pPrefix + "-4040"
	targets := map[string]string{"missing": missing, "hidden": hiddenIssue, "other space": farIssue}

	kinds := []struct {
		name  string
		build func(id string) string
		want  found
	}{
		{"root.parentId", func(id string) string {
			return e.manifestFor(`"root":{"parentId":"`+id+`"}`, []string{it("a", `"status":"standing"`)}, nil)
		}, found{"parent_not_found", "root.parentId", ""}},
		{"toId", func(id string) string {
			return e.manifestFor("", []string{it("a", "")}, []string{edge(`"from":"a","toId":"` + id + `","type":"blocks"`)})
		}, found{"issue_not_found", "edges[0].toId", "a"}},
		{"closeTargetId", func(id string) string {
			return e.manifestFor("", []string{it("a", `"status":"closed","closeOutcome":"superseded","closeTargetId":"`+id+`"`)}, nil)
		}, found{"issue_not_found", "items[0].closeTargetId", "a"}},
	}
	for _, k := range kinds {
		t.Run(k.name, func(t *testing.T) {
			var first string
			for _, variant := range []string{"missing", "hidden", "other space"} {
				id := targets[variant]
				p := e.check(k.build(id), CheckOptions{})
				sameFound(t, p.Diagnostics, []found{k.want})
				got := reportBytes(t, p)
				if strings.Contains(got, id) {
					t.Errorf("%s: the summary names the unreachable id %s: %s", variant, id, got)
				}
				if first == "" {
					first = got
				} else if got != first {
					t.Errorf("%s differs from missing:\n%s\n%s", variant, got, first)
				}
			}
		})
	}
	t.Run("componentIds", func(t *testing.T) {
		var first string
		for _, c := range []uuid.UUID{uuid.Must(uuid.NewRandom()), e.component(e.hidden), e.component(e.far)} {
			p := e.check(e.manifestFor("", []string{it("a", `"componentIds":["`+c.String()+`"]`)}, nil), CheckOptions{})
			sameFound(t, p.Diagnostics, []found{{"components_wrong_project", "items[0].componentIds", "a"}})
			got := reportBytes(t, p)
			if strings.Contains(got, c.String()) {
				t.Errorf("the summary names the component %s: %s", c, got)
			}
			if first == "" {
				first = got
			} else if got != first {
				t.Errorf("component answers differ:\n%s\n%s", got, first)
			}
		}
	})
}

// TestPrecheckDB_Warnings — matrix row 16 (SC-018, dupCheck): a matching
// externalRef warns with the id of the existing issue; dupCheck=warn names
// at most 5 similar issues of the project; without the semantic layer the
// search warns dup_check_degraded; none of them refuses.
func TestPrecheckDB_Warnings(t *testing.T) {
	e := newDBEnv(t)
	const title = "Rotate the signing keys of the billing gateway"
	var seeded []string
	for i := 1; i <= 8; i++ {
		id := testsupport.SeedIssue(t, e.pool, e.p, e.alice, fmt.Sprintf("%s-%d", e.pPrefix, i), title, "open", 2)
		seeded = append(seeded, id)
	}
	e.exec(`UPDATE issues SET external_ref = 'EXT-1' WHERE id = $1`, seeded[2])
	in := e.manifestFor("", []string{
		item(`"key":"b","type":"task","title":"Write the quarterly accessibility audit for the mobile onboarding","externalRef":"EXT-2"`),
		item(`"key":"a","type":"task","title":` + quote(title) + `,"externalRef":"EXT-1"`),
	}, nil)

	p := e.check(in, CheckOptions{DupCheck: true})
	sameFound(t, p.Diagnostics, nil)
	wantOrder := []found{
		{WarningDupCheckDegraded, "", ""},
		{WarningPossibleDuplicate, "items[1]", "a"},
		{WarningExternalRefDuplicate, "items[1].externalRef", "a"},
	}
	if got := foundOf(p.Warnings); len(got) < len(wantOrder) || !reflect.DeepEqual(got[:len(wantOrder)], wantOrder) {
		t.Errorf("the warnings start with %v, want %v", got, wantOrder)
	}
	byCode := map[string][]Diagnostic{}
	for _, w := range p.Warnings {
		byCode[w.Code] = append(byCode[w.Code], w)
	}
	if ref := byCode[WarningExternalRefDuplicate]; len(ref) != 1 || !reflect.DeepEqual(ref[0].Existing, []string{seeded[2]}) {
		t.Errorf("externalRef warnings %+v, want one naming %s", ref, seeded[2])
	}
	similar := byCode[WarningPossibleDuplicate]
	if len(similar) == 0 || similar[0].Path != "items[1]" {
		t.Fatalf("similar warnings %+v, want one on items[1]", similar)
	}
	if n := len(similar[0].Existing); n != 5 {
		t.Errorf("similar issues named: %d, want the first 5 of the 8 matches", n)
	}
	for _, id := range similar[0].Existing {
		if !strings.HasPrefix(id, e.pPrefix+"-") {
			t.Errorf("similar issue %s is not of the target project", id)
		}
	}
	if deg := byCode[WarningDupCheckDegraded]; len(deg) != 1 {
		t.Errorf("dup_check_degraded warnings %d, want 1: the store has no embedder", len(deg))
	}

	quiet := e.check(in, CheckOptions{})
	if len(quiet.Warnings) != 1 || quiet.Warnings[0].Code != WarningExternalRefDuplicate {
		t.Errorf("without dupCheck the warnings are %+v, want only the externalRef match", foundOf(quiet.Warnings))
	}
}

// TestPrecheckDB_Gates — matrix row 17 (INV-7, INV-24, existing targets):
// each gate of skein_create and skein_dep_add answers in the precheck.
func TestPrecheckDB_Gates(t *testing.T) {
	e := newDBEnv(t)
	standing := e.issue(e.p, e.pPrefix, "1", "standing")
	closed := e.issue(e.p, e.pPrefix, "2", "closed")

	t.Run("no right to create in the project", func(t *testing.T) {
		m := parsed(t, manifest(`"importId":"imp-db","project":"`+e.hidden.String()+`"`, []string{it("a", "")}, nil))
		_, f := e.checker.Check(context.Background(), m, CheckOptions{UserID: e.alice})
		if f == nil || f.Code != "project_not_found" {
			t.Fatalf("got %+v, want project_not_found", f)
		}
	})

	cases := []struct {
		name  string
		top   string
		items []string
		edges []string
		want  []found
	}{
		{name: "assignee by id outside the project",
			items: []string{it("b", `"assignee":"`+e.bob.String()+`"`), it("a", `"assignee":"`+e.carol.String()+`"`)},
			want:  []found{{"assignee_not_allowed", "items[1].assignee", "a"}}},
		{name: "assignee by id of a member, and unassigned",
			items: []string{it("a", `"assignee":"`+e.bob.String()+`"`), it("b", `"unassigned":true`)}},
		{name: "blocks and waits-for at an existing standing issue, related allowed",
			items: []string{it("a", "")},
			edges: []string{edge(`"from":"a","toId":"` + standing + `","type":"related"`),
				edge(`"from":"a","toId":"` + standing + `","type":"blocks"`),
				edge(`"from":"a","toId":"` + standing + `","type":"waits-for"`)},
			want: []found{{"blocker_target_standing", "edges[1].toId", "a"}, {"blocker_target_standing", "edges[2].toId", "a"}}},
		{name: "standing under an existing standing parent",
			top:   `"root":{"parentId":"` + standing + `"}`,
			items: []string{it("a", `"status":"standing"`), it("b", "")},
			want:  []found{{"nested_standing_forbidden", "items[0].status", "a"}}},
		{name: "existing closed parent",
			top:   `"root":{"parentId":"` + closed + `"}`,
			items: []string{it("a", "")},
			want:  []found{{"parent_closed", "root.parentId", ""}}},
		{name: "component of another project",
			items: []string{it("b", `"componentIds":["`+e.component(e.p).String()+`"]`), it("a", `"componentIds":["`+e.component(e.far).String()+`"]`)},
			want:  []found{{"components_wrong_project", "items[1].componentIds", "a"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := e.check(e.manifestFor(tc.top, tc.items, tc.edges), CheckOptions{})
			sameFound(t, p.Diagnostics, tc.want)
		})
	}

	t.Run("explicit id already taken", func(t *testing.T) {
		e.exec(`UPDATE projects SET default_id_mode = 'custom' WHERE id = $1`, e.p)
		taken := e.issue(e.p, e.pPrefix, "taken", "open")
		p := e.check(e.manifestFor("", []string{
			it("a", `"id":"`+taken+`"`), it("b", `"id":"`+e.pPrefix+`-free"`), it("c", `"id":"`+e.pPrefix+`-free"`),
		}, nil), CheckOptions{})
		sameFound(t, p.Diagnostics, []found{{"id_taken", "items[0].id", "a"}, {"id_taken", "items[2].id", "c"}})
	})
}

// TestPrecheckDB_WindowEnds — INV-19: a precheck whose window is over before
// it is done is import_precheck_timeout, not internal_error.
func TestPrecheckDB_WindowEnds(t *testing.T) {
	e := newDBEnv(t)
	m := parsed(t, e.manifestFor("", []string{it("a", "")}, nil))
	for name, ctx := range map[string]func() (context.Context, context.CancelFunc){
		"cancelled": func() (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			return ctx, cancel
		},
		"deadline passed": func() (context.Context, context.CancelFunc) {
			return context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		},
	} {
		t.Run(name, func(t *testing.T) {
			c, cancel := ctx()
			defer cancel()
			_, f := e.checker.Check(c, m, CheckOptions{UserID: e.alice})
			if f == nil || f.Code != "import_precheck_timeout" {
				t.Errorf("precheck after its window: %+v, want import_precheck_timeout", f)
			}
		})
	}

	// The window ends while the precheck's own query of the database is in
	// flight: the query waits for a lock another transaction holds, and the
	// window is cancelled only once the database shows that wait.
	t.Run("during its query of the database", func(t *testing.T) {
		parent := e.issue(e.p, e.pPrefix, "winroot", "open")
		m := parsed(t, e.manifestFor(`"root":{"parentId":"`+parent+`"}`, []string{it("a", "")}, nil))
		bg := context.Background()
		lock, err := e.pool.Begin(bg)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = lock.Rollback(bg) }()
		if _, err := lock.Exec(bg, `LOCK TABLE issues IN ACCESS EXCLUSIVE MODE`); err != nil {
			t.Fatal(err)
		}

		wctx, cancel := context.WithCancel(bg)
		defer cancel()
		out := make(chan *issueops.Failure, 1)
		go func() {
			_, f := e.checker.Check(wctx, m, CheckOptions{UserID: e.alice})
			out <- f
		}()
		// The first query of the precheck that touches issues waits for the
		// lock; which step that is does not matter, only that the window
		// ends while a query of the precheck is in flight.
		deadline := time.Now().Add(30 * time.Second)
		for {
			var waiting []string
			rows, err := e.pool.Query(bg, `
SELECT query FROM pg_stat_activity
 WHERE datname = current_database() AND wait_event_type = 'Lock'
   AND pid <> pg_backend_pid()`)
			if err != nil {
				t.Fatal(err)
			}
			for rows.Next() {
				var q string
				if err := rows.Scan(&q); err != nil {
					t.Fatal(err)
				}
				waiting = append(waiting, q)
			}
			rows.Close()
			if len(waiting) > 0 {
				t.Logf("the window ends while the precheck waits in: %s", strings.Join(strings.Fields(waiting[0]), " "))
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("the precheck never waited for the lock on issues")
			}
			time.Sleep(20 * time.Millisecond)
		}
		cancel()
		f := <-out
		_ = lock.Rollback(bg)
		if f == nil || f.Code != "import_precheck_timeout" {
			t.Errorf("window ended in the precheck query: %+v, want import_precheck_timeout", f)
		}
	})
}

// TestPrecheckDB_ReadsNoProjectCounters: the check of a manifest without
// edges reads the project's id prefix and id mode, not the project card,
// whose counters aggregate every dependency of the project. A transaction
// holds dependencies locked: the check finishes without waiting for it.
// The counters on a project of 10 000 issues once took the whole window of
// the call.
func TestPrecheckDB_ReadsNoProjectCounters(t *testing.T) {
	e := newDBEnv(t)
	m := parsed(t, e.manifestFor("", []string{it("a", ""), it("b", "")}, nil))
	bg := context.Background()
	lock, err := e.pool.Begin(bg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Rollback(bg) }()
	if _, err := lock.Exec(bg, `LOCK TABLE dependencies IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}

	wctx, cancel := context.WithTimeout(bg, 30*time.Second)
	defer cancel()
	type result struct {
		p Precheck
		f *issueops.Failure
	}
	out := make(chan result, 1)
	go func() {
		p, f := e.checker.Check(wctx, m, CheckOptions{UserID: e.alice})
		out <- result{p, f}
	}()
	for {
		select {
		case r := <-out:
			if r.f != nil {
				t.Fatalf("precheck failed: %+v", r.f)
			}
			if len(r.p.Diagnostics) != 0 || r.p.ProjectID != e.p {
				t.Fatalf("precheck: project %s diagnostics %+v, want %s and none", r.p.ProjectID, r.p.Diagnostics, e.p)
			}
			return
		case <-time.After(20 * time.Millisecond):
		}
		var waiting []string
		rows, err := e.pool.Query(bg, `
SELECT query FROM pg_stat_activity
 WHERE datname = current_database() AND wait_event_type = 'Lock'
   AND pid <> pg_backend_pid()`)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var q string
			if err := rows.Scan(&q); err != nil {
				t.Fatal(err)
			}
			waiting = append(waiting, q)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		if len(waiting) > 0 {
			cancel()
			_ = lock.Rollback(bg)
			<-out
			t.Fatalf("the precheck waited for the dependencies in: %s", strings.Join(strings.Fields(waiting[0]), " "))
		}
	}
}

// TestPrecheckDB_UsesTheProjectOfTheCall: the check works on the project
// the call resolved the handle to and does not resolve the handle again,
// so a handle that now names another project does not move the import
// there (the record, its upload and the check name one project).
func TestPrecheckDB_UsesTheProjectOfTheCall(t *testing.T) {
	e := newDBEnv(t)
	m := parsed(t, manifest(`"importId":"imp-once","project":"`+e.far.String()+`"`, []string{it("a", "")}, nil))
	p, f := e.checker.Check(context.Background(), m, CheckOptions{UserID: e.alice, ProjectID: e.p})
	if f != nil {
		t.Fatalf("the check refused the call: %s %s", f.Code, f.Message)
	}
	if p.ProjectID != e.p {
		t.Errorf("the check worked on project %s, want the project of the call %s", p.ProjectID, e.p)
	}
}

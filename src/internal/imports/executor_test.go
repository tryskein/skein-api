package imports

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"skein-api/internal/apikeys"
	"skein-api/internal/errcode"
	"skein-api/internal/issues"
	"skein-api/internal/testsupport"
)

// xOptions are the options of an executed call: an agent's atomic import.
func xOptions() CallOptions {
	return CallOptions{Atomic: "all", DupCheck: "off", Kind: "agent_directed"}
}

// xEnv: tEnv with an executor on a hand clock (E fires when the test fires
// it), wired to the intake.
type xEnv struct {
	*tEnv
	x     *Executor
	clock *handClock
	// extra are the projects alice's key writes to besides p and far.
	extra []uuid.UUID
}

func newXEnv(t *testing.T) *xEnv {
	e := newTEnv(t)
	c := &handClock{}
	x := NewExecutor(e.pool, issues.NewStore(e.pool), apikeys.New(e.pool), c)
	e.intake.Executor = x
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = x.Stop(ctx)
	})
	return &xEnv{tEnv: e, x: x, clock: c}
}

// setSeam sets a seam of the package for the test.
func setSeam[T any](t *testing.T, p *T, v T) {
	old := *p
	*p = v
	t.Cleanup(func() { *p = old })
}

// project seeds a project of alice in the shared space with the id mode
// mode ("" keeps counter) and widens alice's key to it.
func (e *xEnv) project(mode string) (uuid.UUID, string) {
	e.t.Helper()
	id, prefix := testsupport.SeedProject(e.t, e.pool, e.alice, "impx")
	e.t.Cleanup(func() {
		_, _ = e.pool.Exec(context.Background(), `DELETE FROM imports WHERE project_id = $1`, id)
	})
	if mode != "" {
		e.exec(`UPDATE projects SET default_id_mode = $2 WHERE id = $1`, id, mode)
	}
	e.widenKey(id)
	return id, prefix
}

// widenKey gives alice a key that writes to p, far, every project widened
// to before and extra.
func (e *xEnv) widenKey(extra ...uuid.UUID) {
	e.t.Helper()
	e.extra = append(e.extra, extra...)
	g := projectsGrant(append([]uuid.UUID{e.p, e.far}, e.extra...)...)
	key := seedKey(e.t, e.pool, e.alice, g)
	e.ctx, e.grant = callCtx(e.alice, key, g, "mcp-session-executor"), g
}

// tree is a manifest of importID for project.
func tree(importID string, project uuid.UUID, top string, items, edges []string) []byte {
	head := `"importId":` + quote(importID) + `,"project":` + quote(project.String())
	if top != "" {
		head += "," + top
	}
	return []byte(manifest(head, items, edges))
}

func (e *xEnv) accept(data []byte) Outcome {
	e.t.Helper()
	c := e.byBytes(data)
	c.Options = xOptions()
	out, err := e.run(c)
	if err != nil {
		e.t.Fatalf("the import call: %v", err)
	}
	if out.Kind != OutcomeAccepted {
		e.t.Fatalf("the import call answered kind %d code %q (%v), want accepted", out.Kind, out.Code, out.ErrorCodes)
	}
	return out
}

func (e *xEnv) wait(ex *Execution) ExecutionResult {
	e.t.Helper()
	select {
	case <-ex.Done():
	case <-time.After(120 * time.Second):
		e.t.Fatalf("the execution of %s did not end", ex.RecordID)
	}
	return ex.Result()
}

func (e *xEnv) execute(data []byte) (Outcome, ExecutionResult) {
	e.t.Helper()
	out := e.accept(data)
	return out, e.wait(e.x.Start(e.ctx, out))
}

func (e *xEnv) state(record uuid.UUID) string {
	e.t.Helper()
	var s string
	if err := e.pool.QueryRow(context.Background(), `SELECT state FROM imports WHERE id = $1`, record).Scan(&s); err != nil {
		e.t.Fatal(err)
	}
	return s
}

// holding counts the records that hold importID in project.
func (e *xEnv) holding(project uuid.UUID, importID string) int {
	return countOf(e.t, e.pool, `SELECT count(*) FROM imports WHERE project_id = $1 AND import_id = $2
   AND state IN ('running', 'succeeded', 'partial')`, project, importID)
}

// imported is the ids of the issues importID created in the projects of
// this test (p, far and extra), in creation order. The projects scope it:
// the importIds are fixed, so a run on a database that earlier runs filled
// holds their issues under the same reason.
func (e *xEnv) imported(importID string) []string {
	e.t.Helper()
	projects := append([]uuid.UUID{e.p, e.far}, e.extra...)
	rows, err := e.pool.Query(context.Background(),
		`SELECT entity_id FROM events WHERE type = 'issue.created' AND reason = $1
   AND project_id = ANY($2::uuid[]) ORDER BY id`, issues.ImportEventReason(importID), projects)
	if err != nil {
		e.t.Fatal(err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		e.t.Fatal(err)
	}
	return ids
}

// lastSnapshot is the newest snapshot of record.
func (e *xEnv) lastSnapshot(record uuid.UUID) Snapshot {
	e.t.Helper()
	var raw []byte
	if err := e.pool.QueryRow(context.Background(), `SELECT document FROM import_result_snapshots
 WHERE import_record_id = $1 ORDER BY pass_no DESC, created_at DESC LIMIT 1`, record).Scan(&raw); err != nil {
		e.t.Fatalf("the snapshot of %s: %v", record, err)
	}
	var s Snapshot
	if err := json.Unmarshal(raw, &s); err != nil {
		e.t.Fatal(err)
	}
	return s
}

func errorCodesOf(s Snapshot) []string {
	var out []string
	for _, d := range s.Errors {
		out = append(out, d.Code)
	}
	return out
}

// idOf is the id the snapshot gives the item key.
func idOf(t *testing.T, s Snapshot, key string) string {
	t.Helper()
	for _, it := range s.Items {
		if it.Key == key {
			if it.ID == "" {
				t.Fatalf("item %s has no id in the snapshot", key)
			}
			return it.ID
		}
	}
	t.Fatalf("no item %s in the snapshot", key)
	return ""
}

// writeTables are the tables a pass writes through the ordinary paths.
var writeTables = []string{"issues", "dependencies", "events", "notifications", "child_counters"}

func tablesOf(t *testing.T, pool *pgxpool.Pool) map[string]tableState {
	t.Helper()
	out := map[string]tableState{}
	for _, table := range writeTables {
		var s tableState
		if err := pool.QueryRow(context.Background(),
			`SELECT count(*), coalesce(max(xmin::text::bigint), 0)::text FROM `+table).Scan(&s.rows, &s.xmin); err != nil {
			t.Fatalf("read %s: %v", table, err)
		}
		out[table] = s
	}
	return out
}

func (e *xEnv) closeIssue(id string) {
	e.exec(`UPDATE issues SET status = 'closed', closed_at = now(), closed_reason = '' WHERE id = $1`, id)
}

func wantFailed(t *testing.T, cell string, res ExecutionResult, code string) {
	t.Helper()
	if res.State != ResultFailed || res.Code != code {
		t.Errorf("%s: the execution ended %+v, want failed with %s", cell, res, code)
	}
}

// TestExecutor_FailureMidway — matrix row 65 (SC-003, INV-1).
func TestExecutor_FailureMidway(t *testing.T) {
	e := newXEnv(t)
	data := tree("x65", e.p, "", []string{it("a", ""), it("b", `"parent":"a"`), it("c", `"parent":"a"`)},
		[]string{edge(`"from":"c","to":"b","type":"blocks"`)})
	before := tablesOf(t, e.pool)
	setSeam(t, &allInsertSeam, func(_ context.Context, _ uuid.UUID, inserted int) error {
		if inserted == 2 {
			return errors.New("a failure forced after two inserts")
		}
		return nil
	})
	out, res := e.execute(data)
	wantFailed(t, "the failure after two inserts", res, errcode.ImportFailed.String())
	if s := e.state(out.RecordID); s != RecordFailed {
		t.Errorf("the record is %s, want failed", s)
	}
	if !sameTables(before, tablesOf(t, e.pool)) {
		t.Errorf("the failed import left issues, edges, events, notifications or counter rows")
	}
	if n := e.holding(e.p, "x65"); n != 0 {
		t.Errorf("%d records still hold the importId", n)
	}

	allInsertSeam = nil
	again, res := e.execute(data)
	if res.State != ResultSucceeded {
		t.Fatalf("the repeat with the same file ended %+v", res)
	}
	if ids := e.imported("x65"); len(ids) != 3 {
		t.Errorf("the repeat created %v, want 3 issues", ids)
	}
	if s := e.state(again.RecordID); s != RecordSucceeded {
		t.Errorf("the repeat's record is %s", s)
	}
}

// TestExecutor_DeadlineE — matrix row 65a (INV-19, INV-20).
func TestExecutor_DeadlineE(t *testing.T) {
	e := newXEnv(t)
	ctx := context.Background()
	data := tree("x65a", e.p, "", []string{it("a", ""), it("b", `"parent":"a"`)}, nil)
	usageBefore := e.usage(e.p)
	before := tablesOf(t, e.pool)
	held := make(chan struct{})
	setSeam(t, &allWritesSeam, func(ctx context.Context, _ uuid.UUID) error {
		closeOnce(held)
		<-ctx.Done()
		return ctx.Err()
	})
	out := e.accept(data)
	ex := e.x.Start(e.ctx, out)
	select {
	case <-held:
	case <-time.After(60 * time.Second):
		t.Fatal("the writes were never held")
	}
	var live bool
	if err := e.pool.QueryRow(ctx, `SELECT expires_at > now() FROM import_leases WHERE import_record_id = $1`, out.RecordID).
		Scan(&live); err != nil || !live {
		t.Fatalf("the lease is not live while the writes are held (%v)", err)
	}
	e.clock.fire()
	res := e.wait(ex)
	wantFailed(t, "E passed", res, errcode.ImportTimeout.String())
	if s := e.state(out.RecordID); s != RecordFailed {
		t.Errorf("the record is %s, want failed", s)
	}
	findings := e.lastSnapshot(out.RecordID).Errors
	if !slices.ContainsFunc(findings, func(d SnapshotDiagnostic) bool {
		return d.Code == errcode.ImportTimeout.String() && strings.Contains(d.Reason, "nothing was written")
	}) {
		t.Errorf("the timeout snapshot has findings %+v, want a timeout that reports a full rollback", findings)
	}
	if !sameTables(before, tablesOf(t, e.pool)) {
		t.Errorf("the timed out import left writes")
	}
	if n := e.holding(e.p, "x65a"); n != 0 {
		t.Errorf("%d records hold the importId", n)
	}
	if n := countOf(t, e.pool, `SELECT count(*) FROM import_storage_reservations WHERE import_record_id = $1`, out.RecordID); n != 0 {
		t.Errorf("%d reservations left", n)
	}
	var snapBytes int64
	if err := e.pool.QueryRow(ctx, `SELECT sum(size_bytes) FROM import_result_snapshots WHERE import_record_id = $1`, out.RecordID).
		Scan(&snapBytes); err != nil {
		t.Fatal(err)
	}
	if got := e.usage(e.p) - usageBefore; got != snapBytes {
		t.Errorf("the space was charged %d bytes, want the snapshot's %d (the reservation is not charged)", got, snapBytes)
	}
	var slot string
	if err := e.pool.QueryRow(ctx, `SELECT state FROM import_report_slots WHERE import_record_id = $1`, out.RecordID).Scan(&slot); err != nil {
		t.Fatal(err)
	}
	if slot != "report" {
		t.Errorf("the slot is %s, want report", slot)
	}
}

// TestExecutor_LiveStateChanged — matrix row 69 (SC-022 for all, R-6).
func TestExecutor_LiveStateChanged(t *testing.T) {
	e := newXEnv(t)
	custom, cPrefix := e.project("custom")

	// change runs fn once, after the plan of the next pass.
	change := func(t *testing.T, fn func()) {
		var once bool
		setSeam(t, &allPlanSeam, func(uuid.UUID, []string) {
			if !once {
				once = true
				fn()
			}
		})
	}
	refused := func(t *testing.T, importID string, data []byte, code string) Outcome {
		t.Helper()
		out, res := e.execute(data)
		wantFailed(t, importID, res, code)
		if ids := e.imported(importID); len(ids) != 0 {
			t.Errorf("%s wrote %v", importID, ids)
		}
		if n := e.holding(out.Precheck.ProjectID, importID); n != 0 {
			t.Errorf("%s: %d records hold the importId", importID, n)
		}
		return out
	}

	t.Run("the existing parent closed", func(t *testing.T) {
		root := e.issue(e.p, e.pPrefix, "69r", "open")
		change(t, func() { e.closeIssue(root) })
		out := refused(t, "x69-root", tree("x69-root", e.p, `"root":{"parentId":`+quote(root)+`}`, []string{it("a", "")}, nil),
			errcode.ParentClosed.String())
		if findings := e.lastSnapshot(out.RecordID).Errors; len(findings) != 1 || findings[0].Path != rootParentPath {
			t.Errorf("the refusal names %+v, want one finding at %s", findings, rootParentPath)
		}
	})
	t.Run("the existing parent deleted before its range is reserved", func(t *testing.T) {
		root := e.issue(e.p, e.pPrefix, "69g", "open")
		var once bool
		setSeam(t, &reserveSeam, func(context.Context) {
			if !once {
				once = true
				e.exec(`DELETE FROM issues WHERE id = $1`, root)
			}
		})
		out, res := e.execute(tree("x69-gone", e.p, `"root":{"parentId":`+quote(root)+`}`, []string{it("a", "")}, nil))
		wantFailed(t, "x69-gone", res, errcode.ParentNotFound.String())
		if errs := e.lastSnapshot(out.RecordID).Errors; len(errs) != 1 || errs[0].Path != rootParentPath {
			t.Errorf("the refusal names %+v, want one finding at %s", errs, rootParentPath)
		}
		if ids := e.imported("x69-gone"); len(ids) != 0 {
			t.Errorf("x69-gone wrote %v", ids)
		}
	})
	t.Run("the target deleted", func(t *testing.T) {
		target := e.issue(e.p, e.pPrefix, "69d", "open")
		change(t, func() { e.exec(`DELETE FROM issues WHERE id = $1`, target) })
		refused(t, "x69-del", tree("x69-del", e.p, "", []string{it("a", "")},
			[]string{edge(`"from":"a","toId":` + quote(target) + `,"type":"blocks"`)}), errcode.IssueNotFound.String())
	})
	t.Run("the explicit id taken", func(t *testing.T) {
		id := cPrefix + "-69"
		change(t, func() { testsupport.SeedIssue(t, e.pool, custom, e.alice, id, "taken meanwhile", "open", 2) })
		refused(t, "x69-id", tree("x69-id", custom, "", []string{it("a", `"id":`+quote(id))}, nil), errcode.IDTaken.String())
	})
	t.Run("the target no longer visible", func(t *testing.T) {
		testsupport.AddProjectMember(t, e.pool, e.hidden, e.alice, "member")
		e.widenKey(e.hidden)
		target := e.issue(e.hidden, e.hPrefix, "69v", "open")
		change(t, func() {
			e.exec(`DELETE FROM project_members WHERE project_id = $1 AND user_id = $2`, e.hidden, e.alice)
		})
		refused(t, "x69-vis", tree("x69-vis", e.p, "", []string{it("a", "")},
			[]string{edge(`"from":"a","toId":` + quote(target) + `,"type":"related"`)}), errcode.IssueNotFound.String())
	})
	t.Run("the target became standing", func(t *testing.T) {
		target := e.issue(e.p, e.pPrefix, "69s", "open")
		change(t, func() { e.exec(`UPDATE issues SET status = 'standing' WHERE id = $1`, target) })
		out := refused(t, "x69-std", tree("x69-std", e.p, "", []string{it("a", "")},
			[]string{edge(`"from":"a","toId":` + quote(target) + `,"type":"blocks"`)}), errcode.BlockerTargetStanding.String())
		projects, err := visibleExternalProjects(e.ctx, e.pool, out.Manifest, e.alice)
		if want := []uuid.UUID{e.p}; err != nil || !slices.Equal(projects, want) {
			t.Errorf("the existing edge target gave authority projects %v (%v), want %v", projects, err, want)
		}
		_, res := e.execute(tree("x69-std-rel", e.p, "", []string{it("a", "")},
			[]string{edge(`"from":"a","toId":` + quote(target) + `,"type":"related"`)}))
		if res.State != ResultSucceeded {
			t.Errorf("related to a standing target ended %+v", res)
		}
	})
	t.Run("closed targets of blocks, related and close", func(t *testing.T) {
		b := e.issue(e.p, e.pPrefix, "69cb", "open")
		r := e.issue(e.p, e.pPrefix, "69cr", "open")
		c := e.issue(e.p, e.pPrefix, "69cc", "open")
		change(t, func() {
			e.closeIssue(b)
			e.closeIssue(r)
			e.closeIssue(c)
		})
		out, res := e.execute(tree("x69-closed", e.p, "",
			[]string{it("a", ""), it("d", `"status":"closed","closeOutcome":"duplicate","closeTargetId":`+quote(c))},
			[]string{edge(`"from":"a","toId":` + quote(b) + `,"type":"blocks"`), edge(`"from":"a","toId":` + quote(r) + `,"type":"related"`)}))
		if res.State != ResultSucceeded {
			t.Fatalf("the import with closed targets ended %+v", res)
		}
		s := e.lastSnapshot(out.RecordID)
		a, d := idOf(t, s, "a"), idOf(t, s, "d")
		for _, w := range []struct{ from, to, typ string }{{a, b, "blocks"}, {a, r, "related"}, {d, c, "duplicates"}} {
			if n := countOf(t, e.pool, `SELECT count(*) FROM dependencies WHERE from_id = $1 AND to_id = $2 AND type = $3`, w.from, w.to, w.typ); n != 1 {
				t.Errorf("edge %s -%s-> %s: %d rows", w.from, w.typ, w.to, n)
			}
		}
		if s.Edges[0].Target == nil || s.Edges[0].Target.Status != issues.StatusClosed {
			t.Errorf("the blocks edge reports target %+v, want the closed status", s.Edges[0].Target)
		}
	})
}

// fixture reads a manifest of testdata with replacements applied.
func fixture(t *testing.T, name string, replace ...string) []byte {
	t.Helper()
	raw, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return []byte(strings.NewReplacer(replace...).Replace(string(raw)))
}

// childCounts is the number of direct children of each parent key.
func childCounts(m *Manifest) map[string]int {
	out := map[string]int{}
	for _, it := range m.Items {
		if it.Parent != "" {
			out[it.Parent]++
		}
	}
	return out
}

// TestExecutor_ReferenceTree — matrix row 70 (SC-010, OST-3-1, path all).
func TestExecutor_ReferenceTree(t *testing.T) {
	e := newXEnv(t)
	ctx := context.Background()

	t.Run("the reference tree", func(t *testing.T) {
		data := fixture(t, "sc010-tree.json", `"import-fixture-sc010"`, quote(e.p.String()))
		m, d := Parse(data)
		if len(d) > 0 {
			t.Fatalf("the fixture does not parse: %+v", foundOf(d))
		}
		counts := childCounts(m)
		type seen struct {
			id   string
			last *int
		}
		var atCommit []seen
		setSeam(t, &allCommitSeam, func(record uuid.UUID) {
			rows, err := e.pool.Query(ctx, `
SELECT i.planned_issue_id, c.last_child
  FROM import_items i JOIN issues s ON s.id = i.planned_issue_id
  LEFT JOIN child_counters c ON c.parent_id = i.planned_issue_id
 WHERE i.import_record_id = $1 AND i.parent_key IS DISTINCT FROM 'x' AND i.item_key = ANY($2)`, record, keysOf(counts))
			if err != nil {
				t.Error(err)
				return
			}
			for rows.Next() {
				var s seen
				if err := rows.Scan(&s.id, &s.last); err != nil {
					t.Error(err)
				}
				atCommit = append(atCommit, s)
			}
			rows.Close()
		})
		out, res := e.execute(data)
		if res.State != ResultSucceeded {
			t.Fatalf("the reference tree ended %+v", res)
		}
		if len(atCommit) != len(counts) {
			t.Fatalf("at the commit %d new parents are seen, want %d", len(atCommit), len(counts))
		}
		snap := e.lastSnapshot(out.RecordID)
		byID := map[string]string{}
		for _, it := range snap.Items {
			byID[it.ID] = it.Key
		}
		for _, s := range atCommit {
			if s.last == nil || *s.last != counts[byID[s.id]] {
				t.Errorf("new parent %s: last_child %v, want %d", s.id, s.last, counts[byID[s.id]])
			}
		}
		var sum []byte
		if err := e.pool.QueryRow(ctx, `SELECT sha256 FROM imports WHERE id = $1`, out.RecordID).Scan(&sum); err != nil {
			t.Fatal(err)
		}
		if want := sha256.Sum256(data); string(sum) != string(want[:]) {
			t.Errorf("the record's sha256 differs from the file's")
		}
		for _, it := range m.Items {
			id := idOf(t, snap, it.Key)
			var prio int
			var parent *string
			var labels []string
			if err := e.pool.QueryRow(ctx, `SELECT i.priority,
       (SELECT d.to_id FROM dependencies d WHERE d.from_id = i.id AND d.type = 'parent-child'),
       coalesce((SELECT array_agg(l.label ORDER BY l.label) FROM issue_labels l WHERE l.issue_id = i.id), '{}')
  FROM issues i WHERE i.id = $1`, id).Scan(&prio, &parent, &labels); err != nil {
				t.Fatal(err)
			}
			if it.Priority != nil && prio != *it.Priority {
				t.Errorf("%s: priority %d, want %d", it.Key, prio, *it.Priority)
			}
			want := slices.Clone(it.Labels)
			sort.Strings(want)
			if !slices.Equal(labels, want) {
				t.Errorf("%s: labels %v, want %v", it.Key, labels, want)
			}
			switch {
			case it.Parent == "" && parent != nil:
				t.Errorf("%s: parent %s, want none", it.Key, *parent)
			case it.Parent != "" && (parent == nil || *parent != idOf(t, snap, it.Parent)):
				t.Errorf("%s: parent %v, want %s", it.Key, parent, idOf(t, snap, it.Parent))
			}
		}
		for _, ed := range m.Edges {
			if n := countOf(t, e.pool, `SELECT count(*) FROM dependencies WHERE from_id = $1 AND to_id = $2 AND type = $3`,
				idOf(t, snap, ed.From), idOf(t, snap, ed.To), ed.Type); n != 1 {
				t.Errorf("edge %s -%s-> %s: %d rows", ed.From, ed.Type, ed.To, n)
			}
		}
	})

	t.Run("a rollback after the child counter", func(t *testing.T) {
		var epic string
		setSeam(t, &allPlanSeam, func(_ uuid.UUID, tops []string) { epic = tops[0] })
		setSeam(t, &allInsertSeam, func(_ context.Context, _ uuid.UUID, inserted int) error {
			if inserted == 1 {
				return errors.New("a failure forced after the first parent and its counter")
			}
			return nil
		})
		_, res := e.execute(tree("x70-rb", e.p, "", []string{it("p", ""), it("c1", `"parent":"p"`), it("c2", `"parent":"p"`)}, nil))
		wantFailed(t, "the rollback", res, errcode.ImportFailed.String())
		if n := countOf(t, e.pool, `SELECT count(*) FROM issues WHERE id = $1`, epic); n != 0 {
			t.Errorf("the parent %s exists after the rollback", epic)
		}
		if n := countOf(t, e.pool, `SELECT count(*) FROM child_counters WHERE parent_id = $1`, epic); n != 0 {
			t.Errorf("the child counter of %s exists after the rollback", epic)
		}
	})

	t.Run("the custom fixture", func(t *testing.T) {
		cp, prefix := e.project("custom")
		data := fixture(t, "custom-roots.json", `"import-fixture-custom"`, quote(cp.String()), "cfx", prefix)
		out, res := e.execute(data)
		if res.State != ResultSucceeded {
			t.Fatalf("the custom fixture ended %+v", res)
		}
		snap := e.lastSnapshot(out.RecordID)
		for key, want := range map[string]string{"p": prefix + "-1", "p-a": prefix + "-1.2", "p-b": prefix + "-1.3",
			"p-c": prefix + "-1.4", "p1": prefix + "-1.1"} {
			if got := idOf(t, snap, key); got != want {
				t.Errorf("%s got %s, want %s", key, got, want)
			}
		}
		for parent, want := range map[string]int{prefix + "-1": 4, prefix + "-1.1": 1} {
			var last int
			if err := e.pool.QueryRow(ctx, `SELECT last_child FROM child_counters WHERE parent_id = $1`, parent).Scan(&last); err != nil {
				t.Fatalf("the child counter of %s: %v", parent, err)
			}
			if last != want {
				t.Errorf("last_child of %s is %d, want %d", parent, last, want)
			}
		}
	})
}

func keysOf(m map[string]int) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// TestExecutor_OrdinaryCreatesNotHeld — matrix row 71 (L).
func TestExecutor_OrdinaryCreatesNotHeld(t *testing.T) {
	e := newXEnv(t)
	q, qPrefix := e.project("")
	store := issues.NewStore(e.pool)
	parentP := e.issue(e.p, e.pPrefix, "71p", "open")
	parentQ := testsupport.SeedIssue(t, e.pool, q, e.alice, qPrefix+"-71q", "q parent", "open", 2)
	var username string
	if err := e.pool.QueryRow(context.Background(), `SELECT username FROM users WHERE id = $1`, e.alice).Scan(&username); err != nil {
		t.Fatal(err)
	}
	actor := issues.Actor{UserID: e.alice, Username: username, Role: "human"}

	held, release := make(chan struct{}), make(chan struct{})
	setSeam(t, &allWritesSeam, func(context.Context, uuid.UUID) error {
		closeOnce(held)
		<-release
		return nil
	})
	out := e.accept(tree("x71", e.p, "", []string{it("a", ""), it("b", `"parent":"a"`)}, nil))
	ex := e.x.Start(e.ctx, out)
	select {
	case <-held:
	case <-time.After(60 * time.Second):
		t.Fatal("the import never held its transaction")
	}
	for _, c := range []struct {
		name   string
		parent *string
	}{{"at the top of the project", nil}, {"under an existing parent", &parentP}, {"under a parent of another project", &parentQ}} {
		done := make(chan error, 1)
		go func() {
			in := issues.CreateIssueInput{Title: "ordinary " + c.name, Type: "task", Priority: 2, ParentID: c.parent,
				DependenciesCaller: &issues.DependenciesCaller{UserID: e.alice, Role: "user"}}
			_, err := store.CreateIssue(context.Background(), e.p, e.pPrefix, "counter", in, e.alice, actor)
			done <- err
		}()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("the ordinary create %s: %v", c.name, err)
			}
		case <-time.After(15 * time.Second):
			t.Errorf("the ordinary create %s waited for the import", c.name)
		}
	}
	close(release)
	if res := e.wait(ex); res.State != ResultSucceeded {
		t.Errorf("the held import ended %+v", res)
	}
}

// TestExecutor_FullFormat — matrix row 72 (SC-005, FR-007).
func TestExecutor_FullFormat(t *testing.T) {
	e := newXEnv(t)
	ctx := context.Background()
	q, qPrefix := e.project("")
	other := testsupport.SeedIssue(t, e.pool, q, e.alice, qPrefix+"-72o", "other project", "open", 2)
	dupTarget := e.issue(e.p, e.pPrefix, "72t", "open")
	var bobName string
	if err := e.pool.QueryRow(ctx, `SELECT username FROM users WHERE id = $1`, e.bob).Scan(&bobName); err != nil {
		t.Fatal(err)
	}
	e.exec(`
INSERT INTO user_notification_prefs (user_id, review_required_default, updated_at) VALUES ($1, false, now())
ON CONFLICT (user_id) DO UPDATE SET review_required_default = false`, e.alice)

	items := []string{
		item(`"key":"e","type":"epic","title":"Epic","description":"D","acceptanceCriteria":"AC","design":"DS","notes":"N",` +
			`"labels":["x","y"],"priority":1.0,"assignee":` + quote(bobName) + `,"kind":"autonomous","sourceContext":"SC",` +
			`"reviewRequired":true,"externalRef":"ext-72"`),
		item(`"key":"f","parent":"e","type":"feature","title":"T","status":"in_progress"`),
		it("t1", `"parent":"f"`),
		it("t2", `"parent":"f","status":"deferred"`),
		it("t3", `"parent":"f"`),
		it("s", `"status":"standing"`),
		it("c", `"status":"closed","closeOutcome":"done","closedReason":"finished"`),
		it("co", `"parent":"c"`),
		it("d1", `"parent":"e","status":"closed","closeOutcome":"duplicate","closeTarget":"t1"`),
		it("d2", `"status":"closed","closeOutcome":"duplicate","closeTargetId":`+quote(dupTarget)),
		it("sp", `"status":"closed","closeOutcome":"superseded","closeTarget":"t3"`),
	}
	edges := []string{
		edge(`"from":"t2","to":"t1","type":"blocks"`),
		edge(`"from":"t1","to":"s","type":"related"`),
		edge(`"from":"co","to":"t2","type":"waits-for","gate":"all-children"`),
		edge(`"from":"t3","toId":` + quote(other) + `,"type":"blocks"`),
	}
	out, res := e.execute(tree("x72", e.p, "", items, edges))
	if res.State != ResultSucceeded {
		t.Fatalf("the full manifest ended %+v (%v)", res, errorCodesOf(e.lastSnapshot(out.RecordID)))
	}
	s := e.lastSnapshot(out.RecordID)
	id := func(k string) string { return idOf(t, s, k) }

	var (
		title, desc, ac, design, notes, source, status string
		srcCtx, extRef, assignee                       *string
		prio                                           int
		review                                         bool
	)
	var labels []string
	if err := e.pool.QueryRow(ctx, `SELECT title, description, acceptance_criteria, design, notes, source, status,
       source_context, external_ref, assignee, priority, review_required,
       ARRAY(SELECT label FROM issue_labels WHERE issue_id = i.id ORDER BY label)
  FROM issues i WHERE i.id = $1`, id("e")).
		Scan(&title, &desc, &ac, &design, &notes, &source, &status, &srcCtx, &extRef, &assignee, &prio, &review, &labels); err != nil {
		t.Fatal(err)
	}
	if title != "Epic" || desc != "D" || ac != "AC" || design != "DS" || notes != "N" || prio != 1 ||
		source != issues.SourceAgentAutonomous || status != issues.StatusOpen || srcCtx == nil || *srcCtx != "SC" ||
		extRef == nil || *extRef != "ext-72" || assignee == nil || *assignee != bobName || !review {
		t.Errorf("the fields of e: %q %q %q %q %q %d %s %s %v %v %v %v", title, desc, ac, design, notes, prio, source, status,
			srcCtx, extRef, assignee, review)
	}
	if want := []string{"x", "y"}; !slices.Equal(labels, want) {
		t.Errorf("the epic has labels %v, want %v", labels, want)
	}
	var closedReason string
	if err := e.pool.QueryRow(ctx, `SELECT closed_reason FROM issues WHERE id = $1`, id("c")).Scan(&closedReason); err != nil {
		t.Fatal(err)
	}
	if closedReason != "finished" {
		t.Errorf("the closed issue has reason %q, want finished", closedReason)
	}
	for k, want := range map[string]string{"f": "in_progress", "t1": "open", "t2": "deferred", "s": "standing", "c": "closed",
		"co": "open", "d1": "closed", "d2": "closed", "sp": "closed"} {
		var (
			got      string
			priority int
			assignee *string
		)
		if err := e.pool.QueryRow(ctx, `SELECT status, priority, assignee FROM issues WHERE id = $1`, id(k)).
			Scan(&got, &priority, &assignee); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("%s is %s, want %s", k, got, want)
		}
		if priority != 3 || assignee != nil {
			t.Errorf("%s has priority %d and assignee %v, want priority 3 and no assignee", k, priority, assignee)
		}
	}
	for i, k := range []string{"t1", "t2", "t3"} {
		if want := id("f") + "." + string(rune('1'+i)); id(k) != want {
			t.Errorf("sibling %s got %s, want %s (manifest order)", k, id(k), want)
		}
	}
	for _, w := range []struct{ from, to, typ string }{
		{id("t2"), id("t1"), "blocks"}, {id("t1"), id("s"), "related"}, {id("co"), id("t2"), "waits-for"},
		{id("t3"), other, "blocks"}, {id("d1"), id("t1"), "duplicates"}, {id("d2"), dupTarget, "duplicates"},
		{id("t3"), id("sp"), "supersedes"},
	} {
		if n := countOf(t, e.pool, `SELECT count(*) FROM dependencies WHERE from_id = $1 AND to_id = $2 AND type = $3`, w.from, w.to, w.typ); n != 1 {
			t.Errorf("edge %s -%s-> %s: %d rows", w.from, w.typ, w.to, n)
		}
	}
	if n := countOf(t, e.pool, `SELECT count(*) FROM dependencies WHERE from_id = $1 AND to_id = $2 AND metadata->>'gate' = 'all-children'`,
		id("co"), id("t2")); n != 1 {
		t.Errorf("the waits-for edge lost its gate")
	}
	var edgeCounts map[string]int
	if err := e.pool.QueryRow(ctx, `SELECT new_data->'counters'->'edges' FROM events
 WHERE type = 'import.completed' AND project_id = $1 AND new_data->>'recordId' = $2`, e.p, out.RecordID.String()).
		Scan(&edgeCounts); err != nil {
		t.Fatal(err)
	}
	wantEdges := map[string]int{"blocks": 2, "related": 1, "waits-for": 1, "duplicates": 2, "supersedes": 1}
	if len(edgeCounts) != len(wantEdges) {
		t.Errorf("import.completed reports edge counts %v, want %v", edgeCounts, wantEdges)
	}
	for kind, want := range wantEdges {
		if got := edgeCounts[kind]; got != want {
			t.Errorf("import.completed reports %d %s edges, want %d", got, kind, want)
		}
	}

	t.Run("the default assignee under the ancestors of the manifest", func(t *testing.T) {
		var aliceName string
		if err := e.pool.QueryRow(ctx, `SELECT username FROM users WHERE id = $1`, e.alice).Scan(&aliceName); err != nil {
			t.Fatal(err)
		}
		e.exec(`
INSERT INTO user_notification_prefs (user_id, assign_agent_issues_to_me, updated_at) VALUES ($1, true, now())
ON CONFLICT (user_id) DO UPDATE SET assign_agent_issues_to_me = true`, e.alice)
		t.Cleanup(func() {
			e.exec(`UPDATE user_notification_prefs SET assign_agent_issues_to_me = false WHERE user_id = $1`, e.alice)
		})
		foreignRoot := e.issue(e.p, e.pPrefix, "72f", "open")
		testsupport.SetAssignee(t, e.pool, foreignRoot, bobName)
		items := []string{
			it("e", `"assignee":`+quote(bobName)),
			it("f", `"parent":"e"`),
			it("ff", `"parent":"f"`),
			it("g", `"assignee":`+quote(aliceName)),
			it("h", `"parent":"g"`),
			it("u", ""),
			it("v", `"parent":"u"`),
		}
		for _, c := range []struct {
			name, importID, top string
			want                map[string]string
		}{
			{"at the top of the project", "x72-anc", "",
				map[string]string{"f": "", "ff": "", "h": aliceName, "u": aliceName, "v": aliceName}},
			{"under someone else's issue", "x72-anc-f", `"root":{"parentId":` + quote(foreignRoot) + `}`,
				map[string]string{"f": "", "ff": "", "h": aliceName, "u": "", "v": ""}},
		} {
			t.Run(c.name, func(t *testing.T) {
				call := e.byBytes(tree(c.importID, e.p, c.top, items, nil))
				call.Options, call.AssignByDefault = xOptions(), true
				out, err := e.run(call)
				if err != nil || out.Kind != OutcomeAccepted {
					t.Fatalf("the call: %v %+v", err, out)
				}
				if res := e.wait(e.x.Start(e.ctx, out)); res.State != ResultSucceeded {
					t.Fatalf("the import ended %+v", res)
				}
				s := e.lastSnapshot(out.RecordID)
				for k, want := range c.want {
					var got *string
					if err := e.pool.QueryRow(ctx, `SELECT assignee FROM issues WHERE id = $1`, idOf(t, s, k)).Scan(&got); err != nil {
						t.Fatal(err)
					}
					if (got == nil) != (want == "") || (got != nil && *got != want) {
						t.Errorf("%s is assigned %v, want %q", k, got, want)
					}
				}
			})
		}
	})

	t.Run("under an existing node, inherited as skein_create inherits", func(t *testing.T) {
		comp := e.component(e.p)
		node := e.issue(e.p, e.pPrefix, "72n", "open")
		e.exec(`INSERT INTO issue_components (issue_id, component_id) VALUES ($1, $2)`, node, comp)
		c := e.byBytes(tree("x72-node", e.p, `"root":{"parentId":`+quote(node)+`}`, []string{it("a", "")}, nil))
		c.Options, c.AssignByDefault = xOptions(), true
		out, err := e.run(c)
		if err != nil || out.Kind != OutcomeAccepted {
			t.Fatalf("the call under the node: %v %+v", err, out)
		}
		if res := e.wait(e.x.Start(e.ctx, out)); res.State != ResultSucceeded {
			t.Fatalf("the import under the node ended %+v", res)
		}
		imported := idOf(t, e.lastSnapshot(out.RecordID), "a")

		store := issues.NewStore(e.pool)
		var username string
		if err := e.pool.QueryRow(ctx, `SELECT username FROM users WHERE id = $1`, e.alice).Scan(&username); err != nil {
			t.Fatal(err)
		}
		in := issues.CreateIssueInput{Title: "T", Type: "task", Priority: 3, ParentID: &node, Source: issues.SourceAgentDirected,
			DependenciesCaller: &issues.DependenciesCaller{UserID: e.alice, Role: "user"}, AssignCreatorByDefault: true}
		ordinary, err := store.CreateIssue(e.ctx, e.p, e.pPrefix, "counter", in,
			e.alice, issues.Actor{UserID: e.alice, Username: username, Role: "agent", SessionID: "mcp-session-executor"})
		if err != nil {
			t.Fatal(err)
		}
		inherit := func(id string) string {
			var out string
			if err := e.pool.QueryRow(ctx, `SELECT coalesce(i.assignee, '') || '|' || i.review_required::text || '|' ||
       coalesce((SELECT string_agg(component_id::text, ',' ORDER BY component_id) FROM issue_components WHERE issue_id = i.id), '') || '|' ||
       coalesce((SELECT string_agg(user_id::text, ',' ORDER BY user_id) FROM issue_watchers WHERE issue_id = i.id), '')
  FROM issues i WHERE i.id = $1`, id).Scan(&out); err != nil {
				t.Fatal(err)
			}
			return out
		}
		if got, want := inherit(imported), inherit(ordinary.ID); got != want {
			t.Errorf("the imported issue inherits %q, an ordinary create %q", got, want)
		}
		if !strings.Contains(inherit(imported), comp.String()) {
			t.Errorf("the parent's component is not inherited: %q", inherit(imported))
		}
	})
}

// TestExecutor_HashIDs — matrix row 72a (INV-24, hash mode).
func TestExecutor_HashIDs(t *testing.T) {
	e := newXEnv(t)
	ctx := context.Background()
	hp, prefix := e.project("hash")
	var counterBefore int
	if err := e.pool.QueryRow(ctx, `SELECT counter FROM project_counters WHERE project_id = $1`, hp).Scan(&counterBefore); err != nil {
		t.Fatal(err)
	}
	var foreign string
	plans := 0
	setSeam(t, &allPlanSeam, func(_ uuid.UUID, tops []string) {
		plans++
		if plans == 1 {
			foreign = testsupport.SeedIssue(t, e.pool, hp, e.alice, tops[0], "foreign", "open", 2)
			// SeedIssue raises the project counter to the leading digits
			// of a suffix; a hash id is not a counter number.
			e.exec(`UPDATE project_counters SET counter = $2 WHERE project_id = $1`, hp, counterBefore)
		}
	})
	out, res := e.execute(tree("x72a", hp, "", []string{it("r1", ""), it("a", `"parent":"r1"`), it("b", `"parent":"r1"`), it("r2", "")}, nil))
	if res.State != ResultSucceeded {
		t.Fatalf("the hash import ended %+v", res)
	}
	if plans != 2 {
		t.Errorf("%d plans, want 2 (the collision repeats the pass)", plans)
	}
	s := e.lastSnapshot(out.RecordID)
	form := regexp.MustCompile(`^` + regexp.QuoteMeta(prefix) + `-[` + "abcdefghjkmnpqrstuvwxyz23456789" + `]{6}$`)
	for _, k := range []string{"r1", "r2"} {
		if id := idOf(t, s, k); !form.MatchString(id) || id == foreign {
			t.Errorf("root %s got %s", k, id)
		}
	}
	if id := idOf(t, s, "a"); id != idOf(t, s, "r1")+".1" {
		t.Errorf("a got %s", id)
	}
	if id := idOf(t, s, "b"); id != idOf(t, s, "r1")+".2" {
		t.Errorf("b got %s", id)
	}
	if ids := e.imported("x72a"); len(ids) != 4 {
		t.Errorf("the import created %v, want 4 issues and no part of the first plan", ids)
	}
	var counterAfter int
	var title string
	if err := e.pool.QueryRow(ctx, `SELECT counter FROM project_counters WHERE project_id = $1`, hp).Scan(&counterAfter); err != nil {
		t.Fatal(err)
	}
	if err := e.pool.QueryRow(ctx, `SELECT title FROM issues WHERE id = $1`, foreign).Scan(&title); err != nil || title != "foreign" {
		t.Errorf("the foreign issue changed: %q %v", title, err)
	}
	if counterAfter != counterBefore {
		t.Errorf("the project counter moved %d -> %d in hash mode", counterBefore, counterAfter)
	}
}

// TestExecutor_ForeignRootAndExhaustion — matrix row 73.
func TestExecutor_ForeignRootAndExhaustion(t *testing.T) {
	e := newXEnv(t)
	q, qPrefix := e.project("")
	root := testsupport.SeedIssue(t, e.pool, q, e.alice, qPrefix+"-73", "root in q", "open", 2)

	out, res := e.execute(tree("x73", e.p, `"root":{"parentId":`+quote(root)+`}`, []string{it("a", ""), it("b", "")}, nil))
	if res.State != ResultSucceeded {
		t.Fatalf("the import under a parent of another project ended %+v", res)
	}
	projects, err := visibleExternalProjects(e.ctx, e.pool, out.Manifest, e.alice)
	if want := []uuid.UUID{q}; err != nil || !slices.Equal(projects, want) {
		t.Errorf("the existing root parent gave authority projects %v (%v), want %v", projects, err, want)
	}
	if err := pgx.BeginFunc(e.ctx, e.pool, func(tx pgx.Tx) error {
		plan, err := loadPlan(e.ctx, tx, out.RecordID, out.ImportID)
		if err != nil {
			return err
		}
		if plan.Manifest.RootParentID != root {
			t.Errorf("the reloaded import plan has root parent %q, want %q", plan.Manifest.RootParentID, root)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	s := e.lastSnapshot(out.RecordID)
	for i, k := range []string{"a", "b"} {
		id := idOf(t, s, k)
		if want := root + "." + string(rune('1'+i)); id != want {
			t.Errorf("%s got %s, want %s", k, id, want)
		}
		if n := countOf(t, e.pool, `SELECT count(*) FROM issues i JOIN dependencies d ON d.from_id = i.id AND d.type = 'parent-child'
 WHERE i.id = $1 AND i.project_id = $2 AND d.to_id = $3`, id, e.p, root); n != 1 {
			t.Errorf("%s is not in the target project under %s", id, root)
		}
	}

	t.Run("serialization exhausted", func(t *testing.T) {
		setSeam(t, &allWritesSeam, func(context.Context, uuid.UUID) error {
			return &pgconn.PgError{Code: "40001", Message: "forced serialization failure"}
		})
		out, res := e.execute(tree("x73-ser", e.p, "", []string{it("a", "")}, nil))
		wantFailed(t, "exhausted", res, errcode.ImportFailed.String())
		if s := e.state(out.RecordID); s != RecordFailed {
			t.Errorf("the record is %s", s)
		}
		findings := e.lastSnapshot(out.RecordID).Errors
		if !slices.ContainsFunc(findings, func(d SnapshotDiagnostic) bool {
			return d.Code == errcode.ImportFailed.String() && strings.Contains(d.Reason, "serialization races") &&
				strings.Contains(d.Reason, "nothing was written") && strings.Contains(d.Reason, "the same file may be imported again")
		}) {
			t.Errorf("the snapshot has findings %+v, want the serialization conflict, full rollback and retry advice", findings)
		}
		if entry := servedCatalogue(t)[errcode.ImportFailed.String()]; !entry.Retryable {
			t.Errorf("import_failed is not retryable in the catalogue")
		}
	})
}

// TestExecutor_Identity — matrix row 74 (INV-30, SC-007).
func TestExecutor_Identity(t *testing.T) {
	e := newXEnv(t)
	ctx := context.Background()
	var maxBefore int64
	if err := e.pool.QueryRow(ctx, `SELECT coalesce(max(id), 0) FROM events`).Scan(&maxBefore); err != nil {
		t.Fatal(err)
	}
	data := tree("x74", e.p, "", []string{it("a", ""), it("b", `"parent":"a"`)}, []string{edge(`"from":"b","to":"a","type":"related"`)})
	out := e.accept(data)
	var writeContext context.Context
	setSeam(t, &allWritesSeam, func(ctx context.Context, _ uuid.UUID) error {
		writeContext = ctx
		return nil
	})
	call, endCall := context.WithCancel(e.ctx)
	ex := e.x.Start(call, out)
	endCall()
	if res := e.wait(ex); res.State != ResultSucceeded {
		t.Fatalf("the import ended %+v", res)
	}
	if writeContext == nil || !errors.Is(writeContext.Err(), context.Canceled) {
		t.Error("the write context was not canceled after the execution finished")
	}
	e.x.mu.Lock()
	_, registered := e.x.live[ex]
	e.x.mu.Unlock()
	if registered {
		t.Error("the finished execution is still registered as live")
	}
	actors := func() (int, []string) {
		rows, err := e.pool.Query(ctx, `SELECT DISTINCT coalesce(actor_user_id::text, '') || '|' || coalesce(actor_session_id, '') || '|' || actor_type
  FROM events WHERE id > $1 AND project_id = $2`, maxBefore, e.p)
		if err != nil {
			t.Fatal(err)
		}
		got, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatal(err)
		}
		return countOf(t, e.pool, `SELECT count(*) FROM events WHERE id > $1 AND project_id = $2`, maxBefore, e.p), got
	}
	n, got := actors()
	if want := []string{e.alice.String() + "|mcp-session-transitions|agent"}; !slices.Equal(got, want) {
		t.Errorf("the events of the import carry %v, want %v", got, want)
	}
	if n < 4 {
		t.Errorf("%d events, want the creates, the edge and import.completed", n)
	}
	bobKey := seedKey(t, e.pool, e.bob, projectsGrant(e.p))
	bob := callCtx(e.bob, bobKey, projectsGrant(e.p), "mcp-session-bob")
	e.exec(`DELETE FROM import_file_calls WHERE user_id = $1`, e.bob)
	repeat, err := e.intake.Run(bob, Call{UserID: e.bob, Bytes: data, Window: ResponseWindow, Options: xOptions()})
	if err != nil || repeat.Kind != OutcomeResult {
		t.Fatalf("bob's repeat: %v %+v", err, repeat)
	}
	if n2, got2 := actors(); n2 != n || !slices.Equal(got2, got) {
		t.Errorf("bob's repeat changed the events: %d %v -> %d %v", n, got, n2, got2)
	}
}

// TestExecutor_SnapshotOnePath — the snapshot an executor commits equals the
// snapshot the terminalization builds from the rows of the same pass
// (INV-31: one builder).
func TestExecutor_SnapshotOnePath(t *testing.T) {
	e := newXEnv(t)
	ctx := context.Background()
	out, res := e.execute(tree("x-one", e.p, "", []string{it("a", ""), it("b", `"parent":"a"`),
		it("d", `"status":"closed","closeOutcome":"duplicate","closeTarget":"b"`)},
		[]string{edge(`"from":"b","to":"a","type":"related"`)}))
	if res.State != ResultSucceeded {
		t.Fatalf("the import ended %+v", res)
	}
	if n := countOf(t, e.pool, `SELECT count(*) FROM import_report_slots WHERE import_record_id = $1`, out.RecordID); n != 0 {
		t.Errorf("the successful import left %d report slots, want none", n)
	}
	stored := e.lastSnapshot(out.RecordID)
	tx, err := e.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rec, err := scanPassRecord(tx.QueryRow(ctx, `SELECT `+passRecordColumns+` FROM imports WHERE id = $1`, out.RecordID))
	if err != nil {
		t.Fatal(err)
	}
	rebuilt, err := passSnapshot(ctx, tx, rec, passEnd{State: rec.State})
	if err != nil {
		t.Fatal(err)
	}
	a, _ := json.Marshal(stored)
	b, _ := json.Marshal(rebuilt)
	if string(a) != string(b) {
		t.Errorf("the executor's snapshot\n%s\ndiffers from the one built from the rows\n%s", a, b)
	}
}

// boundedPool is a pool of maxConns connections to the test database.
func boundedPool(t *testing.T, maxConns int32) *pgxpool.Pool {
	t.Helper()
	url := os.Getenv(testsupport.TestDatabaseURL)
	if url == "" {
		t.Skipf("set %s to run DB-backed tests", testsupport.TestDatabaseURL)
	}
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		t.Fatal(err)
	}
	cfg.MaxConns = maxConns
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// holdTarget takes the importers' lock of project on its own connection, as
// another importer of the project would hold it, until the returned release.
func holdTarget(t *testing.T, pool *pgxpool.Pool, project uuid.UUID) func() {
	t.Helper()
	conn, err := pool.Acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	key := "skein.import_project:" + project.String()
	if _, err := conn.Exec(context.Background(), `SELECT pg_advisory_lock(hashtextextended($1, 0))`, key); err != nil {
		t.Fatal(err)
	}
	var once bool
	release := func() {
		if once {
			return
		}
		once = true
		_, _ = conn.Exec(context.Background(), `SELECT pg_advisory_unlock(hashtextextended($1, 0))`, key)
		conn.Release()
	}
	t.Cleanup(release)
	return release
}

// advisoryWaiters counts the backends waiting for an advisory lock.
func advisoryWaiters(t *testing.T, pool *pgxpool.Pool) int {
	return countOf(t, pool, `SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND NOT granted`)
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("%s did not happen", what)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// TestExecutor_BoundedReservations — residual #8: importers waiting to
// reserve ids hold at most PassConnections connections of the pool (and
// the renewals of their leases at most PulseConnections); the rest of the
// pool stays free for ordinary work.
func TestExecutor_BoundedReservations(t *testing.T) {
	e := newXEnv(t)
	if RecommendedPoolConnections != 4 {
		t.Fatalf("recommended connection count = %d, want 4", RecommendedPoolConnections)
	}
	small := boundedPool(t, RecommendedPoolConnections)
	if got := PassConnections(RecommendedPoolConnections); got != 1 {
		t.Fatalf("PassConnections(%d) = %d, want 1", RecommendedPoolConnections, got)
	}
	x := NewExecutor(small, issues.NewStore(small), apikeys.New(small), &handClock{})
	if cap(x.pulses) != 1 {
		t.Errorf("the four-connection executor has %d lease slots, want 1", cap(x.pulses))
	}
	if below, at := PulseConnections(15), PulseConnections(16); below != 1 || at != 2 {
		t.Errorf("lease slots at pool sizes 15 and 16 = %d and %d, want 1 and 2", below, at)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = x.Stop(ctx)
	})
	release := holdTarget(t, e.pool, e.p)
	var slotWaits atomic.Int32
	setSeam(t, &passSlotSeam, func(uuid.UUID) { slotWaits.Add(1) })
	var runs []*Execution
	for i := range 4 {
		out := e.accept(tree("x-bound-"+string(rune('a'+i)), e.p, "", []string{it("a", "")}, nil))
		runs = append(runs, x.Start(e.ctx, out))
	}
	// One importer holds the only pass slot and waits for the project
	// lock; the other three found the slot taken and wait for it, so none
	// of them can come to the lock before the first is done.
	eventually(t, "one importer waiting for the project lock and three for the slot", func() bool {
		return slotWaits.Load() == 3 && advisoryWaiters(t, e.pool) == 1
	})
	if n := advisoryWaiters(t, e.pool); n != 1 {
		t.Errorf("%d importers wait for the lock, want 1", n)
	}
	if n, most := small.Stat().AcquiredConns(), int32(PassConnections(RecommendedPoolConnections)+PulseConnections(RecommendedPoolConnections)); n > most {
		t.Errorf("waiting importers hold %d connections of the pool, want at most %d", n, most)
	}
	qctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := small.Exec(qctx, `SELECT 1`); err != nil {
		t.Errorf("an ordinary query found no free connection: %v", err)
	}
	release()
	for _, ex := range runs {
		if res := e.wait(ex); res.State != ResultSucceeded {
			t.Errorf("an import ended %+v", res)
		}
	}
}

// TestExecutor_BoundedPasses — the importers as a whole hold at most
// PassConnections connections for their passes: with the write
// transactions of four imports held, one pass is in its write transaction
// at a time, the others wait for a slot without a connection, and an
// ordinary query still finds one. Every import then completes.
func TestExecutor_BoundedPasses(t *testing.T) {
	e := newXEnv(t)
	small := boundedPool(t, RecommendedPoolConnections)
	x := NewExecutor(small, issues.NewStore(small), apikeys.New(small), &handClock{})
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = x.Stop(ctx)
	})
	var inWrites, most, slotWaits atomic.Int32
	release := make(chan struct{})
	var releaseOnce sync.Once
	open := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(open)
	setSeam(t, &passSlotSeam, func(uuid.UUID) { slotWaits.Add(1) })
	setSeam(t, &allWritesSeam, func(ctx context.Context, _ uuid.UUID) error {
		n := inWrites.Add(1)
		defer inWrites.Add(-1)
		for {
			m := most.Load()
			if n <= m || most.CompareAndSwap(m, n) {
				break
			}
		}
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	var runs []*Execution
	for i := range 4 {
		out := e.accept(tree("x-pass-"+string(rune('a'+i)), e.p, "", []string{it("a", "")}, nil))
		runs = append(runs, x.Start(e.ctx, out))
	}
	// One execution holds the only slot in its write transaction, and the
	// other three found it taken and wait for it until release.
	eventually(t, "one execution in its writes and three waiting for the slot", func() bool {
		return slotWaits.Load() == 3 && inWrites.Load() == 1
	})
	if n := most.Load(); n != int32(PassConnections(RecommendedPoolConnections)) {
		t.Errorf("%d passes were in their write transactions at once, want %d", n, PassConnections(RecommendedPoolConnections))
	}
	if n, bound := small.Stat().AcquiredConns(), int32(PassConnections(RecommendedPoolConnections)+PulseConnections(RecommendedPoolConnections)); n > bound {
		t.Errorf("the importers hold %d connections of the pool, want at most %d", n, bound)
	}
	qctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := small.Exec(qctx, `SELECT 1`); err != nil {
		t.Errorf("an ordinary query found no free connection: %v", err)
	}
	open()
	for _, ex := range runs {
		if res := e.wait(ex); res.State != ResultSucceeded {
			t.Errorf("an import ended %+v", res)
		}
	}
}

// TestExecutor_QueueTimesOutWithinItsSlots — E of a whole queue of passes:
// with one pass held in its write transaction and the others waiting for
// the only pass slot, E ends every one of them as import_timeout. The ends
// take no more than the pass slot (one terminalization at a time) and the
// slot of the statements on leases, so an ordinary query finds a connection
// of the pool while a terminalization holds its own; an end that gets no
// slot within its budget gives up its lease with its cause, and the janitor
// ends it with the same cause.
func TestExecutor_QueueTimesOutWithinItsSlots(t *testing.T) {
	e := newXEnv(t)
	small := boundedPool(t, RecommendedPoolConnections)
	clock := &handClock{}
	x := NewExecutor(small, issues.NewStore(small), apikeys.New(small), clock)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = x.Stop(ctx)
		_, _ = JanitorPass(context.Background(), e.pool)
	})
	held := make(chan struct{})
	setSeam(t, &allWritesSeam, func(ctx context.Context, _ uuid.UUID) error {
		closeOnce(held)
		<-ctx.Done()
		return ctx.Err()
	})
	const n = 5
	var slotWaits atomic.Int32
	setSeam(t, &passSlotSeam, func(uuid.UUID) { slotWaits.Add(1) })
	// The first terminalization is held until an ordinary query has run
	// beside it; each records how many terminalizations and connections
	// are under way.
	var inEnds, mostEnds, mostConns atomic.Int32
	queried := make(chan struct{})
	var queryOnce sync.Once
	t.Cleanup(func() { queryOnce.Do(func() { close(queried) }) })
	first := make(chan struct{})
	setSeam(t, &terminalizeSeam, func(uuid.UUID) {
		k := inEnds.Add(1)
		defer inEnds.Add(-1)
		raise(&mostEnds, k)
		raise(&mostConns, small.Stat().AcquiredConns())
		closeOnce(first)
		<-queried
	})
	var runs []*Execution
	var outs []Outcome
	slotWaitBefore, _ := scrapeImports(t)
	for i := range n {
		out := e.accept(tree(fmt.Sprintf("x-queue-%d", i), e.p, "", []string{it("a", "")}, nil))
		outs = append(outs, out)
		runs = append(runs, x.Start(e.ctx, out))
	}
	// Every execution has registered its timer: one holds the slot in its
	// writes, and the others found it taken and wait for it.
	eventually(t, "one execution in its writes and the others waiting for the slot", func() bool {
		return slotWaits.Load() == n-1 && isClosed(held)
	})
	clock.fire()
	waitClosed(t, first, "no execution ended its pass")
	qctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	_, qerr := small.Exec(qctx, `SELECT 1`)
	cancel()
	queryOnce.Do(func() { close(queried) })
	if qerr != nil {
		t.Errorf("an ordinary query found no free connection while an end held its own: %v", qerr)
	}
	for i, ex := range runs {
		res := e.wait(ex)
		if res.Code != errcode.ImportTimeout.String() || (res.State != ResultFailed && !res.HandedOver) {
			t.Errorf("execution %d ended %+v, want failed or handed over with import_timeout", i, res)
		}
	}
	// The wait for a slot is observed by every execution: the one that got
	// the slot and the n-1 whose wait E cut short.
	slotWaitAfter, _ := scrapeImports(t)
	const slotWaitKey = "skein_import_phase_duration_seconds{phase=slot_wait}"
	if d := slotWaitAfter[slotWaitKey] - slotWaitBefore[slotWaitKey]; d != n {
		t.Errorf("%s moved by %v, want %d (every wait, the cut ones too)", slotWaitKey, d, n)
	}
	if k, bound := mostEnds.Load(), int32(PassConnections(RecommendedPoolConnections)); k > bound {
		t.Errorf("%d terminalizations ran at once, want at most the %d pass slots", k, bound)
	}
	if k, bound := mostConns.Load(), int32(PassConnections(RecommendedPoolConnections)+PulseConnections(RecommendedPoolConnections)); k > bound {
		t.Errorf("the ends held %d connections of the pool, want at most %d", k, bound)
	}
	if _, err := JanitorPass(context.Background(), e.pool); err != nil {
		t.Fatalf("the janitor pass: %v", err)
	}
	for i, out := range outs {
		var code string
		if err := e.pool.QueryRow(context.Background(), `
SELECT document->'errors'->0->>'code' FROM import_result_snapshots WHERE import_record_id = $1
 ORDER BY pass_no DESC LIMIT 1`, out.RecordID).Scan(&code); err != nil {
			t.Fatalf("reading the snapshot of record %d: %v", i, err)
		}
		if code != errcode.ImportTimeout.String() {
			t.Errorf("record %d ended with %q, want import_timeout", i, code)
		}
	}
}

// raise sets most to v when v is larger.
func raise(most *atomic.Int32, v int32) {
	for {
		m := most.Load()
		if v <= m || most.CompareAndSwap(m, v) {
			return
		}
	}
}

// isClosed tells whether ch is closed.
func isClosed(ch chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// TestExecutor_ReserveWaitWithinE — residual #27: the wait for the
// counter's locks is part of the execution and ends with E.
func TestExecutor_ReserveWaitWithinE(t *testing.T) {
	e := newXEnv(t)
	release := holdTarget(t, e.pool, e.p)
	out := e.accept(tree("x-wait-e", e.p, "", []string{it("a", "")}, nil))
	ex := e.x.Start(e.ctx, out)
	eventually(t, "the importer waiting for the project lock", func() bool { return advisoryWaiters(t, e.pool) == 1 })
	e.clock.fire()
	res := e.wait(ex)
	wantFailed(t, "E during the wait", res, errcode.ImportTimeout.String())
	eventually(t, "the wait for the lock ended", func() bool { return advisoryWaiters(t, e.pool) == 0 })
	release()
	if n := e.holding(e.p, "x-wait-e"); n != 0 {
		t.Errorf("%d records hold the importId", n)
	}
}

// closeOnce closes ch unless it is closed: a seam runs again when its
// transaction is retried after a serialization failure.
func closeOnce(ch chan struct{}) {
	select {
	case <-ch:
	default:
		close(ch)
	}
}

// TestExecutor_ExecutionLimitFromTheAcceptance — one start of E: the
// monotonic clock of the intake moves on while the record is written and
// the wall clock is set back meanwhile; the execution is given E less the
// monotonic time since before the record was written, so the executor, the
// cap of its lease and the janitor count from the same moment, and a move
// of the wall clock does not lengthen E.
func TestExecutor_ExecutionLimitFromTheAcceptance(t *testing.T) {
	e := newXEnv(t)
	intakeClock := &wallBackClock{}
	intakeClock.advance(time.Minute)
	e.intake.Clock = intakeClock
	const held = 7 * time.Second
	var once sync.Once
	setSeam(t, &acceptedSeam, func(uuid.UUID) {
		once.Do(func() {
			intakeClock.advance(held)
			intakeClock.setBack(time.Hour)
		})
	})
	limits := make(chan time.Duration, 1)
	setSeam(t, &executionLimitSeam, func(_ uuid.UUID, d time.Duration) {
		select {
		case limits <- d:
		default:
		}
	})
	out := e.accept(tree("x-e-start", e.p, "", []string{it("a", "")}, nil))
	ex := e.x.Start(e.ctx, out)
	select {
	case d := <-limits:
		if d != ExecutionLimit-held {
			t.Errorf("the execution was given %s of E after an acceptance that took %s, want %s",
				d, held, ExecutionLimit-held)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the execution did not start")
	}
	if res := e.wait(ex); res.State != ResultSucceeded {
		t.Errorf("the import ended %+v", res)
	}
}

// wallBackClock is a handClock whose wall clock the test sets back.
type wallBackClock struct {
	handClock
	back atomic.Int64
}

func (c *wallBackClock) Now() time.Time { return time.Now().UTC().Add(-time.Duration(c.back.Load())) }

func (c *wallBackClock) setBack(d time.Duration) { c.back.Store(int64(d)) }

// TestExecutor_EndWithoutASlotKeepsItsCause — INV-19, INV-20: executions
// that end while the only pass slot is held — by their execution limit or
// by the stop of the process — end within their budget and give up their
// leases with their cause; the janitor ends their records with it, and
// their pairs are free for a new import.
func TestExecutor_EndWithoutASlotKeepsItsCause(t *testing.T) {
	for _, tc := range []struct {
		name, code string
		end        func(t *testing.T, x *Executor, clock *handClock)
	}{
		{"the execution limit", errcode.ImportTimeout.String(), func(_ *testing.T, _ *Executor, clock *handClock) { clock.fire() }},
		{"the stop", errcode.ImportFailed.String(), func(t *testing.T, x *Executor, _ *handClock) {
			go func() {
				sctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
				defer cancel()
				_ = x.Stop(sctx)
			}()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newXEnv(t)
			small := boundedPool(t, RecommendedPoolConnections)
			clock := &handClock{}
			x := NewExecutor(small, issues.NewStore(small), apikeys.New(small), clock)
			held, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			open := func() { once.Do(func() { close(release) }) }
			t.Cleanup(func() {
				open()
				sctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				_ = x.Stop(sctx)
				_, _ = JanitorPass(context.Background(), e.pool)
			})
			// The pass in the only slot keeps it until the test releases it,
			// whatever its context.
			setSeam(t, &allWritesSeam, func(context.Context, uuid.UUID) error {
				closeOnce(held)
				<-release
				return nil
			})
			waiting := make(chan uuid.UUID, 4)
			setSeam(t, &passSlotSeam, func(id uuid.UUID) { waiting <- id })
			prefix := "x-cause-" + strings.ReplaceAll(tc.name, " ", "-")
			busy := e.accept(tree(prefix+"-busy", e.p, "", []string{it("a", "")}, nil))
			busyRun := x.Start(e.ctx, busy)
			waitClosed(t, held, "the pass did not take the only slot")
			var outs []Outcome
			var runs []*Execution
			for i := range 2 {
				out := e.accept(tree(fmt.Sprintf("%s-%d", prefix, i), e.p, "", []string{it("a", "")}, nil))
				outs = append(outs, out)
				runs = append(runs, x.Start(e.ctx, out))
				<-waiting
			}
			tc.end(t, x, clock)
			for i, ex := range runs {
				res := e.wait(ex)
				if !res.HandedOver || res.Code != tc.code {
					t.Errorf("execution %d ended %+v, want handed over with %s", i, res, tc.code)
				}
			}
			for i, out := range outs {
				if s := e.state(out.RecordID); s != RecordRunning {
					t.Errorf("record %d is %s before the janitor, want running", i, s)
				}
			}
			if _, err := JanitorPass(context.Background(), e.pool); err != nil {
				t.Fatalf("the janitor pass: %v", err)
			}
			for i, out := range outs {
				if s := e.state(out.RecordID); s != RecordFailed {
					t.Errorf("record %d is %s after the janitor, want failed", i, s)
				}
				var code string
				if err := e.pool.QueryRow(context.Background(), `
SELECT document->'errors'->0->>'code' FROM import_result_snapshots WHERE import_record_id = $1
 ORDER BY pass_no DESC LIMIT 1`, out.RecordID).Scan(&code); err != nil {
					t.Fatalf("reading the snapshot of record %d: %v", i, err)
				}
				if code != tc.code {
					t.Errorf("record %d ended with %q, want the cause %s", i, code, tc.code)
				}
				again := e.accept(tree(fmt.Sprintf("%s-%d", prefix, i), e.p, "", []string{it("a", "")}, nil))
				if again.RecordID == out.RecordID {
					t.Errorf("the pair of record %d is still taken", i)
				}
				// The new record is not executed: its lease is given up for
				// the janitor of the cleanup.
				e.exec(`UPDATE import_leases SET expires_at = clock_timestamp() - interval '1 second'
				         WHERE import_record_id = $1`, again.RecordID)
			}
			open()
			e.wait(busyRun)
		})
	}
}

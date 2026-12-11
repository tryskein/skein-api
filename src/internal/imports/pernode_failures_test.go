package imports

import (
	"context"
	"maps"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"

	"skein-api/internal/apikeys"
	"skein-api/internal/auth"
	"skein-api/internal/errcode"
	"skein-api/internal/issues"
	"skein-api/internal/testsupport"
)

// acceptPN accepts data for a per-node pass without starting it.
func (e *pnEnv) acceptPN(data []byte) Outcome {
	e.t.Helper()
	c := e.byBytes(data)
	c.Options = pnOptions()
	out, err := e.run(c)
	if err != nil || out.Kind != OutcomeAccepted {
		e.t.Fatalf("the per-node call: %v %+v", err, out)
	}
	return out
}

// executePN accepts data for a per-node pass and runs it.
func (e *pnEnv) executePN(data []byte) (Outcome, ExecutionResult) {
	e.t.Helper()
	out := e.acceptPN(data)
	return out, e.wait(e.x.Start(e.ctx, out))
}

// TestPerNode_PassStepFailures — a statement of a per-node pass that fails
// outside the transaction of a unit ends the pass: the cause is the failed
// statement (in the log of the executor), the report names the loss of the
// execution, and the end is not taken for a lost lease.
func TestPerNode_PassStepFailures(t *testing.T) {
	e := newPNEnv(t)
	target := e.issue(e.p, e.pPrefix, "pnf", "open")
	items := []string{it("a", ""), it("b", `"parent":"a"`)}
	link := []string{edge(`"from":"a","toId":` + quote(target) + `,"type":"related"`)}
	for _, tc := range []struct {
		name   string
		tables []string
		cause  string
		arm    func(hold func())
		// written tells that units committed before the failure.
		written bool
	}{
		{name: "the target project", tables: []string{"projects"}, cause: "loading the target project"},
		{name: "the items of the import", tables: []string{"import_items"}, cause: "reading the items of the import"},
		{name: "the edges of the import", tables: []string{"import_edges"}, cause: "reading the edges of the import"},
		{name: "the projects of the links", tables: []string{"issues"}, cause: "reading the projects the unit links to",
			arm: armAt(t, &writeAttemptSeam, func(hold func()) func(uuid.UUID, int) error {
				return func(uuid.UUID, int) error { hold(); return nil }
			})},
		{name: "the end of the pass", tables: []string{"import_result_snapshots"}, cause: "recording the snapshot of pass",
			written: true,
			arm: armAt(t, &unitCommitSeam, func(hold func()) func(uuid.UUID, Unit) {
				return func(_ uuid.UUID, u Unit) {
					if u.Parent == "a" {
						hold()
					}
				}
			})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			importID := "pnf-" + strings.ReplaceAll(tc.name, " ", "-")
			out := e.acceptPN(tree(importID, e.p, "", items, link))
			log := captureLog(t)
			var res ExecutionResult
			_, _ = failAt(t, e.pool, tc.name, tc.tables, tc.arm, func() (Outcome, error) {
				res = e.wait(e.x.Start(e.ctx, out))
				return Outcome{}, nil
			})
			if !strings.Contains(log.String(), tc.cause) {
				t.Errorf("the log of the execution does not name the failed step %q:\n%s", tc.cause, log.String())
			}
			if res.Lost || res.HandedOver || res.State == "" {
				t.Errorf("the execution ended %+v, want ended by itself", res)
			}
			if s := e.state(out.RecordID); s == RecordRunning {
				t.Errorf("the record is still running")
			}
			if s := e.snap(e.lastSnapshot(out.RecordID)); !tc.written &&
				!slicesContainsCode(s.Errors, errcode.ImportFailed.String(), DiagExecutorLost().Reason) {
				t.Errorf("the report has the findings %+v, want the loss of the execution", s.Errors)
			}
			if ids := e.imported(importID); (len(ids) > 0) != tc.written {
				t.Errorf("the pass left the issues %v, want written %v", ids, tc.written)
			}
		})
	}
}

// TestPerNode_ProgressOfTheRecordBroken — a progress of the record that
// does not match its manifest ends the pass before any unit, with the
// broken progress named in the log: rows of its items or edges that are
// not contiguous, or fewer items than the manifest has.
func TestPerNode_ProgressOfTheRecordBroken(t *testing.T) {
	e := newPNEnv(t)
	for _, tc := range []struct {
		name, cause, break_ string
	}{
		{"an item missing in the middle", "are not contiguous at 1",
			`DELETE FROM import_items WHERE import_record_id = $1 AND item_index = 0`},
		{"an edge missing in the middle", "are not contiguous at 1",
			`DELETE FROM import_edges WHERE import_record_id = $1 AND origin = 'edge' AND position = 0`},
		{"the last item missing", "the record holds 1 items",
			`DELETE FROM import_items WHERE import_record_id = $1 AND item_index = 1`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			importID := "pnb-" + strings.ReplaceAll(tc.name, " ", "-")
			out := e.acceptPN(tree(importID, e.p, "", []string{it("a", ""), it("b", "")}, []string{
				edge(`"from":"a","to":"b","type":"related"`), edge(`"from":"b","to":"a","type":"blocks"`)}))
			e.exec(tc.break_, out.RecordID)
			log := captureLog(t)
			res := e.wait(e.x.Start(e.ctx, out))
			if !strings.Contains(log.String(), tc.cause) {
				t.Errorf("the log does not name the broken progress %q:\n%s", tc.cause, log.String())
			}
			// The end of the pass reads the same progress: the janitor may
			// be left to end it.
			if res.Lost || (res.State != ResultFailed && !res.HandedOver) || res.Code != errcode.ImportFailed.String() {
				t.Errorf("the execution ended %+v, want failed or handed over with %s", res, errcode.ImportFailed)
			}
			if ids := e.imported(importID); len(ids) != 0 {
				t.Errorf("the pass wrote %v", ids)
			}
		})
	}
}

// TestPerNode_RootParentGoneBeforeThePass — the existing parent of the top
// items deleted after the acceptance refuses the unit of the top items at
// its plan, with the finding at root.parentId, before its transaction.
func TestPerNode_RootParentGoneBeforeThePass(t *testing.T) {
	e := newPNEnv(t)
	root := e.issue(e.p, e.pPrefix, "pnr", "open")
	out := e.acceptPN(tree("pnr-gone", e.p, `"root":{"parentId":`+quote(root)+`}`, []string{it("a", "")}, nil))
	e.deleteIssue(root)
	attempts := 0
	setSeam(t, &writeAttemptSeam, func(id uuid.UUID, _ int) error {
		if id == out.RecordID {
			attempts++
		}
		return nil
	})
	res := e.wait(e.x.Start(e.ctx, out))
	if res.State != ResultFailed {
		t.Errorf("the pass ended %+v, want failed", res)
	}
	s := e.snap(e.lastSnapshot(out.RecordID))
	if len(s.Errors) != 1 || s.Errors[0].Code != errcode.ParentNotFound.String() || s.Errors[0].Path != rootParentPath {
		t.Errorf("the report has the findings %+v, want parent_not_found at %s", s.Errors, rootParentPath)
	}
	if attempts != 0 {
		t.Errorf("the unit opened %d write transactions, want none", attempts)
	}
}

func slicesContainsCode(ds []SnapshotDiagnostic, code, reason string) bool {
	for _, d := range ds {
		if d.Code == code && d.Reason == reason {
			return true
		}
	}
	return false
}

// TestPerNode_PlannedIDTaken — an issue that takes a planned id before the
// write of its unit: only the generated id of a top item in a project of
// hash ids is planned again, at most hashPlanAttempts times, after which
// the unit is refused; a counter id, an id under root.parentId and the id
// of a child refuse the unit at once, each item at its own id.
func TestPerNode_PlannedIDTaken(t *testing.T) {
	e := newPNEnv(t)
	// seed takes id in project, keeping the counter of a project of hash
	// ids where it was.
	seed := func(t *testing.T, project uuid.UUID, hash bool, id string) {
		var counter int
		if err := e.pool.QueryRow(e.ctx, `SELECT counter FROM project_counters WHERE project_id = $1`, project).Scan(&counter); err != nil {
			t.Fatal(err)
		}
		testsupport.SeedIssue(t, e.pool, project, e.alice, id, "taken", "open", 2)
		if hash {
			e.exec(`UPDATE project_counters SET counter = $2 WHERE project_id = $1`, project, counter)
		}
	}
	// takeTops takes the first planned top id on the plans on names and
	// counts the plans.
	takeTops := func(t *testing.T, project uuid.UUID, hash bool, on func(plan int) bool) *int {
		plans := 0
		setSeam(t, &unitPlanSeam, func(_ uuid.UUID, tops []string) {
			plans++
			if on(plans) {
				seed(t, project, hash, tops[0])
			}
		})
		return &plans
	}
	once := func(plan int) bool { return plan == 1 }
	findings := func(t *testing.T, out Outcome) []SnapshotDiagnostic {
		return e.snap(e.lastSnapshot(out.RecordID)).Errors
	}

	t.Run("a hash id planned again", func(t *testing.T) {
		hp, _ := e.project("hash")
		plans := takeTops(t, hp, true, once)
		_, res := e.executePN(tree("pnt-hash", hp, "", []string{it("a", "")}, nil))
		if res.State != ResultSucceeded || *plans != 2 {
			t.Errorf("the pass ended %+v after %d plans, want succeeded after 2", res, *plans)
		}
		if ids := e.imported("pnt-hash"); len(ids) != 1 {
			t.Errorf("the pass created %v, want one issue", ids)
		}
	})
	t.Run("every hash plan taken", func(t *testing.T) {
		hp, _ := e.project("hash")
		plans := takeTops(t, hp, true, func(int) bool { return true })
		out, res := e.executePN(tree("pnt-hash-all", hp, "", []string{it("a", "")}, nil))
		if *plans != hashPlanAttempts || res.State != ResultFailed {
			t.Errorf("the pass ended %+v after %d plans, want failed after %d", res, *plans, hashPlanAttempts)
		}
		if f := findings(t, out); len(f) != 1 || f[0].Code != errcode.IDTaken.String() || f[0].Path != "items[0]" ||
			!strings.Contains(f[0].Reason, "kept colliding") {
			t.Errorf("the findings %+v, want the ids that kept colliding at items[0]", f)
		}
	})
	for _, tc := range []struct {
		name, mode     string
		root, explicit bool
	}{
		{name: "a counter id", mode: ""},
		{name: "an id under root.parentId", mode: "hash", root: true},
		{name: "an explicit id", mode: "custom", explicit: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			project, prefix := e.project(tc.mode)
			top := ""
			if tc.root {
				top = `"root":{"parentId":` + quote(e.issue(project, prefix, "1", "open")) + `}`
			}
			importID := "pnt-" + strings.ReplaceAll(tc.name, " ", "-")
			members, path := "", "items[0]"
			if tc.explicit {
				// The finding of an explicit id names the id the file gave.
				members, path = `"id":`+quote(prefix+"-"+importID), "items[0].id"
			}
			plans := takeTops(t, project, tc.mode == "hash", once)
			out, res := e.executePN(tree(importID, project, top, []string{it("a", members)}, nil))
			if *plans != 1 || res.State != ResultFailed {
				t.Errorf("the pass ended %+v after %d plans, want failed after 1", res, *plans)
			}
			if f := findings(t, out); len(f) != 1 || f[0].Code != errcode.IDTaken.String() || f[0].Path != path {
				t.Errorf("the findings %+v, want id_taken at %s", f, path)
			}
		})
	}
	t.Run("two top items", func(t *testing.T) {
		// Each item of the refused unit fails by its own finding, the one
		// at its own path, not by the first finding of the unit.
		project, _ := e.project("")
		setSeam(t, &unitPlanSeam, func(_ uuid.UUID, tops []string) {
			for _, id := range tops {
				seed(t, project, false, id)
			}
		})
		out, _ := e.executePN(tree("pnt-two", project, "", []string{it("a", ""), it("b", "")}, nil))
		unitPlanSeam = nil
		s := e.snap(e.lastSnapshot(out.RecordID))
		got := map[string]string{}
		if s.Partial != nil {
			for _, f := range s.Partial.Failed {
				got[f.Key] = f.Origin
			}
		}
		if want := map[string]string{"a": "items[0]", "b": "items[1]"}; !maps.Equal(got, want) {
			t.Errorf("the failed items by origin %v, want %v", got, want)
		}
	})
	t.Run("one of the children", func(t *testing.T) {
		hp, _ := e.project("hash")
		var out Outcome
		setSeam(t, &unitCommitSeam, func(id uuid.UUID, u Unit) {
			if id != out.RecordID || u.Parent != "" {
				return
			}
			var planned string
			if err := e.pool.QueryRow(e.ctx, `SELECT planned_issue_id FROM import_items WHERE import_record_id = $1 AND item_index = 2`,
				id).Scan(&planned); err != nil {
				t.Fatal(err)
			}
			seed(t, hp, true, planned)
		})
		out = e.acceptPN(tree("pnt-child", hp, "", []string{it("r", ""), it("b", `"parent":"r"`), it("c", `"parent":"r"`)}, nil))
		res := e.wait(e.x.Start(e.ctx, out))
		if res.State != ResultPartial {
			t.Errorf("the pass ended %+v, want partial: the unit of the top items committed", res)
		}
		if f := findings(t, out); len(f) != 1 || f[0].Code != errcode.IDTaken.String() || f[0].Path != "items[2]" {
			t.Errorf("the findings %+v, want id_taken of c only", f)
		}
	})
}

// TestPerNode_UnitStepFailures — a statement of the transaction of a unit
// that fails ends the pass with the unit rolled back: the cause is the
// failed statement (in the log of the executor), and no issue of the unit
// exists.
func TestPerNode_UnitStepFailures(t *testing.T) {
	e := newPNEnv(t)
	target := e.issue(e.p, e.pPrefix, "pnu", "open")
	for _, tc := range []struct {
		name   string
		tables []string
		cause  string
		items  []string
		edges  []string
	}{
		{name: "the items applied", tables: []string{"import_items"}, cause: "recording the items applied",
			items: []string{it("a", "")}},
		{name: "the edges written", tables: []string{"import_edges"}, cause: "recording the edges written",
			items: []string{it("a", "")}, edges: []string{edge(`"from":"a","toId":` + quote(target) + `,"type":"related"`)}},
		{name: "the close links written", tables: []string{"import_edges"}, cause: "recording the close links written",
			items: []string{it("a", ""), it("d", `"status":"closed","closeOutcome":"duplicate","closeTarget":"a"`)}},
		{name: "the contribution of the unit", tables: []string{"import_unit_contributions"},
			cause: "recording the contribution of the unit", items: []string{it("a", "")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			importID := "pnu-" + strings.ReplaceAll(tc.name, " ", "-")
			out := e.acceptPN(tree(importID, e.p, "", tc.items, tc.edges))
			log := captureLog(t)
			var res ExecutionResult
			_, _ = failAt(t, e.pool, tc.name, tc.tables,
				armAt(t, &writeAttemptSeam, func(hold func()) func(uuid.UUID, int) error {
					return func(uuid.UUID, int) error { hold(); return nil }
				}),
				func() (Outcome, error) {
					res = e.wait(e.x.Start(e.ctx, out))
					return Outcome{}, nil
				})
			if !strings.Contains(log.String(), tc.cause) {
				t.Errorf("the log of the execution does not name the failed step %q:\n%s", tc.cause, log.String())
			}
			if res.State != ResultFailed {
				t.Errorf("the execution ended %+v, want failed", res)
			}
			if ids := e.imported(importID); len(ids) != 0 {
				t.Errorf("the rolled back unit left the issues %v", ids)
			}
		})
	}
}

// TestPerNode_EdgesOfADeletedEnd — a unit of a later pass refuses for good
// (target_deleted) each waiting edge whose end an earlier pass created and
// people deleted, whichever end it is, and writes its other edges; a
// failure to record the refusal ends the pass with its cause.
func TestPerNode_EdgesOfADeletedEnd(t *testing.T) {
	e := newPNEnv(t)
	// The top unit {a, c, d} commits; the unit of the children of c {b}
	// fails in the first pass and writes in the second, after a is gone.
	items := []string{it("a", ""), it("c", ""), it("d", ""), it("b", `"parent":"c"`)}
	edges := []string{
		edge(`"from":"a","to":"b","type":"related"`),
		edge(`"from":"b","to":"d","type":"related"`),
		edge(`"from":"b","to":"a","type":"blocks"`),
	}
	firstPass := func(t *testing.T, importID string, edges []string) {
		t.Helper()
		setSeam(t, &unitWritesSeam, func(_ context.Context, _ uuid.UUID, passNo int, u Unit) error {
			if passNo == 1 && u.Parent == "c" {
				return issues.ErrSerializationRetry
			}
			return nil
		})
		s := e.snap(e.file(tree(importID, e.p, "", items, edges)).SnapshotID)
		if s.State != ResultPartial {
			t.Fatalf("the first pass ended %s, want partial", s.State)
		}
		e.deleteIssue(idOf(t, s, "a"))
	}

	t.Run("refused for good, the others written", func(t *testing.T) {
		firstPass(t, "pnd-edges", edges)
		s := e.snap(e.file(tree("pnd-edges", e.p, "", items, edges)).SnapshotID)
		got := map[string]string{}
		for _, d := range s.Errors {
			got[d.Path] = d.Code
		}
		want := map[string]string{"edges[0]": errcode.TargetDeleted.String(), "edges[2]": errcode.TargetDeleted.String()}
		if !maps.Equal(got, want) {
			t.Errorf("the findings %+v, want target_deleted of edges[0] and edges[2]", s.Errors)
		}
		if n := countOf(t, e.pool, `SELECT count(*) FROM dependencies WHERE from_id = $1 AND to_id = $2 AND type = 'related'`,
			idOf(t, s, "b"), idOf(t, s, "d")); n != 1 {
			t.Errorf("the edge b -> d: %d rows, want written", n)
		}
	})
	t.Run("the refusal not recorded", func(t *testing.T) {
		// Only refused edges: the record of the refusal is the first
		// statement of the unit on the edges of the import.
		edges := []string{edges[0], edges[2]}
		firstPass(t, "pnd-record", edges)
		log := captureLog(t)
		_, _ = failAt(t, e.pool, "the edges refused", []string{"import_edges"},
			armAt(t, &writeAttemptSeam, func(hold func()) func(uuid.UUID, int) error {
				return func(uuid.UUID, int) error { hold(); return nil }
			}),
			func() (Outcome, error) {
				_, err := e.answerIn(e.ctx, e.intake, e.byBytes(tree("pnd-record", e.p, "", items, edges)))
				return Outcome{}, err
			})
		if !strings.Contains(log.String(), "recording the edges refused") {
			t.Errorf("the log does not name the record of the refused edges:\n%s", log.String())
		}
	})
}

// withQ gives e a second project q in the space of p, and calls by a key
// that reaches p and q.
func (e *pnEnv) withQ(t *testing.T) (uuid.UUID, string) {
	t.Helper()
	q, prefix := testsupport.SeedProject(t, e.pool, e.alice, "pnq")
	g := projectsGrant(e.p, q)
	e.ctx = callCtx(e.alice, seedKey(t, e.pool, e.alice, g), g, "mcp-session-pernode-q")
	return q, prefix
}

// narrowToP narrows the key of the calls of e to the project p.
func (e *pnEnv) narrowToP(t *testing.T) {
	t.Helper()
	key, _ := auth.APIKeyIDFrom(e.ctx)
	g := projectsGrant(e.p)
	if err := e.pool.QueryRow(e.ctx, `SELECT expires_at FROM api_keys WHERE id = $1`, key).Scan(&g.ExpiresAt); err != nil {
		t.Fatal(err)
	}
	if err := apikeys.New(e.pool).Narrow(e.ctx, e.alice, key, g); err != nil {
		t.Fatalf("narrow: %v", err)
	}
}

// TestPerNode_TargetsOutOfReach — a unit is refused with
// import_grant_revoked at each existing issue its links name whose project
// the key no longer reaches, past a target in the project of the import;
// an issue that no longer exists is left to the write, which names it not
// found; root.parentId is a target of the unit of the top items only. The
// targets are in a second project of the space of p, q.
func TestPerNode_TargetsOutOfReach(t *testing.T) {
	refusedAt := func(t *testing.T, e *pnEnv, out Outcome, code, path string) {
		t.Helper()
		s := e.snap(e.lastSnapshot(out.RecordID))
		if len(s.Errors) != 1 || s.Errors[0].Code != code || s.Errors[0].Path != path {
			t.Errorf("the findings %+v, want %s at %s", s.Errors, code, path)
		}
	}
	t.Run("an edge past a target in the project", func(t *testing.T) {
		e := newPNEnv(t)
		q, qPrefix := e.withQ(t)
		own, far := e.issue(e.p, e.pPrefix, "pno", "open"), e.issue(q, qPrefix, "pno", "open")
		out := e.acceptPN(tree("pno-edge", e.p, "", []string{it("a", "")}, []string{
			edge(`"from":"a","toId":` + quote(own) + `,"type":"related"`),
			edge(`"from":"a","toId":` + quote(far) + `,"type":"related"`)}))
		e.narrowToP(t)
		e.wait(e.x.Start(e.ctx, out))
		refusedAt(t, e, out, errcode.ImportGrantRevoked.String(), "edges[1].toId")
	})
	t.Run("a close target by id", func(t *testing.T) {
		e := newPNEnv(t)
		q, qPrefix := e.withQ(t)
		far := e.issue(q, qPrefix, "pnc", "open")
		out := e.acceptPN(tree("pno-close", e.p, "", []string{it("a", ""),
			it("d", `"status":"closed","closeOutcome":"duplicate","closeTargetId":`+quote(far))}, nil))
		e.narrowToP(t)
		e.wait(e.x.Start(e.ctx, out))
		refusedAt(t, e, out, errcode.ImportGrantRevoked.String(), "items[1].closeTargetId")
	})
	t.Run("a target deleted", func(t *testing.T) {
		e := newPNEnv(t)
		q, qPrefix := e.withQ(t)
		far := e.issue(q, qPrefix, "pnx", "open")
		out := e.acceptPN(tree("pno-gone", e.p, "", []string{it("a", "")}, []string{
			edge(`"from":"a","toId":` + quote(far) + `,"type":"related"`)}))
		e.deleteIssue(far)
		e.wait(e.x.Start(e.ctx, out))
		s := e.snap(e.lastSnapshot(out.RecordID))
		if len(s.Errors) != 1 || s.Errors[0].Code == errcode.ImportGrantRevoked.String() || s.Errors[0].Path != "edges[0].toId" {
			t.Errorf("the findings %+v, want the missing issue at edges[0].toId, not a revoked grant", s.Errors)
		}
	})
	t.Run("edges of two items", func(t *testing.T) {
		// Each item fails by the finding of the edge that leaves it.
		e := newPNEnv(t)
		q, qPrefix := e.withQ(t)
		t1, t2 := e.issue(q, qPrefix, "pne1", "open"), e.issue(q, qPrefix, "pne2", "open")
		out := e.acceptPN(tree("pno-edges", e.p, "", []string{it("a", ""), it("b", "")}, []string{
			edge(`"from":"b","toId":` + quote(t1) + `,"type":"related"`),
			edge(`"from":"a","toId":` + quote(t2) + `,"type":"related"`)}))
		e.narrowToP(t)
		e.wait(e.x.Start(e.ctx, out))
		s := e.snap(e.lastSnapshot(out.RecordID))
		got := map[string]string{}
		if s.Partial != nil {
			for _, f := range s.Partial.Failed {
				got[f.Key] = f.Origin
			}
		}
		if want := map[string]string{"a": "edges[1].toId", "b": "edges[0].toId"}; !maps.Equal(got, want) {
			t.Errorf("the failed items by origin %v, want %v", got, want)
		}
	})
	t.Run("root.parentId after the top items", func(t *testing.T) {
		// Only the unit of the top items links to root.parentId: once it is
		// written, the root parent going out of reach refuses no unit under
		// it.
		e := newPNEnv(t)
		q, qPrefix := e.withQ(t)
		root := e.issue(q, qPrefix, "pnr", "open")
		out := e.acceptPN(tree("pno-under", e.p, `"root":{"parentId":`+quote(root)+`}`,
			[]string{it("a", ""), it("b", `"parent":"a"`)}, nil))
		var once sync.Once
		setSeam(t, &unitCommitSeam, func(uuid.UUID, Unit) { once.Do(func() { e.narrowToP(t) }) })
		e.wait(e.x.Start(e.ctx, out))
		if s := e.state(out.RecordID); s != RecordSucceeded {
			t.Errorf("the record is %s, want %s", s, RecordSucceeded)
		}
		if ids := e.imported("pno-under"); len(ids) != 2 {
			t.Errorf("imported %v, want both items", ids)
		}
	})
	t.Run("a link of a later unit after the key narrows", func(t *testing.T) {
		// The key narrows between two units of one pass: the unit after it
		// is checked with the narrowed key, and its link out of reach
		// refuses it.
		e := newPNEnv(t)
		q, qPrefix := e.withQ(t)
		target := e.issue(q, qPrefix, "pnl", "open")
		out := e.acceptPN(tree("pno-later", e.p, "", []string{it("a", ""), it("b", `"parent":"a"`)},
			[]string{edge(`"from":"b","toId":` + quote(target) + `,"type":"related"`)}))
		var once sync.Once
		setSeam(t, &unitCommitSeam, func(uuid.UUID, Unit) { once.Do(func() { e.narrowToP(t) }) })
		e.wait(e.x.Start(e.ctx, out))
		refusedAt(t, e, out, errcode.ImportGrantRevoked.String(), "edges[0].toId")
	})
	t.Run("root.parentId of the top items", func(t *testing.T) {
		e := newPNEnv(t)
		q, qPrefix := e.withQ(t)
		root := e.issue(q, qPrefix, "pnt", "open")
		out := e.acceptPN(tree("pno-top", e.p, `"root":{"parentId":`+quote(root)+`}`, []string{it("a", "")}, nil))
		e.narrowToP(t)
		e.wait(e.x.Start(e.ctx, out))
		refusedAt(t, e, out, errcode.ImportGrantRevoked.String(), rootParentPath)
	})
	t.Run("root.parentId for the top items only", func(t *testing.T) {
		e := newPNEnv(t)
		q, qPrefix := e.withQ(t)
		root := e.issue(q, qPrefix, "pnr", "open")
		items := []string{it("a", ""), it("b", `"parent":"a"`)}
		data := tree("pno-root", e.p, `"root":{"parentId":`+quote(root)+`}`, items, nil)
		setSeam(t, &unitWritesSeam, func(_ context.Context, _ uuid.UUID, passNo int, u Unit) error {
			if passNo == 1 && u.Parent == "a" {
				return issues.ErrSerializationRetry
			}
			return nil
		})
		if s := e.snap(e.file(data).SnapshotID); s.State != ResultPartial {
			t.Fatalf("the first pass ended %s, want partial", s.State)
		}
		e.narrowToP(t)
		if s := e.snap(e.file(data).SnapshotID); s.State != ResultSucceeded {
			t.Errorf("the second pass ended %s with %+v, want the child written: root.parentId is not its target", s.State, s.Errors)
		}
	})
}

// TestPerNode_WriteOfAUnit — the write of a unit: it stops at its first
// statement when the record is no longer the execution's; a child of a
// parent the import created closed is written under it; the top items go
// under root.parentId of another project; an item of a later pass whose
// planned id is missing ends the pass with that cause.
func TestPerNode_WriteOfAUnit(t *testing.T) {
	t.Run("the record taken before the write", func(t *testing.T) {
		e := newPNEnv(t)
		out := e.acceptPN(tree("pnw-taken", e.p, "", []string{it("a", "")}, nil))
		setSeam(t, &writeAttemptSeam, func(id uuid.UUID, _ int) error {
			e.exec(`UPDATE imports SET executor_token = gen_random_uuid() WHERE id = $1`, id)
			return nil
		})
		writes := 0
		setSeam(t, &unitWritesSeam, func(context.Context, uuid.UUID, int, Unit) error { writes++; return nil })
		res := e.wait(e.x.Start(e.ctx, out))
		if !res.Lost || writes != 0 {
			t.Errorf("the pass ended %+v after %d unit writes, want lost before any", res, writes)
		}
	})
	t.Run("a child of a parent created closed", func(t *testing.T) {
		e := newPNEnv(t)
		s := e.snap(e.file(tree("pnw-closed", e.p, "", []string{
			it("p", `"status":"closed","closeOutcome":"done"`), it("c", `"parent":"p"`)}, nil)).SnapshotID)
		if s.State != ResultSucceeded {
			t.Fatalf("the pass ended %s with %+v, want the child under its closed parent", s.State, s.Errors)
		}
		if n := countOf(t, e.pool, `SELECT count(*) FROM dependencies WHERE from_id = $1 AND to_id = $2 AND type = 'parent-child'`,
			idOf(t, s, "c"), idOf(t, s, "p")); n != 1 {
			t.Errorf("c is not under p")
		}
	})
	t.Run("under root.parentId of another project", func(t *testing.T) {
		e := newPNEnv(t)
		q, qPrefix := e.withQ(t)
		root := e.issue(q, qPrefix, "pnw", "open")
		s := e.snap(e.file(tree("pnw-root", e.p, `"root":{"parentId":`+quote(root)+`}`, []string{it("a", "")}, nil)).SnapshotID)
		if s.State != ResultSucceeded {
			t.Fatalf("the pass ended %s with %+v", s.State, s.Errors)
		}
		if n := countOf(t, e.pool, `SELECT count(*) FROM dependencies WHERE from_id = $1 AND to_id = $2 AND type = 'parent-child'`,
			idOf(t, s, "a"), root); n != 1 {
			t.Errorf("a is not under the root parent %s", root)
		}
	})
	t.Run("no id planned for a child", func(t *testing.T) {
		e := newPNEnv(t)
		data := tree("pnw-unplanned", e.p, "", []string{it("a", ""), it("b", `"parent":"a"`)}, nil)
		setSeam(t, &unitWritesSeam, func(_ context.Context, _ uuid.UUID, passNo int, u Unit) error {
			if passNo == 1 && u.Parent == "a" {
				return issues.ErrSerializationRetry
			}
			return nil
		})
		first := e.file(data)
		e.exec(`UPDATE import_items i SET planned_issue_id = NULL FROM imports r
 WHERE r.id = i.import_record_id AND r.import_id = 'pnw-unplanned' AND r.project_id = $1 AND i.item_index = 1`, e.p)
		log := captureLog(t)
		out, err := e.answerIn(e.ctx, e.intake, e.byBytes(data))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(log.String(), "no id is planned for item 1") {
			t.Errorf("the log does not name the missing planned id:\n%s", log.String())
		}
		if ids := e.imported("pnw-unplanned"); len(ids) != 1 {
			t.Errorf("the import holds %v after %+v (first %+v), want only a", ids, out, first)
		}
	})
}

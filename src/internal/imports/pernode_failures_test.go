package imports

import (
	"strings"
	"testing"

	"github.com/google/uuid"

	"skein-api/internal/errcode"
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
		name, mode string
		root       bool
	}{
		{name: "a counter id", mode: ""},
		{name: "an id under root.parentId", mode: "hash", root: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			project, prefix := e.project(tc.mode)
			top := ""
			if tc.root {
				top = `"root":{"parentId":` + quote(e.issue(project, prefix, "1", "open")) + `}`
			}
			plans := takeTops(t, project, tc.mode == "hash", once)
			importID := "pnt-" + strings.ReplaceAll(tc.name, " ", "-")
			out, res := e.executePN(tree(importID, project, top, []string{it("a", "")}, nil))
			if *plans != 1 || res.State != ResultFailed {
				t.Errorf("the pass ended %+v after %d plans, want failed after 1", res, *plans)
			}
			if f := findings(t, out); len(f) != 1 || f[0].Code != errcode.IDTaken.String() || f[0].Path != "items[0]" {
				t.Errorf("the findings %+v, want id_taken at items[0]", f)
			}
		})
	}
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

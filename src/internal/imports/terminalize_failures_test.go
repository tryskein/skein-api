package imports

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"skein-api/internal/errcode"
)

// midPass starts a per-node import of importID (a, b under a, c under b)
// and holds its executor right after the commit of the unit of b, until
// release: a running pass with two units and the link of b to its parent
// committed and c left, which Terminalize ends with its effects.
func (e *pnEnv) midPass(t *testing.T, importID string) (Outcome, *Execution, func()) {
	t.Helper()
	return e.midPassOf(t, tree(importID, e.p, "", []string{it("a", ""), it("b", `"parent":"a"`), it("c", `"parent":"b"`)}, nil), "a")
}

// midPassOf starts a per-node import of data and holds its executor right
// after the commit of the first unit under parent, until release.
func (e *pnEnv) midPassOf(t *testing.T, data []byte, parent string) (Outcome, *Execution, func()) {
	t.Helper()
	c := e.byBytes(data)
	c.Options = pnOptions()
	out, err := e.run(c)
	if err != nil || out.Kind != OutcomeAccepted {
		t.Fatalf("the call answered %+v, %v", out, err)
	}
	ex, release := e.holdAfterUnit(t, out, parent)
	return out, ex, release
}

// holdAfterUnit starts the execution of out and holds it right after the
// commit of its first unit under parent, until release.
func (e *pnEnv) holdAfterUnit(t *testing.T, out Outcome, parent string) (*Execution, func()) {
	t.Helper()
	return e.holdAfter(t, out, "under "+quote(parent), func(u Unit) bool { return u.Parent == parent })
}

// holdAfter starts the execution of out and holds it right after the
// commit of its first unit that is, until release.
func (e *pnEnv) holdAfter(t *testing.T, out Outcome, what string, is func(Unit) bool) (*Execution, func()) {
	t.Helper()
	committed, gate := make(chan struct{}), make(chan struct{})
	var once, opened sync.Once
	release := func() { opened.Do(func() { close(gate) }) }
	t.Cleanup(release)
	setSeam(t, &unitCommitSeam, func(_ uuid.UUID, u Unit) {
		if !is(u) {
			return
		}
		once.Do(func() { close(committed) })
		<-gate
	})
	ex := e.x.Start(e.ctx, out)
	select {
	case <-committed:
	case <-ex.Done():
		s := e.snap(e.lastSnapshot(out.RecordID))
		t.Fatalf("the execution ended before its unit %s committed: %+v, findings %+v", what, ex.Result(), s.Errors)
	case <-time.After(30 * time.Second):
		t.Fatalf("the unit %s did not commit", what)
	}
	return ex, release
}

// unended asserts that record is still running under its lease, with no
// snapshot and no event of its pass.
func (e *pnEnv) unended(t *testing.T, cell string, record uuid.UUID, passNo int) {
	t.Helper()
	if s := e.state(record); s != RecordRunning {
		t.Errorf("%s: the record is %s, want running", cell, s)
	}
	if n := countOf(t, e.pool, `SELECT count(*) FROM import_leases WHERE import_record_id = $1`, record); n != 1 {
		t.Errorf("%s: the record has %d leases, want its own", cell, n)
	}
	if n := countOf(t, e.pool, `SELECT count(*) FROM import_result_snapshots WHERE import_record_id = $1`, record); n != 0 {
		t.Errorf("%s: the record has %d snapshots, want none", cell, n)
	}
	if n := e.completed(record, passNo); n != 0 {
		t.Errorf("%s: %d events import.completed, want none", cell, n)
	}
}

// TestTerminalize_StepFailuresRollBack — a statement of the end of a pass
// that fails rolls the whole end back: the record stays running under its
// lease, with no snapshot, no moved slot and no event, and Terminalize
// answers the failed statement, not «not ended».
func TestTerminalize_StepFailuresRollBack(t *testing.T) {
	e := newPNEnv(t)
	for _, tc := range []struct {
		name   string
		tables []string
		cause  string
		// janitor ends the pass as the janitor does, past an expired lease.
		janitor bool
		// before holds the tables before Terminalize, not after it locked
		// the record.
		before bool
	}{
		{name: "the record", tables: []string{"imports"}, cause: "locking the import record", before: true},
		{name: "the lease of the executor", tables: []string{"import_leases"}, cause: "removing the lease of the import"},
		{name: "the expired lease", tables: []string{"import_leases"}, cause: "removing the expired lease", janitor: true},
		{name: "the contributions", tables: []string{"import_unit_contributions"}, cause: "reading the contributions of the pass"},
		{name: "the plan", tables: []string{"import_items"}, cause: "reading the items of the import"},
		{name: "the live graph", tables: []string{"dependencies"}, cause: "comparing the links of the import with the live graph"},
		{name: "the snapshot", tables: []string{"import_result_snapshots"}, cause: "recording the snapshot of pass"},
		{name: "the report slot", tables: []string{"import_report_slots"}, cause: "passing the report slot of the import on"},
		{name: "the author", tables: []string{"users"}, cause: "reading the author of the import"},
		{name: "the effects", tables: []string{"events"}, cause: "reading the effects of the pass"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, ex, release := e.midPass(t, "tf-"+strings.ReplaceAll(tc.name, " ", "-"))
			by := TerminalizeBy{Token: out.ExecutorToken, Errors: []Diagnostic{DiagExecutorLost()}}
			if tc.janitor {
				by.Token = uuid.Nil
				e.exec(`UPDATE import_leases SET expires_at = clock_timestamp() - interval '1 second' WHERE import_record_id = $1`, out.RecordID)
			}
			var arm func(hold func())
			if !tc.before {
				arm = func(hold func()) {
					var once sync.Once
					setSeam(t, &terminalizeSeam, func(uuid.UUID) { once.Do(hold) })
				}
			}
			var ended bool
			_, err := failAt(t, e.pool, "the end of the pass", tc.tables, arm, func() (Outcome, error) {
				var err error
				ended, err = Terminalize(context.Background(), e.pool, out.RecordID, by)
				return Outcome{}, err
			})
			terminalizeSeam = nil
			wantReadFailure(t, tc.name, Outcome{}, err)
			if ended || err == nil || !strings.Contains(err.Error(), tc.cause) {
				t.Errorf("Terminalize: ended %v, %v; want the failure of the step %q", ended, err, tc.cause)
			}
			e.unended(t, tc.name, out.RecordID, out.PassNo)
			release()
			e.wait(ex)
		})
	}

	t.Run("the plan of an atomic pass", func(t *testing.T) {
		out := e.accept(tree("tf-atomic-plan", e.p, "", []string{it("a", "")}, nil))
		var ended bool
		_, err := failAt(t, e.pool, "the end of the pass", []string{"import_items"}, func(hold func()) {
			var once sync.Once
			setSeam(t, &terminalizeSeam, func(uuid.UUID) { once.Do(hold) })
		}, func() (Outcome, error) {
			var err error
			ended, err = Terminalize(context.Background(), e.pool, out.RecordID,
				TerminalizeBy{Token: out.ExecutorToken, Errors: []Diagnostic{DiagExecutorLost()}})
			return Outcome{}, err
		})
		terminalizeSeam = nil
		wantReadFailure(t, "the plan of an atomic pass", Outcome{}, err)
		if ended || err == nil || !strings.Contains(err.Error(), "reading the items of the import") {
			t.Errorf("Terminalize: ended %v, %v; want the failure of the read of the plan", ended, err)
		}
		e.unended(t, "the plan of an atomic pass", out.RecordID, out.PassNo)
	})
}

// TestTerminalize_EndsOnlyARunningPassItMayEnd — Terminalize ends nothing,
// without an error, for a record that is gone, for a token that is not the
// holder's, and, for the janitor, while the lease lives.
func TestTerminalize_EndsOnlyARunningPassItMayEnd(t *testing.T) {
	e := newPNEnv(t)
	ctx := context.Background()

	t.Run("a record that does not exist", func(t *testing.T) {
		ended, err := Terminalize(ctx, e.pool, uuid.Must(uuid.NewRandom()), TerminalizeBy{Token: uuid.Must(uuid.NewRandom())})
		if ended || err != nil {
			t.Errorf("Terminalize of no record: %v, %v; want not ended, no error", ended, err)
		}
	})

	out := e.accept(tree("tf-holder", e.p, "", []string{it("a", "")}, nil))
	for _, tc := range []struct {
		name string
		by   TerminalizeBy
	}{
		{name: "another token", by: TerminalizeBy{Token: uuid.Must(uuid.NewRandom()), Errors: []Diagnostic{DiagExecutorLost()}}},
		{name: "the janitor while the lease lives", by: TerminalizeBy{Errors: []Diagnostic{DiagExecutorLost()}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ended, err := Terminalize(ctx, e.pool, out.RecordID, tc.by)
			if ended || err != nil {
				t.Errorf("Terminalize: %v, %v; want not ended, no error", ended, err)
			}
			e.unended(t, tc.name, out.RecordID, out.PassNo)
		})
	}
}

// TestTerminalize_StoredCauseOfTheEnd — the findings an executor gave up
// its lease with are the cause of the end, whoever ends the pass past that
// lease: the report names them, not the cause the terminalizer brought.
func TestTerminalize_StoredCauseOfTheEnd(t *testing.T) {
	e := newPNEnv(t)
	out := e.accept(tree("tf-stored-cause", e.p, "", []string{it("a", "")}, nil))
	cause := Diagnostic{Code: errcode.ParentClosed.String(), Path: "root.parentId", Reason: "the cause the executor gave up with"}
	stored, err := encodeEndErrors([]Diagnostic{cause})
	if err != nil {
		t.Fatal(err)
	}
	e.exec(`UPDATE import_leases SET end_errors = $2, expires_at = clock_timestamp() - interval '1 second'
 WHERE import_record_id = $1`, out.RecordID, stored)
	ended, err := Terminalize(context.Background(), e.pool, out.RecordID, TerminalizeBy{Errors: []Diagnostic{DiagExecutorLost()}})
	if !ended || err != nil {
		t.Fatalf("Terminalize past the expired lease: %v, %v", ended, err)
	}
	s := e.snap(e.lastSnapshot(out.RecordID))
	if len(s.Errors) != 1 || s.Errors[0].Code != cause.Code || s.Errors[0].Path != cause.Path {
		t.Errorf("the report has the findings %v, want only the stored cause %s at %s", codeMap(s), cause.Code, cause.Path)
	}
}

// issueOf is the issue the record planned for its item key.
func (e *pnEnv) issueOf(t *testing.T, record uuid.UUID, key string) string {
	t.Helper()
	var id string
	if err := e.pool.QueryRow(context.Background(), `SELECT planned_issue_id FROM import_items
 WHERE import_record_id = $1 AND item_key = $2`, record, key).Scan(&id); err != nil {
		t.Fatalf("the issue of %s: %v", key, err)
	}
	return id
}

// endByToken ends the pass of out as its executor gives it up: lost.
func (e *pnEnv) endByToken(t *testing.T, out Outcome) {
	t.Helper()
	ended, err := Terminalize(context.Background(), e.pool, out.RecordID,
		TerminalizeBy{Token: out.ExecutorToken, Errors: []Diagnostic{DiagExecutorLost()}})
	if !ended || err != nil {
		t.Fatalf("Terminalize: %v, %v", ended, err)
	}
}

// TestTerminalize_LinksChangedSincePasses — INV-28: the end of a pass
// compares every link the import wrote with the live graph, past items not
// written yet and edges still waiting, a single link included, and gives
// its findings in the order of the report.
func TestTerminalize_LinksChangedSincePasses(t *testing.T) {
	e := newPNEnv(t)

	t.Run("the only link written", func(t *testing.T) {
		out, ex, release := e.midPass(t, "tf-one-link")
		a, b := e.issueOf(t, out.RecordID, "a"), e.issueOf(t, out.RecordID, "b")
		e.exec(`DELETE FROM dependencies WHERE from_id = $1 AND to_id = $2`, b, a)
		e.endByToken(t, out)
		release()
		e.wait(ex)
		s := e.snap(e.lastSnapshot(out.RecordID))
		var found bool
		for _, d := range s.Errors {
			found = found || (d.Code == errcode.LinkChangedAfterImport.String() && d.Path == "items[1]")
		}
		if !found {
			t.Errorf("the findings %+v miss the removed link of items[1]", s.Errors)
		}
	})

	t.Run("links past an unwritten item and a waiting edge", func(t *testing.T) {
		// z comes first in the file and is written after b: when the pass
		// ends, z has no issue and the edge from it still waits, while the
		// parent link of b and its edge, later in the file, are written.
		data := tree("tf-past-unwritten", e.p, "", []string{it("z", `"parent":"b"`), it("a", ""), it("b", `"parent":"a"`)},
			[]string{edge(`"from":"z","to":"a","type":"related"`), edge(`"from":"b","to":"a","type":"blocks"`)})
		out, ex, release := e.midPassOf(t, data, "a")
		a, b := e.issueOf(t, out.RecordID, "a"), e.issueOf(t, out.RecordID, "b")
		e.exec(`DELETE FROM dependencies WHERE from_id = $1 AND to_id = $2`, b, a)
		e.endByToken(t, out)
		release()
		e.wait(ex)
		s := e.snap(e.lastSnapshot(out.RecordID))
		want := []Diagnostic{DiagExecutorLost(),
			{Code: errcode.LinkChangedAfterImport.String(), Path: "items[2]", section: sectionItems, index: 2},
			{Code: errcode.LinkChangedAfterImport.String(), Path: "edges[1]", section: sectionEdges, index: 1}}
		SortDiagnostics(want)
		got := make([]string, len(s.Errors))
		for i, d := range s.Errors {
			got[i] = d.Code + "@" + d.Path
		}
		wanted := make([]string, len(want))
		for i, d := range want {
			wanted[i] = d.Code + "@" + d.Path
		}
		if !slices.Equal(got, wanted) {
			t.Errorf("the findings %v, want %v in this order", got, wanted)
		}
	})
}

// TestTerminalize_CountersOfTheUnits — the end of a pass by Terminalize
// sums the counters of the refusals of all its units: here an edge of each
// of two units whose target, written by the pass before, people deleted
// since.
func TestTerminalize_CountersOfTheUnits(t *testing.T) {
	e := newPNEnv(t)
	data := tree("tf-counters", e.p, "", []string{it("a", ""), it("x", ""), it("y", ""),
		it("b", `"parent":"a"`), it("h", `"parent":"x"`)},
		[]string{edge(`"from":"b","to":"y","type":"blocks"`), edge(`"from":"h","to":"y","type":"blocks"`)})
	failUnits(t, "a", "x")
	first := e.file(data)
	unitWritesSeam = nil
	s := e.snap(first.SnapshotID)
	e.deleteIssue(idOf(t, s, "y"))
	c := e.byBytes(data)
	c.Options = pnOptions()
	out, err := e.run(c)
	if err != nil || out.Kind != OutcomeAccepted || out.RecordID != first.RecordID {
		t.Fatalf("the continuation answered %+v, %v", out, err)
	}
	ex, release := e.holdAfter(t, out, "of h", func(u Unit) bool { return slices.Contains(u.Items, 4) })
	e.endByToken(t, out)
	release()
	e.wait(ex)
	var errorCount int
	if err := e.pool.QueryRow(e.ctx, `SELECT (new_data #>> '{counters,errors}')::int FROM events
 WHERE type = 'import.completed' AND new_data->>'recordId' = $1 AND new_data->>'passNo' = '2'`,
		out.RecordID.String()).Scan(&errorCount); err != nil {
		t.Fatal(err)
	}
	if errorCount != 2 {
		t.Errorf("the end of the pass counts %d errors, want the 2 refused edges of its units", errorCount)
	}
}

// TestTerminalize_SnapshotOfAPassThatWroteNothing — a pass that ended with
// the findings of the last snapshot and wrote nothing stands on that
// snapshot; a pass that wrote one item records a new one.
func TestTerminalize_SnapshotOfAPassThatWroteNothing(t *testing.T) {
	e := newPNEnv(t)
	data := tree("tf-reuse", e.p, "", []string{it("a", ""), it("b", `"parent":"a"`), it("c", `"parent":"b"`), it("d", `"parent":"c"`)}, nil)
	first, ex, release := e.midPassOf(t, data, "a")
	e.endByToken(t, first)
	release()
	e.wait(ex)
	snapshots := func() int {
		return countOf(t, e.pool, `SELECT count(*) FROM import_result_snapshots WHERE import_record_id = $1`, first.RecordID)
	}
	last := e.lastSnapshot(first.RecordID)
	continued := func() Outcome {
		t.Helper()
		c := e.byBytes(data)
		c.Options = pnOptions()
		out, err := e.run(c)
		if err != nil || out.Kind != OutcomeAccepted || out.RecordID != first.RecordID {
			t.Fatalf("the continuation answered %+v, %v", out, err)
		}
		return out
	}

	nothing := continued()
	e.endByToken(t, nothing)
	if n, id := snapshots(), e.lastSnapshot(first.RecordID); n != 1 || id != last {
		t.Errorf("the pass that wrote nothing left %d snapshots, the last %s; want the snapshot %s of the pass before", n, id, last)
	}

	one := continued()
	ex, release = e.holdAfterUnit(t, one, "b")
	e.endByToken(t, one)
	release()
	e.wait(ex)
	if n := snapshots(); n != 2 {
		t.Errorf("the pass that wrote one item left %d snapshots, want a new one", n)
	}
}

// TestTerminalize_CloseLinkAfterAnItemWithout — the end of a pass compares
// the close link of every item with the live graph, past the items before
// it that draw none: a close link people removed is
// link_changed_after_import, and the pass is partial.
func TestTerminalize_CloseLinkAfterAnItemWithout(t *testing.T) {
	e := newPNEnv(t)
	data := tree("tf-close-after", e.p, "", []string{it("a", ""), it("t", ""),
		it("d", `"status":"closed","closeOutcome":"duplicate","closeTarget":"t"`), it("b", `"parent":"a"`)}, nil)
	failUnits(t, "a")
	first := e.file(data)
	unitWritesSeam = nil
	s := e.snap(first.SnapshotID)
	e.exec(`DELETE FROM dependencies WHERE from_id = $1 AND to_id = $2`, idOf(t, s, "d"), idOf(t, s, "t"))
	c := e.byBytes(data)
	c.Options = pnOptions()
	out, err := e.run(c)
	if err != nil || out.Kind != OutcomeAccepted || out.RecordID != first.RecordID {
		t.Fatalf("the continuation answered %+v, %v", out, err)
	}
	ex, release := e.holdAfter(t, out, "of b", func(u Unit) bool { return slices.Contains(u.Items, 3) })
	e.endByToken(t, out)
	release()
	e.wait(ex)
	end := e.snap(e.lastSnapshot(out.RecordID))
	wantState(t, "the end of the pass", end, ResultPartial)
	var paths []string
	for _, d := range end.Errors {
		if d.Code == errcode.LinkChangedAfterImport.String() {
			paths = append(paths, d.Path)
		}
	}
	if !slices.Equal(paths, []string{"items[2].closeTarget"}) {
		t.Errorf("the links changed: %v, want the close link of d", paths)
	}
}

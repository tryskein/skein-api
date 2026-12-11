package imports

// result_gaps_test.go — the snapshot of a pass against input that does not
// fit its manifest, against failed reads and writes of the database, and
// the existing issues its findings concern.

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"

	"skein-api/internal/dependencies"
	"skein-api/internal/errcode"
	"skein-api/internal/testsupport"
)

// TestResultGaps_InputOfAnotherLength — ids or edge states that do not
// match the manifest are a defect of the caller: BuildSnapshot answers an
// error before it reads any issue, in both directions.
func TestResultGaps_InputOfAnotherLength(t *testing.T) {
	e := newResultEnv(t)
	m := &Manifest{ImportID: "res-import", Items: []Item{{Key: "a"}, {Key: "b"}},
		Edges: []Edge{{From: "a", To: "b", Type: dependencies.DepBlocks}}}
	for _, c := range []struct {
		name  string
		ids   []string
		edges []string
	}{
		{"an id short", []string{"X-1"}, []string{EdgeWaiting}},
		{"an id over", []string{"X-1", "X-2", "X-3"}, []string{EdgeWaiting}},
		{"an edge state short", []string{"X-1", "X-2"}, nil},
		{"an edge state over", []string{"X-1", "X-2"}, []string{EdgeWaiting, EdgeWaiting}},
	} {
		t.Run(c.name, func(t *testing.T) {
			// The rule names the read of the issues and never fires: it
			// only counts the reads.
			tx, st := injBegin(t, e.pool, injRule{sql: "FROM issues WHERE id = ANY", nth: 1 << 20})
			s, err := BuildSnapshot(context.Background(), tx, SnapshotInput{ImportID: "res-import", Project: e.p,
				State: ResultFailed, Manifest: m, IssueIDs: c.ids, EdgeStates: c.edges})
			if err == nil || s.Items != nil {
				t.Errorf("BuildSnapshot with %d ids and %d edge states for 2 items and 1 edge = %d items, %v; want an error",
					len(c.ids), len(c.edges), len(s.Items), err)
			}
			if st.seen[0] != 0 {
				t.Errorf("BuildSnapshot with input of another length read the issues %d times", st.seen[0])
			}
		})
	}
}

// TestResultGaps_ReadFailures — a failed read of the issues of a snapshot,
// of the created ones or of the existing ones the manifest names, at the
// query, at a row or at the end of the rows, is the answer of
// BuildSnapshot with its cause, not a snapshot without their data.
func TestResultGaps_ReadFailures(t *testing.T) {
	e := newResultEnv(t)
	created := testsupport.SeedIssue(t, e.pool, e.p, e.alice, e.pPrefix+"-701", "created", "open", 2)
	target := testsupport.SeedIssue(t, e.pool, e.p, e.alice, e.pPrefix+"-702", "target", "open", 2)
	in := SnapshotInput{ImportID: "res-import", Project: e.p, State: ResultPartial,
		Manifest: &Manifest{ImportID: "res-import", Items: []Item{{Key: "a"}},
			Edges: []Edge{{From: "a", ToID: target, Type: dependencies.DepBlocks}}},
		IssueIDs: []string{created}, EdgeStates: []string{EdgeWritten}}
	const read = "FROM issues WHERE id = ANY"
	for _, c := range []struct {
		name string
		nth  int
		at   injPoint
	}{
		{"the created issues: the query", 0, injStatement},
		{"the created issues: a row", 0, injScan},
		{"the created issues: the end of the rows", 0, injRowsErr},
		{"the existing issues: the query", 1, injStatement},
		{"the existing issues: a row", 1, injScan},
		{"the existing issues: the end of the rows", 1, injRowsErr},
	} {
		t.Run(c.name, func(t *testing.T) {
			failure := errors.New("a failure injected into the read of " + c.name)
			tx, st := injBegin(t, e.pool, injRule{sql: read, at: c.at, err: failure, nth: c.nth})
			s, err := BuildSnapshot(context.Background(), tx, in)
			st.wantFired(t)
			if !errors.Is(err, failure) || s.Items != nil {
				t.Errorf("BuildSnapshot with a failed read of %s = %d items, %v; want that failure and no snapshot",
					c.name, len(s.Items), err)
			}
		})
	}
}

// TestResultGaps_ConcernedIssues — a finding about toId or closeTargetId
// carries the project of the existing issue it concerns: the one its own
// edge or item names, also a close target no edge and no root names; a
// path past the edges or the items concerns no issue.
func TestResultGaps_ConcernedIssues(t *testing.T) {
	e := newResultEnv(t)
	edgeTarget := testsupport.SeedIssue(t, e.pool, e.hidden, e.carol, e.hPrefix+"-711", "edge target", "open", 2)
	firstClose := testsupport.SeedIssue(t, e.pool, e.p, e.alice, e.pPrefix+"-712", "first close target", "open", 2)
	lastClose := testsupport.SeedIssue(t, e.pool, e.hidden, e.carol, e.hPrefix+"-713", "last close target", "open", 2)
	code := errcode.TargetDeleted.String()

	t.Run("a close target named only by its item", func(t *testing.T) {
		// The close target is on the second item: the first names none.
		m := &Manifest{ImportID: "res-import", Items: []Item{{Key: "a"},
			{Key: "b", CloseOutcome: "duplicate", CloseTargetID: lastClose}}}
		s := e.snapshot(SnapshotInput{ImportID: "res-import", Project: e.p, State: ResultFailed, Manifest: m,
			IssueIDs: []string{"", ""}, EdgeStates: []string{},
			Errors: []Diagnostic{diag(code, "items[1].closeTargetId", "b")}})
		if len(s.Errors) != 1 || s.Errors[0].TargetProject == nil || *s.Errors[0].TargetProject != e.hidden {
			t.Fatalf("the finding about the close target: %+v, want the project %s of its issue", s.Errors, e.hidden)
		}
	})

	t.Run("findings by edge and by item of the same number", func(t *testing.T) {
		m := &Manifest{ImportID: "res-import",
			Items: []Item{{Key: "a", CloseOutcome: "duplicate", CloseTargetID: firstClose},
				{Key: "b", CloseOutcome: "duplicate", CloseTargetID: lastClose}},
			Edges: []Edge{{From: "a", ToID: edgeTarget, Type: dependencies.DepBlocks}}}
		paths := []string{"edges[0].toId", "items[0].closeTargetId", "items[1].closeTargetId",
			"edges[1].toId", "items[2].closeTargetId"}
		want := []*uuid.UUID{&e.hidden, &e.p, &e.hidden, nil, nil}
		errs := make([]Diagnostic, len(paths))
		for i, p := range paths {
			errs[i] = diag(code, p, "")
		}
		s := e.snapshot(SnapshotInput{ImportID: "res-import", Project: e.p, State: ResultFailed, Manifest: m,
			IssueIDs: []string{"", ""}, EdgeStates: []string{EdgeWaiting}, Errors: errs})
		if len(s.Errors) != len(paths) {
			t.Fatalf("the snapshot has %d findings, want %d", len(s.Errors), len(paths))
		}
		for i, p := range paths {
			got := s.Errors[i].TargetProject
			switch {
			case want[i] == nil && got != nil:
				t.Errorf("the finding at %s carries the project %s, want none", p, *got)
			case want[i] != nil && (got == nil || *got != *want[i]):
				t.Errorf("the finding at %s carries the project %v, want %s", p, got, *want[i])
			}
		}
	})
}

// recordGapsSnapshot is a snapshot of a failed pass with no findings.
func recordGapsSnapshot(project uuid.UUID) Snapshot {
	return Snapshot{Schema: ResultSchema, ImportID: "res-import", Project: project, State: ResultFailed,
		Items: []SnapshotItem{}, Edges: []SnapshotEdge{}, Warnings: []SnapshotDiagnostic{}, Errors: []SnapshotDiagnostic{}}
}

// TestResultGaps_RecordFailures — a failed statement of the recording of a
// snapshot is its answer, with its cause: no snapshot stands for the pass,
// and none is recorded after a failure that comes before the insert.
func TestResultGaps_RecordFailures(t *testing.T) {
	e := newResultEnv(t)
	ctx := context.Background()
	record := e.record(e.p, "running")
	// A snapshot already recorded: a pass without progress compares its
	// findings with it.
	if _, fresh := e.pass(record, 1, recordGapsSnapshot(e.p), true); !fresh {
		t.Fatal("the first pass recorded no snapshot")
	}
	for _, c := range []struct {
		name, sql            string
		progressed, hold     bool
		snapshotBeforeInsert bool
	}{
		{"releasing the reservation", "DELETE FROM import_storage_reservations", true, false, true},
		{"reading the last snapshot", "SELECT id, document FROM import_result_snapshots", false, false, true},
		{"recording the snapshot", "INSERT INTO import_result_snapshots", true, false, true},
		{"holding the charge", "INSERT INTO import_storage_reservations", true, true, false},
		{"charging the space", "INSERT INTO space_storage_usage", true, false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			failure := errors.New("a failure injected into " + c.name)
			tx, st := injBegin(t, e.pool, injRule{sql: c.sql, err: failure})
			// The findings differ from the last snapshot's: a pass without
			// progress records its own.
			s := recordGapsSnapshot(e.p)
			s.Errors = []SnapshotDiagnostic{{ReportDiagnostic: diag(errcode.TargetDeleted.String(), "edges[0]", "a").Report()}}
			id, fresh, err := recordSnapshot(ctx, tx, record, e.p, 2, s, c.progressed, c.hold)
			st.wantFired(t)
			if !errors.Is(err, failure) || id != uuid.Nil || fresh {
				t.Errorf("recording a snapshot with a failure of %s = %s, %v, %v; want that failure and no snapshot",
					c.name, id, fresh, err)
			}
			if !c.snapshotBeforeInsert {
				return
			}
			var n int
			if err := tx.Tx.QueryRow(ctx, `SELECT count(*) FROM import_result_snapshots WHERE import_record_id = $1 AND pass_no = 2`,
				record).Scan(&n); err != nil {
				t.Fatal(err)
			}
			if n != 0 {
				t.Errorf("a failure of %s left %d snapshots of the pass", c.name, n)
			}
		})
	}
}

// TestResultGaps_LastSnapshotReadFailures — a failed read of the last
// snapshot is answered with its cause, not as a record without snapshots.
func TestResultGaps_LastSnapshotReadFailures(t *testing.T) {
	e := newResultEnv(t)
	ctx := context.Background()
	record := e.record(e.p, "running")
	if _, fresh := e.pass(record, 1, recordGapsSnapshot(e.p), true); !fresh {
		t.Fatal("the first pass recorded no snapshot")
	}

	t.Run("its id", func(t *testing.T) {
		failure := errors.New("a failure injected into the read of the last snapshot id")
		db := newInjDB(e.pool, injRule{sql: "SELECT id FROM import_result_snapshots", err: failure})
		id, found, err := LastSnapshot(ctx, db, record)
		db.st.wantFired(t)
		if !errors.Is(err, failure) || found || id != uuid.Nil {
			t.Errorf("LastSnapshot with a failed read = %s, %v, %v; want that failure", id, found, err)
		}
	})

	t.Run("its document", func(t *testing.T) {
		failure := errors.New("a failure injected into the read of the last snapshot document")
		tx, st := injBegin(t, e.pool, injRule{sql: "SELECT id, document FROM import_result_snapshots", err: failure})
		id, _, found, err := lastSnapshot(ctx, tx, record)
		st.wantFired(t)
		if !errors.Is(err, failure) || found || id != uuid.Nil {
			t.Errorf("lastSnapshot with a failed read = %s, %v, %v; want that failure", id, found, err)
		}
	})
}

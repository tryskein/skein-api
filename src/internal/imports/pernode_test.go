package imports

// pernode_test.go — atomic=per-node: units, their failures, the
// accumulated end of the passes and the continuation (matrix rows 110–120).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"skein-api/internal/apikeys"
	"skein-api/internal/auth"
	"skein-api/internal/authz"
	"skein-api/internal/dependencies"
	"skein-api/internal/errcode"
	"skein-api/internal/issues"
	"skein-api/internal/projects"
	"skein-api/internal/testsupport"
)

// pnOptions are the options of a per-node call of an agent.
func pnOptions() CallOptions {
	return CallOptions{Atomic: AtomicPerNode, DupCheck: DupCheckOff, Kind: "agent_directed"}
}

type pnEnv struct{ *xEnv }

func newPNEnv(t *testing.T) *pnEnv { return &pnEnv{newXEnv(t)} }

// answerIn runs call c in ctx to its outcome, with a fresh hourly log.
func (e *pnEnv) answerIn(ctx context.Context, in *Intake, c Call) (Outcome, error) {
	e.t.Helper()
	e.exec(`DELETE FROM import_file_calls WHERE user_id = $1`, c.UserID)
	if c.Window == 0 {
		c.Window = ResponseWindow
	}
	if c.Options == (CallOptions{}) {
		c.Options = pnOptions()
	}
	return in.Answer(ctx, c)
}

// answer runs c by alice and wants a stored result.
func (e *pnEnv) answer(c Call) Outcome {
	e.t.Helper()
	out, err := e.answerIn(e.ctx, e.intake, c)
	if err != nil {
		e.t.Fatalf("the per-node call: %v", err)
	}
	if out.Kind != OutcomeResult {
		e.t.Fatalf("the per-node call answered kind %d code %q, want a result", out.Kind, out.Code)
	}
	return out
}

func (e *pnEnv) file(data []byte) Outcome { return e.answer(e.byBytes(data)) }

// snap is the snapshot id.
func (e *pnEnv) snap(id uuid.UUID) Snapshot {
	e.t.Helper()
	var raw []byte
	if err := e.pool.QueryRow(context.Background(), `SELECT document FROM import_result_snapshots WHERE id = $1`, id).
		Scan(&raw); err != nil {
		e.t.Fatalf("the snapshot %s: %v", id, err)
	}
	var s Snapshot
	if err := json.Unmarshal(raw, &s); err != nil {
		e.t.Fatal(err)
	}
	return s
}

func (e *pnEnv) again(importID string) Outcome {
	e.t.Helper()
	out, err := e.intake.Again(e.ctx, Repeat{UserID: e.alice, Project: e.p.String(), ImportID: importID, Window: ResponseWindow})
	if err != nil {
		e.t.Fatalf("the repeat of %s: %v", importID, err)
	}
	return out
}

func (e *pnEnv) passNo(record uuid.UUID) int {
	e.t.Helper()
	return countOf(e.t, e.pool, `SELECT pass_no FROM imports WHERE id = $1`, record)
}

// completed counts the events import.completed of pass passNo of record.
func (e *pnEnv) completed(record uuid.UUID, passNo int) int {
	return countOf(e.t, e.pool, `SELECT count(*) FROM events WHERE type = 'import.completed'
   AND new_data->>'recordId' = $1 AND (new_data->>'passNo')::int = $2`, record.String(), passNo)
}

// intents counts the summary intents of pass passNo of record for user.
func (e *pnEnv) intents(record uuid.UUID, passNo int, user uuid.UUID) int {
	return countOf(e.t, e.pool, `SELECT count(*) FROM notifications n JOIN events v ON v.id = n.event_id
 WHERE v.type = 'import.completed' AND v.new_data->>'recordId' = $1 AND (v.new_data->>'passNo')::int = $2
   AND n.user_id = $3`, record.String(), passNo, user)
}

func (e *pnEnv) username(user uuid.UUID) string {
	e.t.Helper()
	var name string
	if err := e.pool.QueryRow(context.Background(), `SELECT username FROM users WHERE id = $1`, user).Scan(&name); err != nil {
		e.t.Fatal(err)
	}
	return name
}

// deleteIssue removes a leaf issue as a person would.
func (e *pnEnv) deleteIssue(id string) { e.exec(`DELETE FROM issues WHERE id = $1`, id) }

func codeMap(s Snapshot) map[string]int {
	out := map[string]int{}
	for _, d := range s.Errors {
		out[d.Code]++
	}
	return out
}

func sameMap(a, b map[string]int) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

// failUnits refuses with import_failed every unit whose parent key is one
// of parents ("" — the unit of the root), until the seam is reset.
func failUnits(t *testing.T, parents ...string) {
	setSeam(t, &unitWritesSeam, func(_ context.Context, _ uuid.UUID, _ int, u Unit) error {
		if slices.Contains(parents, u.Parent) {
			return &refusal{diags: []Diagnostic{unitDiag(errcode.ImportFailed.String(), itemPath(u.Items[0]), "",
				"a failure forced by the test")}}
		}
		return nil
	})
}

func wantState(t *testing.T, cell string, s Snapshot, state string) {
	t.Helper()
	if s.State != state {
		t.Errorf("%s: the snapshot is %s (errors %v), want %s", cell, s.State, codeMap(s), state)
	}
}

// TestPerNode_UnitsAndRepeats — matrix row 110 (SC-020, INV-11, INV-28).
func TestPerNode_UnitsAndRepeats(t *testing.T) {
	e := newPNEnv(t)

	t.Run("a failed unit, its detail and the repeat", func(t *testing.T) {
		data := tree("pn110", e.p, "", []string{it("a", ""), it("b", `"parent":"a"`), it("c", `"parent":"a"`),
			it("d", `"parent":"b"`), it("x", "")},
			[]string{edge(`"from":"c","to":"x","type":"blocks"`), edge(`"from":"d","to":"c","type":"related"`),
				edge(`"from":"a","to":"x","type":"blocks"`)})
		failUnits(t, "b")
		first := e.file(data)
		s := e.snap(first.SnapshotID)
		wantState(t, "the first pass", s, ResultPartial)
		p := s.Partial
		if p == nil {
			t.Fatal("the partial snapshot has no detail")
		}
		if !slices.Equal(p.Committed, []string{"a", "b", "c", "x"}) || len(p.NotStarted) != 0 ||
			len(p.Failed) != 1 || p.Failed[0].Key != "d" || p.Failed[0].Code != errcode.ImportFailed.String() ||
			!slices.Equal(p.WaitingEdges, []string{"edges[1]"}) || len(p.RefusedEdges) != 0 {
			t.Errorf("the detail %+v", *p)
		}
		if !sameMap(codeMap(s), map[string]int{errcode.ImportFailed.String(): 1}) {
			t.Errorf("the findings %v", codeMap(s))
		}
		var counters CompletedCounters
		if err := e.pool.QueryRow(e.ctx, `SELECT new_data->'counters' FROM events
 WHERE type = 'import.completed' AND new_data->>'recordId' = $1 AND new_data->>'passNo' = '1'`,
			first.RecordID.String()).Scan(&counters); err != nil {
			t.Fatal(err)
		}
		if counters.Created != 4 || !maps.Equal(counters.Edges, map[string]int{"blocks": 2}) {
			t.Errorf("the pass reported %+v, want four issues and two blocking edges", counters)
		}

		unitWritesSeam = nil
		again := e.file(data)
		s = e.snap(again.SnapshotID)
		wantState(t, "the repeat", s, ResultSucceeded)
		if ids := e.imported("pn110"); len(ids) != 5 {
			t.Errorf("the import created %v, want 5 issues", ids)
		}
		if n := countOf(t, e.pool, `SELECT count(*) FROM dependencies WHERE from_id = $1 AND to_id = $2 AND type = 'related'`,
			idOf(t, s, "d"), idOf(t, s, "c")); n != 1 {
			t.Errorf("the waiting edge was written %d times", n)
		}
	})

	t.Run("an issue people deleted is not created again", func(t *testing.T) {
		data := tree("pn110d", e.p, "", []string{it("a", ""), it("x", ""), it("b", `"parent":"a"`)},
			[]string{edge(`"from":"b","to":"x","type":"blocks"`)})
		failUnits(t, "a")
		first := e.file(data)
		x := idOf(t, e.snap(first.SnapshotID), "x")
		unitWritesSeam = nil
		e.deleteIssue(x)

		want := map[string]int{errcode.TargetDeleted.String(): 1}
		for i := range 2 {
			out := e.file(data)
			s := e.snap(out.SnapshotID)
			wantState(t, fmt.Sprintf("repeat %d", i+1), s, ResultPartial)
			if !sameMap(codeMap(s), want) || s.Errors[0].Reason != reasonTargetDeleted {
				t.Errorf("repeat %d: findings %+v, want one target-deleted finding with reason %q", i+1, s.Errors, reasonTargetDeleted)
			}
			if s.Partial == nil || len(s.Partial.RefusedEdges) != 1 || s.Partial.RefusedEdges[0].Path != "edges[0]" ||
				s.Partial.RefusedEdges[0].Code != errcode.TargetDeleted.String() || s.Partial.RefusedEdges[0].Origin != "" {
				t.Errorf("repeat %d: refused edges %+v", i+1, s.Partial)
			}
		}
		var actorType string
		var errorCount int
		if err := e.pool.QueryRow(e.ctx, `SELECT actor_type, (new_data #>> '{counters,errors}')::int FROM events
 WHERE type = 'import.completed' AND new_data->>'recordId' = $1 AND new_data->>'passNo' = '2'`,
			first.RecordID.String()).Scan(&actorType, &errorCount); err != nil {
			t.Fatal(err)
		}
		if actorType != "agent" || errorCount != 1 {
			t.Errorf("the pass reported actor type %q and %d errors, want an agent and one deleted target", actorType, errorCount)
		}
		if ids := e.imported("pn110d"); len(ids) != 3 {
			t.Errorf("the import created %v, want a, x and b once", ids)
		}
		if n := countOf(t, e.pool, `SELECT count(*) FROM issues WHERE id = $1`, x); n != 0 {
			t.Errorf("the deleted issue %s was created again", x)
		}
	})
}

// TestPerNode_AccumulatedEnd — matrix row 111 (INV-18).
func TestPerNode_AccumulatedEnd(t *testing.T) {
	e := newPNEnv(t)

	t.Run("no unit committed: failed, the importId free", func(t *testing.T) {
		failUnits(t, "")
		var attempts atomic.Int32
		setSeam(t, &writeAttemptSeam, func(uuid.UUID, int) error {
			attempts.Add(1)
			return nil
		})
		// A failed record answers its last snapshot as a report.
		out, err := e.answerIn(e.ctx, e.intake, e.byBytes(tree("pn111a", e.p, "", []string{it("a", ""), it("b", `"parent":"a"`)}, nil)))
		if err != nil || out.Kind != OutcomeReport || out.SnapshotID == uuid.Nil {
			t.Fatalf("the call answered %+v, %v; want the report of the failed record", out, err)
		}
		var state string
		if err := e.pool.QueryRow(context.Background(), `SELECT state FROM imports WHERE project_id = $1 AND import_id = 'pn111a'`,
			e.p).Scan(&state); err != nil {
			t.Fatal(err)
		}
		if state != RecordFailed || e.holding(e.p, "pn111a") != 0 {
			t.Errorf("the record is %s and %d records hold the importId", state, e.holding(e.p, "pn111a"))
		}
		if got := attempts.Load(); got != 1 {
			t.Errorf("the refused unit made %d write attempts, want 1", got)
		}
	})

	t.Run("a continuation lost before its first unit stays partial", func(t *testing.T) {
		data := tree("pn111b", e.p, "", []string{it("a", ""), it("b", `"parent":"a"`)}, nil)
		failUnits(t, "a")
		first := e.file(data)
		unitWritesSeam = nil
		// The continuation is accepted, and its executor never starts.
		c := e.byBytes(data)
		c.Options = pnOptions()
		out, err := e.run(c)
		if err != nil || out.Kind != OutcomeAccepted || out.PassNo != 2 {
			t.Fatalf("the continuation answered %+v, %v", out, err)
		}
		e.exec(`UPDATE import_leases SET expires_at = clock_timestamp() - interval '1 second' WHERE import_record_id = $1`, out.RecordID)
		if ended, err := JanitorPass(context.Background(), e.pool); err != nil || !slices.Contains(ended, out.RecordID) {
			t.Fatalf("the janitor ended %v (%v)", ended, err)
		}
		if s := e.state(first.RecordID); s != RecordPartial || e.holding(e.p, "pn111b") != 1 {
			t.Errorf("the record is %s, %d records hold the importId", s, e.holding(e.p, "pn111b"))
		}
		// The lost pass committed no unit: it created nothing, so it writes
		// no import.completed (a pass without created issues has no effects).
		if n := countOf(t, e.pool, `SELECT count(*) FROM import_unit_contributions WHERE import_record_id = $1 AND pass_no = 2`,
			first.RecordID); n != 0 {
			t.Errorf("%d units contributed by the lost pass", n)
		}
		if n := e.completed(first.RecordID, 2); n != 0 {
			t.Errorf("%d events of the lost pass, want none", n)
		}
		if again := e.again("pn111b"); e.snap(again.SnapshotID).PassNo != 2 {
			t.Errorf("the repeat does not give the end of the lost pass")
		}
	})

	t.Run("serialization exhausted with a committed unit", func(t *testing.T) {
		setSeam(t, &unitWritesSeam, func(_ context.Context, _ uuid.UUID, _ int, u Unit) error {
			if u.Parent == "a" {
				return issues.ErrSerializationRetry
			}
			return nil
		})
		out := e.file(tree("pn111c", e.p, "", []string{it("b", `"parent":"a"`), it("a", "")}, nil))
		s := e.snap(out.SnapshotID)
		wantState(t, "the exhausted unit", s, ResultPartial)
		if s.Partial == nil || len(s.Partial.Failed) != 1 || s.Partial.Failed[0].Code != errcode.ImportFailed.String() {
			t.Errorf("the detail %+v", s.Partial)
		}
		if ids := e.imported("pn111c"); len(ids) != 1 {
			t.Errorf("the import created %v, want the committed unit only", ids)
		}
	})
}

// TestPerNode_LinkChanged — matrix row 112 (OST-2-1).
func TestPerNode_LinkChanged(t *testing.T) {
	e := newPNEnv(t)
	// Item and edge zero refer to separate dependencies in the snapshot.
	items := []string{it("d", `"status":"closed","closeOutcome":"duplicate","closeTarget":"c"`),
		it("b", `"parent":"a"`), it("c", ""), it("a", ""), it("g", `"parent":"c"`)}
	edges := []string{edge(`"from":"b","to":"c","type":"blocks"`),
		edge(`"from":"a","to":"c","type":"waits-for","gate":"any-children"`)}
	for _, tc := range []struct {
		name, importID, path string
		change               func(ids func(string) string)
	}{
		{"an edge deleted", "pn112e", "edges[0]", func(ids func(string) string) {
			e.exec(`DELETE FROM dependencies WHERE from_id = $1 AND to_id = $2 AND type = 'blocks'`, ids("b"), ids("c"))
		}},
		{"the parent changed", "pn112p", "items[1]", func(ids func(string) string) {
			e.exec(`UPDATE issues SET parent_id = $2 WHERE id = $1`, ids("b"), ids("c"))
			e.exec(`UPDATE dependencies SET to_id = $2 WHERE from_id = $1 AND type = 'parent-child'`, ids("b"), ids("c"))
		}},
		{"the edge of a close target deleted", "pn112c", "items[0].closeTarget", func(ids func(string) string) {
			e.exec(`DELETE FROM dependencies WHERE from_id = $1 AND to_id = $2 AND type = 'duplicates'`, ids("d"), ids("c"))
		}},
		{"the gate of a waits-for changed", "pn112g", "edges[1]", func(ids func(string) string) {
			e.exec(`UPDATE dependencies SET metadata = jsonb_set(metadata, '{gate}', '"all-children"')
 WHERE from_id = $1 AND to_id = $2 AND type = 'waits-for'`, ids("a"), ids("c"))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := tree(tc.importID, e.p, "", items, edges)
			failUnits(t, "c")
			first := e.file(data)
			unitWritesSeam = nil
			s1 := e.snap(first.SnapshotID)
			tc.change(func(key string) string { return idOf(t, s1, key) })

			out := e.file(data)
			s := e.snap(out.SnapshotID)
			wantState(t, "the continuation", s, ResultPartial)
			want := map[string]int{errcode.LinkChangedAfterImport.String(): 1}
			if !sameMap(codeMap(s), want) || s.Errors[0].Path != tc.path {
				t.Errorf("the findings %+v, want one %s at %s", s.Errors, errcode.LinkChangedAfterImport, tc.path)
			}
			if len(s.Edges) == 0 || s.Edges[0].Path != "edges[0]" {
				t.Fatalf("the snapshot edges %+v, want the explicit blocks edge first", s.Edges)
			}
			if got, want := s.Edges[0].Target != nil, tc.path != "edges[0]"; got != want {
				t.Errorf("the explicit blocks edge has target: %t, want %t", got, want)
			}
			repeat := e.again(tc.importID)
			if repeat.SnapshotID != out.SnapshotID || !sameMap(codeMap(e.snap(repeat.SnapshotID)), want) {
				t.Errorf("the repeat gave snapshot %s, want the stored %s", repeat.SnapshotID, out.SnapshotID)
			}
			if again := e.snap(first.SnapshotID); !sameMap(codeMap(again), codeMap(s1)) {
				t.Errorf("the first snapshot changed: %v", codeMap(again))
			}
		})
	}

	t.Run("a succeeded import is not compared again", func(t *testing.T) {
		data := tree("pn112s", e.p, "", items, edges)
		out := e.file(data)
		s := e.snap(out.SnapshotID)
		wantState(t, "the import", s, ResultSucceeded)
		if n := countOf(t, e.pool, `SELECT COALESCE((new_data #>> '{counters,edges,duplicates}')::int, 0) FROM events
 WHERE type = 'import.completed' AND new_data->>'recordId' = $1 AND new_data->>'passNo' = '1'`,
			out.RecordID.String()); n != 1 {
			t.Errorf("the completed import reported %d duplicates edges, want one", n)
		}
		e.exec(`DELETE FROM dependencies WHERE from_id = $1 AND to_id = $2 AND type = 'blocks'`, idOf(t, s, "b"), idOf(t, s, "c"))
		again := e.file(data)
		if again.SnapshotID != out.SnapshotID {
			t.Errorf("the same file gave snapshot %s, want the stored %s", again.SnapshotID, out.SnapshotID)
		}
		wantState(t, "the repeat", e.snap(again.SnapshotID), ResultSucceeded)
	})
}

// TestPerNode_ContinuationCycles — matrix row 113 (SC-022, OST-2-1).
func TestPerNode_ContinuationCycles(t *testing.T) {
	e := newPNEnv(t)
	items := []string{it("a", ""), it("b", ""), it("c", `"parent":"a"`)}
	edges := []string{edge(`"from":"c","to":"a","type":"blocks"`), edge(`"from":"b","to":"c","type":"blocks"`),
		edge(`"from":"a","to":"b","type":"related"`)}

	t.Run("a live edge closes a cycle", func(t *testing.T) {
		data := tree("pn113a", e.p, "", items, edges)
		failUnits(t, "a")
		first := e.file(data)
		unitWritesSeam = nil
		s1 := e.snap(first.SnapshotID)
		testsupport.SeedDep(t, e.pool, idOf(t, s1, "a"), idOf(t, s1, "b"), dependencies.DepBlocks, e.alice)
		out := e.file(data)
		s := e.snap(out.SnapshotID)
		wantState(t, "the continuation", s, ResultPartial)
		if s.Partial == nil || len(s.Partial.Failed) != 1 || s.Partial.Failed[0].Key != "c" ||
			s.Partial.Failed[0].Code != errcode.DependencyCycle.String() {
			t.Errorf("the detail %+v, want c refused with %s", s.Partial, errcode.DependencyCycle)
		}
	})

	t.Run("a cycle only through an edge people deleted", func(t *testing.T) {
		// The manifest has no cycle: a → x, b → c, c → a. Between the
		// passes people delete the imported a → x and add x → b, so the
		// edges of c would close c → a → x → b → c only through the
		// deleted edge: the check reads the live graph, and c is written.
		data := tree("pn113b", e.p, "", []string{it("a", ""), it("x", ""), it("b", ""), it("c", `"parent":"a"`)},
			[]string{edge(`"from":"a","to":"x","type":"blocks"`), edge(`"from":"b","to":"c","type":"blocks"`),
				edge(`"from":"c","to":"a","type":"blocks"`)})
		failUnits(t, "a")
		first := e.file(data)
		unitWritesSeam = nil
		s1 := e.snap(first.SnapshotID)
		a, x, b := idOf(t, s1, "a"), idOf(t, s1, "x"), idOf(t, s1, "b")
		e.exec(`DELETE FROM dependencies WHERE from_id = $1 AND to_id = $2 AND type = 'blocks'`, a, x)
		testsupport.SeedDep(t, e.pool, x, b, dependencies.DepBlocks, e.alice)
		out := e.file(data)
		s := e.snap(out.SnapshotID)
		wantState(t, "the continuation", s, ResultPartial)
		if !sameMap(codeMap(s), map[string]int{errcode.LinkChangedAfterImport.String(): 1}) || s.Errors[0].Path != "edges[0]" {
			t.Errorf("the findings %+v, want one %s at edges[0]", s.Errors, errcode.LinkChangedAfterImport)
		}
		if s.Partial == nil || !slices.Contains(s.Partial.Committed, "c") || len(s.Partial.Failed) != 0 {
			t.Errorf("the detail %+v, want c written", s.Partial)
		}
	})

	t.Run("an edge the import wrote is not a duplicate", func(t *testing.T) {
		data := tree("pn113c", e.p, "", items, edges)
		failUnits(t, "a")
		first := e.file(data)
		unitWritesSeam = nil
		progress, err := LoadProgress(e.ctx, e.pool, first.RecordID)
		if err != nil {
			t.Fatal(err)
		}
		if progress.Waiting(2) {
			t.Error("the written edge is still waiting in the progress of the first pass")
		}
		manifest := parsed(t, string(data))
		if !progress.TopApplied(manifest) {
			t.Error("the first pass did not record its top-level items as applied")
		}
		view, err := newPassView(manifest, progress)
		if err != nil {
			t.Fatal(err)
		}
		if waiting := view.unitEdges(Unit{Items: []int{0, 1}}); len(waiting) != 0 {
			t.Errorf("the committed unit has edges to write %v, want none", waiting)
		}
		out := e.file(data)
		s := e.snap(out.SnapshotID)
		wantState(t, "the continuation", s, ResultSucceeded)
		if n := countOf(t, e.pool, `SELECT count(*) FROM dependencies WHERE from_id = $1 AND to_id = $2 AND type = 'related'`,
			idOf(t, s, "a"), idOf(t, s, "b")); n != 1 {
			t.Errorf("edges[2] is in the graph %d times", n)
		}
		var edgeCounts map[string]int
		if err := e.pool.QueryRow(e.ctx, `SELECT new_data->'counters'->'edges' FROM events
 WHERE type = 'import.completed' AND new_data->>'recordId' = $1 AND new_data->>'passNo' = '2'`,
			out.RecordID.String()).Scan(&edgeCounts); err != nil {
			t.Fatal(err)
		}
		want := map[string]int{"blocks": 2}
		if !maps.Equal(edgeCounts, want) {
			t.Errorf("the continuation reported %v edges, want %v", edgeCounts, want)
		}
	})
}

// TestPerNode_CustomRoots — matrix row 114 (OST-3-1).
func TestPerNode_CustomRoots(t *testing.T) {
	e := newPNEnv(t)
	ctx := context.Background()
	store := issues.NewStore(e.pool)
	actor := issues.Actor{UserID: e.alice, Username: e.username(e.alice), Role: "human"}

	t.Run("the counter of the root commits with it", func(t *testing.T) {
		cp, prefix := e.project("custom")
		data := fixture(t, "custom-roots.json", `"import-fixture-custom"`, quote(cp.String()), "cfx", prefix)
		root := prefix + "-1"
		var ordinary string
		var once sync.Once
		setSeam(t, &unitCommitSeam, func(_ uuid.UUID, u Unit) {
			if u.Parent != "" {
				return
			}
			once.Do(func() {
				var last int
				if err := e.pool.QueryRow(ctx, `SELECT last_child FROM child_counters WHERE parent_id = $1`, root).Scan(&last); err != nil {
					t.Errorf("the counter of %s after the root unit: %v", root, err)
				}
				// s = 1 (cfx-1.1 is named by the manifest), N = 3.
				if last != 4 {
					t.Errorf("last_child of %s is %d after the root unit, want 4", root, last)
				}
				in := issues.CreateIssueInput{Title: "ordinary", Type: "task", Priority: 2, ParentID: &root,
					DependenciesCaller: &issues.DependenciesCaller{UserID: e.alice, Role: "user"}}
				d, err := store.CreateIssue(ctx, cp, prefix, "custom", in, e.alice, actor)
				if err != nil {
					t.Errorf("the ordinary create under %s: %v", root, err)
					return
				}
				ordinary = d.ID
			})
		})
		c := e.byBytes(data)
		out, err := e.answerIn(e.ctx, e.intake, Call{UserID: c.UserID, Bytes: c.Bytes, Options: pnOptions()})
		if err != nil || out.Kind != OutcomeResult {
			t.Fatalf("the import answered %+v, %v", out, err)
		}
		s := e.snap(out.SnapshotID)
		wantState(t, "the import", s, ResultSucceeded)
		if ordinary != root+".5" {
			t.Errorf("the ordinary child got %s, want %s.5", ordinary, root)
		}
		for key, want := range map[string]string{"p": root, "p-a": root + ".2", "p-b": root + ".3", "p-c": root + ".4",
			"p1": root + ".1", "p1-a": root + ".1.1"} {
			if got := idOf(t, s, key); got != want {
				t.Errorf("%s got %s, want %s", key, got, want)
			}
		}
	})

	t.Run("a rolled back root unit leaves no root and no counter", func(t *testing.T) {
		cp, prefix := e.project("custom")
		data := fixture(t, "custom-roots.json", `"import-fixture-custom"`, quote(cp.String()), "cfx", prefix)
		failUnits(t, "")
		out, err := e.answerIn(e.ctx, e.intake, Call{UserID: e.alice, Bytes: data, Options: pnOptions()})
		if err != nil || out.Kind != OutcomeReport {
			t.Fatalf("the import answered %+v, %v; want the report of a failed record", out, err)
		}
		root := prefix + "-1"
		if n := countOf(t, e.pool, `SELECT count(*) FROM issues WHERE id = $1`, root); n != 0 {
			t.Errorf("%s exists after the rollback", root)
		}
		if n := countOf(t, e.pool, `SELECT count(*) FROM child_counters WHERE parent_id = $1`, root); n != 0 {
			t.Errorf("the counter of %s exists after the rollback", root)
		}
	})
}

// TestPerNode_SecondWindow — matrix row 115 (OST-3-4).
func TestPerNode_SecondWindow(t *testing.T) {
	e := newPNEnv(t)
	ctx := context.Background()
	shortLease(t)
	var record uuid.UUID
	var mu sync.Mutex
	setSeam(t, &pulseSeam, func(id uuid.UUID) bool {
		mu.Lock()
		defer mu.Unlock()
		return id != record
	})
	bob := e.username(e.bob)
	data := func(importID string) []byte {
		return tree(importID, e.p, "", []string{it("a", `"assignee":`+quote(bob)), it("b", `"parent":"a","assignee":`+quote(bob))}, nil)
	}
	// hold starts a pass held after the fence of the unit of b until the
	// lease expired.
	hold := func(t *testing.T, importID string) (*Execution, chan struct{}) {
		fenced, release := make(chan struct{}), make(chan struct{})
		setSeam(t, &unitFenceSeam, func(_ uuid.UUID, u Unit) {
			if u.Parent == "a" {
				closeOnce(fenced)
				<-release
			}
		})
		c := e.byBytes(data(importID))
		c.Options = pnOptions()
		out, err := e.run(c)
		if err != nil || out.Kind != OutcomeAccepted {
			t.Fatalf("the call answered %+v, %v", out, err)
		}
		mu.Lock()
		record = out.RecordID
		mu.Unlock()
		ex := e.x.Start(e.ctx, out)
		waitClosed(t, fenced, "the unit never reached its fence")
		eventually(t, "the lease expired after the fence", func() bool { return e.leaseExpired(out.RecordID) })
		return ex, release
	}
	once := func(t *testing.T, rec uuid.UUID) {
		t.Helper()
		if n := countOf(t, e.pool, `SELECT count(*) FROM import_result_snapshots WHERE import_record_id = $1`, rec); n != 1 {
			t.Errorf("%d snapshots, want 1", n)
		}
		if n := e.completed(rec, 1); n != 1 {
			t.Errorf("%d events import.completed, want 1", n)
		}
		if n := e.intents(rec, 1, e.bob); n != 1 {
			t.Errorf("%d intents to the assignee, want 1", n)
		}
		// Every unit committed: the end is the one its executor would have
		// written, without the cause of the end (INV-18, INV-31).
		s := e.snap(e.lastSnapshot(rec))
		var issueCount, nodeCount int
		var nodeID *string
		if err := e.pool.QueryRow(ctx, `SELECT s.issue_count, s.node_count, s.node_issue_id
 FROM import_summaries s JOIN notifications n ON n.id = s.notification_id JOIN events v ON v.id = n.event_id
 WHERE v.type = 'import.completed' AND v.new_data->>'recordId' = $1 AND n.user_id = $2`,
			rec.String(), e.bob).Scan(&issueCount, &nodeCount, &nodeID); err != nil {
			t.Fatal(err)
		}
		wantNode := idOf(t, s, "a")
		if issueCount != 2 || nodeCount != 1 || nodeID == nil || *nodeID != wantNode {
			t.Errorf("the summary has %d issues in %d nodes, node ID %v, want 2 issues in node %s", issueCount, nodeCount, nodeID, wantNode)
		}
		doc := e.render(s, authz.ForUser(e.alice))
		if len(s.Errors) != 0 || len(doc.Errors) != 0 || len(doc.ErrorCodes) != 0 {
			t.Errorf("the succeeded end carries findings: snapshot %v, errorCodes %v", codeMap(s), doc.ErrorCodes)
		}
	}

	t.Run("a direct terminalizer waits for the unit", func(t *testing.T) {
		ex, release := hold(t, "pn115a")
		rec := ex.RecordID
		other := boundedPool(t, 4)
		done := make(chan error, 1)
		go func() {
			_, err := Terminalize(ctx, other, rec, TerminalizeBy{Errors: []Diagnostic{DiagExecutorLost()}})
			done <- err
		}()
		eventually(t, "the terminalizer waiting on the row of imports", func() bool { return e.waitingLocks() > 0 })
		close(release)
		if err := <-done; err != nil {
			t.Fatalf("the terminalizer: %v", err)
		}
		e.wait(ex)
		if s := e.state(rec); s != RecordSucceeded {
			t.Errorf("the record is %s, want succeeded with the unit that committed", s)
		}
		once(t, rec)
	})

	t.Run("the background pass skips the held row, then ends it", func(t *testing.T) {
		stop := make(chan struct{})
		setSeam(t, &unitCommitSeam, func(_ uuid.UUID, u Unit) {
			if u.Parent == "a" {
				<-stop
			}
		})
		ex, release := hold(t, "pn115b")
		rec := ex.RecordID
		ended, err := JanitorPass(ctx, e.pool)
		if err != nil || slices.Contains(ended, rec) {
			t.Fatalf("the janitor ended %v (%v); it must skip the held row", ended, err)
		}
		close(release)
		eventually(t, "the unit committed", func() bool {
			return countOf(t, e.pool, `SELECT count(*) FROM import_items WHERE import_record_id = $1 AND state = 'applied'`, rec) == 2
		})
		ended, err = JanitorPass(ctx, e.pool)
		if err != nil || !slices.Contains(ended, rec) {
			t.Fatalf("the janitor ended %v (%v)", ended, err)
		}
		close(stop)
		if result := e.wait(ex); !result.Lost {
			t.Errorf("the execution finished with %+v after the janitor ended its pass, want lost", result)
		}
		if s := e.state(rec); s != RecordSucceeded {
			t.Errorf("the record is %s, want succeeded", s)
		}
		once(t, rec)
	})
}

// lastSnapshot is the id of the last snapshot of the record.
func (e *pnEnv) lastSnapshot(rec uuid.UUID) uuid.UUID {
	e.t.Helper()
	var id uuid.UUID
	if err := e.pool.QueryRow(context.Background(), `SELECT id FROM import_result_snapshots WHERE import_record_id = $1
 ORDER BY pass_no DESC, created_at DESC LIMIT 1`, rec).Scan(&id); err != nil {
		e.t.Fatalf("the last snapshot of %s: %v", rec, err)
	}
	return id
}

// render is the document of s for a reader of scope.
func (e *pnEnv) render(s Snapshot, scope authz.Scope) ResultDocument {
	e.t.Helper()
	var doc ResultDocument
	if err := pgx.BeginTxFunc(context.Background(), e.pool, pgx.TxOptions{AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		var err error
		doc, err = Render(context.Background(), tx, s, scope)
		return err
	}); err != nil {
		e.t.Fatalf("rendering the snapshot: %v", err)
	}
	return doc
}

// replica is a second process on its own pool, the store of the uploads
// shared.
func (e *pnEnv) replica() *Intake {
	e.t.Helper()
	pool := boundedPool(e.t, 8)
	x := NewExecutor(pool, issues.NewStore(pool), apikeys.New(pool), &handClock{})
	e.t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = x.Stop(ctx)
	})
	return &Intake{Pool: pool, Pinner: &Pinner{Pool: pool, IO: e.mem, Store: e.store},
		Checker: DBChecker{Pool: pool, Projects: projects.NewStore(pool), Deps: dependencies.NewStore(pool)},
		Clock:   SystemClock{}, Executor: x}
}

// TestPerNode_ContinuationByUpload — matrix row 116 (OST-3-3, SC-021(4)).
func TestPerNode_ContinuationByUpload(t *testing.T) {
	e := newPNEnv(t)
	second := e.replica()
	data := tree("pn116", e.p, "", []string{it("a", ""), it("b", `"parent":"a"`), it("c", `"parent":"b"`)}, nil)
	up, _ := e.pinnedUpload(data)
	failUnits(t, "a", "b")
	c := e.byUpload(up)
	first := e.answer(c)
	s1 := e.snap(first.SnapshotID)
	wantState(t, "the first pass", s1, ResultPartial)

	unitWritesSeam = nil
	failUnits(t, "b")
	// Another call on the second replica with other parameters: the
	// upload is used, its record continues with its own.
	c2 := e.byUpload(up)
	c2.Options = xOptions()
	var (
		mid Outcome
		err error
	)
	moved := movedBy(t, func() { mid, err = e.answerIn(e.ctx, second, c2) })
	if err != nil || mid.Kind != OutcomeResult {
		t.Fatalf("the continuation on the second replica answered %+v, %v", mid, err)
	}
	// The continuation reads and parses the copy of the used upload: one
	// pin phase over the pin and the copy, one size of the parsed file.
	for _, key := range []string{"skein_import_phase_duration_seconds{phase=pin}", "skein_import_manifest_bytes"} {
		if moved[key] != 1 {
			t.Errorf("the continuation by the used upload moved %s by %v, want 1", key, moved[key])
		}
	}
	if s := e.snap(mid.SnapshotID); s.Options.Atomic != AtomicPerNode || s.PassNo != 2 || s.State != ResultPartial {
		t.Errorf("the continuation: options %+v, pass %d, state %s", s.Options, s.PassNo, s.State)
	}

	unitWritesSeam = nil
	var wg sync.WaitGroup
	outs := make([]Outcome, 2)
	errs := make([]error, 2)
	for i, in := range []*Intake{e.intake, second} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			outs[i], errs[i] = in.Answer(e.ctx, Call{UserID: e.alice, UploadID: up, Actor: e.actor, Window: ResponseWindow,
				Options: pnOptions()})
		}()
	}
	wg.Wait()
	for i := range outs {
		var inProgress *ErrInProgress
		if errs[i] != nil && !errors.As(errs[i], &inProgress) {
			t.Errorf("concurrent call %d: %v", i, errs[i])
		}
	}
	if n := e.passNo(first.RecordID); n != 3 {
		t.Errorf("the record is at pass %d after two concurrent calls, want one more pass: 3", n)
	}
	last := e.again("pn116")
	if s := e.snap(last.SnapshotID); s.State != ResultSucceeded || s.PassNo != 3 {
		t.Errorf("the repeat gives pass %d in %s, want the last snapshot", s.PassNo, s.State)
	}
	if again := e.snap(first.SnapshotID); again.PassNo != 1 || again.State != ResultPartial {
		t.Errorf("the early snapshot is pass %d in %s, want its own", again.PassNo, again.State)
	}
}

// TestPerNode_ConcurrentContinuation — two calls by one upload meet the
// same partial pass; the first reopens it and its pass ends partial again.
// The second is one operation with it: it answers that pass and opens no
// third (INV-17, INV-32).
func TestPerNode_ConcurrentContinuation(t *testing.T) {
	e := newPNEnv(t)
	data := tree("pn116r", e.p, "", []string{it("a", ""), it("b", `"parent":"a"`), it("c", `"parent":"b"`)}, nil)
	up, _ := e.pinnedUpload(data)
	failUnits(t, "a", "b")
	first := e.answer(e.byUpload(up))
	wantState(t, "the first pass", e.snap(first.SnapshotID), ResultPartial)
	// The continuation writes b and is refused c: it advances and ends
	// partial again.
	unitWritesSeam = nil
	failUnits(t, "b")

	// Both calls are classified against pass 1, then wait before the
	// capture of the record.
	arrived := make(chan struct{}, 2)
	release := [2]chan struct{}{make(chan struct{}), make(chan struct{})}
	var released [2]sync.Once
	free := func(k int) { released[k].Do(func() { close(release[k]) }) }
	var n atomic.Int32
	setSeam(t, &precheckSeam, func(context.Context) {
		k := n.Add(1) - 1
		arrived <- struct{}{}
		if k < 2 {
			<-release[k]
		}
	})
	type answer struct {
		out Outcome
		err error
	}
	answers := [2]chan answer{make(chan answer, 1), make(chan answer, 1)}
	// The calls are released and awaited before the seams are reset, also
	// when the test ends early.
	var calls sync.WaitGroup
	t.Cleanup(func() {
		free(0)
		free(1)
		calls.Wait()
	})
	answerOf := func(k int) answer {
		t.Helper()
		select {
		case a := <-answers[k]:
			return a
		case <-time.After(120 * time.Second):
			t.Fatalf("call %d did not answer", k)
			return answer{}
		}
	}
	for i := range answers {
		calls.Add(1)
		go func() {
			defer calls.Done()
			out, err := e.answerIn(e.ctx, e.intake, e.byUpload(up))
			answers[i] <- answer{out, err}
		}()
		waitClosed(t, arrived, "a call did not reach the capture")
	}
	before, _ := scrapeImports(t)
	free(0)
	a0 := answerOf(0)
	if a0.err != nil || a0.out.Kind != OutcomeResult {
		t.Fatalf("the first continuation answered %+v, %v", a0.out, a0.err)
	}
	if s := e.snap(a0.out.SnapshotID); s.PassNo != 2 || s.State != ResultPartial {
		t.Fatalf("the first continuation ended pass %d in %s, want pass 2 partial again", s.PassNo, s.State)
	}
	free(1)
	a1 := answerOf(1)
	if a1.err != nil || a1.out.Kind != OutcomeResult || a1.out.SnapshotID != a0.out.SnapshotID {
		t.Errorf("the second call answered %+v, %v; want the outcome of pass 2 %s", a1.out, a1.err, a0.out.SnapshotID)
	}
	if p := e.passNo(first.RecordID); p != 2 {
		t.Errorf("the record is at pass %d after two calls that met pass 1, want 2", p)
	}
	after, _ := scrapeImports(t)
	const reserved = "skein_import_storage_reservation_events_total{event=reserved}"
	if got := after[reserved] - before[reserved]; got != 1 {
		t.Errorf("the two calls recorded %v new storage reservations, want 1", got)
	}
}

// TestPerNode_StopReachesTheContinuation — the execution of a pass that
// ended removes only its own registration: a continuation accepted between
// the end of the last pass and that removal is still cancelled by Stop
// (INV-20).
func TestPerNode_StopReachesTheContinuation(t *testing.T) {
	e := newPNEnv(t)
	clock := &handClock{}
	clock.advance(7 * time.Second)
	e.intake.Clock = clock
	data := tree("pn120s", e.p, "", []string{it("a", ""), it("b", `"parent":"a"`)}, nil)
	ended, release := make(chan struct{}), make(chan struct{})
	var once, released sync.Once
	free := func() { released.Do(func() { close(release) }) }
	setSeam(t, &executionEndSeam, func(uuid.UUID) {
		once.Do(func() {
			close(ended)
			<-release
		})
	})
	// The executions are released, stopped and awaited before the seams
	// are reset, also when the test ends early.
	var started []*Execution
	t.Cleanup(func() {
		free()
		stop, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = e.x.Stop(stop)
		for _, ex := range started {
			select {
			case <-ex.Done():
			case <-stop.Done():
				t.Errorf("the execution of %s did not end", ex.RecordID)
			}
		}
	})
	failUnits(t, "a")
	c1 := e.byBytes(data)
	c1.Options = pnOptions()
	first, err := e.run(c1)
	if err != nil || first.Kind != OutcomeAccepted {
		t.Fatalf("the first call answered %+v, %v", first, err)
	}
	ex1 := e.x.Start(e.ctx, first)
	started = append(started, ex1)
	waitClosed(t, ended, "the first execution did not reach its end")
	if s := e.state(first.RecordID); s != RecordPartial {
		t.Fatalf("the record is %s after the first pass, want partial", s)
	}

	// The continuation writes no unit until it is cancelled.
	writing := make(chan struct{})
	var writeOnce sync.Once
	setSeam(t, &unitWritesSeam, func(ctx context.Context, _ uuid.UUID, passNo int, _ Unit) error {
		if passNo == 2 {
			writeOnce.Do(func() { close(writing) })
			<-ctx.Done()
			return ctx.Err()
		}
		return nil
	})
	c := e.byBytes(data)
	c.Options = pnOptions()
	out, err := e.run(c)
	if err != nil || out.Kind != OutcomeAccepted || out.PassNo != 2 {
		t.Fatalf("the continuation answered %+v, %v", out, err)
	}
	if out.sinceAccepted == nil {
		t.Fatal("the continuation has no monotonic acceptance clock")
	}
	clock.advance(time.Second)
	if got := out.sinceAccepted(); got != time.Second {
		t.Errorf("the continuation has been accepted for %v, want 1s", got)
	}
	ex := e.x.Start(e.ctx, out)
	started = append(started, ex)
	waitClosed(t, writing, "the continuation did not reach its unit")
	// The first execution removes its registration only now.
	free()
	if result := e.wait(ex1); result.State != ResultPartial || result.Lost {
		t.Errorf("the first execution finished with %+v, want partial", result)
	}

	stop, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := e.x.Stop(stop); err != nil {
		t.Fatalf("Stop did not end the continuation: %v", err)
	}
	e.wait(ex)
	if s := e.state(first.RecordID); s == RecordRunning {
		t.Errorf("the record is still running after Stop")
	}
}

// TestPerNode_CounterSkipsTakenNumbers — a number of the project counter
// an issue holds by an explicit id (idMode=custom, which does not move the
// counter) is not reserved: the import takes the free numbers after it, in
// the order of its top items.
func TestPerNode_CounterSkipsTakenNumbers(t *testing.T) {
	e := newPNEnv(t)
	q, prefix := e.project("")
	var c int
	if err := e.pool.QueryRow(e.ctx, `SELECT counter FROM project_counters WHERE project_id = $1`, q).Scan(&c); err != nil {
		t.Fatal(err)
	}
	taken := fmt.Sprintf("%s-%d", prefix, c+1)
	testsupport.SeedIssue(t, e.pool, q, e.alice, taken, "created with an explicit id", "open", 2)
	e.exec(`UPDATE project_counters SET counter = $2 WHERE project_id = $1`, q, c)

	s := e.snap(e.file(tree("pn130", q, "", []string{it("a", ""), it("b", "")}, nil)).SnapshotID)
	wantState(t, "the import", s, ResultSucceeded)
	if a, b := idOf(t, s, "a"), idOf(t, s, "b"); a != fmt.Sprintf("%s-%d", prefix, c+2) || b != fmt.Sprintf("%s-%d", prefix, c+3) {
		t.Errorf("a is %s and b %s, want the numbers after %s in the order of the items", a, b, taken)
	}
}

// TestPerNode_ContinuationWarnings — a continuation is checked with the
// dupCheck of the record, and its warnings are the warnings of its pass: an
// externalRef match that appeared between the passes is in the snapshot of
// the continuation, and the snapshot of the first pass keeps its own
// (FR-013, SC-018).
func TestPerNode_ContinuationWarnings(t *testing.T) {
	e := newPNEnv(t)
	data := tree("pn131", e.p, "", []string{it("a", ""), it("b", `"parent":"a","externalRef":"ref-pn131"`)}, nil)
	call := func() Outcome {
		c := e.byBytes(data)
		c.Options = CallOptions{Atomic: AtomicPerNode, DupCheck: DupCheckWarn, Kind: "agent_directed"}
		return e.answer(c)
	}
	// refs are the externalRef warnings of s (the check without its
	// semantic layer also warns dup_check_degraded on every pass).
	refs := func(s Snapshot) []SnapshotDiagnostic {
		var out []SnapshotDiagnostic
		for _, w := range s.Warnings {
			if w.Code == WarningExternalRefDuplicate {
				out = append(out, w)
			}
		}
		return out
	}
	failUnits(t, "a")
	first := call()
	unitWritesSeam = nil
	if s := e.snap(first.SnapshotID); s.State != ResultPartial || len(refs(s)) != 0 {
		t.Fatalf("the first pass: %s, warnings %+v; want partial with no externalRef match", s.State, s.Warnings)
	}
	match := testsupport.SeedIssue(t, e.pool, e.p, e.alice, e.pPrefix+"-131m", "the same externalRef", "open", 2)
	e.exec(`UPDATE issues SET external_ref = 'ref-pn131' WHERE id = $1`, match)

	var continued Outcome
	moved := movedBy(t, func() { continued = call() })
	if got := moved["skein_import_phase_duration_seconds{phase=precheck}"]; got != 1 {
		t.Errorf("the continuation recorded %v precheck durations, want 1", got)
	}
	if got := moved["skein_import_storage_reservation_events_total{event=reserved}"]; got != 1 {
		t.Errorf("the continuation recorded %v storage reservations, want 1", got)
	}
	s := e.snap(continued.SnapshotID)
	wantState(t, "the continuation", s, ResultSucceeded)
	if r := refs(s); len(r) != 1 || r[0].Path != "items[1].externalRef" {
		t.Errorf("the warnings of the continuation %+v, want one %s at items[1].externalRef", s.Warnings, WarningExternalRefDuplicate)
	}
	degraded := 0
	for _, warning := range s.Warnings {
		if warning.Code == WarningDupCheckDegraded {
			degraded++
		}
	}
	if degraded != 1 {
		t.Errorf("the continuation has %d degraded duplicate-check warnings, want 1", degraded)
	}
	if again := e.snap(first.SnapshotID); len(refs(again)) != 0 {
		t.Errorf("the snapshot of the first pass changed: warnings %+v", again.Warnings)
	}
}

// TestPerNode_DeletedBlockingEdgeBlocksNothing — a blocking edge an
// earlier pass wrote and people deleted since is not counted as blocking in
// the snapshot of a later pass: blocked follows the live graph as the pass
// ends (INV-29).
func TestPerNode_DeletedBlockingEdgeBlocksNothing(t *testing.T) {
	e := newPNEnv(t)
	data := tree("pn132", e.p, "", []string{it("a", ""), it("t", ""), it("b", `"parent":"a"`), it("c", `"parent":"t"`)},
		[]string{edge(`"from":"b","to":"t","type":"blocks"`)})
	blockedOf := func(cell string, s Snapshot) int {
		t.Helper()
		for _, n := range e.render(s, authz.ForUser(e.alice)).Nodes {
			if n.Key == "a" {
				return n.Blocked
			}
		}
		t.Fatalf("%s: no node a in the result", cell)
		return 0
	}
	failUnits(t, "t")
	firstID := e.file(data).SnapshotID
	first := e.snap(firstID)
	unitWritesSeam = nil
	if n := blockedOf("the first pass", first); n != 1 {
		t.Fatalf("the first pass counts %d blocked children of a, want b", n)
	}
	e.exec(`DELETE FROM dependencies WHERE from_id = $1 AND to_id = $2 AND type = 'blocks'`, idOf(t, first, "b"), idOf(t, first, "t"))

	s := e.snap(e.file(data).SnapshotID)
	wantState(t, "the continuation", s, ResultPartial)
	if n := blockedOf("the continuation", s); n != 0 {
		t.Errorf("the continuation counts %d blocked children of a, want none: the edge is gone", n)
	}
	if again := blockedOf("the first snapshot again", e.snap(firstID)); again != 1 {
		t.Errorf("the snapshot of the first pass changed: %d blocked", again)
	}
}

// TestPerNode_GateChangeKeepsTheBlocker — a waits-for edge whose gate
// alone people changed is reported as link_changed_after_import, but the
// link is still in the live graph: the snapshot keeps counting it as
// blocking.
func TestPerNode_GateChangeKeepsTheBlocker(t *testing.T) {
	e := newPNEnv(t)
	data := tree("pn133", e.p, "", []string{it("a", ""), it("t", ""), it("b", `"parent":"a"`), it("c", `"parent":"t"`)},
		[]string{edge(`"from":"b","to":"t","type":"waits-for","gate":"any-children"`)})
	blockedOf := func(cell string, s Snapshot) int {
		t.Helper()
		for _, n := range e.render(s, authz.ForUser(e.alice)).Nodes {
			if n.Key == "a" {
				return n.Blocked
			}
		}
		t.Fatalf("%s: no node a in the result", cell)
		return 0
	}
	failUnits(t, "t")
	first := e.snap(e.file(data).SnapshotID)
	unitWritesSeam = nil
	if n := blockedOf("the first pass", first); n != 1 {
		t.Fatalf("the first pass counts %d blocked children of a, want b", n)
	}
	e.exec(`UPDATE dependencies SET metadata = jsonb_set(metadata, '{gate}', '"all-children"')
 WHERE from_id = $1 AND to_id = $2 AND type = 'waits-for'`, idOf(t, first, "b"), idOf(t, first, "t"))

	s := e.snap(e.file(data).SnapshotID)
	wantState(t, "the continuation", s, ResultPartial)
	if !sameMap(codeMap(s), map[string]int{errcode.LinkChangedAfterImport.String(): 1}) || s.Errors[0].Path != "edges[0]" {
		t.Errorf("the findings %+v, want one %s at edges[0]", s.Errors, errcode.LinkChangedAfterImport)
	}
	if n := blockedOf("the continuation", s); n != 1 {
		t.Errorf("the continuation counts %d blocked children of a, want b: the link is still in the graph", n)
	}
}

// TestPerNode_Authority — matrix row 117 (SC-025).
func TestPerNode_Authority(t *testing.T) {
	e := newPNEnv(t)
	ctx := context.Background()

	t.Run("a closed duplicate whose target unit failed is not created", func(t *testing.T) {
		// d is in the unit of r, which waits for the unit of t (the children
		// of a); that unit fails.
		data := tree("pn117a", e.p, "", []string{it("a", ""), it("t", `"parent":"a"`), it("r", ""),
			it("d", `"parent":"r","status":"closed","closeOutcome":"duplicate","closeTarget":"t"`)}, nil)
		failUnits(t, "a")
		var attempts atomic.Int32
		setSeam(t, &writeAttemptSeam, func(uuid.UUID, int) error {
			attempts.Add(1)
			return nil
		})
		out := e.file(data)
		s := e.snap(out.SnapshotID)
		if s.Partial == nil || !slices.Equal(s.Partial.Committed, []string{"a", "r"}) || !slices.Contains(s.Partial.NotStarted, "d") ||
			!slices.Equal(s.Partial.WaitingEdges, []string{"items[3].closeTarget"}) {
			t.Errorf("the detail %+v, want d not started and its close target waiting", s.Partial)
		}
		if len(s.Errors) != 1 || s.Errors[0].Code != errcode.ImportFailed.String() || s.Errors[0].Path != "items[1]" {
			t.Errorf("the findings %+v, want only the failed target unit", s.Errors)
		}
		if got := attempts.Load(); got != 2 {
			t.Errorf("the pass made %d write attempts, want only the root unit and the failed unit of a", got)
		}
		unitWritesSeam = nil
		progress, err := LoadProgress(e.ctx, e.pool, out.RecordID)
		if err != nil {
			t.Fatal(err)
		}
		view, err := newPassView(parsed(t, string(data)), progress)
		if err != nil {
			t.Fatal(err)
		}
		if view.ready(Unit{Parent: "r", Items: []int{3}}) {
			t.Error("the duplicate's unit is ready with an unapplied close target")
		}
	})

	t.Run("the continuation keeps the defaults of the original call", func(t *testing.T) {
		e.exec(`INSERT INTO user_notification_prefs (user_id, assign_agent_issues_to_me, review_required_default)
VALUES ($1, true, true) ON CONFLICT (user_id) DO UPDATE SET assign_agent_issues_to_me = true, review_required_default = true`, e.alice)
		data := tree("pn117b", e.p, "", []string{it("a", ""), it("b", `"parent":"a"`)}, nil)
		failUnits(t, "a")
		c := e.byBytes(data)
		c.AssignByDefault = true
		e.answer(c)
		unitWritesSeam = nil
		e.exec(`UPDATE user_notification_prefs SET assign_agent_issues_to_me = false, review_required_default = false WHERE user_id = $1`, e.alice)

		testsupport.AddProjectMember(t, e.pool, e.p, e.carol, "member")
		g := projectsGrant(e.p)
		carol := callCtx(e.carol, seedKey(t, e.pool, e.carol, g), g, "mcp-session-carol")
		cc := Call{UserID: e.carol, Bytes: data, AssignByDefault: false}
		out, err := e.answerIn(carol, e.intake, cc)
		if err != nil || out.Kind != OutcomeResult {
			t.Fatalf("carol's continuation answered %+v, %v", out, err)
		}
		b := idOf(t, e.snap(out.SnapshotID), "b")
		var (
			creator  uuid.UUID
			assignee *string
			review   bool
		)
		if err := e.pool.QueryRow(ctx, `SELECT created_by, assignee, review_required FROM issues WHERE id = $1`, b).
			Scan(&creator, &assignee, &review); err != nil {
			t.Fatal(err)
		}
		if creator != e.alice || assignee == nil || *assignee != e.username(e.alice) || !review {
			t.Errorf("b: created by %s, assignee %v, review %v; want alice's call and its defaults", creator, assignee, review)
		}
		var actorType string
		if err := e.pool.QueryRow(ctx, `SELECT actor_type FROM events WHERE type = 'issue.created' AND entity_id = $1`, b).
			Scan(&actorType); err != nil {
			t.Fatal(err)
		}
		if actorType != "agent" {
			t.Errorf("b: issue.created actor type %q, want agent", actorType)
		}
	})

	t.Run("waits-for at a standing issue refuses the unit", func(t *testing.T) {
		target := e.issue(e.p, e.pPrefix, "117s", "open")
		data := tree("pn117c", e.p, "", []string{it("a", ""), it("b", `"parent":"a"`)},
			[]string{edge(`"from":"b","toId":` + quote(target) + `,"type":"waits-for"`)})
		failUnits(t, "a")
		e.file(data)
		unitWritesSeam = nil
		e.exec(`UPDATE issues SET status = 'standing' WHERE id = $1`, target)
		s := e.snap(e.file(data).SnapshotID)
		if s.Partial == nil || len(s.Partial.Failed) != 1 || s.Partial.Failed[0].Code != errcode.BlockerTargetStanding.String() {
			t.Errorf("the detail %+v, want b refused with %s", s.Partial, errcode.BlockerTargetStanding)
		}
	})

	t.Run("the refusal of a unit by a hidden target is rendered by the reader's horizon", func(t *testing.T) {
		q, qPrefix := e.project("")
		target := testsupport.SeedIssue(t, e.pool, q, e.alice, qPrefix+"-117h", "external", "open", 2)
		data := tree("pn117h", e.p, "", []string{it("a", ""), it("b", `"parent":"a"`)},
			[]string{edge(`"from":"b","toId":` + quote(target) + `,"type":"waits-for"`)})
		failUnits(t, "a")
		e.file(data)
		unitWritesSeam = nil
		e.exec(`UPDATE issues SET status = 'standing' WHERE id = $1`, target)
		standing, hidden := errcode.BlockerTargetStanding.String(), errcode.IssueNotFound.String()
		check := func(cell string, s Snapshot) {
			t.Helper()
			for _, r := range []struct {
				reader string
				scope  authz.Scope
				code   string
			}{{"alice", authz.ForUser(e.alice), standing}, {"bob", authz.ForUser(e.bob), hidden}} {
				doc := e.render(s, r.scope)
				if doc.Partial == nil || len(doc.Partial.Failed) != 1 || doc.Partial.Failed[0].Code != r.code ||
					doc.Partial.Failed[0].TargetProject != nil {
					t.Errorf("%s, %s: partial.failed %+v, want b with %s", cell, r.reader, doc.Partial, r.code)
				}
				if len(doc.Errors) != 1 || doc.Errors[0].Code != r.code || !sameMap(doc.ErrorCodes, map[string]int{r.code: 1}) {
					t.Errorf("%s, %s: errors %+v, errorCodes %v, want one %s", cell, r.reader, doc.Errors, doc.ErrorCodes, r.code)
				}
			}
		}
		first := e.file(data)
		check("the pass that refused b", e.snap(first.SnapshotID))
		// A pass that makes no progress: b is refused again by the same
		// target.
		again := e.file(data)
		check("the next pass", e.snap(again.SnapshotID))
	})

	t.Run("each item of a refused unit fails by its own finding", func(t *testing.T) {
		data := tree("pn117i", e.p, "", []string{it("b", `"parent":"a"`), it("c", `"parent":"a"`),
			it("d", `"parent":"a"`), it("a", "")}, nil)
		setSeam(t, &unitWritesSeam, func(_ context.Context, _ uuid.UUID, _ int, u Unit) error {
			if u.Parent != "a" {
				return nil
			}
			// b has no finding of its own; c and d each have one.
			return &refusal{diags: []Diagnostic{
				unitDiag(errcode.AssigneeNotAllowed.String(), itemPath(u.Items[2])+".assignee", "d", "forced by the test"),
				unitDiag(errcode.IDTaken.String(), itemPath(u.Items[1])+".id", "c", "forced by the test"),
			}}
		})
		s := e.snap(e.file(data).SnapshotID)
		unitWritesSeam = nil
		got := map[string]string{}
		origins := map[string]string{}
		if s.Partial != nil {
			for _, f := range s.Partial.Failed {
				got[f.Key] = f.Code
				origins[f.Key] = f.Origin
			}
		}
		want := map[string]string{"b": errcode.IDTaken.String(), "c": errcode.IDTaken.String(), "d": errcode.AssigneeNotAllowed.String()}
		if !maps.Equal(got, want) {
			t.Errorf("partial.failed %v, want %v (b by the first finding of the unit)", got, want)
		}
		wantOrigins := map[string]string{"b": "items[1].id", "c": "items[1].id", "d": "items[2].assignee"}
		if !maps.Equal(origins, wantOrigins) {
			t.Errorf("the failure origins are %v, want %v", origins, wantOrigins)
		}
	})

	// narrowTo narrows the key of the calls made so far to projects, and
	// gives the later calls a key of their own.
	narrowTo := func(t *testing.T, projects ...uuid.UUID) {
		t.Helper()
		original, _ := auth.APIKeyIDFrom(e.ctx)
		e.widenKey()
		g := projectsGrant(projects...)
		if err := e.pool.QueryRow(ctx, `SELECT expires_at FROM api_keys WHERE id = $1`, original).Scan(&g.ExpiresAt); err != nil {
			t.Fatal(err)
		}
		if err := apikeys.New(e.pool).Narrow(ctx, e.alice, original, g); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("a key that no longer reaches the target of one unit refuses only that unit", func(t *testing.T) {
		q, qPrefix := e.project("")
		target := testsupport.SeedIssue(t, e.pool, q, e.alice, qPrefix+"-117n", "external", "open", 2)
		data := tree("pn117n", e.p, "", []string{it("a", ""), it("x", ""), it("b", `"parent":"a"`), it("y", `"parent":"x"`)},
			[]string{edge(`"from":"b","toId":` + quote(target) + `,"type":"waits-for"`)})
		failUnits(t, "a", "x")
		e.file(data)
		unitWritesSeam = nil
		narrowTo(t, e.p, e.far)
		s := e.snap(e.file(data).SnapshotID)
		if s.State != ResultPartial || !slices.Contains(s.Partial.Committed, "y") {
			t.Fatalf("the pass: %s, %+v; want y written and the record partial", s.State, s.Partial)
		}
		if len(s.Partial.Failed) != 1 || s.Partial.Failed[0].Key != "b" ||
			s.Partial.Failed[0].Code != errcode.ImportGrantRevoked.String() {
			t.Errorf("partial.failed %+v, want b refused with %s", s.Partial.Failed, errcode.ImportGrantRevoked)
		}
		if len(s.Errors) != 1 || s.Errors[0].Path != "edges[0].toId" || s.Errors[0].Code != errcode.ImportGrantRevoked.String() {
			t.Errorf("errors %+v, want one %s at edges[0].toId", s.Errors, errcode.ImportGrantRevoked)
		}
	})

	t.Run("a target the user no longer sees refuses its unit", func(t *testing.T) {
		q, qPrefix := testsupport.SeedProject(t, e.pool, e.bob, "impx")
		testsupport.AddProjectMember(t, e.pool, q, e.alice, "member")
		e.widenKey(q)
		target := testsupport.SeedIssue(t, e.pool, q, e.bob, qPrefix+"-117u", "external", "open", 2)
		data := tree("pn117u", e.p, "", []string{it("a", ""), it("b", `"parent":"a"`)},
			[]string{edge(`"from":"b","toId":` + quote(target) + `,"type":"waits-for"`)})
		failUnits(t, "a")
		e.file(data)
		unitWritesSeam = nil
		e.exec(`DELETE FROM project_members WHERE project_id = $1 AND user_id = $2`, q, e.alice)
		// The later calls get a key without q, which alice no longer sees;
		// the record keeps the key of its original call.
		e.extra = slices.DeleteFunc(e.extra, func(p uuid.UUID) bool { return p == q })
		e.widenKey()
		if _, err := authz.ProjectAccess(ctx, e.pool, authz.ForUser(e.alice), q); !errors.Is(err, authz.ErrNotVisible) {
			t.Fatalf("alice still sees the project of the target: %v", err)
		}
		s := e.snap(e.file(data).SnapshotID)
		if s.State != ResultPartial || s.Partial == nil || !slices.Equal(s.Partial.Committed, []string{"a"}) {
			t.Fatalf("the continuation: %s, %+v; want b refused and the record partial", s.State, s.Partial)
		}
		if len(s.Partial.Failed) != 1 || s.Partial.Failed[0].Key != "b" ||
			s.Partial.Failed[0].Code != errcode.ImportGrantRevoked.String() {
			t.Errorf("partial.failed %+v, want b refused with %s", s.Partial.Failed, errcode.ImportGrantRevoked)
		}
		if len(s.Errors) != 1 || s.Errors[0].Path != "edges[0].toId" || s.Errors[0].Code != errcode.ImportGrantRevoked.String() {
			t.Errorf("errors %+v, want one %s at edges[0].toId", s.Errors, errcode.ImportGrantRevoked)
		}
	})

	t.Run("each item of a unit fails by the finding of its own edge", func(t *testing.T) {
		q1, q1Prefix := e.project("")
		q2, q2Prefix := e.project("")
		testsupport.AddProjectMember(t, e.pool, q1, e.bob, "member")
		t1 := testsupport.SeedIssue(t, e.pool, q1, e.alice, q1Prefix+"-117o", "external", "open", 2)
		t2 := testsupport.SeedIssue(t, e.pool, q2, e.alice, q2Prefix+"-117o", "external", "open", 2)
		data := tree("pn117o", e.p, "", []string{it("a", ""), it("b", `"parent":"a"`), it("c", `"parent":"a"`)},
			[]string{edge(`"from":"b","toId":` + quote(t1) + `,"type":"waits-for"`),
				edge(`"from":"c","toId":` + quote(t2) + `,"type":"waits-for"`)})
		failUnits(t, "a")
		e.file(data)
		unitWritesSeam = nil
		narrowTo(t, e.p, e.far)
		s := e.snap(e.file(data).SnapshotID)
		revoked, hidden := errcode.ImportGrantRevoked.String(), errcode.IssueNotFound.String()
		for _, r := range []struct {
			reader string
			scope  authz.Scope
			want   map[string]string
		}{
			{"alice", authz.ForUser(e.alice), map[string]string{"b": revoked, "c": revoked}},
			// bob sees the target of b only: c fails by its own hidden
			// target, not by the finding of b.
			{"bob", authz.ForUser(e.bob), map[string]string{"b": revoked, "c": hidden}},
		} {
			doc := e.render(s, r.scope)
			got := map[string]string{}
			if doc.Partial != nil {
				for _, f := range doc.Partial.Failed {
					got[f.Key] = f.Code
				}
			}
			if !maps.Equal(got, r.want) {
				t.Errorf("%s: partial.failed %v, want %v", r.reader, got, r.want)
			}
		}
	})

	t.Run("the target of a link already written does not stop the pass", func(t *testing.T) {
		q, qPrefix := e.project("")
		target := testsupport.SeedIssue(t, e.pool, q, e.alice, qPrefix+"-117w", "external", "open", 2)
		data := tree("pn117w", e.p, "", []string{it("a", ""), it("b", `"parent":"a"`)},
			[]string{edge(`"from":"a","toId":` + quote(target) + `,"type":"waits-for"`)})
		failUnits(t, "a")
		first := e.snap(e.file(data).SnapshotID)
		if first.State != ResultPartial || !slices.Equal(first.Partial.Committed, []string{"a"}) || len(first.Partial.WaitingEdges) != 0 {
			t.Fatalf("the first pass: %s, %+v; want a and its link written", first.State, first.Partial)
		}
		unitWritesSeam = nil
		narrowTo(t, e.p, e.far)
		if s := e.snap(e.file(data).SnapshotID); s.State != ResultSucceeded || len(s.Errors) != 0 {
			t.Errorf("the continuation: %s, errors %+v; want b written", s.State, s.Errors)
		}
	})

	t.Run("a key narrowed between the passes", func(t *testing.T) {
		data := tree("pn117d", e.p, "", []string{it("a", ""), it("b", `"parent":"a"`)}, nil)
		failUnits(t, "a")
		first := e.file(data)
		unitWritesSeam = nil
		original, _ := auth.APIKeyIDFrom(e.ctx)
		e.widenKey()
		g := projectsGrant(e.far)
		if err := e.pool.QueryRow(ctx, `SELECT expires_at FROM api_keys WHERE id = $1`, original).Scan(&g.ExpiresAt); err != nil {
			t.Fatal(err)
		}
		if err := apikeys.New(e.pool).Narrow(ctx, e.alice, original, g); err != nil {
			t.Fatal(err)
		}
		out := e.file(data)
		s := e.snap(out.SnapshotID)
		if out.SnapshotID == first.SnapshotID || s.State != ResultPartial ||
			!sameMap(codeMap(s), map[string]int{errcode.ImportGrantRevoked.String(): 1}) ||
			!slices.Equal(s.Partial.Committed, []string{"a"}) {
			t.Errorf("the pass: snapshot %s (first %s), %s, %v, %+v", out.SnapshotID, first.SnapshotID, s.State, codeMap(s), s.Partial)
		}
		if again := e.again("pn117d"); again.SnapshotID != out.SnapshotID {
			t.Errorf("the repeat gave %s, want %s", again.SnapshotID, out.SnapshotID)
		}
	})

	t.Run("no reservation for the continuation", func(t *testing.T) {
		data := tree("pn117e", e.p, "", []string{it("a", ""), it("b", `"parent":"a"`)}, nil)
		failUnits(t, "a")
		first := e.file(data)
		unitWritesSeam = nil
		none := int64(0)
		e.intake.Quota = Quota{SpaceBytes: &none, PersonalBytes: &none}
		t.Cleanup(func() { e.intake.Quota = Quota{} })
		_, err := e.answerIn(e.ctx, e.intake, e.byBytes(data))
		if !errors.Is(err, ErrStorageQuotaExceeded) {
			t.Errorf("the continuation without room: %v, want %v", err, ErrStorageQuotaExceeded)
		}
		e.intake.Quota = Quota{}
		if s := e.state(first.RecordID); s != RecordPartial || e.passNo(first.RecordID) != 1 {
			t.Errorf("the record is %s at pass %d", s, e.passNo(first.RecordID))
		}
		if again := e.again("pn117e"); again.SnapshotID != first.SnapshotID {
			t.Errorf("the repeat gave %s, want the stored %s", again.SnapshotID, first.SnapshotID)
		}
	})

	t.Run("a closed external blocker is not a refusal; a narrow reader does not see it", func(t *testing.T) {
		q, qPrefix := e.project("")
		target := testsupport.SeedIssue(t, e.pool, q, e.alice, qPrefix+"-117x", "external", "open", 2)
		data := tree("pn117f", e.p, "", []string{it("a", ""), it("b", `"parent":"a"`)},
			[]string{edge(`"from":"b","toId":` + quote(target) + `,"type":"blocks"`)})
		failUnits(t, "a")
		e.file(data)
		unitWritesSeam = nil
		e.closeIssue(target)
		s := e.snap(e.file(data).SnapshotID)
		wantState(t, "the continuation", s, ResultSucceeded)
		var doc ResultDocument
		if err := pgx.BeginTxFunc(ctx, e.pool, pgx.TxOptions{AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
			var err error
			doc, err = Render(ctx, tx, s, authz.ForUser(e.bob))
			return err
		}); err != nil {
			t.Fatal(err)
		}
		raw := mustJSON(t, doc)
		var decoded any
		if err := json.Unmarshal(raw, &decoded); err != nil {
			t.Fatal(err)
		}
		var values []string
		jsonStrings(decoded, &values)
		for _, v := range values {
			if v == target || v == q.String() {
				t.Errorf("the narrow reader's file names %q: %s", v, raw)
			}
		}
	})
}

// TestPerNode_CustomContinuation — matrix row 118 (R-6).
func TestPerNode_CustomContinuation(t *testing.T) {
	e := newPNEnv(t)
	cp, prefix := e.project("custom")
	data := func(importID string) []byte {
		return tree(importID, cp, "", []string{it("p", `"id":`+quote(prefix+"-"+importID+"p")), it("pa", `"parent":"p"`),
			it("q", `"id":`+quote(prefix+"-"+importID+"q")), it("qa", `"parent":"q"`)}, nil)
	}
	call := func(d []byte) Snapshot {
		t.Helper()
		out, err := e.answerIn(e.ctx, e.intake, Call{UserID: e.alice, Bytes: d, Options: pnOptions()})
		if err != nil || out.Kind != OutcomeResult {
			t.Fatalf("the call answered %+v, %v", out, err)
		}
		return e.snap(out.SnapshotID)
	}

	t.Run("an id taken by hand refuses its unit only", func(t *testing.T) {
		d := data("118a")
		failUnits(t, "p", "q")
		s1 := call(d)
		if !slices.Equal(s1.Partial.Committed, []string{"p", "q"}) {
			t.Fatalf("the first pass committed %v", s1.Partial.Committed)
		}
		unitWritesSeam = nil
		taken := prefix + "-118ap.1"
		testsupport.SeedIssue(t, e.pool, cp, e.alice, taken, "by hand", "open", 2)
		s := call(d)
		if s.Partial == nil || len(s.Partial.Failed) != 1 || s.Partial.Failed[0].Key != "pa" ||
			s.Partial.Failed[0].Code != errcode.IDTaken.String() || !slices.Contains(s.Partial.Committed, "qa") {
			t.Errorf("the detail %+v", s.Partial)
		}
		if len(s.Errors) != 1 || s.Errors[0].Code != errcode.IDTaken.String() || s.Errors[0].Path != "items[1]" ||
			s.Errors[0].Reason != "an issue already has the id planned for the item" {
			t.Errorf("the findings %+v, want the planned ID conflict for pa", s.Errors)
		}
		if got := idOf(t, s, "p"); got != prefix+"-118ap" {
			t.Errorf("p is %s, want its own id", got)
		}
	})

	t.Run("a parent closed by people refuses its children", func(t *testing.T) {
		d := data("118b")
		failUnits(t, "p", "q")
		s1 := call(d)
		unitWritesSeam = nil
		e.closeIssue(idOf(t, s1, "q"))
		s := call(d)
		if s.Partial == nil || len(s.Partial.Failed) != 1 || s.Partial.Failed[0].Key != "qa" ||
			s.Partial.Failed[0].Code != errcode.ParentClosed.String() || !slices.Contains(s.Partial.Committed, "pa") {
			t.Errorf("the detail %+v", s.Partial)
		}
	})
}

// TestPerNode_DryRunOfPartial — matrix row 119 (FR-009, INV-32).
func TestPerNode_DryRunOfPartial(t *testing.T) {
	e := newPNEnv(t)
	data := tree("pn119", e.p, "", []string{it("a", ""), it("b", `"parent":"a"`), it("c", `"parent":"a"`)}, nil)
	up, pin := e.pinnedUpload(data)
	failUnits(t, "a")
	first := e.answer(e.byUpload(up))
	unitWritesSeam = nil
	before := tablesOf(t, e.pool)

	for name, c := range map[string]Call{"by the upload": e.byUpload(up), "with the file": e.byBytes(data)} {
		c.DryRun = true
		out, err := e.run(c)
		if err != nil || out.Kind != OutcomeValid {
			t.Fatalf("%s: the dry run answered %+v, %v", name, out, err)
		}
		var items int
		if err := e.pool.QueryRow(context.Background(), `SELECT jsonb_array_length(report->'items') FROM import_attempts WHERE id = $1`,
			out.AttemptID).Scan(&items); err != nil {
			t.Fatal(err)
		}
		if items != 2 {
			t.Errorf("%s: the report counts %d items, want the 2 left", name, items)
		}
	}
	if !sameTables(before, tablesOf(t, e.pool)) || e.passNo(first.RecordID) != 1 || e.state(first.RecordID) != RecordPartial {
		t.Errorf("the dry run wrote or continued the import")
	}

	e.dropObject(pin.Key)
	c := e.byUpload(up)
	c.DryRun = true
	if _, err := e.run(c); !errors.Is(err, ErrUploadSnapshotGone) {
		t.Errorf("a dry run without the bytes: %v, want %v", err, ErrUploadSnapshotGone)
	}
}

// TestPerNode_DryRunOfPartialMeetsTheLiveState — a dry run of a partial
// record finds what the write of the units left would meet in the live
// state: a parent the import applied and people closed, an id planned for
// a child that an issue holds now, an edge that closes a cycle through a
// live edge (FR-009, INV-32). The record is not continued.
func TestPerNode_DryRunOfPartialMeetsTheLiveState(t *testing.T) {
	e := newPNEnv(t)
	dryRun := func(t *testing.T, data []byte) Snapshot {
		t.Helper()
		c := e.byBytes(data)
		c.Options, c.DryRun = pnOptions(), true
		out, err := e.run(c)
		if err != nil || out.Kind != OutcomeRejected || out.Code != errcode.ImportRejected.String() {
			t.Fatalf("the dry run answered %+v, %v; want %s", out, err, errcode.ImportRejected)
		}
		var raw []byte
		if err := e.pool.QueryRow(e.ctx, `SELECT report FROM import_attempts WHERE id = $1`, out.AttemptID).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var s Snapshot
		if err := json.Unmarshal(raw, &s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	wantOne := func(t *testing.T, snapshot Snapshot, code, path string) {
		t.Helper()
		errs := snapshot.Errors
		if len(errs) != 1 || errs[0].Code != code || errs[0].Path != path {
			t.Errorf("the findings %+v, want one %s at %s", errs, code, path)
		}
	}
	partial := func(t *testing.T, data []byte) Snapshot {
		t.Helper()
		failUnits(t, "a")
		s := e.snap(e.file(data).SnapshotID)
		unitWritesSeam = nil
		wantState(t, "the first pass", s, ResultPartial)
		return s
	}

	t.Run("a parent the import applied, closed since", func(t *testing.T) {
		data := tree("pn119c", e.p, "", []string{it("a", ""), it("b", `"parent":"a"`)}, nil)
		s1 := partial(t, data)
		e.closeIssue(idOf(t, s1, "a"))
		wantOne(t, dryRun(t, data), errcode.ParentClosed.String(), "items[1]")
	})

	t.Run("an id planned for a child, taken since", func(t *testing.T) {
		data := tree("pn119t", e.p, "", []string{it("a", ""), it("b", `"parent":"a"`)}, nil)
		partial(t, data)
		var planned string
		if err := e.pool.QueryRow(e.ctx, `
SELECT i.planned_issue_id FROM import_items i JOIN imports r ON r.id = i.import_record_id
 WHERE r.project_id = $1 AND r.import_id = 'pn119t' AND i.item_key = 'b'`, e.p).Scan(&planned); err != nil {
			t.Fatal(err)
		}
		testsupport.SeedIssue(t, e.pool, e.p, e.alice, planned, "created by hand", "open", 2)
		wantOne(t, dryRun(t, data), errcode.IDTaken.String(), "items[1]")
	})

	t.Run("an edge that closes a cycle through a live edge", func(t *testing.T) {
		// c is refused in the first pass; people add a blocks b, so the
		// edges of c close c → a → b → c through the waits-for edge.
		data := tree("pn119y", e.p, "", []string{it("a", ""), it("b", ""), it("c", `"parent":"a"`)},
			[]string{edge(`"from":"c","to":"a","type":"blocks"`), edge(`"from":"b","to":"c","type":"waits-for"`)})
		s1 := partial(t, data)
		testsupport.SeedDep(t, e.pool, idOf(t, s1, "a"), idOf(t, s1, "b"), dependencies.DepBlocks, e.alice)
		wantOne(t, dryRun(t, data), errcode.DependencyCycle.String(), "edges[1]")
		// The write meets the same refusal.
		s := e.snap(e.file(data).SnapshotID)
		if s.Partial == nil || len(s.Partial.Failed) != 1 || s.Partial.Failed[0].Code != errcode.DependencyCycle.String() {
			t.Errorf("the continuation: %+v, want c refused with %s", s.Partial, errcode.DependencyCycle)
		}
	})

	t.Run("a parent the import applied, made standing since", func(t *testing.T) {
		data := tree("pn119s", e.p, "", []string{it("a", ""), it("b", `"parent":"a"`)}, nil)
		s1 := partial(t, data)
		e.exec(`UPDATE issues SET status = 'standing' WHERE id = $1`, idOf(t, s1, "a"))
		wantOne(t, dryRun(t, data), errcode.NestedStandingForbidden.String(), "items[1]")
	})

	t.Run("a cycle through two units left", func(t *testing.T) {
		// The unit of c is refused in the first pass, so d is not started.
		// People add x blocks a: the edges of c and d, both left, close
		// a → c → d → x → a, and only the dry run that takes c as written
		// before d meets it.
		data := tree("pn119w", e.p, "", []string{it("a", ""), it("x", ""), it("p", ""), it("c", `"parent":"p"`),
			it("d", `"parent":"c"`)},
			[]string{edge(`"from":"a","to":"c","type":"blocks"`), edge(`"from":"c","to":"d","type":"blocks"`),
				edge(`"from":"d","to":"x","type":"blocks"`)})
		failUnits(t, "p")
		first := e.file(data)
		s1 := e.snap(first.SnapshotID)
		unitWritesSeam = nil
		wantState(t, "the first pass", s1, ResultPartial)
		progress, err := LoadProgress(e.ctx, e.pool, first.RecordID)
		if err != nil {
			t.Fatal(err)
		}
		view, err := newPassView(parsed(t, string(data)), progress)
		if err != nil {
			t.Fatal(err)
		}
		if view.ready(Unit{Parent: "c", Items: []int{4}}) {
			t.Error("the unit of d is ready before its parent c has been applied")
		}
		testsupport.SeedDep(t, e.pool, idOf(t, s1, "x"), idOf(t, s1, "a"), dependencies.DepBlocks, e.alice)
		preview := dryRun(t, data)
		wantOne(t, preview, errcode.DependencyCycle.String(), "edges[2]")
		var paths []string
		for _, edge := range preview.Edges {
			paths = append(paths, edge.Path)
		}
		if want := []string{"edges[0]", "edges[1]", "edges[2]"}; !slices.Equal(paths, want) {
			t.Errorf("the dry run reports edges %v, want the waiting edges %v", paths, want)
		}
		// The write meets the same refusal: c is written, d refused.
		s := e.snap(e.file(data).SnapshotID)
		if s.Partial == nil || !slices.Contains(s.Partial.Committed, "c") || len(s.Partial.Failed) != 1 ||
			s.Partial.Failed[0].Key != "d" || s.Partial.Failed[0].Code != errcode.DependencyCycle.String() {
			t.Errorf("the continuation: %+v, want c written and d refused with %s", s.Partial, errcode.DependencyCycle)
		}
	})
}

// TestPerNode_OneEffectPerPass — matrix row 120 (SC-021(5), INV-31).
func TestPerNode_OneEffectPerPass(t *testing.T) {
	e := newPNEnv(t)
	ctx := context.Background()
	bob := e.username(e.bob)
	items := []string{it("a", `"assignee":`+quote(bob)), it("b", `"parent":"a","assignee":`+quote(bob)),
		it("c", `"parent":"b","assignee":`+quote(bob))}

	t.Run("the executor lost after the first unit", func(t *testing.T) {
		shortLease(t)
		var record uuid.UUID
		var mu sync.Mutex
		setSeam(t, &pulseSeam, func(id uuid.UUID) bool {
			mu.Lock()
			defer mu.Unlock()
			return id != record
		})
		stop := make(chan struct{})
		setSeam(t, &unitCommitSeam, func(_ uuid.UUID, u Unit) {
			if u.Parent == "" {
				<-stop
			}
		})
		c := e.byBytes(tree("pn120a", e.p, "", items, nil))
		c.Options = pnOptions()
		out, err := e.run(c)
		if err != nil || out.Kind != OutcomeAccepted {
			t.Fatalf("the call answered %+v, %v", out, err)
		}
		mu.Lock()
		record = out.RecordID
		mu.Unlock()
		ex := e.x.Start(e.ctx, out)
		eventually(t, "the first unit committed and the lease expired", func() bool {
			return e.leaseExpired(out.RecordID) &&
				countOf(t, e.pool, `SELECT count(*) FROM import_items WHERE import_record_id = $1 AND state = 'applied'`, out.RecordID) == 1
		})
		if ended, err := JanitorPass(ctx, e.pool); err != nil || !slices.Contains(ended, out.RecordID) {
			t.Fatalf("the janitor ended %v (%v)", ended, err)
		}
		close(stop)
		e.wait(ex)
		if s := e.state(out.RecordID); s != RecordPartial {
			t.Errorf("the record is %s, want partial", s)
		}
		if n, i := e.completed(out.RecordID, 1), e.intents(out.RecordID, 1, e.bob); n != 1 || i != 1 {
			t.Errorf("%d events and %d intents of the pass, want one each", n, i)
		}
	})

	t.Run("the last unit rolled back", func(t *testing.T) {
		failUnits(t, "b")
		out := e.file(tree("pn120b", e.p, "", items, nil))
		wantState(t, "the pass", e.snap(out.SnapshotID), ResultPartial)
		if n, i := e.completed(out.RecordID, 1), e.intents(out.RecordID, 1, e.bob); n != 1 || i != 1 {
			t.Errorf("%d events and %d intents of the pass, want one each", n, i)
		}
	})
}

// TestIntake_ProjectReadFailureIsNoAttempt — the server failing to read
// the projects is not a finding of the file: the call fails with the
// error and no attempt is stored (regression).
func TestIntake_ProjectReadFailureIsNoAttempt(t *testing.T) {
	e := newTEnv(t)
	closed, err := pgxpool.New(context.Background(), e.pool.Config().ConnString())
	if err != nil {
		t.Fatal(err)
	}
	closed.Close()
	in := *e.intake
	in.Checker.Projects = projects.NewStore(closed)
	in.Executor = NewExecutor(e.pool, issues.NewStore(e.pool), apikeys.New(e.pool), &handClock{})
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = in.Executor.Stop(ctx)
	})
	before := countOf(t, e.pool, `SELECT count(*) FROM import_attempts WHERE created_by = $1`, e.alice)
	e.exec(`DELETE FROM import_file_calls WHERE user_id = $1`, e.alice)
	out, err := in.Run(e.ctx, Call{UserID: e.alice, Bytes: doc("pf1", "no-such-alias", "a"), Window: ResponseWindow,
		Options: defaults()})
	// The answer: a failure of the server, which the channels give as
	// internal_error, not a refusal of the file.
	if err == nil {
		t.Errorf("the call answered %+v, want the error of the server", out)
	} else if r, refused := RefusalOf(err); refused {
		t.Errorf("the call was refused with %s, want a failure of the server (internal_error): %v", r.Code, err)
	}
	// The record of the call: no attempt is stored.
	if after := countOf(t, e.pool, `SELECT count(*) FROM import_attempts WHERE created_by = $1`, e.alice); after != before {
		t.Errorf("%d attempts stored for a failure of the server", after-before)
	}
}

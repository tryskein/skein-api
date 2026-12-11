package imports

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"skein-api/internal/dependencies"
	"skein-api/internal/errcode"
	"skein-api/internal/testsupport"
)

// dryRunReport runs a dry run of data by alice and reads its report.
func (e *pnEnv) dryRunReport(t *testing.T, data []byte) (Outcome, Snapshot) {
	t.Helper()
	c := e.byBytes(data)
	c.Options, c.DryRun = pnOptions(), true
	out, err := e.run(c)
	if err != nil || (out.Kind != OutcomeValid && out.Kind != OutcomeRejected) {
		t.Fatalf("the dry run answered %+v, %v", out, err)
	}
	var raw []byte
	if err := e.pool.QueryRow(e.ctx, `SELECT report FROM import_attempts WHERE id = $1`, out.AttemptID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var s Snapshot
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatal(err)
	}
	return out, s
}

// partialOf runs a first pass of data whose units under parents fail.
func (e *pnEnv) partialOf(t *testing.T, data []byte, parents ...string) Snapshot {
	t.Helper()
	failUnits(t, parents...)
	s := e.snap(e.file(data).SnapshotID)
	unitWritesSeam = nil
	wantState(t, "the first pass", s, ResultPartial)
	return s
}

func findingsAt(s Snapshot) []string {
	var out []string
	for _, d := range s.Errors {
		out = append(out, d.Code+"@"+d.Path)
	}
	return out
}

// TestPerNode_DryRunOfTheRest — the dry run of a partial record runs the
// units left as a pass would: a unit already written is not checked again,
// a parent the import created closed is no parent closed since, only
// blocking edges close cycles, every edge of a unit that closes one is
// reported, a refused unit adds none of its edges to the graph the next
// units meet, each refused unit is reported, and a cycle already in the
// live graph does not keep the walk going.
func TestPerNode_DryRunOfTheRest(t *testing.T) {
	e := newPNEnv(t)
	valid := func(t *testing.T, data []byte) {
		t.Helper()
		if out, s := e.dryRunReport(t, data); out.Kind != OutcomeValid {
			t.Errorf("the dry run found %v, want nothing", findingsAt(s))
		}
	}
	found := func(t *testing.T, data []byte, want ...string) {
		t.Helper()
		if _, s := e.dryRunReport(t, data); !slices.Equal(findingsAt(s), want) {
			t.Errorf("the dry run found %v, want %v", findingsAt(s), want)
		}
	}

	t.Run("a parent the import created closed", func(t *testing.T) {
		data := tree("pdr-closed", e.p, "", []string{it("a", `"status":"closed","closeOutcome":"done"`), it("b", `"parent":"a"`)}, nil)
		e.partialOf(t, data, "a")
		valid(t, data)
	})
	t.Run("a unit written before, its parent closed since", func(t *testing.T) {
		data := tree("pdr-done", e.p, "", []string{it("a", ""), it("b", `"parent":"a"`), it("x", ""), it("y", `"parent":"x"`)}, nil)
		s1 := e.partialOf(t, data, "x")
		e.closeIssue(idOf(t, s1, "a"))
		valid(t, data)
	})
	t.Run("a cycle through a related edge", func(t *testing.T) {
		data := tree("pdr-related", e.p, "", []string{it("a", ""), it("b", ""), it("c", `"parent":"a"`)},
			[]string{edge(`"from":"c","to":"a","type":"related"`), edge(`"from":"b","to":"c","type":"waits-for"`)})
		s1 := e.partialOf(t, data, "a")
		testsupport.SeedDep(t, e.pool, idOf(t, s1, "a"), idOf(t, s1, "b"), dependencies.DepBlocks, e.alice)
		valid(t, data)
	})
	t.Run("two edges of a unit closing cycles", func(t *testing.T) {
		data := tree("pdr-two", e.p, "", []string{it("a", ""), it("b", ""), it("d", ""), it("c", `"parent":"a"`)},
			[]string{edge(`"from":"c","to":"a","type":"blocks"`), edge(`"from":"b","to":"c","type":"waits-for"`),
				edge(`"from":"d","to":"c","type":"waits-for"`)})
		s1 := e.partialOf(t, data, "a")
		testsupport.SeedDep(t, e.pool, idOf(t, s1, "a"), idOf(t, s1, "b"), dependencies.DepBlocks, e.alice)
		testsupport.SeedDep(t, e.pool, idOf(t, s1, "a"), idOf(t, s1, "d"), dependencies.DepBlocks, e.alice)
		found(t, data, errcode.DependencyCycle.String()+"@edges[1]", errcode.DependencyCycle.String()+"@edges[2]")
	})
	t.Run("the edges of a refused unit", func(t *testing.T) {
		// The unit of c is refused for c → a (a blocks b, b blocks c by
		// the file); its other edges, b → c and c → x, are not in the
		// graph the unit of d meets, so x → d → a closes no cycle.
		data := tree("pdr-rollback", e.p, "", []string{it("a", ""), it("b", ""), it("x", ""), it("q", ""), it("p", ""),
			it("c", `"parent":"q"`), it("d", `"parent":"p"`)},
			[]string{edge(`"from":"b","to":"c","type":"blocks"`), edge(`"from":"c","to":"x","type":"blocks"`),
				edge(`"from":"c","to":"a","type":"blocks"`), edge(`"from":"x","to":"d","type":"blocks"`),
				edge(`"from":"d","to":"a","type":"blocks"`)})
		s1 := e.partialOf(t, data, "q", "p")
		testsupport.SeedDep(t, e.pool, idOf(t, s1, "a"), idOf(t, s1, "b"), dependencies.DepBlocks, e.alice)
		found(t, data, errcode.DependencyCycle.String()+"@edges[2]")
	})
	t.Run("two units refused", func(t *testing.T) {
		data := tree("pdr-units", e.p, "", []string{it("a", ""), it("b", `"parent":"a"`), it("x", ""), it("y", `"parent":"x"`)}, nil)
		s1 := e.partialOf(t, data, "a", "x")
		e.closeIssue(idOf(t, s1, "a"))
		e.exec(`UPDATE issues SET status = 'standing' WHERE id = $1`, idOf(t, s1, "x"))
		found(t, data, errcode.ParentClosed.String()+"@items[1]", errcode.NestedStandingForbidden.String()+"@items[3]")
	})
	t.Run("a cycle already in the live graph", func(t *testing.T) {
		// The walk from w meets the cycle x ⇄ y past its start.
		data := tree("pdr-live", e.p, "", []string{it("a", ""), it("w", ""), it("x", ""), it("y", ""), it("c", `"parent":"a"`)},
			[]string{edge(`"from":"c","to":"w","type":"blocks"`)})
		s1 := e.partialOf(t, data, "a")
		w, x, y := idOf(t, s1, "w"), idOf(t, s1, "x"), idOf(t, s1, "y")
		testsupport.SeedDep(t, e.pool, w, x, dependencies.DepBlocks, e.alice)
		testsupport.SeedDep(t, e.pool, x, y, dependencies.DepBlocks, e.alice)
		testsupport.SeedDep(t, e.pool, y, x, dependencies.DepBlocks, e.alice)
		valid(t, data)
	})
	t.Run("an edge between two items no id is planned for", func(t *testing.T) {
		// The units of b and d failed in the first pass; b2 and d2 under
		// them were never reached, so no id is planned for either.
		data := tree("pdr-unplanned", e.p, "", []string{it("a", ""), it("b", `"parent":"a"`), it("b2", `"parent":"b"`),
			it("c", ""), it("d", `"parent":"c"`), it("d2", `"parent":"d"`)},
			[]string{edge(`"from":"b2","to":"d2","type":"blocks"`)})
		e.partialOf(t, data, "a", "c")
		valid(t, data)
	})
	t.Run("an edge between two unplanned items of one unit", func(t *testing.T) {
		// The unit of b failed in the first pass, so no id is planned for
		// b2 and b3 under it; the dry run takes b as written, and the unit
		// of b2 and b3 writes the edge between them.
		data := tree("pdr-siblings", e.p, "", []string{it("a", ""), it("b", `"parent":"a"`), it("b2", `"parent":"b"`),
			it("b3", `"parent":"b"`)},
			[]string{edge(`"from":"b2","to":"b3","type":"blocks"`)})
		e.partialOf(t, data, "a")
		valid(t, data)
	})
	t.Run("a unit under a refused unit", func(t *testing.T) {
		// The unit of b is refused (its parent closed), so the unit of c
		// is never ready: its edges x → c → y, with y blocking x live,
		// are not checked.
		data := tree("pdr-notready", e.p, "", []string{it("a", ""), it("b", `"parent":"a"`), it("c", `"parent":"b"`),
			it("x", ""), it("y", "")},
			[]string{edge(`"from":"x","to":"c","type":"blocks"`), edge(`"from":"c","to":"y","type":"blocks"`)})
		s1 := e.partialOf(t, data, "a")
		e.closeIssue(idOf(t, s1, "a"))
		testsupport.SeedDep(t, e.pool, idOf(t, s1, "y"), idOf(t, s1, "x"), dependencies.DepBlocks, e.alice)
		found(t, data, errcode.ParentClosed.String()+"@items[1]")
	})
	t.Run("a related edge before a blocking one", func(t *testing.T) {
		data := tree("pdr-mixed", e.p, "", []string{it("a", ""), it("b", ""), it("c", `"parent":"a"`)},
			[]string{edge(`"from":"c","to":"b","type":"related"`), edge(`"from":"b","to":"c","type":"waits-for"`),
				edge(`"from":"c","to":"a","type":"blocks"`)})
		s1 := e.partialOf(t, data, "a")
		testsupport.SeedDep(t, e.pool, idOf(t, s1, "a"), idOf(t, s1, "b"), dependencies.DepBlocks, e.alice)
		found(t, data, errcode.DependencyCycle.String()+"@edges[2]")
	})
	t.Run("findings in the order of the file", func(t *testing.T) {
		// The unit of c meets its cycle before the unit of z meets its
		// closed parent; the report gives the items first.
		data := tree("pdr-order", e.p, "", []string{it("a", ""), it("b", ""), it("c", `"parent":"a"`), it("y", ""),
			it("z", `"parent":"y"`)},
			[]string{edge(`"from":"c","to":"a","type":"blocks"`), edge(`"from":"b","to":"c","type":"waits-for"`)})
		s1 := e.partialOf(t, data, "a", "y")
		testsupport.SeedDep(t, e.pool, idOf(t, s1, "a"), idOf(t, s1, "b"), dependencies.DepBlocks, e.alice)
		e.closeIssue(idOf(t, s1, "y"))
		found(t, data, errcode.ParentClosed.String()+"@items[4]", errcode.DependencyCycle.String()+"@edges[1]")
	})
	t.Run("a parent deleted since", func(t *testing.T) {
		data := tree("pdr-gone", e.p, "", []string{it("a", ""), it("b", `"parent":"a"`)}, nil)
		s1 := e.partialOf(t, data, "a")
		e.deleteIssue(idOf(t, s1, "a"))
		// The dry run answers: a parent that is gone is no read failure.
		e.dryRunReport(t, data)
	})
}

// TestPerNode_DryRunOfTheRestReadFailures — a read of the dry run of the
// rest that fails fails the call with its cause.
func TestPerNode_DryRunOfTheRestReadFailures(t *testing.T) {
	e := newPNEnv(t)
	for _, tc := range []struct {
		name   string
		tables []string
		cause  string
	}{
		{name: "the target project", tables: []string{"projects"}, cause: "loading the target project"},
		{name: "the parent of a unit", tables: []string{"issues"}, cause: "reading the parent of a unit"},
		{name: "the blocking links", tables: []string{"dependencies"}, cause: "walking the blocking links"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			importID := "pdf-" + strings.ReplaceAll(tc.name, " ", "-")
			data := tree(importID, e.p, "", []string{it("a", ""), it("c", `"parent":"a"`)},
				[]string{edge(`"from":"c","to":"a","type":"blocks"`)})
			e.partialOf(t, data, "a")
			c := e.byBytes(data)
			c.Options, c.DryRun = pnOptions(), true
			_, err := failRead(t, e.pool, "remaining units", tc.tables, func() (Outcome, error) { return e.run(c) })
			if err == nil || !strings.Contains(err.Error(), tc.cause) {
				t.Errorf("the dry run answered %v, want the cause %q", err, tc.cause)
			}
		})
	}
}

// TestPerNode_DryRunAgainstAPartialRecord — a dry run of the file of a
// partial record keeps the findings of the check of the file when the
// units left would meet nothing more.
func TestPerNode_DryRunAgainstAPartialRecord(t *testing.T) {
	e := newPNEnv(t)

	t.Run("a finding of the check of the file", func(t *testing.T) {
		target := e.issue(e.p, e.pPrefix, "pda-target", "open")
		data := tree("pda-check", e.p, "", []string{it("a", ""), it("b", `"parent":"a"`)},
			[]string{edge(`"from":"b","toId":` + quote(target) + `,"type":"related"`)})
		e.partialOf(t, data, "a")
		e.deleteIssue(target)
		out, s := e.dryRunReport(t, data)
		if out.Kind != OutcomeRejected || len(s.Errors) == 0 {
			t.Errorf("the dry run past a deleted target: kind %d, findings %v; want the finding of the check",
				out.Kind, findingsAt(s))
		}
	})
}

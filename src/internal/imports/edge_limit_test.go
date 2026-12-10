package imports

// edge_limit_test.go — sk-1207: an import at the published edge limit, and an
// edge write that loses a serialization race.
//
// The race is staged at the database boundary, as in
// projects/patch_retry_test.go: a trigger of the test on dependencies fails
// the inserts of edges from the issues of the test's project with SQLSTATE
// 40001 while a sequence (non-transactional, so a rollback does not reset
// it) stays within a bound, and lets the later ones through.

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"skein-api/internal/errcode"
)

// denseEdges are n edges among keys k000…k(items-1), every edge from a later
// key to an earlier one (no cycle), cycling the four edge types of a pair
// before moving to the next pair.
func denseEdges(items, n int) []string {
	types := []string{"blocks", "related", "waits-for", "discovered-from"}
	out := make([]string, 0, n)
	for from := 1; from < items && len(out) < n; from++ {
		for to := 0; to < from && len(out) < n; to++ {
			for _, ty := range types {
				if len(out) == n {
					break
				}
				out = append(out, edge(fmt.Sprintf(`"from":"k%03d","to":"k%03d","type":%q`, from, to, ty)))
			}
		}
	}
	return out
}

// denseItems are items k000…k(n-1), the ones from k004 on children of
// k000…k003: two levels.
func denseItems(n int) []string {
	out := make([]string, n)
	for i := range out {
		parent := ""
		if i >= 4 {
			parent = fmt.Sprintf(`"parent":"k%03d"`, i%4)
		}
		out[i] = it(fmt.Sprintf("k%03d", i), parent)
	}
	return out
}

// TestExecutor_EdgeLimit — an atomic import at the published edge limit
// (MaxEdges) among few items is written whole.
func TestExecutor_EdgeLimit(t *testing.T) {
	e := newXEnv(t)
	data := tree("x1207", e.p, "", denseItems(40), denseEdges(40, MaxEdges))
	_, res := e.execute(data)
	if res.State != ResultSucceeded {
		t.Fatalf("the import at the edge limit ended %+v, want succeeded", res)
	}
	if n := e.edgesFrom(e.imported("x1207")); n != MaxEdges {
		t.Errorf("the import wrote %d edges, want %d", n, MaxEdges)
	}
}

// TestExecutor_AllLimitsAtOnce — an atomic import of a valid manifest at
// every published limit together: MaxItems items, MaxEdges edges and a file
// of nearly MaxManifestBytes, its bulk in the descriptions, is written whole.
func TestExecutor_AllLimitsAtOnce(t *testing.T) {
	e := newXEnv(t)
	importID := "x1207max"
	edges := denseEdges(MaxItems, MaxEdges)
	bare := len(tree(importID, e.p, "", denseItems(MaxItems), edges))
	// Each item gets a description of pad bytes; the members around it
	// take 17 more.
	pad := (MaxManifestBytes - bare - 4096) / MaxItems
	pad -= len(`,"description":""`)
	items := make([]string, MaxItems)
	for i := range items {
		parent := ""
		if i >= 4 {
			parent = fmt.Sprintf(`"parent":"k%03d",`, i%4)
		}
		items[i] = it(fmt.Sprintf("k%03d", i), parent+`"description":"`+strings.Repeat("d", pad)+`"`)
	}
	data := tree(importID, e.p, "", items, edges)
	if len(data) > MaxManifestBytes || len(data) < MaxManifestBytes-8192 {
		t.Fatalf("the fixture is %d bytes, want just under %d", len(data), MaxManifestBytes)
	}
	_, res := e.execute(data)
	if res.State != ResultSucceeded {
		t.Fatalf("the import at every limit ended %+v, want succeeded", res)
	}
	ids := e.imported(importID)
	if len(ids) != MaxItems {
		t.Fatalf("the import created %d issues, want %d", len(ids), MaxItems)
	}
	if n := e.edgesFrom(ids); n != MaxEdges {
		t.Errorf("the import wrote %d edges, want %d", n, MaxEdges)
	}
}

// failEdgeInserts makes the inserts of edges from the issues of project fail
// with SQLSTATE 40001 while the count of the inserts tried stays within
// bound.
func (e *xEnv) failEdgeInserts(project uuid.UUID, bound int) {
	e.t.Helper()
	e.failEdgeInsertsOf(project, "", bound)
}

// failEdgeInsertsOf is failEdgeInserts for the edges of type edgeType only
// (every type when it is empty).
func (e *xEnv) failEdgeInsertsOf(project uuid.UUID, edgeType string, bound int) {
	e.t.Helper()
	var prefix string
	if err := e.pool.QueryRow(context.Background(), `SELECT id_prefix FROM projects WHERE id = $1`, project).
		Scan(&prefix); err != nil {
		e.t.Fatal(err)
	}
	typeFilter := ""
	if edgeType != "" {
		typeFilter = fmt.Sprintf(" AND NEW.type = '%s'", edgeType)
	}
	tag := "imp_edge_race_" + strings.ReplaceAll(uuid.NewString()[:8], "-", "")
	for _, ddl := range []string{
		`CREATE SEQUENCE ` + tag,
		fmt.Sprintf(`CREATE FUNCTION %s() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF nextval('%s') <= %d THEN
    RAISE EXCEPTION 'injected serialization failure' USING ERRCODE = '40001';
  END IF;
  RETURN NEW;
END $$`, tag, tag, bound),
		fmt.Sprintf(`CREATE TRIGGER %s BEFORE INSERT ON dependencies FOR EACH ROW
WHEN (NEW.from_id LIKE '%s-%%'%s)
EXECUTE FUNCTION %s()`, tag, prefix, typeFilter, tag),
	} {
		if _, err := e.pool.Exec(context.Background(), ddl); err != nil {
			e.t.Fatalf("staging the race: %v", err)
		}
	}
	e.t.Cleanup(func() {
		c := context.Background()
		_, _ = e.pool.Exec(c, `DROP TRIGGER IF EXISTS `+tag+` ON dependencies`)
		_, _ = e.pool.Exec(c, `DROP FUNCTION IF EXISTS `+tag+`()`)
		_, _ = e.pool.Exec(c, `DROP SEQUENCE IF EXISTS `+tag)
	})
}

// edgesFrom counts the edges from ids other than parent-child.
func (e *xEnv) edgesFrom(ids []string) int {
	e.t.Helper()
	var n int
	if err := e.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM dependencies WHERE from_id = ANY($1::text[]) AND type <> 'parent-child'`, ids).
		Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

// TestExecutor_EdgeLostRaceIsRetried — sk-1207: an edge insert that loses a
// serialization race ends the attempt of the write transaction, which runs
// again; it is not a finding of the edge. In both modes the import is then
// written whole.
func TestExecutor_EdgeLostRaceIsRetried(t *testing.T) {
	items := []string{it("a", ""), it("b", ""), it("c", "")}
	edges := []string{
		edge(`"from":"b","to":"a","type":"blocks"`),
		edge(`"from":"c","to":"a","type":"related"`),
		edge(`"from":"c","to":"b","type":"waits-for"`),
	}
	for _, mode := range []string{AtomicAll, AtomicPerNode} {
		t.Run(mode, func(t *testing.T) {
			e := newXEnv(t)
			p, _ := e.project("")
			importID := "x1207r-" + mode
			// The first edge insert loses its race.
			e.failEdgeInserts(p, 1)
			c := e.byBytes(tree(importID, p, "", items, edges))
			c.Options = xOptions()
			c.Options.Atomic = mode
			out, err := e.run(c)
			if err != nil {
				t.Fatalf("the import call: %v", err)
			}
			var res ExecutionResult
			if out.Kind == OutcomeAccepted {
				res = e.wait(e.x.Start(e.ctx, out))
			} else {
				res.State = e.lastSnapshot(out.RecordID).State
			}
			if res.State != ResultSucceeded {
				t.Fatalf("the import with a lost edge race ended %+v (%v), want succeeded",
					res, errorCodesOf(e.lastSnapshot(out.RecordID)))
			}
			ids := e.imported(importID)
			if len(ids) != len(items) {
				t.Fatalf("the import created %v, want %d issues", ids, len(items))
			}
			if n := e.edgesFrom(ids); n != len(edges) {
				t.Errorf("the import wrote %d edges, want %d", n, len(edges))
			}
		})
	}
}

// TestExecutor_EdgeRacesExhaustedAreRetryable — sk-1207: when every attempt
// loses its edge race and nothing of the import was committed — an atomic
// import, or a per-node import whose one unit holds the edge — the import
// fails as import_failed with no finding of the edge, the answer says it
// is retryable, and nothing of it is left.
func TestExecutor_EdgeRacesExhaustedAreRetryable(t *testing.T) {
	for _, mode := range []string{AtomicAll, AtomicPerNode} {
		t.Run(mode, func(t *testing.T) {
			e := newXEnv(t)
			e.failEdgeInserts(e.p, 1<<30)
			importID := "x1207x-" + mode
			c := e.byBytes(tree(importID, e.p, "", []string{it("a", ""), it("b", "")},
				[]string{edge(`"from":"b","to":"a","type":"blocks"`)}))
			c.Options = xOptions()
			c.Options.Atomic = mode
			out, err := e.run(c)
			if err != nil || out.Kind != OutcomeAccepted {
				t.Fatalf("the import call: %+v, %v", out, err)
			}
			// The per-node executor ends failed with the finding of its unit
			// and no code of its own; the answer below names the code.
			if res := e.wait(e.x.Start(e.ctx, out)); res.State != ResultFailed {
				t.Fatalf("every edge race lost: the execution ended %+v, want failed", res)
			}
			codes := errorCodesOf(e.lastSnapshot(out.RecordID))
			if len(codes) == 0 || slices.ContainsFunc(codes, func(c string) bool { return c != errcode.ImportFailed.String() }) {
				t.Errorf("the failure has findings %v, want only %s", codes, errcode.ImportFailed)
			}
			again, err := e.intake.Again(e.ctx, Repeat{UserID: e.alice, Project: e.p.String(), ImportID: importID, Window: ResponseWindow})
			if err != nil {
				t.Fatalf("the repeat of the failed import: %v", err)
			}
			pr := e.present(again)
			if !pr.Refused || pr.Code != errcode.ImportFailed || pr.Retryable == nil || !*pr.Retryable {
				t.Errorf("the answer: refused %v, code %s, retryable %v; want import_failed, retryable true",
					pr.Refused, pr.Code, pr.Retryable)
			}
			if ids := e.imported(importID); len(ids) != 0 {
				t.Errorf("the failed import left %v", ids)
			}
		})
	}
}

// TestExecutor_EdgeRacesExhaustedAfterACommittedUnit — sk-1207: a per-node
// import whose later unit keeps losing its edge race after an earlier unit
// committed ends partial: the committed unit stays, the lost unit is
// refused with import_failed, and the summary counts what was written.
func TestExecutor_EdgeRacesExhaustedAfterACommittedUnit(t *testing.T) {
	e := newXEnv(t)
	// Only the related edge, which lies in the unit of the children of n,
	// loses its races; the root unit (a and n) has no edge.
	e.failEdgeInsertsOf(e.p, "related", 1<<30)
	importID := "x1207p"
	c := e.byBytes(tree(importID, e.p, "",
		[]string{it("a", ""), it("n", ""), it("c1", `"parent":"n"`), it("c2", `"parent":"n"`)},
		[]string{edge(`"from":"c2","to":"c1","type":"related"`)}))
	c.Options = xOptions()
	c.Options.Atomic = AtomicPerNode
	out, err := e.run(c)
	if err != nil || out.Kind != OutcomeAccepted {
		t.Fatalf("the import call: %+v, %v", out, err)
	}
	res := e.wait(e.x.Start(e.ctx, out))
	if res.State != ResultPartial {
		t.Fatalf("the import ended %+v, want partial", res)
	}
	s := e.lastSnapshot(out.RecordID)
	if s.Partial == nil || len(s.Partial.Failed) == 0 || s.Partial.Failed[0].Code != errcode.ImportFailed.String() {
		t.Errorf("the partial details %+v, want the lost unit failed with %s", s.Partial, errcode.ImportFailed)
	}
	if ids := e.imported(importID); len(ids) != 2 {
		t.Errorf("the import created %v, want the 2 items of the root unit", ids)
	}
	again, err := e.intake.Again(e.ctx, Repeat{UserID: e.alice, Project: e.p.String(), ImportID: importID, Window: ResponseWindow})
	if err != nil {
		t.Fatalf("the repeat: %v", err)
	}
	pr := e.present(again)
	if pr.Refused || pr.Doc.State != ResultPartial || pr.Doc.Summary.Items != 2 || len(pr.Doc.Summary.Edges) != 0 {
		t.Errorf("the answer: state %s, summary %+v; want partial with the 2 items written and no edge", pr.Doc.State, pr.Doc.Summary)
	}
}

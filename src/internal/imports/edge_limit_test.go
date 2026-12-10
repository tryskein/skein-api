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

// failEdgeInserts makes the inserts of edges from the issues of project fail
// with SQLSTATE 40001 while the count of the inserts tried stays within
// bound.
func (e *xEnv) failEdgeInserts(project uuid.UUID, bound int) {
	e.t.Helper()
	var prefix string
	if err := e.pool.QueryRow(context.Background(), `SELECT id_prefix FROM projects WHERE id = $1`, project).
		Scan(&prefix); err != nil {
		e.t.Fatal(err)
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
WHEN (NEW.from_id LIKE '%s-%%')
EXECUTE FUNCTION %s()`, tag, prefix, tag),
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
// of an atomic import loses its edge race, the import fails as import_failed
// with no finding of the edge, so the failure is retryable, and nothing of
// it is left.
func TestExecutor_EdgeRacesExhaustedAreRetryable(t *testing.T) {
	e := newXEnv(t)
	p, _ := e.project("")
	e.failEdgeInserts(p, 1<<30)
	data := tree("x1207x", p, "", []string{it("a", ""), it("b", "")},
		[]string{edge(`"from":"b","to":"a","type":"blocks"`)})
	out, res := e.execute(data)
	wantFailed(t, "every edge race lost", res, errcode.ImportFailed.String())
	codes := errorCodesOf(e.lastSnapshot(out.RecordID))
	if len(codes) != 1 || codes[0] != errcode.ImportFailed.String() {
		t.Errorf("the failure has findings %v, want only %s", codes, errcode.ImportFailed)
	}
	if !FailureRetryable(codes) {
		t.Errorf("the failure with findings %v is not retryable", codes)
	}
	if ids := e.imported("x1207x"); len(ids) != 0 {
		t.Errorf("the failed import left %v", ids)
	}
}

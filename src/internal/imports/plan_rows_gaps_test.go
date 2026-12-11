package imports

// plan_rows_gaps_test.go — the structure of a record kept in its rows:
// failed writes and reads of it, and stored rows that the structure must
// refuse or carry as they are.

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"skein-api/internal/dependencies"
	"skein-api/internal/errcode"
)

// planGapsManifest has three items (the last closed as a duplicate of an
// existing issue, which keeps a close link of its own), a root parent and
// two edges.
func planGapsManifest() *Manifest {
	return &Manifest{ImportID: "res-import", RootParentID: "X-1",
		Items: []Item{{Index: 0, Key: "a"}, {Index: 1, Key: "b", Parent: "a"},
			{Index: 2, Key: "c", CloseOutcome: "duplicate", CloseTargetID: "X-2"}},
		Edges: []Edge{{Index: 0, From: "a", To: "b", Type: dependencies.DepBlocks},
			{Index: 1, From: "b", ToID: "X-3", Type: dependencies.DepWaitsFor}}}
}

// planGapsRecord is a running record of e whose structure is that of
// planGapsManifest, committed.
func planGapsRecord(e *resultEnv) uuid.UUID {
	e.t.Helper()
	record := e.record(e.p, "running")
	e.inTx(func(tx pgx.Tx) error { return writePlan(context.Background(), tx, record, planGapsManifest(), nil) })
	return record
}

func planGapsCount(t *testing.T, tx *injTx, table string, record uuid.UUID) int {
	t.Helper()
	var n int
	if err := tx.Tx.QueryRow(context.Background(), `SELECT count(*) FROM `+table+` WHERE import_record_id = $1`,
		record).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// TestPlanRowsGaps_WriteFailures — a failed statement of the writing of a
// structure is the answer with its cause, and nothing after it is
// written: no items after the root, no edges after the items.
func TestPlanRowsGaps_WriteFailures(t *testing.T) {
	e := newResultEnv(t)
	ctx := context.Background()
	for _, c := range []struct{ name, sql string }{
		{"the root and the warnings", "UPDATE imports SET root_parent_id"},
		{"the items", "INSERT INTO import_items"},
		{"the edges", "INSERT INTO import_edges"},
	} {
		t.Run(c.name, func(t *testing.T) {
			record := e.record(e.p, "running")
			failure := errors.New("a failure injected into the writing of " + c.name)
			tx, st := injBegin(t, e.pool, injRule{sql: c.sql, err: failure})
			err := writePlan(ctx, tx, record, planGapsManifest(), nil)
			st.wantFired(t)
			if !errors.Is(err, failure) {
				t.Errorf("writePlan with a failure of %s = %v, want that failure", c.name, err)
			}
			if c.sql != "INSERT INTO import_items" && c.sql != "INSERT INTO import_edges" {
				if n := planGapsCount(t, tx, "import_items", record); n != 0 {
					t.Errorf("writePlan with a failure of %s wrote %d items", c.name, n)
				}
			}
			if c.sql != "INSERT INTO import_edges" {
				if n := planGapsCount(t, tx, "import_edges", record); n != 0 {
					t.Errorf("writePlan with a failure of %s wrote %d edges", c.name, n)
				}
			}
		})
	}

	t.Run("the warnings of a pass", func(t *testing.T) {
		record := e.record(e.p, "running")
		failure := errors.New("a failure injected into the warnings of a pass")
		tx, st := injBegin(t, e.pool, injRule{sql: "UPDATE imports SET warnings", err: failure})
		err := writePassWarnings(ctx, tx, record, []Diagnostic{diag(errcode.TargetDeleted.String(), "edges[0]", "a")})
		st.wantFired(t)
		if !errors.Is(err, failure) {
			t.Errorf("writePassWarnings with a failed update = %v, want that failure", err)
		}
	})
}

// TestPlanRowsGaps_ReadFailures — a failed read of a stored structure, at
// a query, at a row or at the end of the rows of each of its parts, is the
// answer of loadPlan with its cause, not a partial plan.
func TestPlanRowsGaps_ReadFailures(t *testing.T) {
	e := newResultEnv(t)
	ctx := context.Background()
	record := planGapsRecord(e)
	e.exec(`INSERT INTO import_unit_contributions (import_record_id, pass_no, unit_index, contribution)
VALUES ($1, 1, 0, '{"failed":[{"index":0,"code":"target_deleted","path":"items[0]"}]}'::jsonb)`, record)
	const (
		items         = "FROM import_items WHERE"
		edges         = "origin = 'edge'"
		closes        = "origin = 'close_target'"
		contributions = "FROM import_unit_contributions"
	)
	for _, c := range []struct {
		name, sql string
		at        injPoint
	}{
		{"the root", "SELECT root_parent_id, warnings FROM imports", injStatement},
		{"the items: the query", items, injStatement},
		{"the items: a row", items, injScan},
		{"the items: the end of the rows", items, injRowsErr},
		{"the edges: the query", edges, injStatement},
		{"the edges: a row", edges, injScan},
		{"the edges: the end of the rows", edges, injRowsErr},
		{"the close links: the query", closes, injStatement},
		{"the close links: a row", closes, injScan},
		{"the close links: the end of the rows", closes, injRowsErr},
		{"the refused units: the query", contributions, injStatement},
		{"the refused units: a row", contributions, injScan},
		{"the refused units: the end of the rows", contributions, injRowsErr},
	} {
		t.Run(c.name, func(t *testing.T) {
			failure := errors.New("a failure injected into the read of " + c.name)
			tx, st := injBegin(t, e.pool, injRule{sql: c.sql, at: c.at, err: failure})
			plan, err := loadPlan(ctx, tx, record, "res-import")
			st.wantFired(t)
			if !errors.Is(err, failure) || plan.Manifest != nil {
				t.Errorf("loadPlan with a failed read of %s = %+v, %v; want that failure and no plan", c.name, plan.Manifest, err)
			}
		})
	}
}

// TestPlanRowsGaps_StoredRows — loadPlan over stored rows: a structure
// with a hole among its items or its edges is refused, an applied item
// without a planned id has no id, a refused close link keeps its code, and
// the paths of the refused units go to their items whatever stray indexes
// a contribution holds.
func TestPlanRowsGaps_StoredRows(t *testing.T) {
	e := newResultEnv(t)
	ctx := context.Background()
	load := func(record uuid.UUID) (recordPlan, error) {
		var (
			plan recordPlan
			err  error
		)
		e.inTx(func(tx pgx.Tx) error {
			plan, err = loadPlan(ctx, tx, record, "res-import")
			return nil
		})
		return plan, err
	}

	t.Run("a hole among the items", func(t *testing.T) {
		record := planGapsRecord(e)
		e.exec(`UPDATE import_items SET item_index = 3 WHERE import_record_id = $1 AND item_index = 2`, record)
		if plan, err := load(record); err == nil || plan.Manifest != nil {
			t.Errorf("loadPlan over items 0, 1, 3 = %+v, %v; want an error", plan.Manifest, err)
		}
	})

	t.Run("a hole among the edges", func(t *testing.T) {
		record := planGapsRecord(e)
		e.exec(`UPDATE import_edges SET position = 2 WHERE import_record_id = $1 AND origin = 'edge' AND position = 1`, record)
		if plan, err := load(record); err == nil || plan.Manifest != nil {
			t.Errorf("loadPlan over edges 0, 2 = %+v, %v; want an error", plan.Manifest, err)
		}
	})

	t.Run("applied items with and without a planned id", func(t *testing.T) {
		record := planGapsRecord(e)
		e.exec(`UPDATE import_items SET state = 'applied', planned_issue_id = NULL WHERE import_record_id = $1 AND item_index = 0`, record)
		e.exec(`UPDATE import_items SET state = 'applied', planned_issue_id = 'X-9' WHERE import_record_id = $1 AND item_index = 1`, record)
		plan, err := load(record)
		if err != nil {
			t.Fatal(err)
		}
		if want := []string{"", "X-9", ""}; len(plan.IssueIDs) != len(want) ||
			plan.IssueIDs[0] != want[0] || plan.IssueIDs[1] != want[1] || plan.IssueIDs[2] != want[2] {
			t.Errorf("the ids of the items %q, want %q", plan.IssueIDs, want)
		}
	})

	t.Run("a refused close link", func(t *testing.T) {
		record := planGapsRecord(e)
		code := errcode.TargetDeleted.String()
		e.exec(`UPDATE import_edges SET state = 'refused', error_code = $2 WHERE import_record_id = $1 AND origin = 'close_target'`,
			record, code)
		plan, err := load(record)
		if err != nil {
			t.Fatal(err)
		}
		if got, ok := plan.Closes[2]; !ok || got != (planLink{State: EdgeRefused, Code: code}) {
			t.Errorf("the close link of item 2: %+v (%v), want refused with %s", got, ok, code)
		}
	})

	t.Run("the paths of the refused units", func(t *testing.T) {
		record := planGapsRecord(e)
		// Indexes -1 and 3 (the number of items) name no item.
		e.exec(`INSERT INTO import_unit_contributions (import_record_id, pass_no, unit_index, contribution) VALUES
($1, 1, 0, '{"failed":[{"index":-1,"code":"target_deleted","path":"before"},{"index":3,"code":"target_deleted","path":"past"},{"index":2,"code":"target_deleted","path":"items[2].closeTargetId"}]}'::jsonb),
($1, 1, 1, '{"failed":[{"index":0,"code":"target_deleted","path":"items[0]"}]}'::jsonb)`, record)
		plan, err := load(record)
		if err != nil {
			t.Fatal(err)
		}
		if want := []string{"items[0]", "", "items[2].closeTargetId"}; len(plan.ItemOrigins) != len(want) ||
			plan.ItemOrigins[0] != want[0] || plan.ItemOrigins[1] != want[1] || plan.ItemOrigins[2] != want[2] {
			t.Errorf("the origins of the items %q, want %q", plan.ItemOrigins, want)
		}
	})
}

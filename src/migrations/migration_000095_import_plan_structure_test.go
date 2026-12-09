package migrations

// migration_000095_import_plan_structure_test.go — the rollback of 000095
// on a database that holds an import with edges: down removes the edge rows
// with their columns (its header says so), and up applies again, so the
// process starts after a rollback and a new deployment.

import (
	"context"
	"testing"

	"github.com/google/uuid"
)

func TestMigration000095_UpDownUpWithAnImport(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	m := m59Migrator(t)
	// Checked steps stop at 95; m59Migrator returns to head in t.Cleanup.
	if err := m.Migrate(95); err != nil {
		t.Fatalf("first up: Migrate(95): %v", err)
	}

	owner := seedUser(t, pool, "m95")
	project, _ := seedProject(t, pool, owner, "m95")
	var record uuid.UUID
	if err := pool.QueryRow(ctx, `
INSERT INTO imports (project_id, import_id, sha256, atomic, dup_check, call_kind, state, created_by,
                     actor_session_id, defaults, finished_at, root_parent_id)
VALUES ($1, 'm95-import', sha256('m95'::bytea), 'all', 'off', 'human', 'succeeded', $2, 'm95-session', '{}'::jsonb, now(), NULL)
RETURNING id`, project, owner).Scan(&record); err != nil {
		t.Fatalf("seed import: %v", err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM imports WHERE id = $1`, record) })
	m59Exec(t, pool, "seed items", `
INSERT INTO import_items (import_record_id, item_index, item_key, parent_key, close_outcome, close_target_key)
VALUES ($1, 0, 'a', NULL, NULL, NULL), ($1, 1, 'b', NULL, 'superseded', 'a')`, record)
	m59Exec(t, pool, "seed edges", `
INSERT INTO import_edges (import_record_id, origin, position, from_key, from_id, to_key, to_id, type)
VALUES ($1, 'edge', 0, 'b', NULL, 'a', NULL, 'related'),
       ($1, 'close_target', 1, 'a', NULL, 'b', NULL, 'supersedes')`, record)

	if err := m.Migrate(94); err != nil {
		t.Fatalf("down: Migrate(94): %v", err)
	}
	if n := m59Count(t, pool, "edge rows after down", `SELECT count(*) FROM import_edges WHERE import_record_id = $1`, record); n != 0 {
		t.Errorf("after down: %d edge rows of the import stay, want none", n)
	}
	if n := m59Count(t, pool, "items after down", `SELECT count(*) FROM import_items WHERE import_record_id = $1`, record); n != 2 {
		t.Errorf("after down: %d item rows, want the 2 states kept", n)
	}
	if n := m59Count(t, pool, "record after down", `SELECT count(*) FROM imports WHERE id = $1`, record); n != 1 {
		t.Errorf("after down: the import record is gone")
	}

	if err := m.Migrate(95); err != nil {
		t.Fatalf("up after down: Migrate(95): %v", err)
	}
	cols := m59Count(t, pool, "columns after up", `
SELECT count(*) FROM information_schema.columns
 WHERE table_name = 'import_edges' AND column_name IN ('from_key', 'from_id', 'to_key', 'to_id', 'type', 'gate')`)
	if cols != 6 {
		t.Errorf("after up again: import_edges has %d of its 6 structure columns", cols)
	}
	m59Exec(t, pool, "write an edge after up again", `
INSERT INTO import_edges (import_record_id, origin, position, from_key, to_key, type)
VALUES ($1, 'edge', 0, 'b', 'a', 'related')`, record)
}

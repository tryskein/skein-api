package migrations

// migration_000095_import_plan_structure_test.go — the rollback of 000095
// on a database that holds imports with edges and held storage charges:
// down removes the edge rows with their columns (its header says so) and
// moves the held charges to the counter of the space, and up applies again
// without charging them twice, so the process starts after a rollback and a
// new deployment.

import (
	"context"
	"testing"

	"github.com/google/uuid"
)

func TestMigration000095_UpDownUpWithAnImport(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	m := m59Migrator(t)
	// The database is at head (95): down to 94 first, then the checked up.
	// m59Migrator returns to head in t.Cleanup.
	if err := m.Migrate(94); err != nil {
		t.Fatalf("first down: Migrate(94): %v", err)
	}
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

	// Two records of one space hold charges not yet moved to its counter;
	// a reservation of a running pass is not a charge.
	var space uuid.UUID
	if err := pool.QueryRow(ctx, `SELECT space_id FROM projects WHERE id = $1`, project).Scan(&space); err != nil {
		t.Fatal(err)
	}
	var second uuid.UUID
	if err := pool.QueryRow(ctx, `
INSERT INTO imports (project_id, import_id, sha256, atomic, dup_check, call_kind, state, created_by,
                     actor_session_id, defaults, finished_at)
VALUES ($1, 'm95-second', sha256('m95b'::bytea), 'all', 'off', 'human', 'succeeded', $2, 'm95-session', '{}'::jsonb, now())
RETURNING id`, project, owner).Scan(&second); err != nil {
		t.Fatalf("seed the second import: %v", err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM imports WHERE id = $1`, second) })
	m59Exec(t, pool, "seed the counter", `
INSERT INTO space_storage_usage (space_id, bytes, updated_at) VALUES ($1, 1000, now())
ON CONFLICT (space_id) DO UPDATE SET bytes = 1000`, space)
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM space_storage_usage WHERE space_id = $1`, space)
	})
	m59Exec(t, pool, "seed the charges", `
INSERT INTO import_storage_reservations (space_id, import_record_id, pass_no, bytes, charged)
VALUES ($1, $2, 1, 30, true), ($1, $3, 1, 12, true), ($1, $3, 2, 7, false)`, space, record, second)
	counter := func(step string) int {
		t.Helper()
		return m59Count(t, pool, step, `SELECT bytes::int FROM space_storage_usage WHERE space_id = $1`, space)
	}

	if err := m.Migrate(94); err != nil {
		t.Fatalf("down: Migrate(94): %v", err)
	}
	if got := counter("counter after down"); got != 1042 {
		t.Errorf("after down: the counter is %d, want 1042 (1000 and the held charges 30 and 12)", got)
	}
	if n := m59Count(t, pool, "reservations after down",
		`SELECT count(*) FROM import_storage_reservations WHERE import_record_id = ANY($1)`, []uuid.UUID{record, second}); n != 1 {
		t.Errorf("after down: %d reservations, want only the one that is not a charge", n)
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
	if got := counter("counter after up again"); got != 1042 {
		t.Errorf("after up again: the counter is %d, want 1042: the charges are not charged twice", got)
	}
	if n := m59Count(t, pool, "charges after up again",
		`SELECT count(*) FROM import_storage_reservations WHERE space_id = $1 AND charged`, space); n != 0 {
		t.Errorf("after up again: %d charges held, want none", n)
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

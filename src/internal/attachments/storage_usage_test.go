package attachments_test

// storage_usage_test.go — sk-674.18 T026, matrix row 112 (K-8). Reference —
// K-8 of the plan, written before the code: the denormalized counter
// space_storage_usage(space_id, bytes) is kept in the transactions of
// Confirm, Delete / DeleteByID and of the deletion cascade, so it always
// equals the sum of the confirmed attachments of the space's projects;
// pending uploads are not counted. The cascade of the product is the
// deletion of a space (spaces/delete.go): its files and its counter go
// together. Another space's counter is never touched.
//
// Since the issue-tree import the counter also carries the result
// snapshots of imports and the renderings of those snapshots (charged by
// the imports package through AdjustStorage), so the invariant reads:
// counter = confirmed attachments + snapshots + renderings of snapshots.
// The test is an external package so that it can drive the import code.

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"skein-api/internal/attachments"
	"skein-api/internal/authz"
	"skein-api/internal/imports"
	"skein-api/internal/spaces"
	"skein-api/internal/testsupport"
)

func TestStorageUsage_EqualsTheConfirmedSum(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	ctx := context.Background()
	store := attachments.NewStore(pool)
	owner, ownerName := testsupport.SeedUser(t, pool, "user")
	actor := attachments.Actor{UserID: owner, Username: ownerName, Role: "human"}
	space := testsupport.SeedSpace(t, pool, owner)
	other := testsupport.SeedSpace(t, pool, owner)

	upload := func(space uuid.UUID, size int64) uuid.UUID {
		t.Helper()
		project, prefix := testsupport.SeedProjectInSpace(t, pool, owner, space, "su")
		issue := testsupport.SeedIssue(t, pool, project, owner, prefix+"-1", "usage", "open", 2)
		id := testsupport.SeedAttachment(t, pool, issue, owner, "pending")
		if _, err := pool.Exec(ctx, `UPDATE attachments SET size_bytes = $2 WHERE id = $1`, id, size); err != nil {
			t.Fatal(err)
		}
		return id
	}
	confirm := func(id uuid.UUID) {
		t.Helper()
		if _, err := store.Confirm(ctx, id, owner, "user", actor); err != nil {
			t.Fatalf("confirm %s: %v", id, err)
		}
	}
	check := func(step string, space uuid.UUID, want int64) {
		t.Helper()
		var counter, sum int64
		if err := pool.QueryRow(ctx, `
SELECT COALESCE((SELECT bytes FROM space_storage_usage WHERE space_id = $1), 0),
       COALESCE((SELECT sum(a.size_bytes) FROM attachments a
                   JOIN issues i ON i.id = a.issue_id JOIN projects p ON p.id = i.project_id
                  WHERE p.space_id = $1 AND a.status = 'ready'), 0)
     + COALESCE((SELECT sum(s.size_bytes) FROM import_result_snapshots s
                   JOIN imports r ON r.id = s.import_record_id JOIN projects p ON p.id = r.project_id
                  WHERE p.space_id = $1), 0)
     + COALESCE((SELECT sum(g.size_bytes) FROM import_renderings g
                   JOIN import_result_snapshots s ON s.id = g.snapshot_id
                   JOIN imports r ON r.id = s.import_record_id JOIN projects p ON p.id = r.project_id
                  WHERE p.space_id = $1), 0)`, space).Scan(&counter, &sum); err != nil {
			t.Fatal(err)
		}
		if counter != sum || counter != want {
			t.Errorf("%s: the counter %d, the stored sum %d, want both %d", step, counter, sum, want)
		}
	}

	elsewhere := upload(other, 7)
	confirm(elsewhere)
	a, b, c := upload(space, 100), upload(space, 250), upload(space, 40)
	pending := upload(space, 999)
	check("pending uploads only", space, 0)
	confirm(a)
	confirm(b)
	confirm(c)
	check("three confirmations over three projects", space, 390)
	confirm(a)
	check("a repeated confirmation", space, 390)

	if _, _, err := store.Delete(ctx, b, owner, "user", actor); err != nil {
		t.Fatalf("delete: %v", err)
	}
	check("Delete of a confirmed file", space, 140)
	var events int
	if err := pool.QueryRow(ctx, `
SELECT count(*) FROM events
 WHERE type = 'attachment.removed' AND entity_type = 'issue' AND payload->>'id' = $1`,
		b.String()).Scan(&events); err != nil {
		t.Fatalf("count attachment removal events: %v", err)
	}
	if events != 1 {
		t.Errorf("deletion of a confirmed attachment emitted %d removal events, want 1", events)
	}
	if err := store.DeleteByID(ctx, pending); err != nil {
		t.Fatalf("delete by id (pending): %v", err)
	}
	check("DeleteByID of a pending upload", space, 140)
	if err := store.DeleteByID(ctx, c); err != nil {
		t.Fatalf("delete by id (ready): %v", err)
	}
	check("DeleteByID of a confirmed file", space, 100)
	check("the other space throughout", other, 7)

	// An import in the space: the snapshot of its pass and a rendering of
	// that snapshot are charged to the same counter.
	importProject, _ := testsupport.SeedProjectInSpace(t, pool, owner, space, "suimp")
	var record uuid.UUID
	if err := pool.QueryRow(ctx, `
INSERT INTO imports (project_id, import_id, sha256, atomic, dup_check, call_kind, state, created_by,
                     actor_session_id, defaults, executor_token)
VALUES ($1, 'usage-import', decode(repeat('ef', 32), 'hex'), 'all', 'off', 'human', 'running', $2,
        'mcp-session-usage', '{}'::jsonb, gen_random_uuid())
RETURNING id`, importProject, owner).Scan(&record); err != nil {
		t.Fatalf("insert an import record: %v", err)
	}
	var snapshot uuid.UUID
	if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if err := (imports.Quota{}).Reserve(ctx, tx, importProject, record, 1, 4096, owner); err != nil {
			return err
		}
		var err error
		snapshot, _, err = imports.RecordSnapshot(ctx, tx, record, importProject, 1, imports.Snapshot{
			Schema: imports.ResultSchema, ImportID: "usage-import", Project: importProject, State: imports.ResultSucceeded,
			Items: []imports.SnapshotItem{{Key: "a"}}, Edges: []imports.SnapshotEdge{},
			Warnings: []imports.SnapshotDiagnostic{}, Errors: []imports.SnapshotDiagnostic{}}, true)
		return err
	}); err != nil {
		t.Fatalf("record the snapshot: %v", err)
	}
	var snapshotBytes int64
	if err := pool.QueryRow(ctx, `SELECT size_bytes FROM import_result_snapshots WHERE id = $1`, snapshot).Scan(&snapshotBytes); err != nil {
		t.Fatal(err)
	}
	check("a snapshot of an import", space, 100+snapshotBytes)
	results := &imports.Results{Pool: pool, LinkTTL: time.Minute}
	tok, err := results.Issue(ctx, imports.ResultSource{SnapshotID: snapshot},
		imports.Reader{UserID: owner, Scope: authz.ForUser(owner)})
	if err != nil {
		t.Fatalf("issue a result token: %v", err)
	}
	var renderingBytes int64
	if err := pool.QueryRow(ctx, `SELECT size_bytes FROM import_renderings WHERE id = $1`, tok.RenderingID).Scan(&renderingBytes); err != nil {
		t.Fatal(err)
	}
	check("a rendering of the snapshot", space, 100+snapshotBytes+renderingBytes)
	check("the other space with an import elsewhere", other, 7)

	// The cascade: deleting the space takes its files and its counter.
	var short, name string
	if err := pool.QueryRow(ctx, `SELECT short_id, name FROM spaces WHERE id = $1`, space).Scan(&short, &name); err != nil {
		t.Fatal(err)
	}
	svc := spaces.NewService(pool, spaces.Options{Creation: spaces.CreationAll})
	if err := svc.Delete(ctx, spaces.Caller{UserID: owner, Username: ownerName,
		Actor: spaces.Actor{UserID: owner, Username: ownerName, Type: "human"}}, short, name); err != nil {
		t.Fatalf("delete the space: %v", err)
	}
	if rows := countRows(t, pool, `SELECT count(*) FROM space_storage_usage WHERE space_id = $1`, space); rows != 0 {
		t.Errorf("the deleted space keeps %d counter rows", rows)
	}
	check("the deleted space", space, 0)
	check("the other space after the cascade", other, 7)
}

func countRows(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

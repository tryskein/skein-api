package attachments_test

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"

	"skein-api/internal/attachments"
	"skein-api/internal/testsupport"
)

// TestQuota_CountsHeldImportCharges: the charge of an import snapshot held
// until it is moved to the counter of the space (a process that stopped
// before moving it) counts in the storage quota of the space: an upload
// that the counter alone would let through is refused.
func TestQuota_CountsHeldImportCharges(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	ctx := context.Background()
	store := attachments.NewStore(pool)
	quota := int64(1000)
	store.SetStorageQuotas(nil, &quota)
	owner, ownerName := testsupport.SeedUser(t, pool, "user")
	space := testsupport.SeedSpace(t, pool, owner)
	project, prefix := testsupport.SeedProjectInSpace(t, pool, owner, space, "qhc")
	issue := testsupport.SeedIssue(t, pool, project, owner, prefix+"-1", "quota", "open", 2)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	exec(`INSERT INTO space_storage_usage (space_id, bytes, updated_at) VALUES ($1, 990, now())`, space)
	var record uuid.UUID
	if err := pool.QueryRow(ctx, `
INSERT INTO imports (project_id, import_id, sha256, atomic, dup_check, call_kind, state, created_by,
                     actor_session_id, defaults, executor_token)
VALUES ($1, 'held-charge', decode(repeat('ab', 32), 'hex'), 'all', 'off', 'human', 'succeeded', $2,
        'mcp-session-held', '{}'::jsonb, gen_random_uuid())
RETURNING id`, project, owner).Scan(&record); err != nil {
		t.Fatalf("insert an import record: %v", err)
	}
	// The record and its reservation go before the project they belong to.
	t.Cleanup(func() {
		if _, err := pool.Exec(context.Background(), `DELETE FROM imports WHERE id = $1`, record); err != nil {
			t.Errorf("removing the import record: %v", err)
		}
	})
	// The held charge brings usage exactly to the quota before the upload.
	exec(`INSERT INTO import_storage_reservations (space_id, import_record_id, pass_no, bytes, charged)
VALUES ($1, $2, 1, 10, true)`, space, record)

	pending := testsupport.SeedAttachment(t, pool, issue, owner, "pending")
	exec(`UPDATE attachments SET size_bytes = 5 WHERE id = $1`, pending)
	_, err := store.Confirm(ctx, pending, owner, "user", attachments.Actor{UserID: owner, Username: ownerName, Role: "human"})
	var over *attachments.ErrStorageQuota
	if !errors.As(err, &over) {
		t.Fatalf("the upload past the quota with a held charge: %v, want the storage quota refusal", err)
	}
	if over.StorageUsedBytes != quota {
		t.Errorf("the refusal shows %d bytes used, want %d (the counter and the held charge)", over.StorageUsedBytes, quota)
	}
}

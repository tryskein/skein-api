package attachments_test

import (
	"context"
	"errors"
	"testing"

	"skein-api/internal/attachments"
	"skein-api/internal/testsupport"
)

// TestQuota_KindsOfSpace: an upload is confirmed while the space is
// strictly below its quota, and a personal space is held to the quota of
// personal spaces, not to that of shared ones.
func TestQuota_KindsOfSpace(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	ctx := context.Background()
	confirm := func(t *testing.T, personal, shared *int64, kind string, used int64) error {
		t.Helper()
		store := attachments.NewStore(pool)
		store.SetStorageQuotas(personal, shared)
		owner, ownerName := testsupport.SeedUser(t, pool, "user")
		space := testsupport.SeedSpaceOfKind(t, pool, owner, kind)
		project, prefix := testsupport.SeedProjectInSpace(t, pool, owner, space, "qks")
		issue := testsupport.SeedIssue(t, pool, project, owner, prefix+"-1", "quota", "open", 2)
		if _, err := pool.Exec(ctx, `INSERT INTO space_storage_usage (space_id, bytes, updated_at) VALUES ($1, $2, now())`,
			space, used); err != nil {
			t.Fatal(err)
		}
		pending := testsupport.SeedAttachment(t, pool, issue, owner, "pending")
		_, err := store.Confirm(ctx, pending, owner, "user", attachments.Actor{UserID: owner, Username: ownerName, Role: "human"})
		return err
	}
	limit := int64(1000)
	var over *attachments.ErrStorageQuota
	t.Run("a shared space below its quota", func(t *testing.T) {
		if err := confirm(t, nil, &limit, "regular", limit-1); err != nil {
			t.Errorf("the upload below the quota: %v", err)
		}
	})
	t.Run("a personal space at the personal quota", func(t *testing.T) {
		if err := confirm(t, &limit, nil, "personal", limit); !errors.As(err, &over) {
			t.Errorf("the upload at the personal quota: %v, want the storage quota refusal", err)
		}
	})
	t.Run("a personal space at the shared quota", func(t *testing.T) {
		if err := confirm(t, nil, &limit, "personal", limit); err != nil {
			t.Errorf("the personal space held to the shared quota: %v", err)
		}
	})
}

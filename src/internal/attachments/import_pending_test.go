package attachments

// import_pending_test.go — matrix row 39 (INV-23): the pending attachment
// an import upload permission issues is confirmed by the import alone. The
// ordinary confirm refuses it, the stale-pending sweep does not list it, and
// the sweep deletes a row only while it is still pending, so a row
// confirmed after the list was read keeps its row and its object.

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

type pendingEnv struct {
	t      *testing.T
	pool   *pgxpool.Pool
	store  *Store
	owner  uuid.UUID
	pid    uuid.UUID
	issue  string
	actor  Actor
	bucket string
}

func newPendingEnv(t *testing.T) *pendingEnv {
	t.Helper()
	pool := newTestPool(t)
	e := &pendingEnv{t: t, pool: pool, store: NewStore(pool), bucket: "skein-attachments"}
	e.owner = seedUser(t, pool)
	var prefix string
	e.pid, prefix = seedProject(t, pool, e.owner)
	e.issue = prefix + "-1"
	seedIssue(t, pool, e.pid, e.owner, e.issue, "test")
	e.actor = Actor{UserID: e.owner, Role: "human"}
	return e
}

// ordinary creates an ordinary pending attachment and returns its id and key.
func (e *pendingEnv) ordinary(name string) (uuid.UUID, string) {
	e.t.Helper()
	id := uuid.Must(uuid.NewV7())
	key := BuildS3Key(e.pid, e.issue, id, name)
	if _, err := e.store.CreatePending(context.Background(), id, e.issue, nil, name, "image/png", 1,
		e.bucket, key, e.owner); err != nil {
		e.t.Fatalf("CreatePending: %v", err)
	}
	return id, key
}

// imported creates the pending attachment of an import upload (path (a))
// the way the permission does: the attachment row with the upload key and
// the upload row that names it.
func (e *pendingEnv) imported() (uuid.UUID, string) {
	e.t.Helper()
	ctx := context.Background()
	uploadID := uuid.New()
	key := ImportKeyPrefix + "up/" + uploadID.String()
	tx, err := e.pool.Begin(ctx)
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	id, err := InsertImportPending(ctx, tx, e.issue, "plan.json", "application/json", 10, e.bucket, key, e.owner)
	if err != nil {
		e.t.Fatalf("InsertImportPending: %v", err)
	}
	digest := uuid.New()
	if _, err := tx.Exec(ctx, `
INSERT INTO import_uploads (id, kind, project_id, attachment_id, created_by, filename, size_bytes,
                            upload_key, descriptor_token_digest, form, form_expires_at)
VALUES ($1, 'attachment', $2, $3, $4, 'plan.json', 10, $5, $6, '{}'::jsonb, now() + interval '15 minutes')`,
		uploadID, e.pid, id, e.owner, key, append(digest[:], digest[:]...)); err != nil {
		e.t.Fatalf("insert upload: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		e.t.Fatal(err)
	}
	return id, key
}

func (e *pendingEnv) backdate(ids ...uuid.UUID) {
	e.t.Helper()
	for _, id := range ids {
		if _, err := e.pool.Exec(context.Background(),
			`UPDATE attachments SET uploaded_at = timestamptz '2001-01-01 00:00:00+00' WHERE id = $1`, id); err != nil {
			e.t.Fatalf("backdate: %v", err)
		}
	}
}

func (e *pendingEnv) status(id uuid.UUID) string {
	e.t.Helper()
	var s string
	err := e.pool.QueryRow(context.Background(), `SELECT status FROM attachments WHERE id = $1`, id).Scan(&s)
	if err != nil {
		return "gone"
	}
	return s
}

// TestImportPending_ConfirmRefusesImportRows — row 39, the ordinary confirm.
func TestImportPending_ConfirmRefusesImportRows(t *testing.T) {
	e := newPendingEnv(t)
	ctx := context.Background()
	imp, _ := e.imported()
	ord, _ := e.ordinary("shot.png")

	if owned, err := e.store.ImportPending(ctx, imp); err != nil || !owned {
		t.Errorf("ImportPending(import row) = %v, %v; want true", owned, err)
	}
	if owned, err := e.store.ImportPending(ctx, ord); err != nil || owned {
		t.Errorf("ImportPending(ordinary row) = %v, %v; want false", owned, err)
	}
	if _, err := e.store.Confirm(ctx, imp, e.owner, "user", e.actor); !errors.Is(err, ErrImportPending) {
		t.Errorf("Confirm(import row) = %v, want attachment_import_pending", err)
	}
	if got := e.status(imp); got != StatusPending {
		t.Errorf("import row after the refused confirm: %s, want pending", got)
	}
	// The ordinary row keeps its contract: pending → ready, then idempotent.
	att, err := e.store.Confirm(ctx, ord, e.owner, "user", e.actor)
	if err != nil || att.Status != StatusReady {
		t.Fatalf("Confirm(ordinary row) = %+v, %v; want ready", att, err)
	}
	if att, err := e.store.Confirm(ctx, ord, e.owner, "user", e.actor); err != nil || att.Status != StatusReady {
		t.Errorf("second Confirm(ordinary row) = %+v, %v; want ready", att, err)
	}
}

// TestImportPending_StaleListSkipsImportRows — row 39, ListStalePending.
func TestImportPending_StaleListSkipsImportRows(t *testing.T) {
	e := newPendingEnv(t)
	imp, _ := e.imported()
	ord, _ := e.ordinary("old.png")
	e.backdate(imp, ord)

	rows, _, _, err := e.store.ListStalePending(context.Background(), time.Hour, 1000)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[uuid.UUID]bool{}
	for _, r := range rows {
		seen[r.ID] = true
	}
	if seen[imp] {
		t.Error("ListStalePending returned the pending attachment of an import upload")
	}
	if !seen[ord] {
		t.Error("ListStalePending missed a stale ordinary pending row")
	}
}

// TestImportPending_SweepDeletesOnlyStillPending — row 39, cleanupTick: a
// row confirmed between the list and the delete keeps its row and object;
// an ordinary stale row goes with its object; an import row is not touched.
func TestImportPending_SweepDeletesOnlyStillPending(t *testing.T) {
	e := newPendingEnv(t)
	ctx := context.Background()
	raced, racedKey := e.ordinary("raced.png")
	stale, staleKey := e.ordinary("stale.png")
	imp, impKey := e.imported()
	e.backdate(raced, stale, imp)

	cleanupListedSeam = func() {
		if _, err := e.store.Confirm(ctx, raced, e.owner, "user", e.actor); err != nil {
			t.Errorf("confirm after the list: %v", err)
		}
	}
	t.Cleanup(func() { cleanupListedSeam = nil })

	mio := &stubS3{}
	cleanupTick(ctx, e.pool, e.store, mio, CleanupConfig{PendingMaxAge: time.Hour, BatchSize: 1000})

	removed := map[string]bool{}
	for _, k := range mio.removed {
		removed[k] = true
	}
	if got := e.status(raced); got != StatusReady {
		t.Errorf("row confirmed after the list: %s, want ready", got)
	}
	if removed[racedKey] {
		t.Error("the object of a row confirmed after the list was removed")
	}
	if got := e.status(stale); got != "gone" {
		t.Errorf("stale ordinary row: %s, want deleted", got)
	}
	if !removed[staleKey] {
		t.Errorf("the object of the stale row was not removed: %v", mio.removed)
	}
	if got := e.status(imp); got != StatusPending {
		t.Errorf("import row: %s, want pending", got)
	}
	if removed[impKey] {
		t.Error("the object of an import upload was removed by the attachment sweep")
	}
}

package attachments

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// failOnTable runs call while table is held, cancels the statement of call
// that waits on it and releases it: that statement fails as a read error
// does, and the rest of call runs against a free table.
func failOnTable(t *testing.T, pool *pgxpool.Pool, table string, call func() error) error {
	t.Helper()
	ctx := context.Background()
	hold, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = hold.Rollback(ctx) }()
	if _, err := hold.Exec(ctx, `LOCK TABLE `+table+` IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatalf("holding %s: %v", table, err)
	}
	done := make(chan error, 1)
	go func() { done <- call() }()
	for deadline := time.Now().Add(30 * time.Second); ; {
		select {
		case err := <-done:
			t.Fatalf("the call answered %v without waiting on %s", err, table)
		default:
		}
		var cancelled int
		if err := pool.QueryRow(ctx, `
SELECT count(*) FILTER (WHERE pg_cancel_backend(pid)) FROM (
  SELECT DISTINCT pid FROM pg_locks WHERE NOT granted AND relation = to_regclass($1)) AS waiting`, table).
			Scan(&cancelled); err != nil {
			t.Fatalf("cancelling the statement waiting on %s: %v", table, err)
		}
		if cancelled > 0 {
			_ = hold.Rollback(ctx)
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no statement waited on %s", table)
		}
		time.Sleep(20 * time.Millisecond)
	}
	select {
	case err := <-done:
		return err
	case <-time.After(60 * time.Second):
		t.Fatalf("the call did not answer after the failure on %s", table)
		return nil
	}
}

func (e *pendingEnv) addedEvents(id uuid.UUID) int {
	e.t.Helper()
	var n int
	if err := e.pool.QueryRow(context.Background(), `
SELECT count(*) FROM events WHERE type = 'attachment.added' AND payload->>'id' = $1`, id.String()).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

// confirmImported runs ConfirmImported for caller in a transaction of its
// own and commits it when the confirmation passes.
func (e *pendingEnv) confirmImported(id uuid.UUID, caller uuid.UUID) error {
	e.t.Helper()
	ctx := context.Background()
	tx, err := e.pool.Begin(ctx)
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	snapshotKey := ImportKeyPrefix + "snap/" + uuid.NewString() + "/" + uuid.NewString()
	if err := e.store.ConfirmImported(ctx, tx, id, snapshotKey, caller, e.actor); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// TestConfirm_FanOutFails — a failed fan-out of attachment.added fails the
// confirmation, although its savepoint leaves the transaction usable: the
// attachment stays pending and no event is written.
func TestConfirm_FanOutFails(t *testing.T) {
	e := newPendingEnv(t)
	id, _ := e.ordinary("a.png")
	err := failOnTable(t, e.pool, "issue_watchers", func() error {
		_, err := e.store.Confirm(context.Background(), id, e.owner, "user", e.actor)
		return err
	})
	if err == nil {
		t.Fatal("the confirmation passed with a failed fan-out")
	}
	if s := e.status(id); s != "pending" {
		t.Errorf("the attachment is %s, want pending", s)
	}
	if n := e.addedEvents(id); n != 0 {
		t.Errorf("%d attachment.added events, want none", n)
	}
}

// TestConfirmImported_Refusals — the import confirms its pending
// attachment once, and only for a caller who may write in the project.
func TestConfirmImported_Refusals(t *testing.T) {
	t.Run("confirmed already", func(t *testing.T) {
		e := newPendingEnv(t)
		id, _ := e.imported()
		if err := e.confirmImported(id, e.owner); err != nil {
			t.Fatalf("the first confirmation: %v", err)
		}
		if err := e.confirmImported(id, e.owner); !errors.Is(err, ErrImportAttachmentGone) {
			t.Errorf("the second confirmation: %v, want ErrImportAttachmentGone", err)
		}
	})
	t.Run("a caller without the write right", func(t *testing.T) {
		e := newPendingEnv(t)
		id, _ := e.imported()
		stranger := seedUser(t, e.pool)
		if err := e.confirmImported(id, stranger); err == nil {
			t.Error("a caller outside the project confirmed the attachment")
		}
		if s := e.status(id); s != "pending" {
			t.Errorf("the attachment is %s, want pending", s)
		}
	})
}

// TestCreatePending_IssueCap — an ordinary upload permission for an issue
// that holds HardPerIssueCap ready attachments is refused and writes no
// pending row.
func TestCreatePending_IssueCap(t *testing.T) {
	e := newPendingEnv(t)
	ctx := context.Background()
	if _, err := e.pool.Exec(ctx, `
INSERT INTO attachments (id, issue_id, filename, content_type, size_bytes, s3_bucket, s3_key, status,
                         uploaded_by, uploaded_at, metadata)
SELECT gen_random_uuid(), $1, 'f' || n || '.png', 'image/png', 1, $2, 'cap/' || n, 'ready', $3, now(), '{}'::jsonb
  FROM generate_series(1, $4::int) AS n`, e.issue, e.bucket, e.owner, HardPerIssueCap); err != nil {
		t.Fatal(err)
	}
	id := uuid.Must(uuid.NewV7())
	_, err := e.store.CreatePending(ctx, id, e.issue, nil, "over.png", "image/png", 1, e.bucket,
		BuildS3Key(e.pid, e.issue, id, "over.png"), e.owner)
	var limit *ErrLimitExceeded
	if !errors.As(err, &limit) {
		t.Errorf("CreatePending at the cap: %v, want ErrLimitExceeded", err)
	}
	if s := e.status(id); s != "gone" {
		t.Errorf("the refused upload left a %s row", s)
	}
}

// TestPendingReads_Fail — a failed read of the attachments table is an
// error, not "nothing to delete" or "not an import upload".
func TestPendingReads_Fail(t *testing.T) {
	e := newPendingEnv(t)
	ctx := context.Background()
	id, _ := e.ordinary("a.png")
	t.Run("DeleteStalePending", func(t *testing.T) {
		var deleted bool
		err := failOnTable(t, e.pool, "attachments", func() error {
			var err error
			_, deleted, err = e.store.DeleteStalePending(ctx, id)
			return err
		})
		if err == nil || deleted {
			t.Errorf("the failed delete answered deleted=%v, %v; want an error", deleted, err)
		}
		if s := e.status(id); s != "pending" {
			t.Errorf("the attachment is %s, want pending", s)
		}
	})
	t.Run("ImportPending", func(t *testing.T) {
		if err := failOnTable(t, e.pool, "attachments", func() error {
			_, err := e.store.ImportPending(ctx, id)
			return err
		}); err == nil {
			t.Error("the failed read answered no error")
		}
	})
}

// TestCleanup_StopsAtAFailedDelete — the sweep of stale pending rows stops
// at the first row whose delete fails: no row after it is deleted and no
// object is removed.
func TestCleanup_StopsAtAFailedDelete(t *testing.T) {
	e := newPendingEnv(t)
	ctx := context.Background()
	a, _ := e.ordinary("a.png")
	b, _ := e.ordinary("b.png")
	e.backdate(a, b)
	hold, err := e.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = hold.Rollback(ctx) }()
	released := make(chan struct{})
	cleanupListedSeam = func() {
		if _, err := hold.Exec(ctx, `LOCK TABLE attachments IN ACCESS EXCLUSIVE MODE`); err != nil {
			t.Errorf("holding attachments: %v", err)
			close(released)
			return
		}
		go func() {
			defer close(released)
			for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
				var cancelled int
				if err := e.pool.QueryRow(ctx, `
SELECT count(*) FILTER (WHERE pg_cancel_backend(pid)) FROM (
  SELECT DISTINCT pid FROM pg_locks WHERE NOT granted AND relation = 'attachments'::regclass) AS waiting`).
					Scan(&cancelled); err != nil {
					t.Errorf("cancelling the delete: %v", err)
					return
				}
				if cancelled > 0 {
					_ = hold.Rollback(ctx)
					return
				}
			}
			t.Error("no delete waited on attachments")
		}()
	}
	t.Cleanup(func() { cleanupListedSeam = nil })
	mio := &stubS3{}
	cleanupTick(ctx, e.pool, e.store, mio, CleanupConfig{PendingMaxAge: time.Hour, BatchSize: 1000})
	<-released
	for _, id := range []uuid.UUID{a, b} {
		if s := e.status(id); s != "pending" {
			t.Errorf("the attachment %s is %s, want pending", id, s)
		}
	}
	if len(mio.removed) != 0 {
		t.Errorf("removed objects %q, want none", mio.removed)
	}
}

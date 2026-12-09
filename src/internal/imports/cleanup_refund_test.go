package imports

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"skein-api/internal/attachments"
	"skein-api/internal/authz"
)

// TestCleanup_RefundOnceUnderTwoSweepers: the removal of an expired failed
// record and the sweep of an idle rendering of its snapshot run at the same
// time on two replicas; the bytes of the rendering are given back once
// (INV-31), by the transaction that removed it.
func TestCleanup_RefundOnceUnderTwoSweepers(t *testing.T) {
	e := newCEnv(t)
	ctx := context.Background()
	results := &Results{Pool: e.pool, LinkTTL: 10 * time.Minute}

	out, res := e.execute(tree("c2-refund", e.p, "", []string{it("a", "")}, nil))
	if res.State != ResultSucceeded {
		t.Fatalf("the import ended %+v", res)
	}
	src := ResultSource{SnapshotID: e.snapshotOf(out.RecordID)}
	tok, err := results.Issue(ctx, src, Reader{UserID: e.alice, Scope: authz.ForUser(e.alice)})
	if err != nil {
		t.Fatal(err)
	}
	var snapBytes, renderBytes int64
	if err := e.pool.QueryRow(ctx, `SELECT size_bytes FROM import_result_snapshots WHERE import_record_id = $1`, out.RecordID).
		Scan(&snapBytes); err != nil {
		t.Fatal(err)
	}
	if err := e.pool.QueryRow(ctx, `SELECT size_bytes FROM import_renderings WHERE id = $1`, tok.RenderingID).
		Scan(&renderBytes); err != nil {
		t.Fatal(err)
	}
	// A margin of other bytes in the space, so a second refund shows
	// instead of being clamped at zero.
	addMargin(t, e.pool, e.p)
	// The record is now an expired failed report, its token expired.
	e.exec(`UPDATE imports SET state = 'failed', finished_at = now() - interval '25 hours' WHERE id = $1`, out.RecordID)
	e.exec(`UPDATE import_result_tokens SET expires_at = now() - interval '1 second' WHERE rendering_id = $1`, tok.RenderingID)
	before := e.usage(e.p)

	// Replica one sweeps the rendering and holds its transaction open.
	sweep, err := e.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sweep.Rollback(ctx) }()
	if n, err := SweepRenderings(ctx, sweep, time.Now()); err != nil || n < 1 {
		t.Fatalf("the rendering sweep removed %d (%v), want the idle rendering", n, err)
	}
	// Replica two removes the failed record meanwhile.
	dropped := make(chan error, 1)
	go func() {
		_, err := e.sweeper.dropFailedRecords(ctx)
		dropped <- err
	}()
	eventually(t, "the removal of the record waits for the swept rendering", func() bool { return e.waitingLocks() > 0 })
	if err := sweep.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-dropped:
		if err != nil {
			t.Fatalf("the removal of the failed record: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the removal of the failed record did not end")
	}

	if n := countOf(t, e.pool, `SELECT count(*) FROM imports WHERE id = $1`, out.RecordID); n != 0 {
		t.Fatal("the expired failed record stayed")
	}
	if got, want := e.usage(e.p), before-snapBytes-renderBytes; got != want {
		t.Errorf("usage %d, want %d: the snapshot (%d) and the rendering (%d) refunded once each",
			got, want, snapBytes, renderBytes)
	}
}

// addMargin adds a margin of 1 MiB to the storage of the space of project,
// so a refund given twice shows instead of being clamped at zero, and takes
// it back when the test ends: the space is shared by the tests.
func addMargin(t *testing.T, pool *pgxpool.Pool, project uuid.UUID) {
	t.Helper()
	ctx := context.Background()
	adjust := func(delta int64) error {
		return pgx.BeginTxFunc(ctx, pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
			return attachments.AdjustStorage(ctx, tx, project, delta)
		})
	}
	if err := adjust(1 << 20); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := adjust(-(1 << 20)); err != nil {
			t.Errorf("taking the margin back: %v", err)
		}
	})
}

// TestCleanup_RenderingWrittenDuringTheRemoval: a rendering of the
// snapshot of an expired failed record is being written while the record
// is removed. The removal waits for it, removes it and gives its bytes
// back with those of the snapshot: no rendering goes with its snapshot by
// the cascade without a refund (INV-31).
func TestCleanup_RenderingWrittenDuringTheRemoval(t *testing.T) {
	e := newCEnv(t)
	ctx := context.Background()
	out, res := e.execute(tree("c12-render", e.p, "", []string{it("a", "")}, nil))
	if res.State != ResultSucceeded {
		t.Fatalf("the import ended %+v", res)
	}
	snapshot := e.snapshotOf(out.RecordID)
	var snapBytes int64
	if err := e.pool.QueryRow(ctx, `SELECT size_bytes FROM import_result_snapshots WHERE id = $1`, snapshot).
		Scan(&snapBytes); err != nil {
		t.Fatal(err)
	}
	addMargin(t, e.pool, e.p)
	e.exec(`UPDATE imports SET state = 'failed', finished_at = now() - interval '25 hours' WHERE id = $1`, out.RecordID)
	before := e.usage(e.p)

	// A rendering is being written: inserted and charged, not committed.
	writer, err := e.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = writer.Rollback(ctx) }()
	var renderBytes int64
	if err := writer.QueryRow(ctx, `
INSERT INTO import_renderings (snapshot_id, digest, document, size_bytes)
SELECT $1, decode(repeat('cd', 32), 'hex'), d, octet_length(d::text) FROM (SELECT '{"r": 1}'::jsonb AS d) x
RETURNING size_bytes`, snapshot).Scan(&renderBytes); err != nil {
		t.Fatal(err)
	}
	if err := attachments.AdjustStorage(ctx, writer, e.p, renderBytes); err != nil {
		t.Fatal(err)
	}

	dropped := make(chan error, 1)
	go func() {
		_, err := e.sweeper.dropFailedRecords(ctx)
		dropped <- err
	}()
	eventually(t, "the removal of the record waits for the rendering being written", func() bool { return e.waitingLocks() > 0 })
	if err := writer.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-dropped:
		if err != nil {
			t.Fatalf("the removal of the failed record: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the removal of the failed record did not end")
	}
	if n := countOf(t, e.pool, `SELECT count(*) FROM imports WHERE id = $1`, out.RecordID); n != 0 {
		t.Fatal("the expired failed record stayed")
	}
	if got, want := e.usage(e.p), before+renderBytes-snapBytes-renderBytes; got != want {
		t.Errorf("usage %d, want %d: the rendering written meanwhile (%d) and the snapshot (%d) given back",
			got, want, renderBytes, snapBytes)
	}
}

// TestCleanup_HeldChargeOfARemovedRecord: an expired failed record whose
// snapshot charge is still held by its reservation (not yet moved to the
// counter) is removed. The removal moves the charge and gives it back, so
// the counter keeps exactly the bytes of the other data of the space, and
// no held charge of the record is left.
func TestCleanup_HeldChargeOfARemovedRecord(t *testing.T) {
	e := newCEnv(t)
	ctx := context.Background()
	out, res := e.execute(tree("c7-held", e.p, "", []string{it("a", "")}, nil))
	if res.State != ResultSucceeded {
		t.Fatalf("the import ended %+v", res)
	}
	var snapBytes int64
	if err := e.pool.QueryRow(ctx, `SELECT size_bytes FROM import_result_snapshots WHERE import_record_id = $1`, out.RecordID).
		Scan(&snapBytes); err != nil {
		t.Fatal(err)
	}
	addMargin(t, e.pool, e.p)
	// The charge of the snapshot goes back to its reservation, as if the
	// move after the commit had not run.
	if err := pgx.BeginTxFunc(ctx, e.pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		if err := attachments.AdjustStorage(ctx, tx, e.p, -snapBytes); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
INSERT INTO import_storage_reservations (space_id, import_record_id, pass_no, bytes, charged)
SELECT p.space_id, $2, 1, $3, true FROM projects p WHERE p.id = $1`, e.p, out.RecordID, snapBytes)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	others := e.usage(e.p)
	if others <= 0 {
		t.Fatalf("the counter holds %d bytes of other data, want some", others)
	}
	e.exec(`UPDATE imports SET state = 'failed', finished_at = now() - interval '25 hours' WHERE id = $1`, out.RecordID)

	if _, err := e.sweeper.dropFailedRecords(ctx); err != nil {
		t.Fatalf("the removal of the failed record: %v", err)
	}
	if n := countOf(t, e.pool, `SELECT count(*) FROM imports WHERE id = $1`, out.RecordID); n != 0 {
		t.Fatal("the expired failed record stayed")
	}
	if got := e.usage(e.p); got != others {
		t.Errorf("usage %d, want %d: the other bytes of the space, the held charge (%d) moved and given back", got, others, snapBytes)
	}
	if n := countOf(t, e.pool, `SELECT count(*) FROM import_storage_reservations WHERE import_record_id = $1`, out.RecordID); n != 0 {
		t.Errorf("%d reservations of the removed record are left", n)
	}
}

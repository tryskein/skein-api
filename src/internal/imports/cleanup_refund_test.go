package imports

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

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
	if err := pgx.BeginTxFunc(ctx, e.pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		return attachments.AdjustStorage(ctx, tx, e.p, 1<<20)
	}); err != nil {
		t.Fatal(err)
	}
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

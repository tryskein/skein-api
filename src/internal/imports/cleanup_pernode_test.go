package imports

// cleanup_pernode_test.go — the passes of the cleaner and the janitor for
// atomic=per-node (matrix row 122): the reservation of a continuation
// whose executor was lost, and the bytes of a path (b) upload of a partial
// import kept for the continuation within R and dropped after it.

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"skein-api/internal/errcode"
)

// spaceUsage is the storage counter of the space of the project.
func (e *pnEnv) spaceUsage(project uuid.UUID) int64 {
	e.t.Helper()
	var n int64
	if err := e.pool.QueryRow(context.Background(), `
SELECT COALESCE((SELECT u.bytes FROM space_storage_usage u JOIN projects p ON p.space_id = u.space_id WHERE p.id = $1), 0)`,
		project).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

func (e *pnEnv) sweep(c *Cleaner) {
	e.t.Helper()
	if err := c.Pass(context.Background()); err != nil {
		e.t.Fatalf("the cleaner pass: %v", err)
	}
}

// TestCleanupPerNode — matrix row 122 (OST-3-8, INV-20, INV-32, SC-021(4–5)).
func TestCleanupPerNode(t *testing.T) {
	e := newPNEnv(t)
	ctx := context.Background()
	cleaner := &Cleaner{Pool: e.pool, Objects: e.mem, PendingMaxAge: time.Hour}

	t.Run("a lost continuation: its reservation goes without a charge, the record ends without a call", func(t *testing.T) {
		first, data, _, _ := e.partialRecord("cpn-lost", false)
		e.sweep(cleaner)
		before := e.spaceUsage(e.p)

		c := e.byBytes(data)
		c.Options = pnOptions()
		out, err := e.run(c)
		if err != nil || out.Kind != OutcomeAccepted || out.PassNo != 2 {
			t.Fatalf("the continuation answered %+v, %v", out, err)
		}
		// Its executor never runs: the lease expires, and only the
		// workers end the pass.
		e.exec(`UPDATE import_leases SET expires_at = clock_timestamp() - interval '1 second' WHERE import_record_id = $1`, out.RecordID)
		ended, err := JanitorPass(ctx, e.pool)
		if err != nil || !slices.Contains(ended, out.RecordID) {
			t.Fatalf("the janitor ended %v (%v)", ended, err)
		}
		e.sweep(cleaner)

		if s := e.state(first.RecordID); s != RecordPartial {
			t.Errorf("the record is %s after the workers, want partial", s)
		}
		if n := countOf(t, e.pool, `SELECT count(*) FROM import_storage_reservations WHERE import_record_id = $1`, first.RecordID); n != 0 {
			t.Errorf("%d reservations of the record after the cleaner", n)
		}
		var snapshot int64
		if err := e.pool.QueryRow(ctx, `SELECT COALESCE(sum(size_bytes), 0) FROM import_result_snapshots
 WHERE import_record_id = $1 AND pass_no = 2`, first.RecordID).Scan(&snapshot); err != nil {
			t.Fatal(err)
		}
		if got := e.spaceUsage(e.p) - before; got != snapshot {
			t.Errorf("the space was charged %d bytes for the lost pass, want only its snapshot: %d", got, snapshot)
		}
		if n := e.completed(first.RecordID, 2); n != 1 {
			t.Errorf("%d events import.completed of the lost pass, want 1", n)
		}
		if again := e.again("cpn-lost"); e.snap(again.SnapshotID).PassNo != 2 {
			t.Errorf("the repeat does not give the end of the lost pass")
		}
	})

	t.Run("the bytes of a path (b) upload: kept within R, dropped after", func(t *testing.T) {
		first, data, up, pin := e.partialRecord("cpn-bytes", true)
		var uploadKey string
		if err := e.pool.QueryRow(ctx, `SELECT upload_key FROM import_uploads WHERE id = $1`, up).Scan(&uploadKey); err != nil {
			t.Fatal(err)
		}
		e.sweep(cleaner)
		e.sweep(cleaner)
		if !e.mem.has(pin.Key) || countOf(t, e.pool, `SELECT count(*) FROM import_pin_attempts WHERE upload_id = $1 AND state = 'won'`, up) != 1 {
			t.Fatal("the bytes of the partial import were dropped within R")
		}

		e.exec(`UPDATE import_uploads SET pinned_at = pinned_at - interval '25 hours',
		        retry_until = now() - interval '1 second' WHERE id = $1`, up)
		e.sweep(cleaner)
		e.sweep(cleaner)
		if e.mem.has(pin.Key) || e.mem.has(uploadKey) {
			t.Errorf("the bytes are kept past R: copy %v, upload %v", e.mem.has(pin.Key), e.mem.has(uploadKey))
		}
		if n := countOf(t, e.pool, `SELECT count(*) FROM import_uploads WHERE id = $1`, up); n != 1 {
			t.Fatalf("the upload of the partial record was removed")
		}

		if out := e.answer(e.byUpload(up)); out.SnapshotID != first.SnapshotID {
			t.Errorf("the call by the uploadId gave %s, want the stored partial %s", out.SnapshotID, first.SnapshotID)
		}
		e.unchanged("after the bytes are gone", first, "cpn-bytes")

		other, _ := e.pinnedUpload(tree("cpn-bytes", e.p, "", []string{it("z", "")}, nil))
		out, err := e.answerIn(e.ctx, e.intake, e.byUpload(other))
		wantRejected(t, "an upload of another file", out, err, errcode.ImportIDConflict.String())
		e.unchanged("an upload of another file", first, "cpn-bytes")

		again, _ := e.pinnedUpload(data)
		out = e.answer(e.byUpload(again))
		wantState(t, "the continuation by a new upload", e.snap(out.SnapshotID), ResultSucceeded)
	})
}

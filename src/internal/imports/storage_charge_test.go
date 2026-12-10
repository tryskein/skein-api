package imports

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"skein-api/internal/attachments"
)

// TestExecutor_SpaceStorageWrittenDuringThePass: a write of the storage of
// the space that commits while an atomic pass writes (an attachment) does
// not fail the pass: the long transaction holds the charge of its snapshot
// in the reservation of the pass and leaves the counter of the space
// alone, so the pass commits at its first attempt. The charge reaches the
// counter once, after the commit.
func TestExecutor_SpaceStorageWrittenDuringThePass(t *testing.T) {
	e := newXEnv(t)
	ctx := context.Background()
	const attached = 1000
	before := e.usage(e.p)
	writes := 0
	setSeam(t, &allWritesSeam, func(context.Context, uuid.UUID) error {
		writes++
		if writes > 1 {
			return nil
		}
		return pgx.BeginFunc(ctx, e.pool, func(tx pgx.Tx) error {
			return attachments.AdjustStorage(ctx, tx, e.p, attached)
		})
	})
	t.Cleanup(func() {
		_ = pgx.BeginFunc(ctx, e.pool, func(tx pgx.Tx) error {
			return attachments.AdjustStorage(ctx, tx, e.p, -attached)
		})
	})

	out, res := e.execute(tree("x27", e.p, "", []string{it("a", ""), it("b", `"parent":"a"`)}, nil))
	if res.State != ResultSucceeded {
		t.Fatalf("the pass ended %+v", res)
	}
	if writes != 1 {
		t.Errorf("the pass wrote %d times, want once", writes)
	}
	var size int64
	if err := e.pool.QueryRow(ctx, `SELECT size_bytes FROM import_result_snapshots WHERE import_record_id = $1`,
		out.RecordID).Scan(&size); err != nil {
		t.Fatal(err)
	}
	if got, want := e.usage(e.p), before+attached+size; got != want {
		t.Errorf("the space counts %d bytes, want %d (%d attached, a snapshot of %d)", got, want, attached, size)
	}
	if n := countOf(t, e.pool, `SELECT count(*) FROM import_storage_reservations WHERE import_record_id = $1`, out.RecordID); n != 0 {
		t.Errorf("%d reservations of the record left after its charge was moved", n)
	}
	if n, err := SettleCharges(ctx, e.pool, out.RecordID); err != nil || n != 0 {
		t.Errorf("a second move of the charge moved %d (%v), want none", n, err)
	}
	if got, want := e.usage(e.p), before+attached+size; got != want {
		t.Errorf("after a second move the space counts %d bytes, want %d", got, want)
	}
}

// TestSettleCharges_LeftForTheSweep: a charge the executor did not move
// after its commit is moved by the sweep, once; the removal of abandoned
// reservations leaves it alone.
func TestSettleCharges_LeftForTheSweep(t *testing.T) {
	e := newXEnv(t)
	ctx := context.Background()
	const held = 77
	out, res := e.execute(tree("x27-sweep", e.p, "", []string{it("a", "")}, nil))
	if res.State != ResultSucceeded {
		t.Fatalf("the pass ended %+v", res)
	}
	before := e.usage(e.p)
	e.exec(`
INSERT INTO import_storage_reservations (space_id, import_record_id, pass_no, bytes, charged)
SELECT p.space_id, $2, 1, $3, true FROM projects p WHERE p.id = $1`, e.p, out.RecordID, held)
	t.Cleanup(func() {
		_ = pgx.BeginFunc(ctx, e.pool, func(tx pgx.Tx) error {
			return attachments.AdjustStorage(ctx, tx, e.p, -held)
		})
	})

	cleaner := Cleaner{Pool: e.pool}
	if err := cleaner.terms(ctx); err != nil {
		t.Fatal(err)
	}
	if n := countOf(t, e.pool, `SELECT count(*) FROM import_storage_reservations WHERE import_record_id = $1 AND charged`, out.RecordID); n != 1 {
		t.Fatalf("the removal of abandoned reservations took the held charge (%d left)", n)
	}
	if err := cleaner.Pass(ctx); err != nil {
		t.Fatalf("sweep with object storage disabled: %v", err)
	}
	if n := countOf(t, e.pool, `SELECT count(*) FROM import_storage_reservations WHERE import_record_id = $1 AND charged`, out.RecordID); n != 0 {
		t.Fatalf("the sweep left %d held charges for the import, want none", n)
	}
	if got, want := e.usage(e.p), before+held; got != want {
		t.Errorf("the space counts %d bytes, want %d", got, want)
	}
	if n, err := SettleCharges(ctx, e.pool, out.RecordID); err != nil || n != 0 {
		t.Errorf("a second move moved %d (%v), want none", n, err)
	}
}

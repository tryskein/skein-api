package imports

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

// TestJanitor_OneFailingRecordDoesNotHoldTheRest: a record whose end fails
// every time (a contribution it cannot read) is left for the next pass,
// and the record with an expired lease accepted after it still ends in the
// same pass (INV-20).
func TestJanitor_OneFailingRecordDoesNotHoldTheRest(t *testing.T) {
	e := newXEnv(t)
	ctx := context.Background()
	bad := e.accept(tree("j18-bad", e.p, "", []string{it("a", "")}, nil))
	good := e.accept(tree("j18-good", e.p, "", []string{it("a", "")}, nil))
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := e.pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO import_unit_contributions (import_record_id, pass_no, unit_index, contribution)
	      SELECT id, pass_no, 0, '{"created": 5}'::jsonb FROM imports WHERE id = $1`, bad.RecordID)
	t.Cleanup(func() {
		_, _ = e.pool.Exec(context.Background(), `DELETE FROM import_unit_contributions WHERE import_record_id = $1`, bad.RecordID)
		_, _ = JanitorPass(context.Background(), e.pool)
	})
	exec(`UPDATE import_leases SET expires_at = clock_timestamp() - interval '1 second'
	       WHERE import_record_id = ANY($1)`, []uuid.UUID{bad.RecordID, good.RecordID})

	ended, err := JanitorPass(ctx, e.pool)
	if err != nil {
		t.Fatalf("the janitor pass failed: %v", err)
	}
	if slices.Contains(ended, bad.RecordID) {
		t.Errorf("the janitor ended the record it cannot read")
	}
	if !slices.Contains(ended, good.RecordID) {
		t.Errorf("the janitor ended %v, want the record after the failing one", ended)
	}
	if s := e.state(bad.RecordID); s != RecordRunning {
		t.Errorf("the failing record is %s, want running for the next pass", s)
	}
	if s := e.state(good.RecordID); s != RecordFailed {
		t.Errorf("the record after the failing one is %s, want failed", s)
	}
}

// TestJanitor_HeldRecordDoesNotDelayTheRest — INV-20: the janitor ends the
// records it found side by side, each by its own deadline. While the end
// of the first is held past its whole budget, the others are already
// ended, well within the bound of their leases (expiry + leaseEndMargin).
func TestJanitor_HeldRecordDoesNotDelayTheRest(t *testing.T) {
	e := newXEnv(t)
	ctx := context.Background()
	var ids []uuid.UUID
	for _, k := range []string{"j1-held", "j1-b", "j1-c"} {
		ids = append(ids, e.accept(tree(k, e.p, "", []string{it("a", "")}, nil)).RecordID)
	}
	held := ids[0]
	gate := make(chan struct{})
	var once sync.Once
	open := func() { once.Do(func() { close(gate) }) }
	t.Cleanup(func() {
		open()
		_, _ = JanitorPass(context.Background(), e.pool)
	})
	setSeam(t, &terminalizeSeam, func(id uuid.UUID) {
		if id == held {
			<-gate
		}
	})
	var expired time.Time
	if err := e.pool.QueryRow(ctx, `
UPDATE import_leases SET expires_at = clock_timestamp() - interval '1 second'
 WHERE import_record_id = ANY($1) RETURNING expires_at`, ids).Scan(&expired); err != nil {
		t.Fatal(err)
	}

	pass := make(chan error, 1)
	go func() {
		_, err := JanitorPass(ctx, e.pool)
		pass <- err
	}()
	eventually(t, "the records after the held one ended", func() bool {
		return countOf(t, e.pool, `SELECT count(*) FROM imports WHERE id = ANY($1) AND state = 'failed'`, ids[1:]) == 2
	})
	if n := countOf(t, e.pool, `
SELECT count(*) FROM imports
 WHERE id = ANY($1) AND finished_at > $2::timestamptz + ($3::bigint * interval '1 microsecond')`,
		ids[1:], expired, leaseEndMargin.Microseconds()); n != 0 {
		t.Errorf("%d records ended past the expiry of their lease plus the margin", n)
	}
	if s := e.state(held); s != RecordRunning {
		t.Errorf("the held record is %s while its end is held", s)
	}
	open()
	select {
	case <-pass:
	case <-time.After(60 * time.Second):
		t.Fatal("the janitor pass did not end")
	}
}

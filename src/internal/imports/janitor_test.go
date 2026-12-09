package imports

import (
	"context"
	"slices"
	"testing"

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

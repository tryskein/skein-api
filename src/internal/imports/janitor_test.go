package imports

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"skein-api/internal/apikeys"
	"skein-api/internal/issues"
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

// TestJanitor_EndsEveryExpiredRecordWithinItsBound — INV-20: more records
// expire together than one set of the janitor holds, while the pool of the
// process is taken whole — its pass slot held by a pass in its writes, every
// other connection acquired. The janitor, on a connection of its own, ends
// every one of them, and the last end is visible before the deadline of the
// earliest lease (its expiry plus leaseEndMargin), counted from the database.
func TestJanitor_EndsEveryExpiredRecordWithinItsBound(t *testing.T) {
	e := newXEnv(t)
	ctx := context.Background()
	small := boundedPool(t, RecommendedPoolConnections)
	x := NewExecutor(small, issues.NewStore(small), apikeys.New(small), &handClock{})
	held, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	open := func() { once.Do(func() { close(release) }) }
	t.Cleanup(func() {
		open()
		sctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = x.Stop(sctx)
	})
	setSeam(t, &allWritesSeam, func(ctx context.Context, _ uuid.UUID) error {
		closeOnce(held)
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	busy := e.accept(tree("j1-busy", e.p, "", []string{it("a", "")}, nil))
	x.Start(e.ctx, busy)
	waitClosed(t, held, "the pass did not take the pass slot")
	var conns []*pgxpool.Conn
	for small.Stat().AcquiredConns() < small.Config().MaxConns {
		c, err := small.Acquire(ctx)
		if err != nil {
			t.Fatal(err)
		}
		conns = append(conns, c)
	}
	t.Cleanup(func() {
		for _, c := range conns {
			c.Release()
		}
	})

	var ids []uuid.UUID
	for i := range 2*janitorBatch + 3 {
		ids = append(ids, e.accept(tree(fmt.Sprintf("j1-%02d", i), e.p, "", []string{it("a", "")}, nil)).RecordID)
	}
	t.Cleanup(func() { _, _ = JanitorPass(context.Background(), e.pool) })
	var expired time.Time
	if err := e.pool.QueryRow(ctx, `
WITH u AS (UPDATE import_leases SET expires_at = clock_timestamp() - interval '1 second'
            WHERE import_record_id = ANY($1) RETURNING expires_at)
SELECT min(expires_at) FROM u`, ids).Scan(&expired); err != nil {
		t.Fatal(err)
	}

	conn, err := pgx.ConnectConfig(ctx, e.pool.Config().ConnConfig.Copy())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	ended, err := JanitorPass(ctx, conn)
	if err != nil {
		t.Fatalf("the janitor pass: %v", err)
	}
	var visible time.Time
	if err := e.pool.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&visible); err != nil {
		t.Fatal(err)
	}
	if deadline := expired.Add(leaseEndMargin); visible.After(deadline) {
		t.Errorf("the ends were visible at %s, past the deadline of the earliest lease %s", visible, deadline)
	}
	for i, id := range ids {
		if s := e.state(id); s != RecordFailed {
			t.Errorf("record %d of %d is %s after the pass, want failed", i+1, len(ids), s)
		}
		if !slices.Contains(ended, id) {
			t.Errorf("record %d of %d is not among the records the pass ended", i+1, len(ids))
		}
	}
	if s := e.state(busy.RecordID); s != RecordRunning {
		t.Errorf("the record with a live lease is %s, want running", s)
	}
}

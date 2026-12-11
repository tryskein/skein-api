package imports

// janitor_gaps_test.go — the janitor beyond its happy paths: the findings
// an executor left, a set that fails or is replayed, a record whose end
// fails in its last statement, the charge of an end held off the counter,
// the work after the sets, and the own connection of RunJanitor.

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// expireLeases moves the leases of records into the past, the first one
// furthest, so the janitor takes them in this order.
func (e *cEnv) expireLeases(records ...uuid.UUID) {
	e.t.Helper()
	for i, rec := range records {
		e.exec(`UPDATE import_leases SET expires_at = clock_timestamp() - make_interval(secs => $2) WHERE import_record_id = $1`,
			rec, float64(len(records)-i))
	}
}

// clearJanitor ends whatever an earlier test left expired, and, at the end
// of the test, what this one left running.
func (e *cEnv) clearJanitor() {
	e.t.Helper()
	if _, err := JanitorPass(context.Background(), e.pool); err != nil {
		e.t.Fatalf("the janitor pass before the test: %v", err)
	}
	e.t.Cleanup(func() { _, _ = JanitorPass(context.Background(), e.pool) })
}

// TestJanitor_StoredEndErrors: the findings an executor gave up its lease
// with are read back; none stored, or an empty list, is the loss of the
// executor; a document that is not a list of findings is an error.
func TestJanitor_StoredEndErrors(t *testing.T) {
	lost := DiagExecutorLost()
	cases := []struct {
		name     string
		stored   []byte
		wantCode []string
		wantErr  bool
	}{
		{name: "nothing stored", stored: nil, wantCode: []string{lost.Code}},
		{name: "an empty list", stored: []byte(`[]`), wantCode: []string{lost.Code}},
		{name: "a finding", stored: []byte(`[{"code":"import_item_invalid","reason":"bad"}]`), wantCode: []string{"import_item_invalid"}},
		{name: "not a list", stored: []byte(`{"code":"import_item_invalid"}`), wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := storedEndErrors(tc.stored)
			if tc.wantErr {
				if err == nil {
					t.Errorf("storedEndErrors(%s) = %v, want an error", tc.stored, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("storedEndErrors(%s): %v", tc.stored, err)
			}
			codes := make([]string, len(got))
			for i, d := range got {
				codes[i] = d.Code
			}
			if !slices.Equal(codes, tc.wantCode) {
				t.Errorf("storedEndErrors(%s) has the codes %v, want %v", tc.stored, codes, tc.wantCode)
			}
			if tc.stored == nil || string(tc.stored) == "[]" {
				if got[0].Reason != lost.Reason {
					t.Errorf("storedEndErrors(%s) has the reason %q, want the loss of the executor", tc.stored, got[0].Reason)
				}
			}
		})
	}
}

// TestJanitor_UnreadableEndErrorsKeepTheRecord: a record whose stored
// findings cannot be read is not ended; it stays running for the next pass.
func TestJanitor_UnreadableEndErrorsKeepTheRecord(t *testing.T) {
	e := newCEnv(t)
	e.clearJanitor()
	rec := e.accept(tree(fmt.Sprintf("jg-unreadable-%d", time.Now().UnixNano()), e.p, "", []string{it("a", "")}, nil)).RecordID
	e.exec(`UPDATE import_leases SET end_errors = '{"code":"import_item_invalid"}'::jsonb WHERE import_record_id = $1`, rec)
	t.Cleanup(func() {
		_, _ = e.pool.Exec(context.Background(), `UPDATE import_leases SET end_errors = NULL WHERE import_record_id = $1`, rec)
	})
	e.expireLeases(rec)
	ended, err := JanitorPass(context.Background(), e.pool)
	if err != nil {
		t.Fatalf("the janitor pass: %v", err)
	}
	if slices.Contains(ended, rec) {
		t.Error("the janitor ended the record whose findings it cannot read")
	}
	if s := e.state(rec); s != RecordRunning {
		t.Errorf("the record is %s, want running for the next pass", s)
	}
}

// TestJanitor_FailingRecordsDoNotHoldTheNextSet: a whole set of records
// whose end fails is left out of the rest of the pass, so the record
// expired after them is ended by the same pass and the pass ends.
func TestJanitor_FailingRecordsDoNotHoldTheNextSet(t *testing.T) {
	e := newCEnv(t)
	e.clearJanitor()
	stamp := time.Now().UnixNano()
	var records []uuid.UUID
	for i := range janitorBatch {
		records = append(records, e.accept(tree(fmt.Sprintf("jg-fail-%d-%02d", stamp, i), e.p, "", []string{it("a", "")}, nil)).RecordID)
	}
	failing := slices.Clone(records)
	e.exec(`INSERT INTO import_unit_contributions (import_record_id, pass_no, unit_index, contribution)
	        SELECT id, pass_no, 0, '{"created": 5}'::jsonb FROM imports WHERE id = ANY($1)`, failing)
	t.Cleanup(func() {
		_, _ = e.pool.Exec(context.Background(), `DELETE FROM import_unit_contributions WHERE import_record_id = ANY($1)`, failing)
	})
	good := e.accept(tree(fmt.Sprintf("jg-fail-%d-good", stamp), e.p, "", []string{it("a", "")}, nil)).RecordID
	e.expireLeases(append(records, good)...)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	ended, err := JanitorPass(ctx, e.pool)
	if err != nil {
		t.Fatalf("the janitor pass: %v", err)
	}
	if !slices.Contains(ended, good) || e.state(good) != RecordFailed {
		t.Errorf("the record after a set of failing ones is %s (ended %v), want ended failed", e.state(good), ended)
	}
	for i, rec := range failing {
		if s := e.state(rec); s != RecordRunning {
			t.Errorf("failing record %d is %s, want running for the next pass", i+1, s)
		}
	}
}

// TestJanitor_FailedSetIsReported: a set whose own transaction fails is
// answered with the failure of its statement, and its records stay running.
func TestJanitor_FailedSetIsReported(t *testing.T) {
	e := newCEnv(t)
	e.clearJanitor()
	rec := e.accept(tree(fmt.Sprintf("jg-set-%d", time.Now().UnixNano()), e.p, "", []string{it("a", "")}, nil)).RecordID
	e.expireLeases(rec)
	var ended []uuid.UUID
	err := failWhileHeld(t, e.pool, `LOCK TABLE imports IN ACCESS EXCLUSIVE MODE`, nil, func() error {
		var err error
		ended, err = JanitorPass(context.Background(), e.pool)
		return err
	})
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || (pgErr.Code != "57014" && pgErr.Code != "55P03") {
		t.Errorf("the pass whose set failed answered %v; want the failed statement as its cause", err)
	}
	if len(ended) != 0 {
		t.Errorf("the pass whose set failed ended %v, want none", ended)
	}
	if s := e.state(rec); s != RecordRunning {
		t.Errorf("the record of the failed set is %s, want running", s)
	}
}

// TestJanitor_SerializationFailureReplaysTheSet: a record whose end meets a
// serialization failure — a concurrent change of its lease after the set
// read it — is ended by the replay of the whole set in the same pass, and
// every record of the set is reported ended once.
func TestJanitor_SerializationFailureReplaysTheSet(t *testing.T) {
	e := newCEnv(t)
	e.clearJanitor()
	stamp := time.Now().UnixNano()
	first := e.accept(tree(fmt.Sprintf("jg-replay-a-%d", stamp), e.p, "", []string{it("a", "")}, nil)).RecordID
	second := e.accept(tree(fmt.Sprintf("jg-replay-b-%d", stamp), e.p, "", []string{it("a", "")}, nil)).RecordID
	e.expireLeases(first, second)
	var once sync.Once
	changed := false
	setSeam(t, &janitorSetSeam, func(records []uuid.UUID) {
		if !slices.Contains(records, second) {
			return
		}
		once.Do(func() {
			if _, err := e.pool.Exec(context.Background(),
				`UPDATE import_leases SET expires_at = expires_at WHERE import_record_id = $1`, second); err != nil {
				t.Errorf("changing the lease under the set: %v", err)
				return
			}
			changed = true
		})
	})
	ended, err := JanitorPass(context.Background(), e.pool)
	if err != nil {
		t.Fatalf("the janitor pass: %v", err)
	}
	if !changed {
		t.Fatal("the set never took the second record")
	}
	for name, rec := range map[string]uuid.UUID{"first": first, "second": second} {
		n := 0
		for _, id := range ended {
			if id == rec {
				n++
			}
		}
		if n != 1 {
			t.Errorf("the %s record is reported ended %d times, want once", name, n)
		}
		if s := e.state(rec); s != RecordFailed {
			t.Errorf("the %s record is %s after the pass, want failed", name, s)
		}
	}
}

// TestJanitor_FailedEndKeepsTheSetGoing: a record whose end fails in the
// statements of its result is rolled back alone; the record after it in
// the same set is still ended.
func TestJanitor_FailedEndKeepsTheSetGoing(t *testing.T) {
	e := newCEnv(t)
	e.clearJanitor()
	ctx := context.Background()
	stamp := time.Now().UnixNano()
	stuck := e.accept(tree(fmt.Sprintf("jg-end-a-%d", stamp), e.p, "", []string{it("a", "")}, nil)).RecordID
	next := e.accept(tree(fmt.Sprintf("jg-end-b-%d", stamp), e.p, "", []string{it("a", "")}, nil)).RecordID
	e.exec(`INSERT INTO import_storage_reservations (space_id, import_record_id, pass_no, bytes)
	        SELECT p.space_id, i.id, i.pass_no, 1 FROM imports i JOIN projects p ON p.id = i.project_id WHERE i.id = $1
	        ON CONFLICT (import_record_id, pass_no) DO NOTHING`, stuck)
	e.expireLeases(stuck, next)
	// The reservation of the first record is held: releasing it waits past
	// the lock timeout of the janitor, so the end of that record fails.
	hold, err := e.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = hold.Rollback(ctx) }()
	if _, err := hold.Exec(ctx, `SELECT 1 FROM import_storage_reservations
	        WHERE import_record_id = $1 AND pass_no = (SELECT pass_no FROM imports WHERE id = $1) FOR UPDATE`, stuck); err != nil {
		t.Fatal(err)
	}
	ended, err := JanitorPass(ctx, e.pool)
	if err != nil {
		t.Fatalf("the janitor pass: %v", err)
	}
	_ = hold.Rollback(ctx)
	if slices.Contains(ended, stuck) {
		t.Error("the record whose end failed is reported ended")
	}
	if s := e.state(stuck); s != RecordRunning {
		t.Errorf("the record whose end failed is %s, want running", s)
	}
	if !slices.Contains(ended, next) || e.state(next) != RecordFailed {
		t.Errorf("the record after the failed one is %s (ended %v), want ended failed", e.state(next), ended)
	}
}

// TestJanitor_HeldChargeDoesNotWaitForTheCounter: the end of a record does
// not wait for the counter of its space — the charge of its snapshot is
// held — so the end is visible while the counter is held by another
// transaction; the charge moves once the counter is free.
func TestJanitor_HeldChargeDoesNotWaitForTheCounter(t *testing.T) {
	e := newCEnv(t)
	e.clearJanitor()
	ctx := context.Background()
	e.chargeSpaceOf(e.p, 1)
	rec := e.accept(tree(fmt.Sprintf("jg-held-%d", time.Now().UnixNano()), e.p, "", []string{it("a", "")}, nil)).RecordID
	e.expireLeases(rec)
	hold, err := e.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = hold.Rollback(ctx) }()
	if _, err := hold.Exec(ctx, `SELECT 1 FROM space_storage_usage
	        WHERE space_id = (SELECT space_id FROM projects WHERE id = $1) FOR UPDATE`, e.p); err != nil {
		t.Fatal(err)
	}
	type passed struct {
		ended []uuid.UUID
		err   error
	}
	done := make(chan passed, 1)
	go func() {
		ended, err := JanitorPass(ctx, e.pool)
		done <- passed{ended, err}
	}()
	eventually(t, "the end of the record while the counter is held", func() bool { return e.state(rec) == RecordFailed })
	_ = hold.Rollback(ctx)
	select {
	case p := <-done:
		if p.err != nil || !slices.Contains(p.ended, rec) {
			t.Errorf("the janitor pass ended %v (%v), want the record", p.ended, p.err)
		}
	case <-time.After(60 * time.Second):
		t.Fatal("the janitor pass did not end after the counter was freed")
	}
	if n := countOf(t, e.pool, `SELECT count(*) FROM import_storage_reservations WHERE import_record_id = $1 AND charged`, rec); n != 0 {
		t.Errorf("%d charges of the record are still held after the pass", n)
	}
}

// TestJanitor_WorkAfterTheSets: after its sets the pass moves every held
// charge, more than one batch of them, and answers a failure of moving the
// charges or of removing the leases of ended records.
func TestJanitor_WorkAfterTheSets(t *testing.T) {
	e := newCEnv(t)
	e.clearJanitor()
	ctx := context.Background()

	t.Run("more held charges than a batch", func(t *testing.T) {
		rec := e.seedRecord(e.p, fmt.Sprintf("jg-charges-%d", time.Now().UnixNano()), RecordFailed, []byte("c"))
		e.exec(`INSERT INTO import_storage_reservations (space_id, import_record_id, pass_no, bytes, charged)
		        SELECT p.space_id, $1, g, 1, true FROM projects p, generate_series(1, $3::int) AS g WHERE p.id = $2`,
			rec, e.p, cleanupBatch+1)
		if _, err := JanitorPass(ctx, e.pool); err != nil {
			t.Fatalf("the janitor pass: %v", err)
		}
		if n := countOf(t, e.pool, `SELECT count(*) FROM import_storage_reservations WHERE import_record_id = $1`, rec); n != 0 {
			t.Errorf("%d of %d held charges are left after the pass", n, cleanupBatch+1)
		}
	})

	t.Run("moving the held charges fails", func(t *testing.T) {
		err := failWhileHeld(t, e.pool, `LOCK TABLE import_storage_reservations IN ACCESS EXCLUSIVE MODE`, nil,
			func() error { _, err := JanitorPass(ctx, e.pool); return err })
		wantCancelledStatement(t, "the pass whose charges could not move", err)
	})

	t.Run("removing the lease of an ended record fails", func(t *testing.T) {
		rec := e.seedRecord(e.p, fmt.Sprintf("jg-lease-%d", time.Now().UnixNano()), RecordFailed, []byte("l"))
		e.exec(`INSERT INTO import_leases (import_record_id, token, expires_at) VALUES ($1, gen_random_uuid(), now())`, rec)
		err := failWhileHeld(t, e.pool, `SELECT 1 FROM import_leases WHERE import_record_id = $1 FOR UPDATE`, []any{rec},
			func() error { _, err := JanitorPass(ctx, e.pool); return err })
		wantCancelledStatement(t, "the pass whose lease removal failed", err)
		if n := countOf(t, e.pool, `SELECT count(*) FROM import_leases WHERE import_record_id = $1`, rec); n != 1 {
			t.Error("the lease went although its removal failed")
		}
	})
}

// janitorBackends counts the backends of the database named application.
func janitorBackends(t *testing.T, pool *pgxpool.Pool, application string) []int32 {
	t.Helper()
	rows, err := pool.Query(context.Background(),
		`SELECT pid FROM pg_stat_activity WHERE application_name = $1 ORDER BY pid`, application)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var pids []int32
	for rows.Next() {
		var pid int32
		if err := rows.Scan(&pid); err != nil {
			t.Fatal(err)
		}
		pids = append(pids, pid)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return pids
}

// TestRunJanitor_OwnConnection: RunJanitor stops before its first
// connection without one; it opens its connection again after it broke,
// closes it when it stops, and goes on after a refused connection.
func TestRunJanitor_OwnConnection(t *testing.T) {
	e := newCEnv(t)

	t.Run("stopped before its first connection", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		done := make(chan struct{})
		go RunJanitor(ctx, e.pool, done)
		waitClosed(t, done, "the janitor stopped before its first connection did not return")
	})

	t.Run("broken, opened again, closed on stop", func(t *testing.T) {
		app := "jg-janitor-" + uuid.NewString()[:8]
		cfg := e.pool.Config()
		if cfg.ConnConfig.RuntimeParams == nil {
			cfg.ConnConfig.RuntimeParams = map[string]string{}
		}
		cfg.ConnConfig.RuntimeParams["application_name"] = app
		pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(pool.Close)
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go RunJanitor(ctx, pool, done)
		t.Cleanup(func() { cancel(); <-done })
		var first int32
		eventually(t, "the janitor opened its connection", func() bool {
			pids := janitorBackends(t, e.pool, app)
			if len(pids) == 1 {
				first = pids[0]
			}
			return len(pids) == 1
		})
		e.exec(`SELECT pg_terminate_backend($1)`, first)
		eventually(t, "the janitor opened its connection again", func() bool {
			pids := janitorBackends(t, e.pool, app)
			return len(pids) == 1 && pids[0] != first
		})
		cancel()
		waitClosed(t, done, "the janitor did not stop")
		eventually(t, "the janitor closed its connection", func() bool { return len(janitorBackends(t, e.pool, app)) == 0 })
	})

	t.Run("a refused connection is tried again", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ln.Close() })
		accepted := make(chan struct{}, 16)
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				_ = c.Close()
				accepted <- struct{}{}
			}
		}()
		cfg := e.pool.Config()
		cfg.MinConns = 0
		cfg.ConnConfig.Host = "127.0.0.1"
		cfg.ConnConfig.Port = uint16(ln.Addr().(*net.TCPAddr).Port)
		cfg.ConnConfig.TLSConfig = nil
		cfg.ConnConfig.Fallbacks = nil
		refusing, err := pgxpool.NewWithConfig(context.Background(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(refusing.Close)
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go RunJanitor(ctx, refusing, done)
		for i := range 2 {
			select {
			case <-accepted:
			case <-time.After(30 * time.Second):
				cancel()
				<-done
				t.Fatalf("the janitor made %d connection attempts, want 2", i)
			}
		}
		cancel()
		waitClosed(t, done, "the janitor with a refused connection did not stop")
	})
}

package imports

// lease_gaps_test.go — the lease of an execution: failed statements of the
// lease and of the fencing, the pulse without test seams, a failed renewal
// that is tried again, a loss the pulse finds first, a unit fenced before
// the loss, and the check that the record still runs under the token.

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// leaseGapsRecord is a record of e in state with its executor token.
func leaseGapsRecord(t *testing.T, e *resultEnv, state string) (uuid.UUID, uuid.UUID) {
	t.Helper()
	record := e.record(e.p, state)
	var token uuid.UUID
	if err := e.pool.QueryRow(context.Background(), `SELECT executor_token FROM imports WHERE id = $1`, record).
		Scan(&token); err != nil {
		t.Fatal(err)
	}
	return record, token
}

// leaseGapsPulse runs the pulse of l until the test ends; the context of
// the execution it may cancel is returned.
func leaseGapsPulse(t *testing.T, e *resultEnv, l *lease, slots chan struct{}) context.Context {
	t.Helper()
	pulseCtx, stop := context.WithCancel(context.Background())
	execCtx, cancelExec := context.WithCancelCause(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		l.pulse(pulseCtx, e.pool, slots, cancelExec)
	}()
	t.Cleanup(func() {
		stop()
		select {
		case <-done:
		case <-time.After(30 * time.Second):
			t.Error("the pulse did not stop")
		}
	})
	return execCtx
}

func leaseGapsWait(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(30 * time.Second):
		t.Fatalf("%s did not happen", what)
	}
}

// TestLeaseGaps_StatementFailures — a failed write of the lease or of a
// fencing statement is answered with its cause, not as a fenced import and
// not as a lease held.
func TestLeaseGaps_StatementFailures(t *testing.T) {
	e := newResultEnv(t)
	ctx := context.Background()
	record, token := leaseGapsRecord(t, e, "running")
	far := time.Now().Add(time.Hour)

	t.Run("writing the lease", func(t *testing.T) {
		failure := errors.New("a failure injected into the lease")
		tx, st := injBegin(t, e.pool, injRule{sql: "INSERT INTO import_leases", err: failure})
		until, err := startLease(ctx, tx, record, token)
		st.wantFired(t)
		if !errors.Is(err, failure) || !until.IsZero() {
			t.Errorf("startLease with a failed insert = %v, %v; want that failure as its cause", until, err)
		}
	})
	for _, c := range []struct {
		name, sql string
		fence     func(l *lease, tx pgx.Tx) error
	}{
		{"the fence of the pass", "UPDATE imports SET state = $3", func(l *lease, tx pgx.Tx) error {
			return l.fence(ctx, tx, RecordSucceeded)
		}},
		{"the fence of a unit", "UPDATE imports SET state = 'running'", func(l *lease, tx pgx.Tx) error {
			return l.fenceUnit(ctx, tx)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			failure := errors.New("a failure injected into " + c.name)
			tx, st := injBegin(t, e.pool, injRule{sql: c.sql, err: failure})
			err := c.fence(newLease(record, token, far), tx)
			st.wantFired(t)
			if !errors.Is(err, failure) || errors.Is(err, errFenced) {
				t.Errorf("%s with a failed update = %v, want that failure, not errFenced", c.name, err)
			}
		})
	}
	if n := countOf(t, e.pool, `SELECT count(*) FROM imports WHERE id = $1 AND state = 'running'`, record); n != 1 {
		t.Errorf("the record left running after the failed fences: %d", n)
	}
}

// TestLeaseGaps_PulseWithoutSeams — the pulse of a process that set no
// test seam renews the lease.
func TestLeaseGaps_PulseWithoutSeams(t *testing.T) {
	e := newResultEnv(t)
	setSeam(t, &leaseTerm, 3*time.Second)
	setSeam(t, &pulseSeam, nil)
	setSeam(t, &pulseLostSeam, nil)
	record, token := leaseGapsRecord(t, e, "running")
	var until time.Time
	if err := e.pool.QueryRow(context.Background(), `
INSERT INTO import_leases (import_record_id, token, expires_at) VALUES ($1, $2, clock_timestamp() + interval '2 seconds')
RETURNING expires_at`, record, token).Scan(&until); err != nil {
		t.Fatal(err)
	}
	l := newLease(record, token, until)
	execCtx := leaseGapsPulse(t, e, l, make(chan struct{}, 1))
	renewed := make(chan struct{})
	go func() {
		defer close(renewed)
		for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			if l.until().After(until) || execCtx.Err() != nil {
				return
			}
		}
	}()
	leaseGapsWait(t, renewed, "a renewal of the lease")
	if !l.until().After(until) || context.Cause(execCtx) != nil {
		t.Errorf("the pulse confirmed %s (from %s), cause %v; want a later expiry and the execution alive",
			l.until(), until, context.Cause(execCtx))
	}
}

// TestLeaseGaps_FailedRenewalIsTriedAgain — a renewal that fails (here it
// finds no free slot within its beat) is not a lost lease: the next beat
// renews it and the execution goes on.
func TestLeaseGaps_FailedRenewalIsTriedAgain(t *testing.T) {
	e := newResultEnv(t)
	setSeam(t, &leaseTerm, 600*time.Millisecond)
	record, token := leaseGapsRecord(t, e, "running")
	e.exec(`INSERT INTO import_leases (import_record_id, token, expires_at) VALUES ($1, $2, now() + interval '1 hour')`,
		record, token)
	slots := make(chan struct{}, 1)
	third := make(chan struct{})
	var (
		mu    sync.Mutex
		beats int
	)
	setSeam(t, &pulseSeam, func(id uuid.UUID) bool {
		if id != record {
			return true
		}
		mu.Lock()
		defer mu.Unlock()
		beats++
		switch beats {
		case 1:
			slots <- struct{}{} // the renewal of this beat finds no free slot
		case 2:
			<-slots
		case 3:
			close(third) // the second renewal has ended
		}
		return true
	})
	lost := make(chan struct{}, 1)
	setSeam(t, &pulseLostSeam, func(id uuid.UUID, _ bool) {
		if id == record {
			lost <- struct{}{}
		}
	})
	execCtx := leaseGapsPulse(t, e, newLease(record, token, time.Now().Add(time.Hour)), slots)
	select {
	case <-third:
	case <-lost:
		t.Fatalf("the pulse took a failed renewal for a lost lease (cause %v)", context.Cause(execCtx))
	case <-time.After(30 * time.Second):
		t.Fatal("the pulse did not come to its third beat")
	}
	if cause := context.Cause(execCtx); cause != nil {
		t.Errorf("the execution was cancelled with %v after a failed renewal", cause)
	}
}

// TestLeaseGaps_LossFoundByThePulse — once the pulse found the lease lost,
// neither fence reaches the database: both answer errFenced.
func TestLeaseGaps_LossFoundByThePulse(t *testing.T) {
	e := newResultEnv(t)
	ctx := context.Background()
	setSeam(t, &leaseTerm, 600*time.Millisecond)
	setSeam(t, &pulseSeam, nil)
	record, token := leaseGapsRecord(t, e, "running")
	// No lease row: the first renewal finds the lease gone.
	l := newLease(record, token, time.Now().Add(time.Hour))
	found := make(chan bool, 1)
	setSeam(t, &pulseLostSeam, func(id uuid.UUID, fenced bool) {
		if id == record {
			found <- fenced
		}
	})
	execCtx := leaseGapsPulse(t, e, l, make(chan struct{}, 1))
	select {
	case fenced := <-found:
		if fenced {
			t.Errorf("the pulse found the loss of an unfenced pass as fenced")
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the pulse did not find the lease lost")
	}
	if !errors.Is(context.Cause(execCtx), errLeaseLost) {
		t.Errorf("the execution ended with %v, want errLeaseLost", context.Cause(execCtx))
	}
	for _, c := range []struct {
		name  string
		fence func(tx pgx.Tx) error
	}{
		{"the fence of the pass", func(tx pgx.Tx) error { return l.fence(ctx, tx, RecordSucceeded) }},
		{"the fence of a unit", func(tx pgx.Tx) error { return l.fenceUnit(ctx, tx) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			tx, st := injBegin(t, e.pool, injRule{sql: "UPDATE imports", err: errors.New("a fence that reached the database")})
			answered := make(chan error, 1)
			go func() { answered <- c.fence(tx) }()
			select {
			case err := <-answered:
				if !errors.Is(err, errFenced) {
					t.Errorf("%s after the loss = %v, want errFenced", c.name, err)
				}
			case <-time.After(30 * time.Second):
				t.Fatalf("%s after the loss did not answer", c.name)
			}
			if st.fired[0] {
				t.Errorf("%s after the loss ran its statement", c.name)
			}
		})
	}
	if n := countOf(t, e.pool, `SELECT count(*) FROM imports WHERE id = $1 AND state = 'running'`, record); n != 1 {
		t.Errorf("the record left running after the refused fences: %d", n)
	}
}

// TestLeaseGaps_UnitFence — the fence of a unit holds only while the record
// runs under the token, and a unit fenced before the pulse finds the loss
// is not cancelled by it: it commits.
func TestLeaseGaps_UnitFence(t *testing.T) {
	e := newResultEnv(t)
	ctx := context.Background()

	t.Run("a record that no longer runs", func(t *testing.T) {
		record, token := leaseGapsRecord(t, e, RecordSucceeded)
		tx, err := e.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(context.Background()) }()
		if err := newLease(record, token, time.Now().Add(time.Hour)).fenceUnit(ctx, tx); !errors.Is(err, errFenced) {
			t.Errorf("the fence of a unit of an ended record = %v, want errFenced", err)
		}
	})

	t.Run("a unit fenced before the loss", func(t *testing.T) {
		setSeam(t, &leaseTerm, 600*time.Millisecond)
		setSeam(t, &pulseSeam, nil)
		record, token := leaseGapsRecord(t, e, "running")
		l := newLease(record, token, time.Now().Add(time.Hour))
		tx, err := e.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(context.Background()) }()
		if err := l.fenceUnit(ctx, tx); err != nil {
			t.Fatalf("the fence of a unit: %v", err)
		}
		// No lease row: the first renewal after the fence finds the lease
		// lost.
		found := make(chan bool, 1)
		setSeam(t, &pulseLostSeam, func(id uuid.UUID, fenced bool) {
			if id == record {
				found <- fenced
			}
		})
		execCtx := leaseGapsPulse(t, e, l, make(chan struct{}, 1))
		select {
		case fenced := <-found:
			if !fenced {
				t.Errorf("the pulse found the loss after the fence of a unit as unfenced")
			}
		case <-time.After(30 * time.Second):
			t.Fatal("the pulse did not find the lease lost")
		}
		if cause := context.Cause(execCtx); cause != nil {
			t.Errorf("a unit fenced before the loss was cancelled with %v", cause)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Errorf("the commit of the fenced unit: %v", err)
		}
	})
}

// TestLeaseGaps_Running — the check that the record still runs under the
// token answers a failed read with its cause and a changed token with
// errFenced.
func TestLeaseGaps_Running(t *testing.T) {
	e := newResultEnv(t)
	ctx := context.Background()
	record, token := leaseGapsRecord(t, e, "running")
	l := newLease(record, token, time.Now().Add(time.Hour))

	t.Run("a failed read", func(t *testing.T) {
		failure := errors.New("a failure injected into the read of the record")
		tx, st := injBegin(t, e.pool, injRule{sql: "SELECT EXISTS (SELECT 1 FROM imports", err: failure})
		err := l.running(ctx, tx)
		st.wantFired(t)
		if !errors.Is(err, failure) || errors.Is(err, errFenced) {
			t.Errorf("running with a failed read = %v, want that failure, not errFenced", err)
		}
	})
	t.Run("the token of the record", func(t *testing.T) {
		tx, _ := injBegin(t, e.pool)
		if err := l.running(ctx, tx); err != nil {
			t.Errorf("running under the token of the record = %v, want nil", err)
		}
	})
	t.Run("another token", func(t *testing.T) {
		e.exec(`UPDATE imports SET executor_token = gen_random_uuid() WHERE id = $1`, record)
		tx, _ := injBegin(t, e.pool)
		if err := l.running(ctx, tx); !errors.Is(err, errFenced) {
			t.Errorf("running after the token changed = %v, want errFenced", err)
		}
	})
}

package imports

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
)

// TestExecutor_OneEndWithAConcurrentTerminalization: a terminalization
// that locks the record while the atomic pass is writing ends the record
// once, and the pass gives way to it without a deadlock: both take the row
// of the record before the storage of the space, so the pass waits for the
// row, and once the record has ended its next attempt stops at its first
// statement. One end, one snapshot, nothing written by the pass.
func TestExecutor_OneEndWithAConcurrentTerminalization(t *testing.T) {
	e := newXEnv(t)
	data := tree("x8-order", e.p, "", []string{it("a", ""), it("b", `"parent":"a"`)}, nil)
	out := e.accept(data)

	locked, resume := make(chan struct{}), make(chan struct{})
	setSeam(t, &terminalizeSeam, func(id uuid.UUID) {
		if id != out.RecordID {
			return
		}
		closeOnce(locked)
		<-resume
	})
	type ended struct {
		ok  bool
		err error
	}
	terminalized := make(chan ended, 1)
	var once sync.Once
	setSeam(t, &allWritesSeam, func(_ context.Context, id uuid.UUID) error {
		once.Do(func() {
			go func() {
				ok, err := Terminalize(context.Background(), e.pool, id,
					TerminalizeBy{Token: out.ExecutorToken, Errors: []Diagnostic{DiagExecutorLost()}})
				terminalized <- ended{ok, err}
			}()
			<-locked
		})
		return nil
	})

	var attempts atomic.Int32
	setSeam(t, &allAttemptSeam, func(id uuid.UUID) {
		if id == out.RecordID {
			attempts.Add(1)
		}
	})

	ex := e.x.Start(e.ctx, out)
	eventually(t, "the pass waits for the row of the record", func() bool {
		return countOf(t, e.pool, `
SELECT count(*) FROM pg_stat_activity
 WHERE datname = current_database() AND wait_event_type = 'Lock' AND query ILIKE '%imports%'`) > 0
	})
	close(resume)

	select {
	case r := <-terminalized:
		if r.err != nil || !r.ok {
			t.Fatalf("the concurrent terminalization: ended %v, %v", r.ok, r.err)
		}
	case <-time.After(60 * time.Second):
		t.Fatal("the concurrent terminalization did not end")
	}
	if res := e.wait(ex); !res.Lost {
		t.Errorf("the pass ended %+v, want it to give way to the terminalization", res)
	}
	if s := e.state(out.RecordID); s != RecordFailed {
		t.Errorf("the record is %s, want failed", s)
	}
	if n := countOf(t, e.pool, `SELECT count(*) FROM import_leases WHERE import_record_id = $1`, out.RecordID); n != 0 {
		t.Errorf("%d leases of the failed record, want none", n)
	}
	if n := countOf(t, e.pool, `SELECT count(*) FROM import_result_snapshots WHERE import_record_id = $1`, out.RecordID); n != 1 {
		t.Errorf("%d snapshots of the record, want 1", n)
	}
	if ids := e.imported("x8-order"); len(ids) != 0 {
		t.Errorf("the pass wrote %v", ids)
	}
	// The attempt that waited for the row, then one that stopped at its
	// first statement on the ended record.
	if n := attempts.Load(); n != 2 {
		t.Errorf("the pass made %d attempts of its writes, want 2", n)
	}
}

package imports

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

// TestPerNode_StopBetweenUnits — a Stop that comes after a unit committed
// ends the pass before the next unit: the record is ended by its own
// execution, not left running without a lease.
func TestPerNode_StopBetweenUnits(t *testing.T) {
	e := newPNEnv(t)
	data := tree("pn-stop-between", e.p, "", []string{it("a", ""), it("b", `"parent":"a"`)}, nil)
	c := e.byBytes(data)
	c.Options = pnOptions()
	out, err := e.run(c)
	if err != nil || out.Kind != OutcomeAccepted {
		t.Fatalf("the call answered %+v, %v", out, err)
	}
	stopped := make(chan error, 1)
	var once sync.Once
	setSeam(t, &unitCommitSeam, func(uuid.UUID, Unit) {
		once.Do(func() {
			go func() {
				stop, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				stopped <- e.x.Stop(stop)
			}()
			// The executions are cancelled under the lock that marks the
			// executor stopping.
			eventually(t, "the executor stopping", func() bool {
				e.x.mu.Lock()
				defer e.x.mu.Unlock()
				return e.x.stopping
			})
		})
	})
	ex := e.x.Start(e.ctx, out)
	select {
	case err := <-stopped:
		if err != nil {
			t.Fatalf("the stop: %v", err)
		}
	case <-time.After(60 * time.Second):
		t.Fatal("the stop did not end")
	}
	<-ex.Done()
	if s := e.state(out.RecordID); s == RecordRunning {
		t.Errorf("the record stopped between its units is %s, want it ended by its execution", s)
	}
	if n := countOf(t, e.pool, `SELECT count(*) FROM import_items WHERE import_record_id = $1 AND state = 'applied'`, out.RecordID); n != 1 {
		t.Errorf("%d items applied, want the one of the unit before the stop", n)
	}
}

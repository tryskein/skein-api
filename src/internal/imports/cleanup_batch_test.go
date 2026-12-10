package imports

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
)

// TestCleanup_BacklogDrainsInOnePass: a queue longer than a batch is worked
// off within one pass, and a key whose removal keeps failing at the head of
// the queue does not hold the keys after it; it stays queued for the next
// pass.
func TestCleanup_BacklogDrainsInOnePass(t *testing.T) {
	e := newCEnv(t)
	ctx := context.Background()
	stamp := time.Now().UnixNano()
	stuck := fmt.Sprintf("imports/up/backlog-%d-stuck", stamp)
	keys := []string{stuck}
	for i := range 2*cleanupBatch + 5 {
		keys = append(keys, fmt.Sprintf("imports/up/backlog-%d-%03d", stamp, i))
	}
	e.mem.mu.Lock()
	for _, k := range keys {
		e.mem.objs[k] = []byte("x")
	}
	e.mem.mu.Unlock()
	// The stuck key is queued first, the rest after it.
	for i, k := range keys {
		e.exec(`INSERT INTO import_object_sweep (object_key, enqueued_at)
		        VALUES ($1, now() - interval '1 hour' + make_interval(secs => $2))`, k, float64(i)/1000)
	}
	t.Cleanup(func() {
		_, _ = e.pool.Exec(context.Background(), `DELETE FROM import_object_sweep WHERE object_key = $1`, stuck)
	})
	refused := errors.New("the storage refuses this key")
	attempts := 0
	setSeam(t, &removeSeam, func(k string) error {
		if k == stuck {
			attempts++
			return refused
		}
		return nil
	})

	if err := e.sweeper.Pass(ctx); !errors.Is(err, refused) {
		t.Errorf("the pass returned %v, want the storage refusal as its cause", err)
	}
	if attempts != 1 {
		t.Errorf("the pass tried to remove the stuck key %d times, want one", attempts)
	}
	for _, k := range keys[1:] {
		if e.mem.has(k) {
			t.Fatalf("%s is still stored after the pass: the backlog was not worked off", k)
		}
	}
	if n := countOf(t, e.pool, `SELECT count(*) FROM import_object_sweep WHERE object_key = ANY($1)`, keys[1:]); n != 0 {
		t.Errorf("%d keys are still queued after the pass, want none", n)
	}
	if n := countOf(t, e.pool, `SELECT count(*) FROM import_object_sweep WHERE object_key = $1`, stuck); n != 1 {
		t.Errorf("the stuck key is queued %d times, want once for the next pass", n)
	}
}

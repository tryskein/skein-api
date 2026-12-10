package issues

import (
	"context"
	"errors"
	"net/url"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"

	"skein-api/internal/storage"
)

// TestRequireCounterLockPools — the startup check: a main pool without a
// pool of counter-lock connections stops the process; once required, a
// counted create on a main pool nobody attached one to fails and builds
// no pool, while a create without a counter is unaffected.
func TestRequireCounterLockPools(t *testing.T) {
	e := newArbEnv(t)
	locks := newTestPool(t)

	if _, err := RequireCounterLockPools(e.pool); !errors.Is(err, ErrNoCounterLockPool) {
		t.Fatalf("a main pool without a lock pool: %v, want ErrNoCounterLockPool", err)
	}

	attached := newTestPool(t)
	AttachCounterLockPool(attached, locks)
	allow, err := RequireCounterLockPools(attached)
	if err != nil {
		t.Fatalf("a main pool with a lock pool: %v", err)
	}
	t.Cleanup(allow)

	if _, err := e.child(e.store, e.parent); !errors.Is(err, ErrNoCounterLockPool) {
		t.Fatalf("a counted create on an unattached pool: %v, want ErrNoCounterLockPool", err)
	}
	if CounterLockPool(e.pool) != nil {
		t.Fatal("a lock pool was built for an unattached main pool after the check")
	}
	if _, err := e.store.CreateIssue(context.Background(), e.pid, e.prefix, "hash",
		CreateIssueInput{Title: "hash id", Type: "task", Priority: 2}, e.user, e.actor); err != nil {
		t.Fatalf("a create without a counter: %v", err)
	}

	other := NewStore(attached)
	if _, err := e.child(other, e.parent); err != nil {
		t.Fatalf("a counted create on the attached pool: %v", err)
	}
}

// TestCounterLockPool_LazyForTests — without the startup check a main pool
// gets its lock pool on the first counted create: the size of the main
// pool, no idle connection kept, the same pool afterwards.
func TestCounterLockPool_LazyForTests(t *testing.T) {
	e := newArbEnv(t)
	if CounterLockPool(e.pool) != nil {
		t.Fatal("a fresh main pool already has a lock pool")
	}
	if _, err := e.child(e.store, e.parent); err != nil {
		t.Fatalf("the first counted create: %v", err)
	}
	locks := CounterLockPool(e.pool)
	if locks == nil {
		t.Fatal("no lock pool after the first counted create")
	}
	cfg := locks.Config()
	if want := e.pool.Config().MaxConns; cfg.MaxConns != want {
		t.Errorf("lazy lock pool MaxConns = %d, want %d", cfg.MaxConns, want)
	}
	if cfg.MinConns != 0 || cfg.MaxConnIdleTime != lazyLockPoolIdle {
		t.Errorf("lazy lock pool MinConns %d, idle %v; want 0, %v", cfg.MinConns, cfg.MaxConnIdleTime, lazyLockPoolIdle)
	}
	if _, err := e.child(e.store, e.parent); err != nil {
		t.Fatalf("the second counted create: %v", err)
	}
	if CounterLockPool(e.pool) != locks {
		t.Error("the second counted create built another lock pool")
	}
}

// TestCounterLockPool_LazyIgnoresMinIdle — a main pool whose URL asks for
// idle connections (pool_min_idle_conns) gets a lazy lock pool that keeps
// none.
func TestCounterLockPool_LazyIgnoresMinIdle(t *testing.T) {
	e := newArbEnv(t)
	u, err := url.Parse(os.Getenv(testDatabaseURL))
	if err != nil || u.Scheme == "" {
		t.Skipf("%s is not a URL, pool_min_idle_conns cannot be added: %v", testDatabaseURL, err)
	}
	q := u.Query()
	q.Set("pool_min_idle_conns", "2")
	u.RawQuery = q.Encode()
	main, err := pgxpool.New(context.Background(), u.String())
	if err != nil {
		t.Fatalf("the main pool: %v", err)
	}
	t.Cleanup(main.Close)
	if _, err := e.child(NewStore(main), e.parent); err != nil {
		t.Fatalf("a counted create: %v", err)
	}
	locks := CounterLockPool(main)
	if locks == nil {
		t.Fatal("no lock pool after the counted create")
	}
	if got := locks.Config(); got.MinIdleConns != 0 || got.MinConns != 0 {
		t.Errorf("lazy lock pool MinIdleConns %d, MinConns %d; want 0, 0", got.MinIdleConns, got.MinConns)
	}
}

// counterPools builds the pools of the process (storage.NewPool,
// storage.NewCounterLockPool) of size n, attached, and a store on the main
// pool.
func counterPools(t *testing.T, n int32) (main, locks *pgxpool.Pool, store *Store) {
	t.Helper()
	url := os.Getenv(testDatabaseURL)
	ctx := context.Background()
	main, err := storage.NewPool(ctx, url, n)
	if err != nil {
		t.Fatalf("the main pool: %v", err)
	}
	t.Cleanup(main.Close)
	locks, err = storage.NewCounterLockPool(ctx, url, n)
	if err != nil {
		t.Fatalf("the lock pool: %v", err)
	}
	t.Cleanup(locks.Close)
	AttachCounterLockPool(main, locks)
	return main, locks, NewStore(main)
}

// created is the outcome of one counted create.
type created struct {
	id  string
	err error
}

// scenario runs the background operations of a test under one cancellable
// context. Build every pool the operations use and set every seam before
// newScenario: its cleanup, registered last, runs first — it cancels the
// context, runs stops (freeing the seams) and waits for every operation, so
// the seams are restored and the pools closed only after they all ended.
type scenario struct {
	ctx context.Context
	wg  sync.WaitGroup
}

func newScenario(t *testing.T, stops ...func()) *scenario {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	sc := &scenario{ctx: ctx}
	t.Cleanup(func() {
		cancel()
		for _, stop := range stops {
			stop()
		}
		sc.wg.Wait()
	})
	return sc
}

// run runs op in the background under the scenario's context.
func (sc *scenario) run(op func(ctx context.Context)) {
	sc.wg.Add(1)
	go func() {
		defer sc.wg.Done()
		op(sc.ctx)
	}()
}

// create starts a counted create of a child of parent, its outcome sent
// to done.
func (sc *scenario) create(e *arbEnv, store *Store, parent string, done chan<- created) {
	sc.run(func(ctx context.Context) {
		p := parent
		dto, err := store.CreateIssue(ctx, e.pid, e.prefix, "counter",
			CreateIssueInput{Title: "neighbour", Type: "task", Priority: 2, ParentID: &p}, e.user, e.actor)
		if err != nil {
			done <- created{err: err}
			return
		}
		done <- created{id: dto.ID}
	})
}

// segmentScene holds importer A in a segment of the parent's counter (on
// the pool of e) and importer B of the same project, on poolB, in a row
// behind it, waiting for the import lock of the project; release ends A's
// segment.
type segmentScene struct {
	a, b    chan rangeResult
	release chan struct{}
}

func newSegmentScene(t *testing.T, sc *scenario, e *arbEnv, poolB *pgxpool.Pool) segmentScene {
	t.Helper()
	seg := segmentScene{a: make(chan rangeResult, 1), b: make(chan rangeResult, 1), release: make(chan struct{})}
	entered := make(chan struct{})
	sc.run(func(ctx context.Context) {
		r, err := ReserveChildRange(ctx, e.pool, e.pid, e.parent, 5,
			ReserveOptions{Budget: time.Minute, WhileHeld: heldSegment(entered, seg.release)})
		seg.a <- rangeResult{r, err}
	})
	await(t, "A to hold its segment", entered)
	sc.run(func(ctx context.Context) {
		r, err := ReserveChildRange(ctx, poolB, e.pid, e.parent, 5, longHold)
		seg.b <- rangeResult{r, err}
	})
	waitUntil(t, "B waits behind A", func() bool { _, w := advisoryLocksOf(t, e.pool, pName(e.pid), ""); return w == 1 })
	return seg
}

// startCreates starts count counted creates of the parent's counter one at
// a time, each once the one before it waits for K shared (waiting more
// waiters than before it).
func startCreates(t *testing.T, sc *scenario, e *arbEnv, store *Store, done chan<- created, count, waiting int) {
	t.Helper()
	key := ChildCounterKey(e.parent)
	for i := 1; i <= count; i++ {
		sc.create(e, store, e.parent, done)
		waitUntil(t, "a create waits for K shared", func() bool {
			_, w := advisoryLocksOf(t, e.pool, kName(key), "ShareLock")
			return w == waiting+i
		})
	}
}

// TestCounterLockPool_OverflowCreateQueuesBeforeImporter — pools of size
// n = 4 (c(4) = 2 overflow slots): importer A holds the parent's counter,
// importer B of the same project comes in a row after it, n + 1 counted
// creates of that counter arrive. n creates wait for K on lock connections
// without a connection of the main pool; the create past n takes an
// overflow slot and waits for K on a connection of the main pool, queued
// before B. Released, every create gets an id after A's range and before
// B's, each its own.
func TestCounterLockPool_OverflowCreateQueuesBeforeImporter(t *testing.T) {
	e := newArbEnv(t)
	const n = 4
	main, locks, store := counterPools(t, n)
	poolB := newTestPool(t)
	sc := newScenario(t)
	seg := newSegmentScene(t, sc, e, poolB)

	done := make(chan created, n+1)
	startCreates(t, sc, e, store, done, n, 0)
	if got, used := locks.Stat().AcquiredConns(), main.Stat().AcquiredConns(); got != n || used != 0 {
		t.Fatalf("%d creates wait for K on %d lock connections and %d of the main pool; want %d and none",
			n, got, used, n)
	}
	startCreates(t, sc, e, store, done, 1, n)
	if got := main.Stat().AcquiredConns(); got != 1 {
		t.Fatalf("the create past n holds %d connections of the main pool, want 1", got)
	}

	close(seg.release)
	a := await(t, "A", seg.a)
	b := await(t, "B", seg.b)
	if a.err != nil || b.err != nil {
		t.Fatalf("A %v, B %v", a.err, b.err)
	}
	ids := map[string]bool{}
	for i := 0; i <= n; i++ {
		c := await(t, "a create", done)
		if c.err != nil {
			t.Fatalf("a create: %v", c.err)
		}
		if k := suffixOf(t, c.id, "."); k <= a.r.Last || k >= b.r.First || ids[c.id] {
			t.Errorf("a create got %s: want a distinct id between A's range %v and B's %v", c.id, a.r, b.r)
		}
		ids[c.id] = true
	}
}

// TestCounterLockPool_OtherCounterRunsWhileSlotsWait — pools of size
// n = 4: with A holding the parent's counter, n counted creates of it take
// every lock slot and wait for K. A create of another counter (a child of
// another parent) does not wait for them: it takes an overflow slot and
// gets its id while A still holds its segment.
func TestCounterLockPool_OtherCounterRunsWhileSlotsWait(t *testing.T) {
	e := newArbEnv(t)
	const n = 4
	_, locks, store := counterPools(t, n)
	other := e.prefix + "-901"
	seedIssue(t, e.pool, e.pid, e.user, other, "other parent")
	poolB := newTestPool(t)
	sc := newScenario(t)
	seg := newSegmentScene(t, sc, e, poolB)

	done := make(chan created, n)
	startCreates(t, sc, e, store, done, n, 0)
	if got := locks.Stat().AcquiredConns(); got != n {
		t.Fatalf("%d creates wait for K on %d lock connections, want %d", n, got, n)
	}
	otherDone := make(chan created, 1)
	sc.create(e, store, other, otherDone)
	o := await(t, "the create of another counter", otherDone)
	if o.err != nil {
		t.Fatalf("the create of another counter: %v", o.err)
	}
	if _, w := advisoryLocksOf(t, e.pool, kName(ChildCounterKey(e.parent)), "ShareLock"); w != n {
		t.Fatalf("%d creates wait for K of the parent after the other create, want %d still waiting", w, n)
	}

	close(seg.release)
	a := await(t, "A", seg.a)
	for i := 0; i < n; i++ {
		if c := await(t, "a create", done); c.err != nil {
			t.Fatalf("a create: %v", c.err)
		}
	}
	if b := await(t, "B", seg.b); a.err != nil || b.err != nil {
		t.Fatalf("A %v, B %v", a.err, b.err)
	}
}

// TestCounterLockPool_PastOverflowWaitsForSlot — pools of size n = 4: with
// A holding the parent's counter, n + c(4) counted creates take every lock
// slot and every overflow slot; the next one waits for a slot, holding
// neither a lock connection nor a connection of the main pool, and is
// counted as waiting. Released, every create gets a distinct id after A's
// range, the waiting one too.
func TestCounterLockPool_PastOverflowWaitsForSlot(t *testing.T) {
	e := newArbEnv(t)
	const n = 4
	c := overflowCreates(n)
	if c != 2 {
		t.Fatalf("c(%d) = %d, want 2", n, c)
	}
	main, locks, store := counterPools(t, n)
	poolB := newTestPool(t)
	sc := newScenario(t)
	seg := newSegmentScene(t, sc, e, poolB)

	done := make(chan created, n+c+1)
	startCreates(t, sc, e, store, done, n+c, 0)
	sc.create(e, store, e.parent, done)
	waitUntil(t, "the create past n + c waits for a slot", func() bool {
		return gaugeValue(t, "skein_db_counter_lock_pool_waiting_acquires") == 1
	})
	if _, w := advisoryLocksOf(t, e.pool, kName(ChildCounterKey(e.parent)), "ShareLock"); w != n+c {
		t.Fatalf("%d creates wait for K, want %d: the create past n + c got a slot", w, n+c)
	}
	if got, used := locks.Stat().AcquiredConns(), main.Stat().AcquiredConns(); got != n || used != int32(c) {
		t.Fatalf("%d lock connections and %d of the main pool are held, want %d and %d", got, used, n, c)
	}

	close(seg.release)
	a := await(t, "A", seg.a)
	ids := map[string]bool{}
	for i := 0; i < n+c+1; i++ {
		cr := await(t, "a create", done)
		if cr.err != nil {
			t.Fatalf("a create: %v", cr.err)
		}
		if k := suffixOf(t, cr.id, "."); k <= a.r.Last || ids[cr.id] {
			t.Errorf("a create got %s: want a distinct id after A's range %v", cr.id, a.r)
		}
		ids[cr.id] = true
	}
	if b := await(t, "B", seg.b); a.err != nil || b.err != nil {
		t.Fatalf("A %v, B %v", a.err, b.err)
	}
	if got := gaugeValue(t, "skein_db_counter_lock_pool_waiting_acquires"); got != 0 {
		t.Errorf("%v creates are still counted as waiting for a slot", got)
	}
}

// TestCounterLockPool_HolderRunsWhileOverflowWaits — the layout that would
// hold the main pool for good: pools of size n = 4 (one pass connection,
// c(4) = 2). Create L holds K shared on a lock connection and has not yet
// begun its attempt (counterHeldSeam); importer B, reserving on the main
// pool, waits for K exclusively behind it on one connection of the main
// pool; three more creates take the other lock slots and two the overflow
// slots, all queued for K behind B, the two holding connections of the
// main pool. One connection of the main pool is left: L runs its attempt
// on it and ends, B gets its range, and the others their ids after it.
func TestCounterLockPool_HolderRunsWhileOverflowWaits(t *testing.T) {
	e := newArbEnv(t)
	const n = 4
	c := overflowCreates(n)
	main, locks, store := counterPools(t, n)
	key := ChildCounterKey(e.parent)

	held, go1 := make(chan struct{}), make(chan struct{})
	var first atomic.Bool
	prev := counterHeldSeam
	counterHeldSeam = func(ctx context.Context, _ CounterKey, overflow bool) {
		if overflow || !first.CompareAndSwap(false, true) {
			return
		}
		close(held)
		select {
		case <-go1:
		case <-ctx.Done():
		}
	}
	t.Cleanup(func() { counterHeldSeam = prev })
	var once sync.Once
	free := func() { once.Do(func() { close(go1) }) }
	sc := newScenario(t, free)

	lDone := make(chan created, 1)
	sc.create(e, store, e.parent, lDone)
	await(t, "L to hold K", held)
	bDone := make(chan rangeResult, 1)
	sc.run(func(ctx context.Context) {
		r, err := ReserveChildRange(ctx, main, e.pid, e.parent, 5, longHold)
		bDone <- rangeResult{r, err}
	})
	waitUntil(t, "B waits for K behind L", func() bool {
		_, w := advisoryLocksOf(t, e.pool, kName(key), "ExclusiveLock")
		return w == 1
	})
	done := make(chan created, n-1+c)
	startCreates(t, sc, e, store, done, n-1+c, 0)
	if got, used := locks.Stat().AcquiredConns(), main.Stat().AcquiredConns(); got != n || used != int32(1+c) {
		t.Fatalf("%d lock connections and %d of the main pool are held, want %d and %d", got, used, n, 1+c)
	}

	free()
	l := await(t, "L", lDone)
	b := await(t, "B", bDone)
	if l.err != nil || b.err != nil {
		t.Fatalf("L %v, B %v", l.err, b.err)
	}
	if k := suffixOf(t, l.id, "."); k >= b.r.First {
		t.Errorf("L got %s, want an id before B's range %v", l.id, b.r)
	}
	ids := map[string]bool{l.id: true}
	for i := 0; i < n-1+c; i++ {
		cr := await(t, "a create", done)
		if cr.err != nil {
			t.Fatalf("a create: %v", cr.err)
		}
		if k := suffixOf(t, cr.id, "."); k <= b.r.Last || ids[cr.id] {
			t.Errorf("a create got %s: want a distinct id after B's range %v", cr.id, b.r)
		}
		ids[cr.id] = true
	}
}

// gaugeValue reads the gauge name from the default registry.
func gaugeValue(t *testing.T, name string) float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("gathering the metrics: %v", err)
	}
	for _, f := range families {
		if f.GetName() == name {
			return f.GetMetric()[0].GetGauge().GetValue()
		}
	}
	t.Fatalf("no metric %s", name)
	return 0
}

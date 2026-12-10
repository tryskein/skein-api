package issues

import (
	"context"
	"errors"
	"net/url"
	"os"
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

// TestCounterLockPool_WaitsOnlyWhenMainPoolWould — the pools of the process
// (storage.NewPool, storage.NewCounterLockPool) of size n: importer A holds
// the parent's counter, importer B of the same project comes in a row
// after it, n + 1 counted creates of that counter arrive. n creates get a
// lock connection each and wait for K without a connection of the main
// pool; only the create past n waits for a lock connection — as many
// creates as the main pool has connections are then in flight, as many as
// would hold all of them if K were held on the main pool. Released, every
// create gets an id after A's range, each its own, and B its range.
func TestCounterLockPool_WaitsOnlyWhenMainPoolWould(t *testing.T) {
	e := newArbEnv(t)
	const n = 4
	url := os.Getenv(testDatabaseURL)
	ctx := context.Background()
	main, err := storage.NewPool(ctx, url, n)
	if err != nil {
		t.Fatalf("the main pool: %v", err)
	}
	t.Cleanup(main.Close)
	locks, err := storage.NewCounterLockPool(ctx, url, n)
	if err != nil {
		t.Fatalf("the lock pool: %v", err)
	}
	t.Cleanup(locks.Close)
	AttachCounterLockPool(main, locks)
	store := NewStore(main)
	key := ChildCounterKey(e.parent)

	entered, release := make(chan struct{}), make(chan struct{})
	aDone, bDone := make(chan rangeResult, 1), make(chan rangeResult, 1)
	go func() {
		r, err := ReserveChildRange(ctx, e.pool, e.pid, e.parent, 5,
			ReserveOptions{Budget: time.Minute, WhileHeld: heldSegment(entered, release)})
		aDone <- rangeResult{r, err}
	}()
	await(t, "A to hold its segment", entered)
	poolB := newTestPool(t)
	go func() {
		r, err := ReserveChildRange(ctx, poolB, e.pid, e.parent, 5, longHold)
		bDone <- rangeResult{r, err}
	}()
	waitUntil(t, "B waits behind A", func() bool { _, w := advisoryLocksOf(t, e.pool, pName(e.pid), ""); return w == 1 })

	type created struct {
		id  string
		err error
	}
	done := make(chan created, n+1)
	create := func() {
		id, err := e.child(store, e.parent)
		done <- created{id, err}
	}
	for i := 1; i <= n; i++ {
		go create()
		waitUntil(t, "a create waits for K shared", func() bool {
			_, w := advisoryLocksOf(t, e.pool, kName(key), "ShareLock")
			return w == i
		})
		if got := locks.Stat().AcquiredConns(); got != int32(i) {
			t.Fatalf("%d creates wait for K on %d lock connections", i, got)
		}
		if got := main.Stat().AcquiredConns(); got != 0 {
			t.Fatalf("%d creates waiting for K hold %d connections of the main pool, want none", i, got)
		}
	}
	go create()
	waitUntil(t, "the create past n waits for a lock connection", func() bool {
		return gaugeValue(t, "skein_db_counter_lock_pool_waiting_acquires") == 1
	})
	if _, w := advisoryLocksOf(t, e.pool, kName(key), "ShareLock"); w != n {
		t.Fatalf("%d creates wait for K, want %d: the create past n got a lock connection", w, n)
	}

	close(release)
	a := await(t, "A", aDone)
	ids := map[string]bool{}
	for i := 0; i <= n; i++ {
		c := await(t, "a create", done)
		if c.err != nil {
			t.Fatalf("a create: %v", c.err)
		}
		if k := suffixOf(t, c.id, "."); k <= a.r.Last || ids[c.id] {
			t.Errorf("a create got %s: want a distinct id after A's range %v", c.id, a.r)
		}
		ids[c.id] = true
	}
	if b := await(t, "B", bDone); a.err != nil || b.err != nil {
		t.Fatalf("A %v, B %v", a.err, b.err)
	}
	if got := gaugeValue(t, "skein_db_counter_lock_pool_waiting_acquires"); got != 0 {
		t.Errorf("%v acquires of a lock connection are still counted as waiting", got)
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

package issues

// counter_locks.go — the pool of counter-lock connections of a main pool,
// and the slots of the counted creates.
//
// An ordinary create holds the shared lock K of its counter, and the turn C
// of the creates of that counter, for its whole retry loop. On the lock
// path it holds them on a connection of a small pool of its own while
// every attempt runs on a connection of the main pool (withCounterShared):
// a create that waits for K or C holds no connection of the main pool, and
// the attempts run on the main pool as they do without them.
// The lock pool has the size of the main pool, outside its budget, and as
// many lock slots: a create takes a lock connection only with a lock slot,
// so it waits for a connection to connect, not for another create to end.
//
// When every lock slot is taken, a create takes an overflow slot: it holds
// K and C, the turn of the creates of its counter (retry.go), on a
// connection of the main pool and runs all its attempts on that
// connection, as before the lock pool. It waits for K and C holding that
// connection, so the overflow slots are bounded by what the main pool can
// give to waiters for K and C and still run the holder of C: see
// overflowCreates. Past both, a create waits for a slot, within its
// deadline. Slots are taken without a blocking pool call, so which path a
// create takes is decided by the slots alone.
//
// The process attaches the lock pool to its main pool at startup
// (AttachCounterLockPool) and requires it (RequireCounterLockPools): a
// process whose main pool has none does not start, and a counted create on
// any other main pool fails instead of building an extra pool. A main
// pool nobody attached one to — the pools of tests — gets one lazily on its
// first counted create: it keeps no idle connection for long and is closed
// when the main pool is collected.

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
	"weak"

	"github.com/jackc/pgx/v5/pgxpool"

	"skein-api/internal/storage"
)

// ErrNoCounterLockPool — the main pool of the store has no pool of
// counter-lock connections attached, and lazy ones are forbidden.
var ErrNoCounterLockPool = errors.New("no pool of counter-lock connections is attached to the database pool")

// Lazy lock pools (tests) have the size of their main pool, as the pool the
// process opens (storage.NewCounterLockPool); an idle connection is closed
// within a few seconds, so that the pools of finished tests hold none.
const (
	lazyLockPoolIdle        = 2 * time.Second
	lazyLockPoolHealthCheck = time.Second
)

var (
	// counterLockPools maps a main pool to its lock pool. The key is weak,
	// so a lazy entry does not keep the main pool of a finished test alive.
	counterLockPools sync.Map // weak.Pointer[pgxpool.Pool] → *counterLocks
	lazyLockPools    atomic.Bool
	lazyLockPoolsMu  sync.Mutex
)

func init() { lazyLockPools.Store(true) }

// counterLocks is the lock pool of a main pool with the slots of its
// counted creates: lock slots, one per connection of the lock pool, and
// overflow slots (overflowCreates).
type counterLocks struct {
	pool     *pgxpool.Pool
	lock     chan struct{}
	overflow chan struct{}
}

func newCounterLocks(main, locks *pgxpool.Pool) *counterLocks {
	return &counterLocks{pool: locks, lock: make(chan struct{}, locks.Config().MaxConns),
		overflow: make(chan struct{}, overflowCreates(main.Config().MaxConns))}
}

// overflowCreates is how many counted creates of a main pool of mainConns
// connections may wait for K or C on a connection of the main pool: c(n) =
// n − storage.ImportPassConnections(n) − 1, at least 0. Whoever waits for K
// or C on the main pool holds a connection of it: these creates, and the
// importers, whose reservation waits for K on the one connection of their
// pass, at most ImportPassConnections(n) at a time — the bound the executor
// of the imports keeps (imports.PassConnections is the same function). So
// at most n − 1 connections of the main pool wait for K or C, and one is
// left for the attempts of a create that holds K and C on a lock
// connection: without it that create could not end, the creates waiting
// for C and the importer waiting for K exclusively behind it could not be
// granted, and the creates queued behind them would hold the main pool for
// good.
func overflowCreates(mainConns int32) int {
	return max(0, int(mainConns)-storage.ImportPassConnections(mainConns)-1)
}

// AttachCounterLockPool makes locks the pool of counter-lock connections of
// main for every Store built on main. The caller owns locks and closes it
// after main is no longer used.
func AttachCounterLockPool(main, locks *pgxpool.Pool) {
	counterLockPools.Store(weak.Make(main), newCounterLocks(main, locks))
}

// RequireCounterLockPools is the check of the process at startup: main
// must have a pool of counter-lock connections attached, and from then on
// a counted create on a main pool without one fails with
// ErrNoCounterLockPool instead of building one. It returns the function
// that allows lazy pools again (for tests of the startup).
func RequireCounterLockPools(main *pgxpool.Pool) (allow func(), err error) {
	if CounterLockPool(main) == nil {
		return nil, ErrNoCounterLockPool
	}
	lazyLockPools.Store(false)
	return func() { lazyLockPools.Store(true) }, nil
}

// CounterLockPool is the pool of counter-lock connections attached to main,
// or nil.
func CounterLockPool(main *pgxpool.Pool) *pgxpool.Pool {
	if l := counterLocksOf(main); l != nil {
		return l.pool
	}
	return nil
}

func counterLocksOf(main *pgxpool.Pool) *counterLocks {
	if v, ok := counterLockPools.Load(weak.Make(main)); ok {
		return v.(*counterLocks)
	}
	return nil
}

// counterLocks is the lock pool and the slots of the store's main pool,
// built lazily when that is allowed.
func (s *Store) counterLocks(ctx context.Context) (*counterLocks, error) {
	if l := counterLocksOf(s.pool); l != nil {
		return l, nil
	}
	if !lazyLockPools.Load() {
		return nil, ErrNoCounterLockPool
	}
	lazyLockPoolsMu.Lock()
	defer lazyLockPoolsMu.Unlock()
	if l := counterLocksOf(s.pool); l != nil {
		return l, nil
	}
	cfg := s.pool.Config()
	cfg.MinConns = 0
	// The main pool may keep idle connections the URL asks for
	// (pool_min_idle_conns); the lock pool keeps none.
	cfg.MinIdleConns = 0
	cfg.MaxConnIdleTime = lazyLockPoolIdle
	cfg.HealthCheckPeriod = lazyLockPoolHealthCheck
	locks, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	key := weak.Make(s.pool)
	l := newCounterLocks(s.pool, locks)
	counterLockPools.Store(key, l)
	runtime.AddCleanup(s.pool, func(locks *pgxpool.Pool) {
		counterLockPools.Delete(key)
		locks.Close()
	}, locks)
	return l, nil
}

// counterSlot is the slot a counted create runs in; release frees it.
type counterSlot struct {
	slots    chan struct{}
	overflow bool
}

func (c counterSlot) release() { <-c.slots }

// take takes a slot: a lock slot when one is free, else an overflow slot
// when one is free, else the first of the two to be freed, within ctx. The
// creates waiting for a slot are counted in
// skein_db_counter_lock_pool_waiting_acquires.
func (l *counterLocks) take(ctx context.Context) (counterSlot, error) {
	select {
	case l.lock <- struct{}{}:
		return counterSlot{slots: l.lock}, nil
	default:
	}
	select {
	case l.overflow <- struct{}{}:
		return counterSlot{slots: l.overflow, overflow: true}, nil
	default:
	}
	done := storage.CountCounterLockWait()
	defer done()
	select {
	case l.lock <- struct{}{}:
		return counterSlot{slots: l.lock}, nil
	case l.overflow <- struct{}{}:
		return counterSlot{slots: l.overflow, overflow: true}, nil
	case <-ctx.Done():
		return counterSlot{}, fmt.Errorf("waiting for a slot of a counted create: %w", context.Cause(ctx))
	}
}

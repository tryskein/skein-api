package issues

// counter_locks.go — the pool of counter-lock connections of a main pool.
//
// An ordinary create holds the shared lock K of its counter for its whole
// retry loop on a connection of a small pool of its own, while every attempt
// runs on a connection of the main pool (withCounterShared). A create that
// holds a connection of the main pool therefore never waits for a second
// one, and the attempts run on the main pool as they do without K: all
// attempts on the one connection that holds K gave a tail of serialization
// failures under contention. The lock pool has the size of the main pool,
// outside its budget, so a create waits for a lock connection only when as
// many counted creates as the main pool has connections hold one.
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
	"runtime"
	"sync"
	"sync/atomic"
	"time"
	"weak"

	"github.com/jackc/pgx/v5/pgxpool"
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
	counterLockPools sync.Map // weak.Pointer[pgxpool.Pool] → *pgxpool.Pool
	lazyLockPools    atomic.Bool
	lazyLockPoolsMu  sync.Mutex
)

func init() { lazyLockPools.Store(true) }

// AttachCounterLockPool makes locks the pool of counter-lock connections of
// main for every Store built on main. The caller owns locks and closes it
// after main is no longer used.
func AttachCounterLockPool(main, locks *pgxpool.Pool) {
	counterLockPools.Store(weak.Make(main), locks)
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
	if v, ok := counterLockPools.Load(weak.Make(main)); ok {
		return v.(*pgxpool.Pool)
	}
	return nil
}

// counterLockPool is the lock pool of the store's main pool, built lazily
// when that is allowed.
func (s *Store) counterLockPool(ctx context.Context) (*pgxpool.Pool, error) {
	if p := CounterLockPool(s.pool); p != nil {
		return p, nil
	}
	if !lazyLockPools.Load() {
		return nil, ErrNoCounterLockPool
	}
	lazyLockPoolsMu.Lock()
	defer lazyLockPoolsMu.Unlock()
	if p := CounterLockPool(s.pool); p != nil {
		return p, nil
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
	counterLockPools.Store(key, locks)
	runtime.AddCleanup(s.pool, func(locks *pgxpool.Pool) {
		counterLockPools.Delete(key)
		locks.Close()
	}, locks)
	return locks, nil
}

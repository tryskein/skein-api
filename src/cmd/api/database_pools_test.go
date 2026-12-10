package main

import (
	"context"
	"os"
	"testing"
	"time"

	"skein-api/internal/issues"
)

// TestOpenDatabasePools — the process opens the main pool and, outside its
// budget, the pool of counter-lock connections, both of DATABASE_MAX_CONNS;
// the lock pool keeps no connection after its startup ping and closes idle
// ones after a minute; it is attached to the main pool, and the startup
// check accepts the result.
func TestOpenDatabasePools(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("set TEST_DATABASE_URL to run DB-backed tests")
	}
	pool, locks, err := openDatabasePools(context.Background(), url, 10)
	if err != nil {
		t.Fatalf("openDatabasePools: %v", err)
	}
	t.Cleanup(pool.Close)
	t.Cleanup(locks.Close)

	if got := pool.Config().MaxConns; got != 10 {
		t.Errorf("main pool MaxConns = %d, want 10", got)
	}
	if got := locks.Config(); got.MaxConns != 10 || got.MinConns != 0 || got.MaxConnIdleTime != time.Minute {
		t.Errorf("lock pool MaxConns %d, MinConns %d, idle %v; want 10, 0, 1m", got.MaxConns, got.MinConns,
			got.MaxConnIdleTime)
	}
	if n := locks.Stat().TotalConns(); n != 0 {
		t.Errorf("the lock pool holds %d connections after its startup, want none", n)
	}
	if issues.CounterLockPool(pool) != locks {
		t.Fatal("the lock pool is not attached to the main pool")
	}
	allow, err := issues.RequireCounterLockPools(pool)
	if err != nil {
		t.Fatalf("the startup check: %v", err)
	}
	allow()
}

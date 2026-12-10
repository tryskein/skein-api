package main

import (
	"context"
	"os"
	"testing"

	"skein-api/internal/issues"
)

// TestOpenDatabasePools — the process divides DATABASE_MAX_CONNS between
// the main pool and the pool of counter-lock connections, attaches the
// latter to the main pool, and the startup check accepts the result.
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

	if got := pool.Config().MaxConns; got != 7 {
		t.Errorf("main pool MaxConns = %d, want 7 of 10", got)
	}
	if got := locks.Config(); got.MaxConns != 3 || got.MinConns != 0 {
		t.Errorf("lock pool MaxConns %d, MinConns %d; want 3, 0", got.MaxConns, got.MinConns)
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

package issues

import (
	"context"
	"errors"
	"testing"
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
// gets its lock pool on the first counted create: a quarter of the main
// pool, at least two, no idle connection kept, the same pool afterwards.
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
	if want := max(2, (e.pool.Config().MaxConns+3)/4); cfg.MaxConns != want {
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

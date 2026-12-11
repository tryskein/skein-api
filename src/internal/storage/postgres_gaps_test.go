package storage

import (
	"context"
	"testing"
)

// TestNewCounterLockPool_InvalidURL: a database URL that does not parse
// fails the build of the counter-lock pool with an error and no pool.
func TestNewCounterLockPool_InvalidURL(t *testing.T) {
	defer func() {
		if p := recover(); p != nil {
			t.Errorf("NewCounterLockPool panicked on an invalid URL: %v", p)
		}
	}()
	pool, err := NewCounterLockPool(context.Background(), "postgres://localhost:notaport/db", 4)
	if err == nil || pool != nil {
		t.Errorf("NewCounterLockPool on an invalid URL = %v, %v; want no pool and an error", pool, err)
	}
}

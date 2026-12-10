package storage

import (
	"math"
	"testing"
)

// TestPoolSize — each pool of the process has the size DATABASE_MAX_CONNS
// names, raised to the minimum of the main pool, with no arithmetic that
// can overflow at the edges of int32.
func TestPoolSize(t *testing.T) {
	cases := []struct{ maxConns, want int32 }{
		{math.MinInt32, minPoolConns},
		{-1, minPoolConns},
		{0, minPoolConns},
		{1, minPoolConns},
		{2, 2},
		{10, 10},
		{math.MaxInt32, math.MaxInt32},
	}
	for _, c := range cases {
		if got := PoolSize(c.maxConns); got != c.want {
			t.Errorf("PoolSize(%d) = %d, want %d", c.maxConns, got, c.want)
		}
	}
}

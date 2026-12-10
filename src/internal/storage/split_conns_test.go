package storage

import "testing"

// TestSplitConns — the lock pool takes a quarter of DATABASE_MAX_CONNS,
// rounded up, at least two; the main pool the rest, never below its
// MinConns floor.
func TestSplitConns(t *testing.T) {
	cases := []struct {
		total, main, locks int32
	}{
		{1, 2, 2},
		{2, 2, 2},
		{3, 2, 2},
		{4, 2, 2},
		{5, 3, 2},
		{6, 4, 2},
		{8, 6, 2},
		{9, 6, 3},
		{10, 7, 3},
		{16, 12, 4},
		{17, 12, 5},
		{40, 30, 10},
	}
	for _, c := range cases {
		main, locks := SplitConns(c.total)
		if main != c.main || locks != c.locks {
			t.Errorf("SplitConns(%d) = %d main, %d locks; want %d, %d", c.total, main, locks, c.main, c.locks)
		}
	}
}

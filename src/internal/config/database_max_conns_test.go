package config

import (
	"testing"
)

// TestLoad_DatabaseMaxConnsRange — DATABASE_MAX_CONNS is accepted in
// [1, 1073741823] and refused outside it, at both edges and past the range
// of int32. The upper edge is the largest n whose peak, 2n + 1 connections,
// fits in int32: 2 × 1073741823 + 1 = 2147483647; n = 1073741824 gives
// 2147483649.
func TestLoad_DatabaseMaxConnsRange(t *testing.T) {
	cases := []struct {
		value   string
		want    int32
		refused bool
	}{
		{value: "-2147483648", refused: true},
		{value: "-1", refused: true},
		{value: "0", refused: true},
		{value: "1", want: 1},
		{value: "10", want: 10},
		{value: "1073741823", want: 1073741823},
		{value: "1073741824", refused: true},
		{value: "2147483647", refused: true},
		// Past int32 and not an integer.
		{value: "2147483648", refused: true},
		{value: "ten", refused: true},
	}
	for _, c := range cases {
		t.Run(c.value, func(t *testing.T) {
			withBaseEnv(t, map[string]string{"DATABASE_MAX_CONNS": c.value})
			cfg, err := Load()
			if c.refused {
				if err == nil {
					t.Fatalf("Load() accepted DATABASE_MAX_CONNS=%s with %d", c.value, cfg.DatabaseMaxConns)
				}
				return
			}
			if err != nil {
				t.Fatalf("Load(): %v", err)
			}
			if cfg.DatabaseMaxConns != c.want {
				t.Errorf("DatabaseMaxConns = %d, want %d", cfg.DatabaseMaxConns, c.want)
			}
		})
	}
}

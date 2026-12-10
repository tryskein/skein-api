package config

import (
	"strconv"
	"strings"
	"testing"
)

// TestLoad_DatabaseMaxConnsRange — DATABASE_MAX_CONNS is accepted in
// [1, MaxDatabaseMaxConns] and refused outside it, at both edges and past
// the range of int32.
func TestLoad_DatabaseMaxConnsRange(t *testing.T) {
	cases := []struct {
		value   string
		want    int32
		wantErr string
	}{
		{value: "-2147483648", wantErr: "DATABASE_MAX_CONNS must be in"},
		{value: "-1", wantErr: "DATABASE_MAX_CONNS must be in"},
		{value: "0", wantErr: "DATABASE_MAX_CONNS must be in"},
		{value: "1", want: 1},
		{value: "10", want: 10},
		{value: strconv.Itoa(MaxDatabaseMaxConns), want: MaxDatabaseMaxConns},
		{value: strconv.Itoa(MaxDatabaseMaxConns + 1), wantErr: "DATABASE_MAX_CONNS must be in"},
		{value: "2147483647", wantErr: "DATABASE_MAX_CONNS must be in"},
		// Past int32 and not an integer: env.Parse refuses the field.
		{value: "2147483648", wantErr: `field "DatabaseMaxConns"`},
		{value: "ten", wantErr: `field "DatabaseMaxConns"`},
	}
	for _, c := range cases {
		t.Run(c.value, func(t *testing.T) {
			withBaseEnv(t, map[string]string{"DATABASE_MAX_CONNS": c.value})
			cfg, err := Load()
			if c.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), c.wantErr) {
					t.Fatalf("Load() error = %v, want one containing %q", err, c.wantErr)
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

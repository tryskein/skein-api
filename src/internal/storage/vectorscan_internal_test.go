package storage

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"skein-api/internal/testsupport"
)

// TestSupportsIterativeScan: hnsw.iterative_scan exists from pgvector 0.8.0
// on; migration 000007 accepts 0.7.0. An extversion that is not
// MAJOR.MINOR[.PATCH] is an error, never a guess.
func TestSupportsIterativeScan(t *testing.T) {
	for _, tc := range []struct {
		version string
		want    bool
		wantErr bool
	}{
		{version: "0.7.0", want: false},
		{version: "0.7.4", want: false},
		{version: "0.8.0", want: true},
		{version: "0.8.7", want: true},
		{version: "0.8", want: true},
		{version: "0.10.0", want: true},
		{version: "1.0.0", want: true},
		{version: "", wantErr: true},
		{version: "0", wantErr: true},
		{version: "0.x.0", wantErr: true},
		{version: "0.8.0.1", wantErr: true},
		{version: "0.8.0-dev", wantErr: true},
	} {
		got, err := supportsIterativeScan(tc.version)
		if tc.wantErr {
			if err == nil {
				t.Errorf("supportsIterativeScan(%q) = %v, want an error", tc.version, got)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("supportsIterativeScan(%q) = %v, %v; want %v", tc.version, got, err, tc.want)
		}
	}
}

// TestVectorScan_SettingsByVersion: the settings a vector-scan transaction
// carries, read back from the transaction. pgvector 0.8+ gets ef_search and
// iterative_scan; an older one gets ef_search only — iterative_scan is left
// as the transaction had it — because the setting does not exist there. The
// version is read once and kept.
//
// Each transaction sets both settings to values the code never writes
// before the code runs, so what is read back shows what the code changed and
// does not depend on the defaults of the pgvector the fixture has (the
// default of iterative_scan is off before 1.0 and strict_order from 1.0 on).
func TestVectorScan_SettingsByVersion(t *testing.T) {
	url := os.Getenv(testsupport.TestDatabaseURL)
	if url == "" {
		t.Skipf("set %s to run DB-backed tests", testsupport.TestDatabaseURL)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool, err := NewPool(ctx, url, 4)
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	defer pool.Close()

	settings := func(t *testing.T, apply func(pgx.Tx) error) (efSearch, iterative string) {
		t.Helper()
		tx, err := pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
		if err != nil {
			t.Fatalf("begin: %v", err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		// Load pgvector's library in this backend, so its settings exist.
		if _, err := tx.Exec(ctx, `SELECT '[1]'::vector`); err != nil {
			t.Fatalf("load pgvector: %v", err)
		}
		if _, err := tx.Exec(ctx, `SELECT set_config('hnsw.ef_search', '7', true),
       set_config('hnsw.iterative_scan', 'relaxed_order', true)`); err != nil {
			t.Fatalf("preset settings: %v", err)
		}
		if err := apply(tx); err != nil {
			t.Fatalf("apply vector scan settings: %v", err)
		}
		if err := tx.QueryRow(ctx,
			`SELECT current_setting('hnsw.ef_search'), current_setting('hnsw.iterative_scan')`).Scan(&efSearch, &iterative); err != nil {
			t.Fatalf("read settings: %v", err)
		}
		return efSearch, iterative
	}

	for _, tc := range []struct {
		version       string
		wantIterative string
	}{
		{version: "0.7.4", wantIterative: "relaxed_order"},
		{version: "0.8.0", wantIterative: "strict_order"},
	} {
		t.Run("pgvector "+tc.version, func(t *testing.T) {
			reads := 0
			v := &vectorScan{readVersion: func(context.Context, pgx.Tx) (string, error) {
				reads++
				return tc.version, nil
			}}
			for i := 0; i < 2; i++ {
				ef, it := settings(t, func(tx pgx.Tx) error { return v.apply(ctx, tx) })
				if ef != "100" || it != tc.wantIterative {
					t.Errorf("call %d: ef_search=%s iterative_scan=%s, want 100 and %s", i+1, ef, it, tc.wantIterative)
				}
			}
			if reads != 1 {
				t.Errorf("version read %d times over two calls, want once", reads)
			}
		})
	}

	// The process path reads the version the database really has; the
	// fixture's pgvector is 0.8 or later.
	t.Run("installed version", func(t *testing.T) {
		ef, it := settings(t, func(tx pgx.Tx) error { return SetVectorScan(ctx, tx) })
		if ef != "100" || it != "strict_order" {
			t.Errorf("ef_search=%s iterative_scan=%s, want 100 and strict_order", ef, it)
		}
	})
}

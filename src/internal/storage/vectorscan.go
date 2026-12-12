package storage

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// BeginVectorScan opens the short read-only transaction a nearest-neighbour
// query over an HNSW index (`ORDER BY embedding <=> $vec LIMIT n`) runs in,
// with the index settings every such query of this service needs. The
// caller ends the transaction (Commit or Rollback) once its rows are read.
//
//   - hnsw.ef_search = 100: the size of the candidate list the index
//     search keeps (pgvector's default is 40, which misses near neighbours
//     under the halfvec dimension reduction).
//   - hnsw.iterative_scan = strict_order, only when the installed pgvector
//     is 0.8.0 or later (the setting does not exist before; migration
//     000007 accepts 0.7.0): the index scan goes on past the first
//     ef_search candidates while the query's filter (the projects the
//     caller sees, a project, a status) leaves fewer rows than its LIMIT.
//     Without it the filter is applied to those first candidates only, and
//     a caller whose projects hold none of the nearest rows of the whole
//     table gets fewer rows than exist, or none (sk-674.3). strict_order
//     keeps the rows in exact distance order, which the callers' ORDER BY
//     and ranks rely on. On an older pgvector only ef_search is set, as
//     before, with that limitation.
//
// The scan stops after pgvector's hnsw.max_scan_tuples (default 20000)
// tuples visited; it is left at the default.
func BeginVectorScan(ctx context.Context, pool *pgxpool.Pool) (pgx.Tx, error) {
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, fmt.Errorf("begin vector scan tx: %w", err)
	}
	if err := SetVectorScan(ctx, tx); err != nil {
		_ = tx.Rollback(ctx)
		return nil, err
	}
	return tx, nil
}

// SetVectorScan applies BeginVectorScan's index settings to a transaction
// the caller has already opened, for the rest of that transaction.
func SetVectorScan(ctx context.Context, tx pgx.Tx) error {
	return processVectorScan.apply(ctx, tx)
}

// processVectorScan is the one vectorScan of the process. The installed
// pgvector version is read once per process: the process serves one
// database (DATABASE_URL), and the version changes only by ALTER EXTENSION,
// after which the process keeps the setting it read until it restarts.
var processVectorScan = &vectorScan{readVersion: installedVectorVersion}

// Values of vectorScan.mode.
const (
	vectorScanUnknown int32 = iota
	vectorScanEfSearchOnly
	vectorScanIterative
)

// vectorScan applies the HNSW settings of BeginVectorScan, choosing them by
// the installed pgvector version, which it reads on first use and keeps.
type vectorScan struct {
	// readVersion returns extversion of the vector extension, read in tx.
	readVersion func(ctx context.Context, tx pgx.Tx) (string, error)
	// mode is vectorScanUnknown until a version was read and understood.
	// A failed read is not kept: the next call reads again.
	mode atomic.Int32
}

func (v *vectorScan) apply(ctx context.Context, tx pgx.Tx) error {
	mode := v.mode.Load()
	if mode == vectorScanUnknown {
		version, err := v.readVersion(ctx, tx)
		if err != nil {
			return fmt.Errorf("read pgvector version: %w", err)
		}
		iterative, err := supportsIterativeScan(version)
		if err != nil {
			return err
		}
		mode = vectorScanEfSearchOnly
		if iterative {
			mode = vectorScanIterative
		}
		v.mode.Store(mode)
	}
	sql := `SELECT set_config('hnsw.ef_search', '100', true)`
	if mode == vectorScanIterative {
		sql = `SELECT set_config('hnsw.ef_search', '100', true),
       set_config('hnsw.iterative_scan', 'strict_order', true)`
	}
	if _, err := tx.Exec(ctx, sql); err != nil {
		return fmt.Errorf("set hnsw scan settings: %w", err)
	}
	return nil
}

// installedVectorVersion reads the installed version of the vector
// extension.
func installedVectorVersion(ctx context.Context, tx pgx.Tx) (string, error) {
	var version string
	err := tx.QueryRow(ctx, `SELECT extversion FROM pg_extension WHERE extname = 'vector'`).Scan(&version)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", errors.New("the vector extension is not installed")
	}
	if err != nil {
		return "", err
	}
	return version, nil
}

// supportsIterativeScan reports whether pgvector of this extversion
// (MAJOR.MINOR[.PATCH]) has hnsw.iterative_scan, added in 0.8.0. A version
// it cannot read is an error, not a guess.
func supportsIterativeScan(version string) (bool, error) {
	parts := strings.Split(version, ".")
	if len(parts) < 2 || len(parts) > 3 {
		return false, fmt.Errorf("unrecognised pgvector version %q", version)
	}
	nums := make([]int, len(parts))
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return false, fmt.Errorf("unrecognised pgvector version %q", version)
		}
		nums[i] = n
	}
	major, minor := nums[0], nums[1]
	return major > 0 || minor >= 8, nil
}

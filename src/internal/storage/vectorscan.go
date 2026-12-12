package storage

import (
	"context"
	"fmt"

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
//   - hnsw.iterative_scan = strict_order (pgvector 0.8+): the index scan
//     goes on past the first ef_search candidates while the query's filter
//     (the projects the caller sees, a project, a status) leaves fewer rows
//     than its LIMIT. Without it the filter is applied to those first
//     candidates only, and a caller whose projects hold none of the
//     nearest rows of the whole table gets fewer rows than exist, or none
//     (sk-674.3). strict_order keeps the rows in exact distance order,
//     which the callers' ORDER BY and ranks rely on.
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
	if _, err := tx.Exec(ctx, `SELECT set_config('hnsw.ef_search', '100', true),
       set_config('hnsw.iterative_scan', 'strict_order', true)`); err != nil {
		return fmt.Errorf("set hnsw scan settings: %w", err)
	}
	return nil
}

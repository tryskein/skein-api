package imports

// janitor.go — the background pass that ends the imports whose executor is
// gone (INV-20): it runs on every replica, so a running import ends within
// E plus the lease term after its executor died, without a call of the
// client.

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// JanitorInterval is how often the janitor looks for imports with an
// expired lease: a small part of the lease term, so the end of an import
// follows the expiry of its lease closely.
const JanitorInterval = 5 * time.Second

// RunJanitor runs janitor passes every JanitorInterval until ctx ends, then
// closes done.
func RunJanitor(ctx context.Context, pool *pgxpool.Pool, done chan<- struct{}) {
	defer close(done)
	t := time.NewTicker(JanitorInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if _, err := JanitorPass(ctx, pool); err != nil && ctx.Err() == nil {
			slog.ErrorContext(ctx, "import janitor pass failed", "error", err.Error())
		}
	}
}

// JanitorPass ends every running import whose lease has expired, skipping a
// record whose row is held (a unit between its fencing statement and its
// commit: the next pass sees its outcome), and removes the leases of
// records that are no longer running. It returns the records it ended.
func JanitorPass(ctx context.Context, pool *pgxpool.Pool) ([]uuid.UUID, error) {
	rows, err := pool.Query(ctx, `
SELECT i.id FROM imports i
  LEFT JOIN import_leases l ON l.import_record_id = i.id
 WHERE i.state = 'running' AND (l.expires_at IS NULL OR l.expires_at <= clock_timestamp())
 ORDER BY i.accepted_at`)
	if err != nil {
		return nil, fmt.Errorf("finding imports with an expired lease: %w", err)
	}
	candidates, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return nil, fmt.Errorf("finding imports with an expired lease: %w", err)
	}
	var ended []uuid.UUID
	for _, id := range candidates {
		if ctx.Err() != nil {
			return ended, ctx.Err()
		}
		// Each record is ended within a budget of its own, and a record
		// that cannot be ended is logged and left for the next pass: it
		// does not hold the records after it (INV-20).
		tctx, cancel := context.WithTimeout(ctx, TerminalizeBudget)
		ok, err := Terminalize(tctx, pool, id, TerminalizeBy{SkipLocked: true, Errors: []Diagnostic{DiagExecutorLost()}})
		cancel()
		if err != nil {
			slog.ErrorContext(ctx, "import janitor could not end a record", "record", id, "error", err.Error())
			continue
		}
		if ok {
			ended = append(ended, id)
		}
	}
	if _, err := pool.Exec(ctx, `
DELETE FROM import_leases l USING imports i
 WHERE i.id = l.import_record_id AND i.state <> 'running'`); err != nil {
		return ended, fmt.Errorf("removing the leases of ended imports: %w", err)
	}
	return ended, nil
}

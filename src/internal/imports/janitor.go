package imports

// janitor.go — the background pass that ends the imports whose executor is
// gone (INV-20): it runs on every replica, so a running import whose
// executor died ends within E plus the lease term of its acceptance, without
// a call of the client. The bound is counted from the acceptance: the lease
// is never renewed past acceptance + E + term − leaseEndMargin (lease.go),
// and the janitor ends a record within leaseEndMargin of the expiry of its
// lease — one JanitorInterval to find it and one TerminalizeBudget to end
// it, side by side with the other records it found.

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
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
//
// The records are ended side by side, at most TerminalizeConnections of the
// pool at a time (the slots it shares with the executor), each by a deadline
// of its own: the expiry of its lease plus leaseEndMargin, and no later than
// one TerminalizeBudget, so a pass ends before the next one is due. One record that
// takes its whole budget does not hold the others, so every record of a
// process that died ends within E + lease term of its acceptance (INV-20)
// while no more of them expire at once than there are slots. A record whose
// deadline has passed already gets one TerminalizeBudget. A record that
// cannot be ended is logged and left for the next pass.
func JanitorPass(ctx context.Context, pool *pgxpool.Pool) ([]uuid.UUID, error) {
	rows, err := pool.Query(ctx, `
SELECT i.id, EXTRACT(EPOCH FROM (COALESCE(l.expires_at, clock_timestamp())
                                 + ($1::bigint * interval '1 microsecond') - clock_timestamp()))::float8
  FROM imports i
  LEFT JOIN import_leases l ON l.import_record_id = i.id
 WHERE i.state = 'running' AND (l.expires_at IS NULL OR l.expires_at <= clock_timestamp())
 ORDER BY l.expires_at NULLS FIRST, i.accepted_at`, leaseEndMargin.Microseconds())
	if err != nil {
		return nil, fmt.Errorf("finding imports with an expired lease: %w", err)
	}
	type candidate struct {
		id   uuid.UUID
		left float64
	}
	candidates, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (candidate, error) {
		var c candidate
		err := r.Scan(&c.id, &c.left)
		return c, err
	})
	if err != nil {
		return nil, fmt.Errorf("finding imports with an expired lease: %w", err)
	}
	var (
		mu    sync.Mutex
		ended []uuid.UUID
		wg    sync.WaitGroup
	)
	for _, c := range candidates {
		budget := min(time.Duration(c.left*float64(time.Second)), TerminalizeBudget)
		if budget <= 0 {
			budget = TerminalizeBudget
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			tctx, cancel := context.WithTimeout(ctx, budget)
			defer cancel()
			ok, err := terminalizeWithin(tctx, pool, c.id, TerminalizeBy{SkipLocked: true, Errors: []Diagnostic{DiagExecutorLost()}})
			if err != nil {
				if ctx.Err() == nil {
					slog.ErrorContext(ctx, "import janitor could not end a record", "record", c.id, "error", err.Error())
				}
				return
			}
			if ok {
				mu.Lock()
				ended = append(ended, c.id)
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return ended, err
	}
	if _, err := pool.Exec(ctx, `
DELETE FROM import_leases l USING imports i
 WHERE i.id = l.import_record_id AND i.state <> 'running'`); err != nil {
		return ended, fmt.Errorf("removing the leases of ended imports: %w", err)
	}
	return ended, nil
}

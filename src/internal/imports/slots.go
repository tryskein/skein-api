package imports

// slots.go — the share of the connection pool the background work of the
// imports takes: the passes of the executor, the renewals of the leases and
// the terminalizations of the executor and of the janitor. Each kind has
// slots of its own, so one never waits for another, and together they
// leave ordinary requests connections of any pool CheckPool admits.

import (
	"context"
	"fmt"
	"sync"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// MinPoolConnections is the smallest pool the imports run on: with one
// pass, one renewal and two terminalizations at a time they hold at most
// four connections, and two stay for ordinary requests.
const MinPoolConnections = 6

// CheckPool refuses a pool of maxConns connections smaller than
// MinPoolConnections: on it the background work of the imports would leave
// ordinary requests too few connections.
func CheckPool(maxConns int32) error {
	if maxConns < MinPoolConnections {
		return fmt.Errorf("the database pool has %d connections; the imports need at least %d (DATABASE_MAX_CONNS)",
			maxConns, MinPoolConnections)
	}
	return nil
}

// PassConnections is how many executions of a pool of maxConns connections
// work in the database at the same time: a quarter, at least one.
func PassConnections(maxConns int32) int {
	return max(1, int(maxConns)/4)
}

// PulseConnections is how many renewals of leases of a pool of maxConns
// connections run at the same time: an eighth, at least one. A renewal is
// one short statement.
func PulseConnections(maxConns int32) int {
	return max(1, int(maxConns)/8)
}

// TerminalizeConnections is how many terminalizations of a pool of
// maxConns connections run at the same time: an eighth, at least two, so a
// terminalization held for its whole budget does not hold the others.
func TerminalizeConnections(maxConns int32) int {
	return max(2, int(maxConns)/8)
}

// terminalizeSlots are the slots of the terminalizations on each pool,
// shared by the executor and the janitor of the process.
var terminalizeSlots sync.Map // *pgxpool.Pool -> chan struct{}

func terminalizeSlotsOf(pool *pgxpool.Pool) chan struct{} {
	if s, ok := terminalizeSlots.Load(pool); ok {
		return s.(chan struct{})
	}
	s, _ := terminalizeSlots.LoadOrStore(pool, make(chan struct{}, TerminalizeConnections(pool.Config().MaxConns)))
	return s.(chan struct{})
}

// terminalizeWithin runs Terminalize once a terminalization slot of pool
// is free: the wait for the slot and the terminalization both fall within
// ctx.
func terminalizeWithin(ctx context.Context, pool *pgxpool.Pool, recordID uuid.UUID, by TerminalizeBy) (bool, error) {
	slots := terminalizeSlotsOf(pool)
	select {
	case slots <- struct{}{}:
	case <-ctx.Done():
		return false, fmt.Errorf("waiting to end import %s: %w", recordID, ctx.Err())
	}
	defer func() { <-slots }()
	return Terminalize(ctx, pool, recordID, by)
}

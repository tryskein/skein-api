package imports

// lease.go — the lease of the executor of a running import (ADR-2, INV-20,
// INV-31).
//
// The lease is the row of import_leases written with the record at
// acceptance: the token of the executor and the time it holds the import
// until. The executor renews it by short transactions of its own (the
// pulse) and keeps the last expiry a pulse confirmed. The long write
// transaction of the executor never touches that row — under SERIALIZABLE a
// row the pulse renewed after the snapshot of the transaction would abort
// it. Its last statement, the fencing statement, moves the record out of
// running only while the confirmed expiry is still ahead of the database
// clock: the stored expiry is never earlier than the confirmed one (a pulse
// only extends it), so an expired lease refuses the commit without any
// sweep. The fencing statement updates the row of imports, which the
// terminalization locks first: a unit fenced before the lease expired is
// ordered before the terminalization, and none can commit after it.

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// leaseTerm is LeaseTerm; a test shortens it to run several terms.
var leaseTerm = LeaseTerm

// pulseInterval is how often the executor renews its lease: three pulses
// fit in one term, so one late pulse does not lose the import.
func pulseInterval() time.Duration { return leaseTerm / 3 }

// errLeaseLost — a pulse found the lease of the executor gone or expired.
var errLeaseLost = errors.New("the executor lost the lease of the import")

// errFenced — the fencing statement found the confirmed expiry passed or
// the record no longer running under the token: nothing of the transaction
// commits.
var errFenced = errors.New("the import was fenced: its lease expired or it is no longer run by this executor")

// startLease writes the lease of a record accepted in tx and returns the
// expiry it holds the import until.
func startLease(ctx context.Context, tx pgx.Tx, recordID, token uuid.UUID) (time.Time, error) {
	var until time.Time
	if err := tx.QueryRow(ctx, `
INSERT INTO import_leases (import_record_id, token, expires_at)
VALUES ($1, $2, clock_timestamp() + ($3::bigint * interval '1 microsecond'))
RETURNING expires_at`, recordID, token, leaseTerm.Microseconds()).Scan(&until); err != nil {
		return time.Time{}, fmt.Errorf("writing the lease of the import: %w", err)
	}
	return until, nil
}

// lease is the executor's view of its lease: the last expiry a pulse (or
// the acceptance) confirmed.
type lease struct {
	recordID, token uuid.UUID
	confirmed       atomic.Int64 // UnixMicro of the confirmed expiry

	// mu orders the fencing statement and a pulse that found the lease
	// lost: a pass fenced before the loss commits (INV-31), a loss signaled
	// first refuses the fence.
	mu     sync.Mutex
	fenced bool
	lost   bool
}

func newLease(recordID, token uuid.UUID, until time.Time) *lease {
	l := &lease{recordID: recordID, token: token}
	l.confirmed.Store(until.UnixMicro())
	return l
}

// until is the confirmed expiry.
func (l *lease) until() time.Time { return time.UnixMicro(l.confirmed.Load()).UTC() }

// leaseEndMargin is the time the janitor may take to end an import after
// its lease expired: one interval of its passes to find it and one
// TerminalizeBudget for the pass that ends it. The janitor ends the records
// on a connection of its own, in sets of one transaction, waiting for no
// slot of the pool and no other record (janitor.go); its locks wait at most
// janitorLockTimeout. The margin holds while that pass ends the records
// that expired together within TerminalizeBudget — a matter of the cost of
// ending a record, not of the number of slots.
const leaseEndMargin = JanitorInterval + TerminalizeBudget

// pulseSeam, when set by a test, runs before each renewal; returning false
// skips that renewal (a delayed pulse).
var pulseSeam func(recordID uuid.UUID) bool

// pulseLostSeam, when set by a test, runs when a renewal finds the lease
// gone or expired; fenced tells that the pass was fenced by then.
var pulseLostSeam func(recordID uuid.UUID, fenced bool)

// renew extends the lease by one term while it still holds, once one of
// slots is free. It runs on its own at READ COMMITTED and touches only
// import_leases, so it neither waits for the write transaction of the
// executor nor aborts it. The lease is never renewed past acceptance + E +
// term − leaseEndMargin, whether the execution works or still waits for a
// pass slot: an executor that dies at the end of E is ended by the janitor
// within leaseEndMargin of that expiry, so within E + term of the
// acceptance (INV-20). A lease that expired — or that its execution gave up
// (handOver) — is never renewed again. false: the lease is gone or expired.
func (l *lease) renew(ctx context.Context, pool *pgxpool.Pool, slots chan struct{}) (bool, error) {
	select {
	case slots <- struct{}{}:
	case <-ctx.Done():
		return false, fmt.Errorf("waiting to renew the lease of the import: %w", ctx.Err())
	}
	defer func() { <-slots }()
	var until time.Time
	err := pool.QueryRow(ctx, `
UPDATE import_leases l
   SET expires_at = GREATEST(l.expires_at, LEAST(
           clock_timestamp() + ($3::bigint * interval '1 microsecond'),
           i.accepted_at + ($4::bigint * interval '1 microsecond')))
  FROM imports i
 WHERE l.import_record_id = $1 AND l.token = $2 AND l.expires_at > clock_timestamp() AND i.id = l.import_record_id
RETURNING l.expires_at`, l.recordID, l.token, leaseTerm.Microseconds(),
		(ExecutionLimit + leaseTerm - leaseEndMargin).Microseconds()).Scan(&until)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("renewing the lease of the import: %w", err)
	}
	l.confirmed.Store(until.UnixMicro())
	return true, nil
}

// pulse renews the lease every pulseInterval until ctx ends. A lease found
// lost cancels the execution with errLeaseLost; a renewal that failed is
// tried again at the next beat, the term covering two missed ones.
// The pulse follows the clock of the process, not the Clock of the import:
// the lease is measured by the database clock, which a test cannot move.
func (l *lease) pulse(ctx context.Context, pool *pgxpool.Pool, slots chan struct{}, cancel context.CancelCauseFunc) {
	for {
		t := time.NewTimer(pulseInterval())
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
		if pulseSeam != nil && !pulseSeam(l.recordID) {
			continue
		}
		rctx, done := context.WithTimeout(ctx, pulseInterval())
		held, err := l.renew(rctx, pool, slots)
		done()
		if err == nil && !held {
			l.mu.Lock()
			fenced := l.fenced
			if !fenced {
				l.lost = true
				cancel(errLeaseLost)
			}
			l.mu.Unlock()
			if pulseLostSeam != nil {
				pulseLostSeam(l.recordID, fenced)
			}
			return
		}
	}
}

// fence runs the fencing statement as the last statement of tx: the record
// moves from running to state only under the executor's token and while the
// confirmed expiry is ahead of the clock of the statement. Once it has, a
// pulse that finds the lease expired no longer cancels the commit: the
// fenced pass is ordered before any terminalization.
func (l *lease) fence(ctx context.Context, tx pgx.Tx, state string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.lost {
		return errFenced
	}
	tag, err := tx.Exec(ctx, `
UPDATE imports SET state = $3, finished_at = now()
 WHERE id = $1 AND executor_token = $2 AND state = 'running' AND $4::timestamptz > clock_timestamp()`,
		l.recordID, l.token, state, l.until())
	if err != nil {
		return fmt.Errorf("fencing the import: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return errFenced
	}
	l.fenced = true
	return nil
}

// fenceUnit runs the fencing statement of a unit of per-node as the last
// statement of tx: the record stays running, and its row is updated only
// under the executor's token while the confirmed expiry is ahead of the
// clock of the statement. Its row lock orders the unit with the
// terminalization of the pass, which locks the row first (INV-31).
func (l *lease) fenceUnit(ctx context.Context, tx pgx.Tx) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.lost {
		return errFenced
	}
	tag, err := tx.Exec(ctx, `
UPDATE imports SET state = 'running'
 WHERE id = $1 AND executor_token = $2 AND state = 'running' AND $3::timestamptz > clock_timestamp()`,
		l.recordID, l.token, l.until())
	if err != nil {
		return fmt.Errorf("fencing the unit of the import: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return errFenced
	}
	l.fenced = true
	return nil
}

// running fails with errFenced unless the record still runs under the
// token of the lease, as tx sees it.
func (l *lease) running(ctx context.Context, tx pgx.Tx) error {
	var ok bool
	if err := tx.QueryRow(ctx, `
SELECT EXISTS (SELECT 1 FROM imports WHERE id = $1 AND executor_token = $2 AND state = 'running')`,
		l.recordID, l.token).Scan(&ok); err != nil {
		return fmt.Errorf("reading the state of the import: %w", err)
	}
	if !ok {
		return errFenced
	}
	return nil
}

// attempt opens a new attempt of the write transaction: a fence of an
// attempt that did not commit no longer shields the pass from a lost lease.
func (l *lease) attempt() {
	l.mu.Lock()
	l.fenced = false
	l.mu.Unlock()
}

// dropLease removes the lease of a record that is no longer running: the
// long transaction leaves the row alone, so the executor removes it after
// its commit. A lease left behind by a process that died there is removed
// by the janitor.
func dropLease(ctx context.Context, pool *pgxpool.Pool, recordID uuid.UUID) error {
	if _, err := pool.Exec(ctx, `
DELETE FROM import_leases l USING imports i
 WHERE l.import_record_id = $1 AND i.id = l.import_record_id AND i.state <> 'running'`, recordID); err != nil {
		return fmt.Errorf("removing the lease of an ended import: %w", err)
	}
	return nil
}

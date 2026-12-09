package imports

// janitor.go — the background pass that ends the imports whose executor is
// gone (INV-20): it runs on every replica, so a running import whose
// executor died or lost its lease ends within E plus the lease term of its
// acceptance, without a call of the client.
//
// The bound is counted from the acceptance and is absolute for every
// record: the lease is never renewed past acceptance + E + term −
// leaseEndMargin (lease.go), and the janitor ends a record within
// leaseEndMargin of the expiry of its lease — one JanitorInterval to find
// it and one TerminalizeBudget to end it. Neither a wait for a connection
// nor the number of records that expire together moves that deadline: the
// janitor works on a connection of its own, outside the pool, and ends the
// expired records in sets, janitorBatch of them in one transaction, each
// set committed before the next is taken. A record waits for no slot and no
// other record; the time a pass takes grows with the cost of ending a
// record, not with the slots of a pool. The charge of a snapshot is held,
// not moved to the counter of the space, so the end of a record waits for
// no lock of another import (SettleCharges moves it after the commit); a
// lock of another transaction is waited for at most janitorLockTimeout. A
// record whose end fails is left out of the rest of the pass and taken
// again by the next one.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"skein-api/internal/issues"
)

// JanitorInterval is how often the janitor looks for imports with an
// expired lease: a small part of the lease term, so the end of an import
// follows the expiry of its lease closely.
const JanitorInterval = 5 * time.Second

// janitorBatch is how many records one transaction of the janitor ends.
const janitorBatch = 16

// janitorLockTimeout bounds a wait of the janitor for a lock held by
// another transaction: a record it cannot end within it is left for the
// next pass instead of holding the records after it. The rows of the
// records themselves are taken with SKIP LOCKED and never waited for.
const janitorLockTimeout = time.Second

// txBeginner opens transactions: a pool or a single connection.
type txBeginner interface {
	BeginTx(ctx context.Context, txOptions pgx.TxOptions) (pgx.Tx, error)
}

// janitorDB is what a janitor pass works on: the janitor's own connection,
// or a pool in tests.
type janitorDB interface {
	txBeginner
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// RunJanitor runs janitor passes every JanitorInterval until ctx ends, then
// closes done. It works on a connection of its own, opened with the
// configuration of pool and outside it, so a busy pool never delays the end
// of an import; the connection is opened again once it breaks.
func RunJanitor(ctx context.Context, pool *pgxpool.Pool, done chan<- struct{}) {
	defer close(done)
	var conn *pgx.Conn
	defer func() {
		if conn != nil {
			cctx, cancel := context.WithTimeout(context.Background(), TerminalizeBudget)
			_ = conn.Close(cctx)
			cancel()
		}
	}()
	t := time.NewTicker(JanitorInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if conn == nil || conn.IsClosed() {
			c, err := pgx.ConnectConfig(ctx, pool.Config().ConnConfig.Copy())
			if err != nil {
				if ctx.Err() == nil {
					slog.ErrorContext(ctx, "import janitor could not connect to the database", "error", err.Error())
				}
				continue
			}
			conn = c
		}
		if _, err := JanitorPass(ctx, conn); err != nil && ctx.Err() == nil {
			slog.ErrorContext(ctx, "import janitor pass failed", "error", err.Error())
		}
	}
}

// JanitorPass ends every running import whose lease has expired (or that
// has none), in sets of janitorBatch records per transaction, oldest
// expiry first, until none is left. A record whose row is held (a unit
// between its fencing statement and its commit) is skipped: the next pass
// sees its outcome. A record is ended with the findings its executor gave
// up the lease with (import_leases.end_errors), or as lost. The charges of
// the snapshots are then moved to the counters of their spaces, and the
// leases of records that are no longer running removed. It returns the
// records it ended.
func JanitorPass(ctx context.Context, db janitorDB) ([]uuid.UUID, error) {
	var (
		ended  []uuid.UUID
		failed = []uuid.UUID{}
		errs   []error
	)
	for {
		set, err := janitorSet(ctx, db, failed)
		if err != nil {
			errs = append(errs, err)
			break
		}
		ended = append(ended, set.ended...)
		failed = append(failed, set.failed...)
		for _, state := range set.states {
			countPassEnd(state)
		}
		if set.taken < janitorBatch {
			break
		}
	}
	if err := ctx.Err(); err != nil {
		return ended, err
	}
	for {
		n, err := SettleCharges(ctx, db, uuid.Nil)
		if err != nil {
			errs = append(errs, err)
			break
		}
		if n < cleanupBatch {
			break
		}
	}
	if _, err := db.Exec(ctx, `
DELETE FROM import_leases l USING imports i
 WHERE i.id = l.import_record_id AND i.state <> 'running'`); err != nil {
		errs = append(errs, fmt.Errorf("removing the leases of ended imports: %w", err))
	}
	return ended, errors.Join(errs...)
}

// janitorSetSeam, when set by a test, runs in the transaction of a set of
// the janitor once its records are locked.
var janitorSetSeam func(records []uuid.UUID)

// janitorSetResult is what one set of the janitor did.
type janitorSetResult struct {
	taken  int
	ended  []uuid.UUID
	failed []uuid.UUID
	// states are the states the ended records ended in, as ended lists them.
	states []string
}

// janitorSet ends, in one transaction, up to janitorBatch running records
// whose lease has expired, except the ones of skip. Each record ends in a
// savepoint of its own: one whose end fails is rolled back alone, logged
// and returned in failed; a serialization failure replays the whole set.
func janitorSet(ctx context.Context, db janitorDB, skip []uuid.UUID) (janitorSetResult, error) {
	var res janitorSetResult
	err := issues.RunImportTx(ctx, db, "endExpiredImports", func(tx pgx.Tx) error {
		res = janitorSetResult{}
		if _, err := tx.Exec(ctx, fmt.Sprintf(`SET LOCAL lock_timeout = %d`, janitorLockTimeout.Milliseconds())); err != nil {
			return fmt.Errorf("bounding the lock waits of the janitor: %w", err)
		}
		rows, err := tx.Query(ctx, `
SELECT i.id, i.project_id, i.import_id, i.sha256, i.atomic, i.dup_check, i.call_kind, i.state,
       i.executor_token, i.pass_no, i.created_by, i.actor_session_id, l.end_errors
  FROM imports i
  LEFT JOIN import_leases l ON l.import_record_id = i.id
 WHERE i.state = 'running' AND (l.expires_at IS NULL OR l.expires_at <= clock_timestamp())
   AND NOT (i.id = ANY($1::uuid[]))
 ORDER BY l.expires_at NULLS FIRST, i.accepted_at, i.id
 LIMIT $2
   FOR UPDATE OF i SKIP LOCKED`, skip, janitorBatch)
		if err != nil {
			return fmt.Errorf("locking imports with an expired lease: %w", err)
		}
		type expired struct {
			rec    passRecord
			stored []byte
		}
		list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (expired, error) {
			var (
				x   expired
				sum []byte
			)
			err := r.Scan(&x.rec.ID, &x.rec.Project, &x.rec.ImportID, &sum, &x.rec.Atomic, &x.rec.DupCheck,
				&x.rec.CallKind, &x.rec.State, &x.rec.Token, &x.rec.PassNo, &x.rec.CreatedBy, &x.rec.SessionID, &x.stored)
			copy(x.rec.Sha256[:], sum)
			return x, err
		})
		if err != nil {
			return fmt.Errorf("locking imports with an expired lease: %w", err)
		}
		res.taken = len(list)
		if janitorSetSeam != nil && len(list) > 0 {
			ids := make([]uuid.UUID, len(list))
			for i, x := range list {
				ids[i] = x.rec.ID
			}
			janitorSetSeam(ids)
		}
		for _, x := range list {
			var state string
			err := pgx.BeginFunc(ctx, tx, func(sp pgx.Tx) error {
				var err error
				state, err = endExpired(ctx, sp, x.rec, x.stored)
				return err
			})
			if err == nil {
				res.ended = append(res.ended, x.rec.ID)
				res.states = append(res.states, state)
				continue
			}
			if retryableTx(err) || ctx.Err() != nil {
				return err
			}
			slog.ErrorContext(ctx, "import janitor could not end a record", "record", x.rec.ID, "error", err.Error())
			res.failed = append(res.failed, x.rec.ID)
		}
		return nil
	})
	if err != nil {
		return janitorSetResult{}, fmt.Errorf("ending imports with an expired lease: %w", err)
	}
	return res, nil
}

// endExpired ends rec, whose row tx holds and whose lease has expired, with
// the findings its executor gave up the lease with (stored, JSON), or as
// lost. The charge of its snapshot is held for SettleCharges. It returns the
// state the record ended in.
func endExpired(ctx context.Context, tx pgx.Tx, rec passRecord, stored []byte) (string, error) {
	if _, err := tx.Exec(ctx, `DELETE FROM import_leases WHERE import_record_id = $1`, rec.ID); err != nil {
		return "", fmt.Errorf("removing the expired lease of the import: %w", err)
	}
	diags, err := storedEndErrors(stored)
	if err != nil {
		return "", err
	}
	end, err := contributedEnd(ctx, tx, rec)
	if err != nil {
		return "", err
	}
	end.addCause(diags)
	end.HoldCharge = true
	if _, err := tx.Exec(ctx, `UPDATE imports SET state = $2, finished_at = clock_timestamp() WHERE id = $1`, rec.ID, end.State); err != nil {
		return "", fmt.Errorf("ending the import record: %w", err)
	}
	if _, err := finishPass(ctx, tx, rec, end); err != nil {
		return "", err
	}
	return end.State, nil
}

// storedDiagnostic is a finding as import_leases.end_errors holds it: every
// field of Diagnostic, the ones that order the findings included.
type storedDiagnostic struct {
	Code     string   `json:"code"`
	Path     string   `json:"path,omitempty"`
	Key      string   `json:"key,omitempty"`
	Reason   string   `json:"reason"`
	Line     int      `json:"line,omitempty"`
	Column   int      `json:"column,omitempty"`
	Cycle    []string `json:"cycle,omitempty"`
	Existing []string `json:"existing,omitempty"`
	Section  int      `json:"section,omitempty"`
	Index    int      `json:"index,omitempty"`
	Offset   int      `json:"offset,omitempty"`
}

// encodeEndErrors is the import_leases.end_errors document of diags.
func encodeEndErrors(diags []Diagnostic) ([]byte, error) {
	doc, err := json.Marshal(encodeStored(diags))
	if err != nil {
		return nil, fmt.Errorf("encoding the cause of the end of the import: %w", err)
	}
	return doc, nil
}

// encodeStored is diags as the rows of the imports keep findings
// (import_leases.end_errors, the contributions of units).
func encodeStored(diags []Diagnostic) []storedDiagnostic {
	out := make([]storedDiagnostic, len(diags))
	for i, d := range diags {
		out[i] = storedDiagnostic{Code: d.Code, Path: d.Path, Key: d.Key, Reason: d.Reason, Line: d.Line,
			Column: d.Column, Cycle: d.Cycle, Existing: d.Existing, Section: d.section, Index: d.index, Offset: d.offset}
	}
	return out
}

// decodeStored is the findings of their stored form.
func decodeStored(in []storedDiagnostic) []Diagnostic {
	out := make([]Diagnostic, len(in))
	for i, d := range in {
		out[i] = Diagnostic{Code: d.Code, Path: d.Path, Key: d.Key, Reason: d.Reason, Line: d.Line,
			Column: d.Column, Cycle: d.Cycle, Existing: d.Existing, section: d.Section, index: d.Index, offset: d.Offset}
	}
	return out
}

// storedEndErrors decodes the findings an executor gave up its lease with;
// none stored: the executor was lost.
func storedEndErrors(stored []byte) ([]Diagnostic, error) {
	if stored == nil {
		return []Diagnostic{DiagExecutorLost()}, nil
	}
	var in []storedDiagnostic
	if err := json.Unmarshal(stored, &in); err != nil {
		return nil, fmt.Errorf("decoding the findings the executor gave up its lease with: %w", err)
	}
	if len(in) == 0 {
		return []Diagnostic{DiagExecutorLost()}, nil
	}
	return decodeStored(in), nil
}

package imports

// cleanup.go — the sweeper of the import (INV-10, INV-23, INV-25, INV-32,
// FR-020): the protocol of the pin attempts and their objects, the life of
// the uploads of both paths, the reconciliation of the imports/ prefix, the
// queue of object keys and the terms of reports, slots, reservations,
// tokens, renderings and the call log. Every pass is idempotent and runs on
// every replica; rows are taken with SKIP LOCKED or by conditional updates,
// so concurrent sweepers do not repeat each other's work.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"skein-api/internal/attachments"
)

const (
	// UploadWindow is the least time an unused upload of path (b) lives
	// after its permission (FR-012); path (a) lives the threshold of the
	// instance's sweep of pending attachments.
	UploadWindow = time.Hour
	// CallLogTerm is how long an import call with a file is logged: the
	// sliding hour of the hourly limit.
	CallLogTerm = time.Hour
	// CleanupInterval is how often the sweeper runs its pass: well inside
	// the quiet term of a settled attempt and the hour of every term.
	CleanupInterval = time.Minute
	// ReconcileInterval is how often the sweeper walks the imports/ prefix
	// of the storage.
	ReconcileInterval = time.Hour
	// cleanupBatch bounds the rows one batch of a step takes.
	cleanupBatch = 100
	// cleanupPassBudget bounds one pass: a step whose batch came back full
	// takes the next batch at once until it is drained or the budget is
	// spent, so a backlog is worked off within the pass, not one batch per
	// interval.
	cleanupPassBudget = 45 * time.Second
)

// ObjectRemover is what the sweeper needs from the storage.
type ObjectRemover interface {
	// RemoveObject deletes the object; a missing object is not an error.
	RemoveObject(ctx context.Context, key string) error
	// ListKeys streams every key under prefix.
	ListKeys(ctx context.Context, prefix string, fn func(key string) error) error
}

// Cleaner sweeps the import. Objects nil (the storage is disabled): the
// passes over rows run, the keys wait in their rows and in the queue.
type Cleaner struct {
	Pool    *pgxpool.Pool
	Objects ObjectRemover
	// PendingMaxAge is the threshold of the sweep of pending attachments
	// (SKEIN_ATTACHMENT_PENDING_MAX_AGE): the window of a path (a) upload.
	PendingMaxAge time.Duration
}

// RunCleaner runs a pass every CleanupInterval and walks the imports/
// prefix every ReconcileInterval until ctx ends; done closes when it has
// returned, so the teardown waits for a pass under way.
func RunCleaner(ctx context.Context, c *Cleaner, done chan<- struct{}) {
	defer close(done)
	t := time.NewTicker(CleanupInterval)
	defer t.Stop()
	var reconciled time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if err := c.Pass(ctx); err != nil && ctx.Err() == nil {
			slog.ErrorContext(ctx, "import sweep pass failed", "error", err.Error())
		}
		if time.Since(reconciled) >= ReconcileInterval {
			reconciled = time.Now()
			if err := c.Reconcile(ctx); err != nil && ctx.Err() == nil {
				slog.ErrorContext(ctx, "import reconcile failed", "error", err.Error())
			}
		}
	}
}

// removeSeam, when set by a test, answers a removal instead of the storage
// when it returns a non-nil error.
var removeSeam func(key string) error

func (c *Cleaner) remove(ctx context.Context, key string) error {
	if removeSeam != nil {
		if err := removeSeam(key); err != nil {
			return err
		}
	}
	return c.Objects.RemoveObject(ctx, key)
}

// Pass runs one pass of every step but the reconciliation of the prefix;
// without a storage the steps that remove objects wait for one.
// A failed step is logged and does not stop the next one; the error of the
// pass joins them.
func (c *Cleaner) Pass(ctx context.Context) error {
	cur := &sweepCursor{}
	once := func(f func(context.Context) error) func(context.Context) (int, error) {
		return func(ctx context.Context) (int, error) { return 0, f(ctx) }
	}
	steps := []sweepStep{
		{"pin attempts", once(c.settleAttempts), false},
		{"pin attempt objects", func(ctx context.Context) (int, error) { return c.sweepAttemptObjects(ctx, cur) }, true},
		{"waiting uploads", c.expireUploads, false},
		{"path (b) bytes", c.dropUsedBytes, false},
		{"upload rows", c.dropUploads, false},
		{"failed records", c.dropFailedRecords, false},
		{"held charges", func(ctx context.Context) (int, error) { return SettleCharges(ctx, c.Pool, uuid.Nil) }, false},
		{"terms", once(c.terms), false},
		{"object queue", func(ctx context.Context) (int, error) { return c.drainQueue(ctx, cur) }, true},
	}
	var run []sweepStep
	for _, st := range steps {
		if !st.objects || c.Objects != nil {
			run = append(run, st)
		}
	}
	return runSweepSteps(ctx, SystemClock{}, run, cleanupPassBudget)
}

// sweepStep is one step of a sweep pass: run removes one batch and tells
// how many rows it took; objects marks a step that needs the storage.
type sweepStep struct {
	name    string
	run     func(context.Context) (int, error)
	objects bool
}

// runSweepSteps runs the steps of one pass within budget. The budget is
// shared by the steps: each runs, within a context that ends with its
// share, until it has no full batch left or its share is spent, and a
// share it leaves goes to the steps after it. A step with a backlog thus
// cannot take the pass from the steps after it.
func runSweepSteps(ctx context.Context, clock Clock, steps []sweepStep, budget time.Duration) error {
	deadline := clock.Elapsed() + budget
	var errs []error
	for k, st := range steps {
		share := max(deadline-clock.Elapsed(), 0) / time.Duration(len(steps)-k)
		sctx, cancel := windowContext(ctx, clock, share)
		for {
			n, err := st.run(sctx)
			if ctx.Err() != nil {
				cancel()
				return ctx.Err()
			}
			if err != nil {
				slog.ErrorContext(ctx, "import sweep step failed", "step", st.name, "error", err.Error())
				errs = append(errs, fmt.Errorf("%s: %w", st.name, err))
			}
			if n < cleanupBatch || sctx.Err() != nil {
				break
			}
		}
		cancel()
	}
	return errors.Join(errs...)
}

// sweepCursor is where the steps of one pass that keep rows past a batch
// went on from: the settled attempts by their transition, and the queued
// keys whose removal failed in this pass, retried by the next one so they
// do not hold the keys after them.
type sweepCursor struct {
	attemptAt time.Time
	attemptID uuid.UUID
	failed    []string
}

// settleAttempts moves the attempts that did not win: written → lost when
// their upload is no longer waiting, writing / written → abandoned past
// their deadline. The winning transition is conditional on written, so an
// attempt this pass settles can no longer win, and its object is removed
// only after this transition.
func (c *Cleaner) settleAttempts(ctx context.Context) error {
	if _, err := c.Pool.Exec(ctx, `
UPDATE import_pin_attempts a SET state = 'lost', state_changed_at = now()
  FROM import_uploads u
 WHERE u.id = a.upload_id AND a.state = 'written' AND u.state <> 'waiting'`); err != nil {
		return fmt.Errorf("settling lost pin attempts: %w", err)
	}
	if _, err := c.Pool.Exec(ctx, `
UPDATE import_pin_attempts SET state = 'abandoned', state_changed_at = now()
 WHERE state IN ('writing', 'written') AND deadline <= now()`); err != nil {
		return fmt.Errorf("settling abandoned pin attempts: %w", err)
	}
	return nil
}

// sweepAttemptObjects removes the object of every lost or abandoned
// attempt on every pass until the quiet term after its transition has
// passed — a late write of the attempt within the term is removed too —
// then removes the row after one more successful removal. A failed removal
// keeps the row for the next pass.
func (c *Cleaner) sweepAttemptObjects(ctx context.Context, cur *sweepCursor) (int, error) {
	type tomb struct {
		id    uuid.UUID
		key   string
		at    time.Time
		quiet bool
	}
	rows, err := c.Pool.Query(ctx, `
SELECT id, object_key, state_changed_at, state_changed_at <= now() - make_interval(secs => $1)
  FROM import_pin_attempts
 WHERE state IN ('lost', 'abandoned') AND (state_changed_at, id) > ($3::timestamptz, $4::uuid)
 ORDER BY state_changed_at, id LIMIT $2`, SweepQuietTerm.Seconds(), cleanupBatch, cur.attemptAt, cur.attemptID)
	if err != nil {
		return 0, fmt.Errorf("reading the settled pin attempts: %w", err)
	}
	tombs, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (tomb, error) {
		var t tomb
		return t, row.Scan(&t.id, &t.key, &t.at, &t.quiet)
	})
	if err != nil {
		return 0, fmt.Errorf("reading the settled pin attempts: %w", err)
	}
	if len(tombs) > 0 {
		last := tombs[len(tombs)-1]
		cur.attemptAt, cur.attemptID = last.at, last.id
	}
	var errs []error
	for _, t := range tombs {
		if err := c.remove(ctx, t.key); err != nil {
			errs = append(errs, fmt.Errorf("removing %s: %w", t.key, err))
			continue
		}
		if !t.quiet {
			continue
		}
		if _, err := c.Pool.Exec(ctx, `DELETE FROM import_pin_attempts WHERE id = $1 AND state IN ('lost', 'abandoned')`,
			t.id); err != nil {
			return 0, fmt.Errorf("removing the pin attempt: %w", err)
		}
	}
	return len(tombs), errors.Join(errs...)
}

// expireUploads moves a waiting upload past its window — whose form has
// expired and which has no attempt writing — to expired by age alone; on
// path (a) its pending attachment goes in the same transaction. The upload
// object is queued for removal. The pin's winning transaction locks the
// upload and requires waiting, so the two end in one order: pinned with its
// copy, or expired with nothing to confirm (INV-23).
func (c *Cleaner) expireUploads(ctx context.Context) (int, error) {
	n := 0
	err := pgx.BeginTxFunc(ctx, c.Pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
SELECT u.id, u.attachment_id FROM import_uploads u
 WHERE u.state = 'waiting' AND u.form_expires_at <= now()
   AND u.created_at <= now() - make_interval(secs => CASE WHEN u.kind = $1 THEN $2::float8 ELSE $3::float8 END)
   AND NOT EXISTS (SELECT 1 FROM import_pin_attempts a
                    WHERE a.upload_id = u.id AND a.state IN ('writing', 'written'))
 ORDER BY u.created_at LIMIT $4
   FOR UPDATE OF u SKIP LOCKED`, UploadKindProject, UploadWindow.Seconds(), c.PendingMaxAge.Seconds(), cleanupBatch)
		if err != nil {
			return fmt.Errorf("selecting expired uploads: %w", err)
		}
		type expiring struct {
			id         uuid.UUID
			attachment *uuid.UUID
		}
		list, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (expiring, error) {
			var x expiring
			return x, row.Scan(&x.id, &x.attachment)
		})
		if err != nil {
			return fmt.Errorf("selecting expired uploads: %w", err)
		}
		n = len(list)
		for _, x := range list {
			if x.attachment != nil {
				if _, err := tx.Exec(ctx, `DELETE FROM attachments WHERE id = $1 AND status = 'pending'`, *x.attachment); err != nil {
					return fmt.Errorf("removing the pending attachment of the upload: %w", err)
				}
			}
			if _, err := tx.Exec(ctx, `
WITH up AS (UPDATE import_uploads SET state = 'expired' WHERE id = $1 RETURNING upload_key)
INSERT INTO import_object_sweep (object_key) SELECT upload_key FROM up ON CONFLICT DO NOTHING`, x.id); err != nil {
				return fmt.Errorf("expiring the upload: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return n, nil
}

// dropUsedBytes queues the bytes of a path (b) upload once its record has
// ended (succeeded or failed): the uploaded object and the pinned copy. The
// winning attempt row goes in the same transaction: an upload without one
// has had its bytes queued, and a repeat by it reads no bytes (INV-32). A
// partial record keeps its bytes for the continuation.
func (c *Cleaner) dropUsedBytes(ctx context.Context) (int, error) {
	n := 0
	err := pgx.BeginTxFunc(ctx, c.Pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
SELECT u.id FROM import_uploads u JOIN imports i ON i.id = u.import_record_id
 WHERE u.kind = $1 AND u.state = 'used' AND i.state IN ('succeeded', 'failed')
   AND EXISTS (SELECT 1 FROM import_pin_attempts a WHERE a.upload_id = u.id AND a.state = 'won')
 ORDER BY i.finished_at LIMIT $2
   FOR UPDATE OF u SKIP LOCKED`, UploadKindProject, cleanupBatch)
		if err != nil {
			return fmt.Errorf("selecting the bytes of ended imports: %w", err)
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
		if err != nil {
			return fmt.Errorf("selecting the bytes of ended imports: %w", err)
		}
		n = len(ids)
		if len(ids) == 0 {
			return nil
		}
		if _, err := tx.Exec(ctx, `
INSERT INTO import_object_sweep (object_key)
SELECT upload_key FROM import_uploads WHERE id = ANY($1::uuid[])
UNION SELECT snapshot_key FROM import_uploads WHERE id = ANY($1::uuid[]) AND snapshot_key IS NOT NULL
ON CONFLICT DO NOTHING`, ids); err != nil {
			return fmt.Errorf("queueing the bytes of ended imports: %w", err)
		}
		if _, err := tx.Exec(ctx, `DELETE FROM import_pin_attempts WHERE upload_id = ANY($1::uuid[]) AND state = 'won'`,
			ids); err != nil {
			return fmt.Errorf("removing the winning attempts of ended imports: %w", err)
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return n, nil
}

// dropUploads removes the upload rows whose life is over, after their keys
// are queued: a pinned or used upload past its retry window R, an expired
// one R after its permission (the window of INV-32 in which it answers
// upload_missing). The settled attempts of an upload keep it until their
// quiet term ends. The pinned copy of path (a) is the confirmed attachment
// of the issue and is never queued.
func (c *Cleaner) dropUploads(ctx context.Context) (int, error) {
	n := 0
	err := pgx.BeginTxFunc(ctx, c.Pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
SELECT u.id FROM import_uploads u
 WHERE ((u.state IN ('pinned', 'used') AND u.retry_until <= now())
     OR (u.state = 'expired' AND u.created_at <= now() - make_interval(secs => $1)))
   AND NOT EXISTS (SELECT 1 FROM import_pin_attempts a WHERE a.upload_id = u.id AND a.state <> 'won')
   AND NOT EXISTS (SELECT 1 FROM imports i WHERE i.id = u.import_record_id AND i.state = 'running')
 ORDER BY u.created_at LIMIT $2
   FOR UPDATE OF u SKIP LOCKED`, RetryWindow.Seconds(), cleanupBatch)
		if err != nil {
			return fmt.Errorf("selecting uploads past their window: %w", err)
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
		if err != nil {
			return fmt.Errorf("selecting uploads past their window: %w", err)
		}
		n = len(ids)
		if len(ids) == 0 {
			return nil
		}
		if err := queueUploadKeys(ctx, tx, `id = ANY($1::uuid[])`, ids); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM import_uploads WHERE id = ANY($1::uuid[])`, ids); err != nil {
			return fmt.Errorf("removing uploads past their window: %w", err)
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return n, nil
}

// queueUploadKeys queues the object keys of the uploads the condition on
// import_uploads selects (bound to $1): the uploaded object, the pinned copy
// of path (b) and the copies of every attempt but the winner of path (a),
// which is the confirmed attachment.
func queueUploadKeys(ctx context.Context, tx pgx.Tx, cond string, arg any) error {
	if _, err := tx.Exec(ctx, `
INSERT INTO import_object_sweep (object_key)
SELECT upload_key FROM import_uploads WHERE `+cond+`
UNION SELECT snapshot_key FROM import_uploads WHERE (`+cond+`) AND kind = '`+UploadKindProject+`' AND snapshot_key IS NOT NULL
UNION SELECT a.object_key FROM import_pin_attempts a JOIN import_uploads u ON u.id = a.upload_id
       WHERE (`+qualified(cond)+`) AND NOT (u.kind = '`+UploadKindAttachment+`' AND a.state = 'won')
ON CONFLICT DO NOTHING`, arg); err != nil {
		return fmt.Errorf("queueing the objects of uploads: %w", err)
	}
	return nil
}

// qualified prefixes the columns of an upload condition with u.
func qualified(cond string) string { return "u." + cond }

// dropFailedRecords removes the failed records whose report is past its
// term (INV-25): available ReportAvailable after the record ended, then due
// for removal. The passes of the sweep (every CleanupInterval) remove them
// in batches of cleanupBatch, skipping records locked elsewhere, so a due
// record waits for a pass with room for it. The space gets back what their
// snapshots and the renderings of them were charged; the uploads that made
// them go too, their keys queued; their report slots go with them — the
// only way the slot of a failed record is freed. A partial record is not
// removed here: its slot is held until a continuation takes it over
// (acceptContinuation).
func (c *Cleaner) dropFailedRecords(ctx context.Context) (int, error) {
	n := 0
	err := pgx.BeginTxFunc(ctx, c.Pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
SELECT i.id, i.project_id FROM imports i
 WHERE i.state = 'failed' AND i.finished_at <= now() - make_interval(secs => $1)
 ORDER BY i.finished_at LIMIT $2
   FOR UPDATE OF i SKIP LOCKED`, ReportAvailable.Seconds(), cleanupBatch)
		if err != nil {
			return fmt.Errorf("selecting expired failed imports: %w", err)
		}
		type expired struct{ id, project uuid.UUID }
		list, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (expired, error) {
			var x expired
			return x, row.Scan(&x.id, &x.project)
		})
		if err != nil {
			return fmt.Errorf("selecting expired failed imports: %w", err)
		}
		n = len(list)
		if len(list) == 0 {
			return nil
		}
		ids := make([]uuid.UUID, len(list))
		projectOf := make(map[uuid.UUID]uuid.UUID, len(list))
		for i, x := range list {
			ids[i] = x.id
			projectOf[x.id] = x.project
		}
		// Every byte is given back once (INV-31): only what this
		// transaction removes is refunded. The snapshots are locked first:
		// a rendering of one of them that is being written is waited for
		// and then seen below, and none can be written after, so no
		// rendering goes with its snapshot by the cascade unrefunded. The
		// renderings go next, by a statement of their own: one a concurrent
		// SweepRenderings holds is waited for, and, removed and refunded
		// there, is not seen here.
		if _, err := tx.Exec(ctx, `
SELECT 1 FROM import_result_snapshots WHERE import_record_id = ANY($1::uuid[]) FOR UPDATE`, ids); err != nil {
			return fmt.Errorf("locking the snapshots of expired failed imports: %w", err)
		}
		// A charge of these records still held by its reservation (an
		// atomic pass or the janitor ended them, and the move after the
		// commit has not run) is moved to the counter first, so the refunds
		// below take back what the counter holds; the cascade would remove
		// the reservation without it.
		if _, err := tx.Exec(ctx, `
WITH charged AS (
    DELETE FROM import_storage_reservations
     WHERE charged AND import_record_id = ANY($1::uuid[])
    RETURNING space_id, bytes
), by_space AS (
    SELECT space_id, sum(bytes)::bigint AS bytes FROM charged GROUP BY space_id
)
INSERT INTO space_storage_usage (space_id, bytes, updated_at)
SELECT space_id, bytes, now() FROM by_space
ON CONFLICT (space_id) DO UPDATE
   SET bytes = space_storage_usage.bytes + EXCLUDED.bytes, updated_at = now()`, ids); err != nil {
			return fmt.Errorf("moving the held charges of expired failed imports: %w", err)
		}
		refund := map[uuid.UUID]int64{}
		for _, q := range []struct{ what, sql string }{
			{"renderings", `
DELETE FROM import_renderings r USING import_result_snapshots s
 WHERE s.id = r.snapshot_id AND s.import_record_id = ANY($1::uuid[])
RETURNING s.import_record_id, r.size_bytes`},
			{"snapshots", `
DELETE FROM import_result_snapshots WHERE import_record_id = ANY($1::uuid[])
RETURNING import_record_id, size_bytes`},
		} {
			gone, err := tx.Query(ctx, q.sql, ids)
			if err != nil {
				return fmt.Errorf("removing the %s of expired failed imports: %w", q.what, err)
			}
			var (
				record uuid.UUID
				size   int64
			)
			if _, err := pgx.ForEachRow(gone, []any{&record, &size}, func() error {
				refund[projectOf[record]] += size
				return nil
			}); err != nil {
				return fmt.Errorf("removing the %s of expired failed imports: %w", q.what, err)
			}
		}
		if err := queueUploadKeys(ctx, tx, `import_record_id = ANY($1::uuid[])`, ids); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM imports WHERE id = ANY($1::uuid[])`, ids); err != nil {
			return fmt.Errorf("removing expired failed imports: %w", err)
		}
		for project, bytes := range refund {
			if bytes == 0 {
				continue
			}
			if err := attachments.AdjustStorage(ctx, tx, project, -bytes); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return n, nil
}

// terms removes what lives by a term: attempts past their expiry (their
// slots and renderings go with them), admitted slots past their deadline,
// the reservations of passes that ended without releasing them, expired
// result tokens and the renderings no live token reads (the space gets
// their charge back once), and the call log past its hour.
func (c *Cleaner) terms(ctx context.Context) error {
	var slots, reservations int64
	err := pgx.BeginTxFunc(ctx, c.Pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		steps := []struct {
			what    string
			sql     string
			args    []any
			removed *int64
		}{
			{"attempts", `DELETE FROM import_attempts WHERE expires_at <= now()`, nil, nil},
			{"admitted slots", `DELETE FROM import_report_slots WHERE state = 'admitted' AND deadline <= now()`, nil, &slots},
			{"abandoned reservations", `
DELETE FROM import_storage_reservations r USING imports i
 WHERE i.id = r.import_record_id AND NOT r.charged AND (i.state <> 'running' OR r.pass_no <> i.pass_no)`, nil, &reservations},
			{"call log", `DELETE FROM import_file_calls WHERE called_at <= now() - make_interval(secs => $1)`,
				[]any{CallLogTerm.Seconds()}, nil},
		}
		for _, st := range steps {
			tag, err := tx.Exec(ctx, st.sql, st.args...)
			if err != nil {
				return fmt.Errorf("removing %s: %w", st.what, err)
			}
			if st.removed != nil {
				*st.removed = tag.RowsAffected()
			}
		}
		if _, err := SweepRenderings(ctx, tx, time.Now()); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return err
	}
	importSlotEventsTotal.WithLabelValues("expired").Add(float64(slots))
	importReservationEventsTotal.WithLabelValues("abandoned").Add(float64(reservations))
	return nil
}

// drainQueue removes the queued objects; a key leaves the queue only after
// its object is removed.
func (c *Cleaner) drainQueue(ctx context.Context, cur *sweepCursor) (int, error) {
	rows, err := c.Pool.Query(ctx, `
SELECT object_key FROM import_object_sweep
 WHERE NOT (object_key = ANY(coalesce($2::text[], '{}')))
 ORDER BY enqueued_at LIMIT $1`, cleanupBatch, cur.failed)
	if err != nil {
		return 0, fmt.Errorf("reading the object queue: %w", err)
	}
	keys, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return 0, fmt.Errorf("reading the object queue: %w", err)
	}
	var errs []error
	for _, key := range keys {
		if err := c.remove(ctx, key); err != nil {
			cur.failed = append(cur.failed, key)
			errs = append(errs, fmt.Errorf("removing %s: %w", key, err))
			continue
		}
		if _, err := c.Pool.Exec(ctx, `DELETE FROM import_object_sweep WHERE object_key = $1`, key); err != nil {
			return 0, fmt.Errorf("dequeuing %s: %w", key, err)
		}
	}
	return len(keys), errors.Join(errs...)
}

// Reconcile walks the imports/ prefix of the storage and removes every key
// no row refers to: an upload, a pinned copy, a pin attempt, an attachment
// or the queue. A row is always written before its object, so a key listed
// before its row is created cannot exist; a lookup that fails removes
// nothing.
func (c *Cleaner) Reconcile(ctx context.Context) error {
	if c.Objects == nil {
		return nil
	}
	batch := make([]string, 0, cleanupBatch)
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		rows, err := c.Pool.Query(ctx, `
SELECT k FROM unnest($1::text[]) AS k
 WHERE NOT EXISTS (SELECT 1 FROM import_uploads WHERE upload_key = k)
   AND NOT EXISTS (SELECT 1 FROM import_uploads WHERE snapshot_key = k)
   AND NOT EXISTS (SELECT 1 FROM import_pin_attempts WHERE object_key = k)
   AND NOT EXISTS (SELECT 1 FROM attachments WHERE s3_key = k)
   AND NOT EXISTS (SELECT 1 FROM import_object_sweep WHERE object_key = k)`, batch)
		if err != nil {
			return fmt.Errorf("looking up the rows of the listed keys: %w", err)
		}
		orphans, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return fmt.Errorf("looking up the rows of the listed keys: %w", err)
		}
		batch = batch[:0]
		for _, key := range orphans {
			if err := c.remove(ctx, key); err != nil {
				slog.WarnContext(ctx, "import reconcile: removing an orphan failed", "key", key, "error", err.Error())
			}
		}
		return nil
	}
	listErr := c.Objects.ListKeys(ctx, attachments.ImportKeyPrefix, func(key string) error {
		batch = append(batch, key)
		if len(batch) >= cleanupBatch {
			return flush()
		}
		return nil
	})
	if err := flush(); err != nil {
		return errors.Join(listErr, err)
	}
	if listErr != nil {
		return fmt.Errorf("listing the imports/ prefix: %w", listErr)
	}
	return nil
}

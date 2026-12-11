package imports

// cleanup_gaps_test.go — the sweeper beyond its happy paths: a step that
// fails reports the failure of its own statement and keeps what it did not
// finish, a backlog of every step is worked off within one pass, a failed
// removal does not hold the rest of its batch, the refunds of the failed
// records reach every space, and the walk of the imports/ prefix checks
// each listed key once, batch by batch.

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"skein-api/internal/attachments"
)

// failWhileHeld runs call while hold, run in a transaction of its own,
// holds what call needs, and cancels the statement of call that waits for
// it (query_canceled). It returns what call answered. A call that answers
// before it waits for the held rows fails the test: it never met them.
func failWhileHeld(t *testing.T, pool *pgxpool.Pool, hold string, args []any, call func() error) error {
	t.Helper()
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, hold, args...); err != nil {
		t.Fatalf("holding %q: %v", hold, err)
	}
	var holder int32
	if err := tx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&holder); err != nil {
		t.Fatal(err)
	}
	answers := make(chan error, 1)
	go func() { answers <- call() }()
	for deadline := time.Now().Add(30 * time.Second); ; {
		select {
		case err := <-answers:
			t.Fatalf("the call answered %v before it waited for %q", err, hold)
		default:
		}
		var cancelled int
		if err := pool.QueryRow(ctx, `
SELECT count(*) FILTER (WHERE pg_cancel_backend(pid)) FROM pg_stat_activity
 WHERE $1::int = ANY(pg_blocking_pids(pid))`, holder).Scan(&cancelled); err != nil {
			t.Fatalf("cancelling the statements waiting for %q: %v", hold, err)
		}
		if cancelled > 0 {
			_ = tx.Rollback(ctx)
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the call did not wait for %q", hold)
		}
		time.Sleep(20 * time.Millisecond)
	}
	select {
	case err := <-answers:
		return err
	case <-time.After(60 * time.Second):
		t.Fatalf("the call did not answer after its statement was cancelled")
	}
	return nil
}

// wantCancelledStatement: err has the cancelled statement as its cause,
// not a later failure of the same transaction nor nothing.
func wantCancelledStatement(t *testing.T, what string, err error) {
	t.Helper()
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "57014" {
		t.Errorf("%s answered %v; want the cancelled statement as its cause", what, err)
	}
}

// gapUploads inserts n project uploads of alice in p in state, permitted
// age ago (their forms expired as long ago); pinned and used ones have a
// pinned copy and a retry window that ends retryIn from now, and record
// is their import record (nil for none). It returns their ids.
func (e *cEnv) gapUploads(n int, state string, age, retryIn time.Duration, record *uuid.UUID) []uuid.UUID {
	e.t.Helper()
	stamp := fmt.Sprintf("gap-%d-", time.Now().UnixNano())
	rows, err := e.pool.Query(context.Background(), `
INSERT INTO import_uploads (kind, project_id, created_by, filename, size_bytes, state, upload_key,
       descriptor_token_digest, form, created_at, form_expires_at,
       snapshot_key, snapshot_sha256, pinned_at, retry_until, import_record_id)
SELECT 'project', $1, $2, 'plan.json', 1, $3::text, $4::text || g, sha256(($4::text || g)::bytea), '{}'::jsonb,
       now() - make_interval(secs => $5), now() - make_interval(secs => $5),
       CASE WHEN $3::text IN ('pinned', 'used') THEN $6::text || g END,
       CASE WHEN $3::text IN ('pinned', 'used') THEN sha256(($6::text || g)::bytea) END,
       CASE WHEN $3::text IN ('pinned', 'used') THEN now() - make_interval(secs => $5) END,
       CASE WHEN $3::text IN ('pinned', 'used') THEN now() + make_interval(secs => $7) END,
       $8::uuid
  FROM generate_series(1, $9::int) AS g
RETURNING id`, e.p, e.alice, state, UploadKeyPrefix+stamp, age.Seconds(), SnapshotKeyPrefix+stamp,
		retryIn.Seconds(), record, n)
	if err != nil {
		e.t.Fatalf("seeding %d %s uploads: %v", n, state, err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		e.t.Fatalf("seeding %d %s uploads: %v", n, state, err)
	}
	return ids
}

// winningAttempts gives each upload a won attempt whose object is its
// pinned copy, and returns their ids in the order of uploads.
func (e *cEnv) winningAttempts(uploads []uuid.UUID) []uuid.UUID {
	e.t.Helper()
	var ids []uuid.UUID
	for _, up := range uploads {
		var id uuid.UUID
		if err := e.pool.QueryRow(context.Background(), `
INSERT INTO import_pin_attempts (upload_id, object_key, state, deadline)
SELECT id, snapshot_key, 'won', now() FROM import_uploads WHERE id = $1
RETURNING id`, up).Scan(&id); err != nil {
			e.t.Fatalf("seeding the won attempt of %s: %v", up, err)
		}
		ids = append(ids, id)
	}
	return ids
}

// expiredFailedRecord seeds a failed record of project whose report term
// is over; its snapshot is charged size bytes.
func (e *cEnv) expiredFailedRecord(project uuid.UUID, name string, size int64) uuid.UUID {
	e.t.Helper()
	rec := e.seedRecord(project, fmt.Sprintf("%s-%d", name, time.Now().UnixNano()), RecordFailed, []byte(name))
	e.exec(`UPDATE import_result_snapshots SET size_bytes = $2 WHERE import_record_id = $1`, rec, size)
	e.exec(`UPDATE imports SET finished_at = now() - make_interval(secs => $2) WHERE id = $1`,
		rec, (ReportAvailable + time.Minute).Seconds())
	return rec
}

// chargeSpaceOf adds n bytes to the counter of the space of project.
func (e *cEnv) chargeSpaceOf(project uuid.UUID, n int64) {
	e.t.Helper()
	ctx := context.Background()
	if err := pgx.BeginTxFunc(ctx, e.pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		return attachments.AdjustStorage(ctx, tx, project, n)
	}); err != nil {
		e.t.Fatal(err)
	}
}

// TestSweepSteps_CancelledPassRunsNoLaterStep: once the context of the pass
// ends, the pass returns its end and no later step runs.
func TestSweepSteps_CancelledPassRunsNoLaterStep(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	firstRuns := 0
	var later []string
	steps := []sweepStep{
		{name: "first", run: func(context.Context) (int, error) {
			firstRuns++
			cancel()
			return cleanupBatch, nil
		}},
		{name: "second", run: func(context.Context) (int, error) {
			later = append(later, "second")
			return 0, nil
		}},
	}
	err := runSweepSteps(ctx, SystemClock{}, steps, time.Minute)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("the cancelled pass answered %v, want its cancellation", err)
	}
	if firstRuns != 1 || len(later) != 0 {
		t.Errorf("after the cancellation the first step ran %d times and the later steps %v; want once and none",
			firstRuns, later)
	}
}

// listedObjects is an ObjectRemover over a fixed listing: it lists keys in
// order, then answers err; afterKey, when set, runs after the callback of
// the key at index i returned. It counts the removals of each key.
type listedObjects struct {
	mu       sync.Mutex
	keys     []string
	err      error
	afterKey func(i int)
	removed  map[string]int
}

func (l *listedObjects) RemoveObject(_ context.Context, key string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.removed == nil {
		l.removed = map[string]int{}
	}
	l.removed[key]++
	return nil
}

func (l *listedObjects) ListKeys(_ context.Context, _ string, fn func(key string) error) error {
	for i, k := range l.keys {
		if err := fn(k); err != nil {
			return err
		}
		if l.afterKey != nil {
			l.afterKey(i)
		}
	}
	return l.err
}

func (l *listedObjects) removals() map[string]int {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make(map[string]int, len(l.removed))
	for k, n := range l.removed {
		out[k] = n
	}
	return out
}

// orphanUploadKeys are n keys under the upload prefix that no row refers to.
func orphanUploadKeys(n int) []string {
	keys := make([]string, n)
	for i := range keys {
		keys[i] = UploadKeyPrefix + uuid.NewString()
	}
	return keys
}

// TestCleanup_ReconcileWithoutRows: the walk needs no database when the
// storage is off or lists nothing, and a listing the storage stops with an
// error is answered with that error.
func TestCleanup_ReconcileWithoutRows(t *testing.T) {
	ctx := context.Background()
	t.Run("no storage: nothing is walked", func(t *testing.T) {
		if err := (&Cleaner{}).Reconcile(ctx); err != nil {
			t.Errorf("the walk without a storage answered %v, want nothing", err)
		}
	})
	t.Run("a failed listing is the error of the walk", func(t *testing.T) {
		refused := errors.New("the storage refused the listing")
		if err := (&Cleaner{Objects: &listedObjects{err: refused}}).Reconcile(ctx); !errors.Is(err, refused) {
			t.Errorf("the walk over a refused listing answered %v, want the refusal", err)
		}
	})
}

// TestCleanup_ReconcileBatches: a lone orphan is removed; a listing longer
// than two batches has every orphan removed exactly once, and a full batch
// is checked and removed while the walk goes on, not after it.
func TestCleanup_ReconcileBatches(t *testing.T) {
	e := newCEnv(t)
	ctx := context.Background()

	t.Run("a single listed orphan", func(t *testing.T) {
		keys := orphanUploadKeys(1)
		objs := &listedObjects{keys: keys}
		if err := (&Cleaner{Pool: e.pool, Objects: objs}).Reconcile(ctx); err != nil {
			t.Fatal(err)
		}
		if got := objs.removals(); got[keys[0]] != 1 || len(got) != 1 {
			t.Errorf("the walk removed %v, want the lone orphan once", got)
		}
	})

	t.Run("more than two batches", func(t *testing.T) {
		keys := orphanUploadKeys(2*cleanupBatch + 1)
		objs := &listedObjects{keys: keys}
		seen := -1
		objs.afterKey = func(i int) {
			if i == cleanupBatch-1 {
				seen = len(objs.removals())
			}
		}
		if err := (&Cleaner{Pool: e.pool, Objects: objs}).Reconcile(ctx); err != nil {
			t.Fatal(err)
		}
		if seen != cleanupBatch {
			t.Errorf("%d orphans were removed once the first %d keys were listed, want the whole batch", seen, cleanupBatch)
		}
		got := objs.removals()
		if len(got) != len(keys) {
			t.Errorf("the walk removed %d distinct keys, want %d", len(got), len(keys))
		}
		for _, k := range keys {
			if got[k] != 1 {
				t.Errorf("the orphan %s was removed %d times, want once", k, got[k])
			}
		}
	})
}

// TestCleanup_StepFailuresAreReported: when a statement of a step fails,
// the step answers that failure as its cause and leaves what the failed
// statement would have changed for the next pass.
func TestCleanup_StepFailuresAreReported(t *testing.T) {
	e := newCEnv(t)
	ctx := context.Background()
	c := e.sweeper
	cursor := func() *sweepCursor { return &sweepCursor{} }

	cases := []struct {
		name string
		// setup seeds the rows of the case and returns the statement that
		// holds what the failing statement needs, with its arguments, and
		// a check of what must be left after the failure.
		setup func(t *testing.T) (hold string, args []any, left func(t *testing.T))
		call  func() error
	}{
		{
			name: "settling the lost attempts",
			setup: func(t *testing.T) (string, []any, func(*testing.T)) {
				return `LOCK TABLE import_uploads IN ACCESS EXCLUSIVE MODE`, nil, nil
			},
			call: func() error { return c.settleAttempts(ctx) },
		},
		{
			name: "settling the abandoned attempts",
			setup: func(t *testing.T) (string, []any, func(*testing.T)) {
				up := e.projectUpload([]byte(`{"schema":"skein-import/v1","gap":"abandoned"}`))
				var id uuid.UUID
				if err := e.pool.QueryRow(ctx, `
INSERT INTO import_pin_attempts (upload_id, object_key, state, deadline)
VALUES ($1, $2, 'writing', now() - interval '1 second') RETURNING id`,
					up, SnapshotKeyPrefix+up.String()+"/"+uuid.NewString()).Scan(&id); err != nil {
					t.Fatal(err)
				}
				return `SELECT 1 FROM import_pin_attempts WHERE id = $1 FOR UPDATE`, []any{id}, func(t *testing.T) {
					if n := countOf(t, e.pool, `SELECT count(*) FROM import_pin_attempts WHERE id = $1 AND state = 'writing'`, id); n != 1 {
						t.Error("the attempt past its deadline changed although its transition failed")
					}
				}
			},
			call: func() error { return c.settleAttempts(ctx) },
		},
		{
			name: "reading the settled attempts",
			setup: func(t *testing.T) (string, []any, func(*testing.T)) {
				var removed []string
				setSeam(t, &removeSeam, func(key string) error {
					removed = append(removed, key)
					return nil
				})
				return `LOCK TABLE import_pin_attempts IN ACCESS EXCLUSIVE MODE`, nil, func(t *testing.T) {
					if len(removed) != 0 {
						t.Errorf("the failed read removed %v, want nothing", removed)
					}
				}
			},
			call: func() error { _, err := c.sweepAttemptObjects(ctx, cursor()); return err },
		},
		{
			name: "removing a quiet attempt row",
			setup: func(t *testing.T) (string, []any, func(*testing.T)) {
				up := e.projectUpload([]byte(`{"schema":"skein-import/v1","gap":"tomb"}`))
				key := SnapshotKeyPrefix + up.String() + "/" + uuid.NewString()
				e.mem.set(key, []byte("copy"))
				var id uuid.UUID
				if err := e.pool.QueryRow(ctx, `
INSERT INTO import_pin_attempts (upload_id, object_key, state, deadline, state_changed_at)
VALUES ($1, $2, 'lost', now(), now() - make_interval(secs => $3)) RETURNING id`,
					up, key, (SweepQuietTerm + time.Minute).Seconds()).Scan(&id); err != nil {
					t.Fatal(err)
				}
				return `SELECT 1 FROM import_pin_attempts WHERE id = $1 FOR UPDATE`, []any{id}, func(t *testing.T) {
					if n := countOf(t, e.pool, `SELECT count(*) FROM import_pin_attempts WHERE id = $1`, id); n != 1 {
						t.Error("the attempt row is gone although its removal failed")
					}
				}
			},
			call: func() error { _, err := c.sweepAttemptObjects(ctx, cursor()); return err },
		},
		{
			name: "selecting the waiting uploads past their window",
			setup: func(t *testing.T) (string, []any, func(*testing.T)) {
				return `LOCK TABLE import_uploads IN ACCESS EXCLUSIVE MODE`, nil, nil
			},
			call: func() error { _, err := c.expireUploads(ctx); return err },
		},
		{
			name: "removing the pending attachment of an expiring upload",
			setup: func(t *testing.T) (string, []any, func(*testing.T)) {
				up, _ := e.attachmentUpload(e.p, e.pPrefix, []byte(`{"schema":"skein-import/v1","gap":"pending"}`))
				e.ageUpload(up, 2*time.Hour)
				return `LOCK TABLE attachments IN ACCESS EXCLUSIVE MODE`, nil, func(t *testing.T) {
					if r := e.row(up); r.state != "waiting" || r.attStatus != "pending" {
						t.Errorf("the upload is %s with its attachment %q after the failure, want waiting with pending", r.state, r.attStatus)
					}
				}
			},
			call: func() error { _, err := c.expireUploads(ctx); return err },
		},
		{
			name: "expiring an upload and queueing its object",
			setup: func(t *testing.T) (string, []any, func(*testing.T)) {
				up := e.projectUpload([]byte(`{"schema":"skein-import/v1","gap":"expire"}`))
				e.ageUpload(up, 2*time.Hour)
				return `LOCK TABLE import_object_sweep IN ACCESS EXCLUSIVE MODE`, nil, func(t *testing.T) {
					if r := e.row(up); r.state != "waiting" {
						t.Errorf("the upload is %s after the failure, want waiting", r.state)
					}
				}
			},
			call: func() error { _, err := c.expireUploads(ctx); return err },
		},
		{
			name: "selecting the bytes of ended imports",
			setup: func(t *testing.T) (string, []any, func(*testing.T)) {
				return `LOCK TABLE import_uploads IN ACCESS EXCLUSIVE MODE`, nil, nil
			},
			call: func() error { _, err := c.dropUsedBytes(ctx); return err },
		},
		{
			name: "queueing the bytes of an ended import",
			setup: func(t *testing.T) (string, []any, func(*testing.T)) {
				rec := e.seedRecord(e.p, fmt.Sprintf("gap-q-%d", time.Now().UnixNano()), RecordSucceeded, []byte("q"))
				won := e.winningAttempts(e.gapUploads(1, "used", time.Hour, time.Hour, &rec))
				return `LOCK TABLE import_object_sweep IN ACCESS EXCLUSIVE MODE`, nil, func(t *testing.T) {
					if n := countOf(t, e.pool, `SELECT count(*) FROM import_pin_attempts WHERE id = $1`, won[0]); n != 1 {
						t.Error("the winning attempt went although its bytes were not queued")
					}
				}
			},
			call: func() error { _, err := c.dropUsedBytes(ctx); return err },
		},
		{
			name: "removing the winning attempt of an ended import",
			setup: func(t *testing.T) (string, []any, func(*testing.T)) {
				rec := e.seedRecord(e.p, fmt.Sprintf("gap-w-%d", time.Now().UnixNano()), RecordSucceeded, []byte("w"))
				up := e.gapUploads(1, "used", time.Hour, time.Hour, &rec)
				won := e.winningAttempts(up)
				return `SELECT 1 FROM import_pin_attempts WHERE id = $1 FOR UPDATE`, []any{won[0]}, func(t *testing.T) {
					if n := countOf(t, e.pool, `SELECT count(*) FROM import_object_sweep WHERE object_key =
					              (SELECT upload_key FROM import_uploads WHERE id = $1)`, up[0]); n != 0 {
						t.Error("the bytes stayed queued although the winning attempt was not removed")
					}
				}
			},
			call: func() error { _, err := c.dropUsedBytes(ctx); return err },
		},
		{
			name: "selecting the uploads past their window",
			setup: func(t *testing.T) (string, []any, func(*testing.T)) {
				return `LOCK TABLE import_uploads IN ACCESS EXCLUSIVE MODE`, nil, nil
			},
			call: func() error { _, err := c.dropUploads(ctx); return err },
		},
		{
			name: "queueing the objects of uploads past their window",
			setup: func(t *testing.T) (string, []any, func(*testing.T)) {
				up := e.gapUploads(1, "expired", RetryWindow+time.Hour, 0, nil)
				return `LOCK TABLE import_object_sweep IN ACCESS EXCLUSIVE MODE`, nil, func(t *testing.T) {
					if !e.uploadExists(up[0]) {
						t.Error("the upload went although its objects were not queued")
					}
				}
			},
			call: func() error { _, err := c.dropUploads(ctx); return err },
		},
		{
			name: "removing the uploads past their window",
			setup: func(t *testing.T) (string, []any, func(*testing.T)) {
				up := e.gapUploads(1, "pinned", RetryWindow+time.Hour, -time.Second, nil)
				won := e.winningAttempts(up)
				return `SELECT 1 FROM import_pin_attempts WHERE id = $1 FOR UPDATE`, []any{won[0]}, func(t *testing.T) {
					if !e.uploadExists(up[0]) {
						t.Error("the upload went although its removal failed")
					}
					if n := countOf(t, e.pool, `SELECT count(*) FROM import_object_sweep WHERE object_key =
					              (SELECT upload_key FROM import_uploads WHERE id = $1)`, up[0]); n != 0 {
						t.Error("the objects of the upload stayed queued although the upload was kept")
					}
				}
			},
			call: func() error { _, err := c.dropUploads(ctx); return err },
		},
		{
			name: "selecting the failed records past their term",
			setup: func(t *testing.T) (string, []any, func(*testing.T)) {
				return `LOCK TABLE imports IN ACCESS EXCLUSIVE MODE`, nil, nil
			},
			call: func() error { _, err := c.dropFailedRecords(ctx); return err },
		},
		{
			name: "removing the renderings of failed records",
			setup: func(t *testing.T) (string, []any, func(*testing.T)) {
				rec := e.expiredFailedRecord(e.p, "gap-r", 2)
				return `LOCK TABLE import_renderings IN ACCESS EXCLUSIVE MODE`, nil, func(t *testing.T) {
					if n := countOf(t, e.pool, `SELECT count(*) FROM imports WHERE id = $1`, rec); n != 1 {
						t.Error("the record went although its renderings were not removed")
					}
				}
			},
			call: func() error { _, err := c.dropFailedRecords(ctx); return err },
		},
		{
			name: "queueing the uploads of failed records",
			setup: func(t *testing.T) (string, []any, func(*testing.T)) {
				rec := e.expiredFailedRecord(e.p, "gap-u", 2)
				return `LOCK TABLE import_object_sweep IN ACCESS EXCLUSIVE MODE`, nil, func(t *testing.T) {
					if n := countOf(t, e.pool, `SELECT count(*) FROM import_result_snapshots WHERE import_record_id = $1`, rec); n != 1 {
						t.Error("the snapshot went although the uploads of its record were not queued")
					}
				}
			},
			call: func() error { _, err := c.dropFailedRecords(ctx); return err },
		},
		{
			name: "removing the failed records",
			setup: func(t *testing.T) (string, []any, func(*testing.T)) {
				rec := e.expiredFailedRecord(e.p, "gap-d", 2)
				return `LOCK TABLE import_report_slots IN ACCESS EXCLUSIVE MODE`, nil, func(t *testing.T) {
					if n := countOf(t, e.pool, `SELECT count(*) FROM import_result_snapshots WHERE import_record_id = $1`, rec); n != 1 {
						t.Error("the snapshot went although its record was not removed")
					}
				}
			},
			call: func() error { _, err := c.dropFailedRecords(ctx); return err },
		},
		{
			name: "giving the space back its bytes",
			setup: func(t *testing.T) (string, []any, func(*testing.T)) {
				e.chargeSpaceOf(e.p, 10)
				rec := e.expiredFailedRecord(e.p, "gap-a", 2)
				before := e.usage(e.p)
				return `SELECT 1 FROM space_storage_usage WHERE space_id = (SELECT space_id FROM projects WHERE id = $1) FOR UPDATE`,
					[]any{e.p}, func(t *testing.T) {
						if n := countOf(t, e.pool, `SELECT count(*) FROM imports WHERE id = $1`, rec); n != 1 {
							t.Error("the record went although its refund failed")
						}
						if got := e.usage(e.p); got != before {
							t.Errorf("usage %d after the failed refund, want %d", got, before)
						}
					}
			},
			call: func() error { _, err := c.dropFailedRecords(ctx); return err },
		},
		{
			name: "removing what lives by a term",
			setup: func(t *testing.T) (string, []any, func(*testing.T)) {
				return `LOCK TABLE import_attempts IN ACCESS EXCLUSIVE MODE`, nil, nil
			},
			call: func() error { return c.terms(ctx) },
		},
		{
			name: "removing the expired result tokens",
			setup: func(t *testing.T) (string, []any, func(*testing.T)) {
				// What an earlier case left expired goes first: the
				// statements before the sweep of renderings then touch no
				// token.
				if err := c.terms(ctx); err != nil {
					t.Fatal(err)
				}
				e.exec(`INSERT INTO import_file_calls (user_id, called_at) VALUES ($1, now() - interval '2 hours')`, e.alice)
				return `LOCK TABLE import_result_tokens IN ACCESS EXCLUSIVE MODE`, nil, func(t *testing.T) {
					if n := countOf(t, e.pool, `SELECT count(*) FROM import_file_calls WHERE user_id = $1 AND called_at <= now() - interval '1 hour'`,
						e.alice); n != 1 {
						t.Error("the call log was removed although the transaction of the terms failed")
					}
				}
			},
			call: func() error { return c.terms(ctx) },
		},
		{
			name: "reading the object queue",
			setup: func(t *testing.T) (string, []any, func(*testing.T)) {
				return `LOCK TABLE import_object_sweep IN ACCESS EXCLUSIVE MODE`, nil, nil
			},
			call: func() error { _, err := c.drainQueue(ctx, cursor()); return err },
		},
		{
			name: "dequeuing a removed object",
			setup: func(t *testing.T) (string, []any, func(*testing.T)) {
				key := UploadKeyPrefix + "gap-dequeue-" + uuid.NewString()
				e.exec(`INSERT INTO import_object_sweep (object_key, enqueued_at) VALUES ($1, now() - interval '1 hour')`, key)
				t.Cleanup(func() {
					_, _ = e.pool.Exec(context.Background(), `DELETE FROM import_object_sweep WHERE object_key = $1`, key)
				})
				return `SELECT 1 FROM import_object_sweep WHERE object_key = $1 FOR UPDATE`, []any{key}, func(t *testing.T) {
					if n := countOf(t, e.pool, `SELECT count(*) FROM import_object_sweep WHERE object_key = $1`, key); n != 1 {
						t.Error("the key left the queue although its dequeue failed")
					}
				}
			},
			call: func() error { _, err := c.drainQueue(ctx, cursor()); return err },
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hold, args, left := tc.setup(t)
			err := failWhileHeld(t, e.pool, hold, args, tc.call)
			wantCancelledStatement(t, tc.name, err)
			if left != nil {
				left(t)
			}
		})
	}

	t.Run("the last check of the walk", func(t *testing.T) {
		keys := orphanUploadKeys(1)
		objs := &listedObjects{keys: keys}
		walker := &Cleaner{Pool: e.pool, Objects: objs}
		err := failWhileHeld(t, e.pool, `LOCK TABLE import_uploads IN ACCESS EXCLUSIVE MODE`, nil,
			func() error { return walker.Reconcile(ctx) })
		wantCancelledStatement(t, "the walk", err)
		if got := objs.removals(); len(got) != 0 {
			t.Errorf("the walk whose check failed removed %v, want nothing", got)
		}
	})

	t.Run("the last check of a walk the storage stopped", func(t *testing.T) {
		refused := errors.New("the storage stopped the listing")
		objs := &listedObjects{keys: orphanUploadKeys(1), err: refused}
		walker := &Cleaner{Pool: e.pool, Objects: objs}
		err := failWhileHeld(t, e.pool, `LOCK TABLE import_uploads IN ACCESS EXCLUSIVE MODE`, nil,
			func() error { return walker.Reconcile(ctx) })
		wantCancelledStatement(t, "the stopped walk", err)
		if !errors.Is(err, refused) {
			t.Errorf("the stopped walk answered %v, want the stop of the listing too", err)
		}
	})
}

// TestCleanup_BacklogOfEveryStepInOnePass: every step that works in
// batches takes the next batch within the same pass, so more rows than a
// batch holds are worked off by one pass.
func TestCleanup_BacklogOfEveryStepInOnePass(t *testing.T) {
	e := newCEnv(t)
	ctx := context.Background()
	const n = cleanupBatch + 1

	// Settled attempts within their quiet term: their objects are removed,
	// their rows stay, so the walk over them has to move on past a batch.
	holder := e.projectUpload([]byte(`{"schema":"skein-import/v1","gap":"backlog"}`))
	tombKeys := make([]string, n)
	for i := range tombKeys {
		tombKeys[i] = fmt.Sprintf("%s%s/%03d", SnapshotKeyPrefix, holder, i)
		e.mem.set(tombKeys[i], []byte("copy"))
	}
	e.exec(`INSERT INTO import_pin_attempts (upload_id, object_key, state, deadline)
	        SELECT $1, k, 'lost', now() FROM unnest($2::text[]) AS k`, holder, tombKeys)

	waiting := e.gapUploads(n, "waiting", 2*time.Hour, 0, nil)
	expired := e.gapUploads(n, "expired", RetryWindow+time.Hour, 0, nil)
	ended := e.seedRecord(e.p, fmt.Sprintf("gap-backlog-%d", time.Now().UnixNano()), RecordSucceeded, []byte("b"))
	used := e.gapUploads(n, "used", time.Hour, time.Hour, &ended)
	e.winningAttempts(used)
	stamp := fmt.Sprintf("gap-failed-%d-", time.Now().UnixNano())
	e.exec(`
INSERT INTO imports (project_id, import_id, sha256, atomic, dup_check, call_kind, state, created_by,
                     actor_session_id, defaults, finished_at)
SELECT $1, $2::text || g, sha256(($2::text || g)::bytea), 'all', 'off', 'human', 'failed', $3,
       'test-session', '{}'::jsonb, now() - make_interval(secs => $4)
  FROM generate_series(1, $5::int) AS g`, e.p, stamp, e.alice, (ReportAvailable + time.Minute).Seconds(), n)

	if err := e.sweeper.Pass(ctx); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	kept := 0
	for _, k := range tombKeys {
		if e.mem.has(k) {
			kept++
		}
	}
	if kept != 0 {
		t.Errorf("%d of %d objects of settled attempts are kept after the pass", kept, n)
	}
	if left := countOf(t, e.pool, `SELECT count(*) FROM import_uploads WHERE id = ANY($1) AND state = 'waiting'`, waiting); left != 0 {
		t.Errorf("%d of %d uploads past their window are still waiting after the pass", left, n)
	}
	if left := countOf(t, e.pool, `SELECT count(*) FROM import_uploads WHERE id = ANY($1)`, expired); left != 0 {
		t.Errorf("%d of %d expired uploads past their window are kept after the pass", left, n)
	}
	if left := countOf(t, e.pool, `SELECT count(*) FROM import_pin_attempts WHERE upload_id = ANY($1) AND state = 'won'`, used); left != 0 {
		t.Errorf("the bytes of %d of %d uploads of an ended import are not queued after the pass", left, n)
	}
	if left := countOf(t, e.pool, `SELECT count(*) FROM imports WHERE project_id = $1 AND import_id LIKE $2::text || '%'`, e.p, stamp); left != 0 {
		t.Errorf("%d of %d failed records past their term are kept after the pass", left, n)
	}
}

// TestCleanup_FailedRemovalDoesNotHoldItsBatch: the removal of one object
// that fails leaves the objects after it in the same batch to be removed;
// the failed one keeps its row for the next pass.
func TestCleanup_FailedRemovalDoesNotHoldItsBatch(t *testing.T) {
	e := newCEnv(t)
	ctx := context.Background()
	refused := errors.New("the storage refuses this key")

	t.Run("settled attempts", func(t *testing.T) {
		up := e.projectUpload([]byte(`{"schema":"skein-import/v1","gap":"attempt-batch"}`))
		stuck := SnapshotKeyPrefix + up.String() + "/stuck"
		next := SnapshotKeyPrefix + up.String() + "/next"
		for i, k := range []string{stuck, next} {
			e.mem.set(k, []byte("copy"))
			e.exec(`INSERT INTO import_pin_attempts (upload_id, object_key, state, deadline, state_changed_at)
			        VALUES ($1, $2, 'lost', now(), now() - make_interval(secs => $3))`,
				up, k, (SweepQuietTerm+time.Minute).Seconds()-float64(i))
		}
		setSeam(t, &removeSeam, func(k string) error {
			if k == stuck {
				return refused
			}
			return nil
		})
		if _, err := e.sweeper.sweepAttemptObjects(ctx, &sweepCursor{}); !errors.Is(err, refused) {
			t.Errorf("the batch answered %v, want the refused removal", err)
		}
		if e.mem.has(next) {
			t.Error("the object after the refused one was kept")
		}
		attempts := e.pinAttempts(up)
		if _, ok := attempts[next]; ok {
			t.Error("the row of the removed object past its quiet term stayed")
		}
		if _, ok := attempts[stuck]; !ok || !e.mem.has(stuck) {
			t.Error("the refused object or its row is gone")
		}
	})

	t.Run("queued objects", func(t *testing.T) {
		stuck := UploadKeyPrefix + "gap-queue-stuck-" + uuid.NewString()
		next := UploadKeyPrefix + "gap-queue-next-" + uuid.NewString()
		for i, k := range []string{stuck, next} {
			e.mem.set(k, []byte("x"))
			e.exec(`INSERT INTO import_object_sweep (object_key, enqueued_at)
			        VALUES ($1, now() - interval '1 hour' + make_interval(secs => $2))`, k, float64(i)/1000)
		}
		t.Cleanup(func() {
			_, _ = e.pool.Exec(context.Background(), `DELETE FROM import_object_sweep WHERE object_key = $1`, stuck)
		})
		setSeam(t, &removeSeam, func(k string) error {
			if k == stuck {
				return refused
			}
			return nil
		})
		if _, err := e.sweeper.drainQueue(ctx, &sweepCursor{}); !errors.Is(err, refused) {
			t.Errorf("the batch answered %v, want the refused removal", err)
		}
		if e.mem.has(next) {
			t.Error("the queued object after the refused one was kept")
		}
		if n := countOf(t, e.pool, `SELECT count(*) FROM import_object_sweep WHERE object_key = $1`, next); n != 0 {
			t.Error("the removed object stayed queued")
		}
		if n := countOf(t, e.pool, `SELECT count(*) FROM import_object_sweep WHERE object_key = $1`, stuck); n != 1 {
			t.Error("the refused object left the queue")
		}
	})
}

// TestCleanup_RefundsReachEverySpace: the failed records of two spaces
// removed together give each space back what their snapshots were
// charged, a charge of a single byte included.
func TestCleanup_RefundsReachEverySpace(t *testing.T) {
	e := newCEnv(t)
	e.chargeSpaceOf(e.p, 10)
	e.chargeSpaceOf(e.far, 10)
	inP := e.expiredFailedRecord(e.p, "gap-one", 1)
	inFar := e.expiredFailedRecord(e.far, "gap-three", 3)
	beforeP, beforeFar := e.usage(e.p), e.usage(e.far)
	if _, err := e.sweeper.dropFailedRecords(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := countOf(t, e.pool, `SELECT count(*) FROM imports WHERE id = ANY($1)`, []uuid.UUID{inP, inFar}); n != 0 {
		t.Fatalf("%d of the two failed records past their term are kept", n)
	}
	if got := e.usage(e.p); got != beforeP-1 {
		t.Errorf("the space of the one-byte snapshot has %d bytes, want %d", got, beforeP-1)
	}
	if got := e.usage(e.far); got != beforeFar-3 {
		t.Errorf("the other space has %d bytes, want %d", got, beforeFar-3)
	}
}

// TestCleanup_ExpiredSlotIsCounted: the term sweep that frees an admitted
// slot past its deadline counts it as expired.
func TestCleanup_ExpiredSlotIsCounted(t *testing.T) {
	e := newCEnv(t)
	ctx := context.Background()
	if err := e.sweeper.terms(ctx); err != nil {
		t.Fatal(err)
	}
	var slot uuid.UUID
	if err := e.pool.QueryRow(ctx, `INSERT INTO import_report_slots (user_id, state, deadline)
		VALUES ($1, 'admitted', now() - interval '1 second') RETURNING id`, e.alice).Scan(&slot); err != nil {
		t.Fatal(err)
	}
	moved := movedBy(t, func() {
		if err := e.sweeper.terms(ctx); err != nil {
			t.Fatal(err)
		}
	})
	if n := countOf(t, e.pool, `SELECT count(*) FROM import_report_slots WHERE id = $1`, slot); n != 0 {
		t.Error("the admitted slot past its deadline stayed")
	}
	wantMoved(t, "the expired slot", moved, importSeries{"skein_import_report_slot_events_total{event=expired}": 1})
}

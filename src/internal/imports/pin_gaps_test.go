package imports

// pin_gaps_test.go — the answers of pinning to the failures of its steps:
// the classification of an error by the window of the call, the reads and
// writes of the storage, the statements of the attempt and of the winner's
// transaction, and a winner found between them (INV-19, INV-23, INV-32).

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"skein-api/internal/attachments"
)

// pinGapsIO is the in-memory storage of the pin tests with a hook on each
// read and write, run before the storage answers, and the count of reads
// by key. An error of a hook is the answer of the storage.
type pinGapsIO struct {
	*memIO
	hookMu sync.Mutex
	onGet  func(ctx context.Context, key string) error
	onPut  func(ctx context.Context, key string) error
	reads  map[string]int
}

func newPinGapsIO(mem *memIO) *pinGapsIO {
	return &pinGapsIO{memIO: mem, reads: map[string]int{}}
}

func (f *pinGapsIO) GetObjectExact(ctx context.Context, key string, size int64) ([]byte, error) {
	f.hookMu.Lock()
	f.reads[key]++
	hook := f.onGet
	f.hookMu.Unlock()
	if hook != nil {
		if err := hook(ctx, key); err != nil {
			return nil, err
		}
	}
	return f.memIO.GetObjectExact(ctx, key, size)
}

func (f *pinGapsIO) PutObject(ctx context.Context, key string, data []byte, contentType string) error {
	f.hookMu.Lock()
	hook := f.onPut
	f.hookMu.Unlock()
	if hook != nil {
		if err := hook(ctx, key); err != nil {
			return err
		}
	}
	return f.memIO.PutObject(ctx, key, data, contentType)
}

func (f *pinGapsIO) readsOf(key string) int {
	f.hookMu.Lock()
	defer f.hookMu.Unlock()
	return f.reads[key]
}

// pinGapsCode is the SQLSTATE of the database error err carries, "" when
// it carries none.
func pinGapsCode(err error) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code
	}
	return ""
}

// TestPin_ReadPinnedAnswers — INV-19: a refusal that names the state of the
// snapshot stands even when the window ends as it is found; a failure of
// the storage within the window is attachments_unavailable with its cause;
// a failure caused by the end of a window — of the call or of the request
// of the storage — is import_precheck_timeout and names the end of the
// call's window when the call's window ended, else the end of the request.
func TestPin_ReadPinnedAnswers(t *testing.T) {
	x := []byte(`{"schema":"skein-import/v1","read":1}`)
	const key = SnapshotKeyPrefix + "read-pinned"
	pin := Pinned{SHA256: *sum(x), Key: key, Size: int64(len(x))}
	storeDown := errors.New("the storage answered 503")

	cancelled := func() context.Context {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		return ctx
	}
	expired := func() context.Context {
		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		t.Cleanup(cancel)
		return ctx
	}
	live := func() context.Context { return context.Background() }

	cases := []struct {
		name    string
		window  func() context.Context
		stored  []byte
		readErr error
		is      []error
		isNot   []error
	}{
		{name: "the snapshot missing as the window ends", window: cancelled,
			is: []error{ErrUploadSnapshotGone}, isNot: []error{ErrPinTimeout, context.Canceled}},
		{name: "the snapshot of the same size changed", window: live,
			stored: []byte(`{"schema":"skein-import/v1","READ":1}`),
			is:     []error{ErrUploadSnapshotGone}, isNot: []error{ErrPinTimeout}},
		{name: "the storage fails within the window", window: live, stored: x, readErr: storeDown,
			is: []error{ErrPinStorage, storeDown}, isNot: []error{ErrPinTimeout}},
		{name: "the request of the storage times out within the window", window: live, stored: x,
			readErr: fmt.Errorf("get: %w", context.DeadlineExceeded),
			is:      []error{ErrPinTimeout, context.DeadlineExceeded}, isNot: []error{ErrPinStorage, context.Canceled}},
		{name: "the request of the storage is cancelled within the window", window: live, stored: x,
			readErr: fmt.Errorf("get: %w", context.Canceled),
			is:      []error{ErrPinTimeout, context.Canceled}, isNot: []error{ErrPinStorage, context.DeadlineExceeded}},
		{name: "the storage fails after the window was cancelled", window: cancelled, stored: x, readErr: storeDown,
			is: []error{ErrPinTimeout, context.Canceled}, isNot: []error{ErrPinStorage, storeDown}},
		{name: "the request times out after the window was cancelled", window: cancelled, stored: x,
			readErr: fmt.Errorf("get: %w", context.DeadlineExceeded),
			is:      []error{ErrPinTimeout, context.Canceled}, isNot: []error{context.DeadlineExceeded}},
		{name: "the request is cancelled after the window's deadline", window: expired, stored: x,
			readErr: fmt.Errorf("get: %w", context.Canceled),
			is:      []error{ErrPinTimeout, context.DeadlineExceeded}, isNot: []error{context.Canceled}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			io := newPinGapsIO(&memIO{objs: map[string][]byte{}})
			if tc.stored != nil {
				io.set(key, tc.stored)
			}
			if tc.readErr != nil {
				io.onGet = func(context.Context, string) error { return tc.readErr }
			}
			p := &Pinner{IO: io}
			data, err := p.ReadPinned(tc.window(), pin)
			if data != nil {
				t.Errorf("ReadPinned gave %q with %v, want no bytes", data, err)
			}
			for _, want := range tc.is {
				if !errors.Is(err, want) {
					t.Errorf("ReadPinned: %v, want it to be %v", err, want)
				}
			}
			for _, not := range tc.isNot {
				if errors.Is(err, not) {
					t.Errorf("ReadPinned: %v, want it not to be %v", err, not)
				}
			}
		})
	}
}

type pinGapsEnv struct {
	*pinEnv
	io     *pinGapsIO
	pinner *Pinner
}

func newPinGapsEnv(t *testing.T) *pinGapsEnv {
	e := newPinEnv(t)
	io := newPinGapsIO(e.mem)
	return &pinGapsEnv{pinEnv: e, io: io, pinner: &Pinner{Pool: e.pool, IO: io, Store: e.store}}
}

func (g *pinGapsEnv) pinCall(uploadID uuid.UUID, expected *[32]byte) (Pinned, error) {
	ctx, cancel := context.WithTimeout(context.Background(), ResponseWindow)
	defer cancel()
	return g.pinner.Pin(ctx, uploadID, g.alice, expected, g.actor)
}

// attemptStates are the states of the pin attempts of an upload.
func (g *pinGapsEnv) attemptStates(uploadID uuid.UUID) []string {
	g.t.Helper()
	rows, err := g.pool.Query(context.Background(),
		`SELECT state FROM import_pin_attempts WHERE upload_id = $1 ORDER BY state`, uploadID)
	if err != nil {
		g.t.Fatal(err)
	}
	states, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		g.t.Fatal(err)
	}
	return states
}

// wantUntouched: the upload is still waiting, with no winner.
func (g *pinGapsEnv) wantUntouched(uploadID uuid.UUID) {
	g.t.Helper()
	if r := g.row(uploadID); r.state != "waiting" || r.won != 0 {
		g.t.Errorf("the upload after the refusal: %+v; want waiting, no winner", r)
	}
}

// TestPin_StorageFailuresOfTheAttempt — a failure of the storage on the
// read of the upload or on the write of the copy is attachments_unavailable
// with its cause; the write's attempt is abandoned and nothing wins.
func TestPin_StorageFailuresOfTheAttempt(t *testing.T) {
	g := newPinGapsEnv(t)
	x := []byte(`{"schema":"skein-import/v1","storage":1}`)
	storeDown := errors.New("the storage answered 503")

	t.Run("the read of the upload", func(t *testing.T) {
		uploadID := g.projectUpload(x)
		g.io.onGet = func(context.Context, string) error { return storeDown }
		t.Cleanup(func() { g.io.onGet = nil })
		_, err := g.pinCall(uploadID, sum(x))
		if !errors.Is(err, ErrPinStorage) || !errors.Is(err, storeDown) {
			t.Fatalf("pin: %v, want attachments_unavailable wrapping the failure of the storage", err)
		}
		if n := g.attempts(uploadID); n != 0 {
			t.Errorf("%d pin attempts, want none", n)
		}
		g.wantUntouched(uploadID)
	})

	t.Run("the write of the copy", func(t *testing.T) {
		uploadID := g.projectUpload(x)
		g.io.onPut = func(context.Context, string) error { return storeDown }
		t.Cleanup(func() { g.io.onPut = nil })
		_, err := g.pinCall(uploadID, sum(x))
		if !errors.Is(err, ErrPinStorage) || !errors.Is(err, storeDown) {
			t.Fatalf("pin: %v, want attachments_unavailable wrapping the failure of the storage", err)
		}
		if got := g.attemptStates(uploadID); len(got) != 1 || got[0] != "abandoned" {
			t.Errorf("pin attempts %v, want one abandoned", got)
		}
		g.wantUntouched(uploadID)
	})
}

// TestPin_UploadStateBesideTheAttempt — an expired upload is refused
// without reading its object; an upload whose row disappears between the
// read of its object and the check of its state is upload_missing; a
// waiting upload that carries a checksum without a snapshot key pins.
func TestPin_UploadStateBesideTheAttempt(t *testing.T) {
	g := newPinGapsEnv(t)
	x := []byte(`{"schema":"skein-import/v1","state":1}`)

	t.Run("an expired upload whose object is still stored", func(t *testing.T) {
		uploadID := g.projectUpload(x)
		g.exec(`UPDATE import_uploads SET state = 'expired' WHERE id = $1`, uploadID)
		if _, err := g.pinCall(uploadID, nil); !errors.Is(err, ErrUploadMissing) {
			t.Fatalf("pin of an expired upload: %v, want upload_missing", err)
		}
		if n := g.io.readsOf(UploadKeyPrefix + uploadID.String()); n != 0 {
			t.Errorf("the object of an expired upload was read %d times, want never", n)
		}
		if n := g.attempts(uploadID); n != 0 {
			t.Errorf("%d pin attempts, want none", n)
		}
	})

	t.Run("the row removed after the read of the object", func(t *testing.T) {
		uploadID := g.projectUpload(x)
		setSeam(t, &pinReadSeam, func(id uuid.UUID) {
			if id == uploadID {
				g.exec(`DELETE FROM import_uploads WHERE id = $1`, uploadID)
			}
		})
		if _, err := g.pinCall(uploadID, nil); !errors.Is(err, ErrUploadMissing) {
			t.Fatalf("pin of a removed upload: %v, want upload_missing", err)
		}
	})

	t.Run("a waiting upload with a checksum and no snapshot key", func(t *testing.T) {
		uploadID := g.projectUpload(x)
		g.exec(`UPDATE import_uploads SET snapshot_sha256 = decode(repeat('cd', 32), 'hex') WHERE id = $1`, uploadID)
		got, err := g.pinCall(uploadID, sum(x))
		if err != nil || !got.Won || !bytes.Equal(got.Bytes, x) {
			t.Fatalf("pin: %+v, %v; want it to win with the bytes", got, err)
		}
	})

	// The pending attachment is confirmed elsewhere while this call reads
	// the object: the upload still names it, so a second attempt would meet
	// the same attachment again. The call answers upload_missing once.
	t.Run("the attachment no longer pending after the read of the object", func(t *testing.T) {
		uploadID, _ := g.attachmentUpload(g.p, g.pPrefix, x)
		var once sync.Once
		setSeam(t, &pinReadSeam, func(id uuid.UUID) {
			if id == uploadID {
				once.Do(func() {
					g.exec(`UPDATE attachments SET status = 'ready'
 WHERE id = (SELECT attachment_id FROM import_uploads WHERE id = $1)`, uploadID)
				})
			}
		})
		if _, err := g.pinCall(uploadID, sum(x)); !errors.Is(err, ErrUploadMissing) {
			t.Fatalf("pin of an upload whose attachment is no longer pending: %v, want upload_missing", err)
		}
		if n := g.attempts(uploadID); n != 1 {
			t.Errorf("%d pin attempts, want the one that met the confirmed attachment", n)
		}
	})
}

// TestPin_WinnerBeforeTheAttemptWrites — another call that pins between
// the read of the object and the check of the state is the winner this
// call answers with: this call writes no attempt and no copy of its own.
func TestPin_WinnerBeforeTheAttemptWrites(t *testing.T) {
	g := newPinGapsEnv(t)
	x := []byte(`{"schema":"skein-import/v1","before":1}`)
	uploadID := g.projectUpload(x)
	var other Pinned
	var otherErr error
	nested := false
	setSeam(t, &pinReadSeam, func(id uuid.UUID) {
		if id != uploadID || nested {
			return
		}
		nested = true
		other, otherErr = g.pinCall(uploadID, sum(x))
	})
	puts := g.mem.putCount()
	got, err := g.pinCall(uploadID, sum(x))
	if otherErr != nil || !other.Won {
		t.Fatalf("the other call: %+v, %v; want it to win", other, otherErr)
	}
	if err != nil || got.Won || got.Key != other.Key || !bytes.Equal(got.Bytes, x) {
		t.Fatalf("pin: %+v, %v; want the other call's snapshot, not won", got, err)
	}
	if n := g.attempts(uploadID); n != 1 {
		t.Errorf("%d pin attempts, want only the winner's", n)
	}
	if n := g.mem.putCount() - puts; n != 1 {
		t.Errorf("%d copies written, want only the winner's", n)
	}
}

// pinGapsFail runs the pin of uploadID and fails, with a database error
// while the window lasts, the first statement of it that waits on tables
// once arm has held them (failAt).
func (g *pinGapsEnv) pinGapsFail(t *testing.T, step string, uploadID uuid.UUID, x []byte, tables []string,
	arm func(hold func())) error {
	t.Helper()
	_, err := failAt(t, g.pool, step, tables, arm, func() (Outcome, error) {
		_, err := g.pinCall(uploadID, sum(x))
		return Outcome{}, err
	})
	return err
}

// TestPin_DatabaseFailuresOfTheSteps — a failure of the database in a step
// of the pin within the window is the answer of the call, with its cause:
// the read of the state after the read of the object, the insert of the
// attempt, the mark of the copy written, the mark of the attempt won; a
// failure the server does not ask to retry is not retried. Nothing wins.
func TestPin_DatabaseFailuresOfTheSteps(t *testing.T) {
	g := newPinGapsEnv(t)
	x := []byte(`{"schema":"skein-import/v1","db":1}`)
	onRead := func(uploadID uuid.UUID) func(hold func()) {
		return func(hold func()) {
			var once sync.Once
			setSeam(t, &pinReadSeam, func(id uuid.UUID) {
				if id == uploadID {
					once.Do(hold)
				}
			})
		}
	}

	t.Run("the read of the state", func(t *testing.T) {
		uploadID := g.projectUpload(x)
		err := g.pinGapsFail(t, "the state of the upload", uploadID, x, []string{"import_uploads"}, onRead(uploadID))
		if pinGapsCode(err) != pgerrQueryCanceled || errors.Is(err, ErrUploadSnapshotGone) {
			t.Fatalf("pin: %v, want the failure of the read of the state", err)
		}
		if n := g.attempts(uploadID); n != 0 {
			t.Errorf("%d pin attempts, want none", n)
		}
		g.wantUntouched(uploadID)
	})

	t.Run("the insert of the attempt", func(t *testing.T) {
		uploadID := g.projectUpload(x)
		err := g.pinGapsFail(t, "the insert of the attempt", uploadID, x, []string{"import_pin_attempts"}, onRead(uploadID))
		if pinGapsCode(err) != pgerrQueryCanceled {
			t.Fatalf("pin: %v, want the failure of the insert of the attempt", err)
		}
		if n := g.attempts(uploadID); n != 0 {
			t.Errorf("%d pin attempts, want none", n)
		}
		g.wantUntouched(uploadID)
	})

	t.Run("the mark of the copy written", func(t *testing.T) {
		uploadID := g.projectUpload(x)
		err := g.pinGapsFail(t, "the mark written", uploadID, x, []string{"import_pin_attempts"}, func(hold func()) {
			var once sync.Once
			g.io.onPut = func(context.Context, string) error {
				once.Do(hold)
				return nil
			}
			t.Cleanup(func() { g.io.onPut = nil })
		})
		if pinGapsCode(err) != pgerrQueryCanceled {
			t.Fatalf("pin: %v, want the failure of the mark written", err)
		}
		g.wantUntouched(uploadID)
	})

	t.Run("the mark of the attempt won", func(t *testing.T) {
		uploadID := g.projectUpload(x)
		err := g.pinGapsFail(t, "the mark won", uploadID, x, []string{"import_pin_attempts"}, func(hold func()) {
			var once sync.Once
			setSeam(t, &pinTxSeam, func(context.Context, pgx.Tx, int) error {
				once.Do(hold)
				return nil
			})
		})
		if pinGapsCode(err) != pgerrQueryCanceled {
			t.Fatalf("pin: %v, want the failure of the mark won", err)
		}
		g.wantUntouched(uploadID)
	})

	t.Run("an error the server does not ask to retry", func(t *testing.T) {
		uploadID := g.projectUpload(x)
		var tries []int
		setSeam(t, &pinTxSeam, func(ctx context.Context, tx pgx.Tx, try int) error {
			tries = append(tries, try)
			_, err := tx.Exec(ctx, `DO $$ BEGIN RAISE EXCEPTION 'forced by the test' USING ERRCODE = 'raise_exception'; END $$`)
			return err
		})
		_, err := g.pinCall(uploadID, sum(x))
		if pinGapsCode(err) != "P0001" {
			t.Fatalf("pin: %v, want the error raised in the winner's transaction", err)
		}
		if len(tries) != 1 {
			t.Errorf("tries of the winner's transaction: %v, want one", tries)
		}
		g.wantUntouched(uploadID)
	})
}

// pgerrQueryCanceled is the SQLSTATE of a statement cancelled by
// pg_cancel_backend, which failAt uses.
const pgerrQueryCanceled = "57014"

// TestPin_WinnersTransactionLoses — the winner's transaction of this call
// does not win: an attempt the sweeper abandoned meanwhile marks nothing,
// and a retried try after another call won answers with that call's
// snapshot, whatever the failed try had set.
func TestPin_WinnersTransactionLoses(t *testing.T) {
	g := newPinGapsEnv(t)
	x := []byte(`{"schema":"skein-import/v1","lose":1}`)

	t.Run("the attempt abandoned before the mark won", func(t *testing.T) {
		uploadID := g.projectUpload(x)
		setSeam(t, &pinTxSeam, func(ctx context.Context, _ pgx.Tx, try int) error {
			if try == 1 {
				_, err := g.pool.Exec(ctx, `UPDATE import_pin_attempts SET state = 'abandoned'
 WHERE upload_id = $1 AND state = 'written'`, uploadID)
				return err
			}
			return nil
		})
		if _, err := g.pinCall(uploadID, sum(x)); !errors.Is(err, ErrUploadMissing) {
			t.Fatalf("pin: %v, want upload_missing", err)
		}
		g.wantUntouched(uploadID)
	})

	t.Run("another call wins before the retry of a try that marked its attempt won", func(t *testing.T) {
		uploadID := g.projectUpload(x)
		var other Pinned
		var otherErr error
		nested := false
		setSeam(t, &pinTxSeam, func(ctx context.Context, tx pgx.Tx, try int) error {
			if nested {
				return nil
			}
			switch try {
			case 1:
				// A deferred trigger fails the commit of this try with a
				// serialization failure, after its body marked the attempt
				// won: the try is retried.
				for _, sql := range []string{
					`CREATE TEMP TABLE pin_gaps_commit (x int) ON COMMIT DROP`,
					`CREATE FUNCTION pg_temp.pin_gaps_fail() RETURNS trigger LANGUAGE plpgsql AS
$$ BEGIN RAISE EXCEPTION 'forced at commit by the test' USING ERRCODE = 'serialization_failure'; END $$`,
					`CREATE CONSTRAINT TRIGGER pin_gaps_commit_fail AFTER INSERT ON pin_gaps_commit
DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION pg_temp.pin_gaps_fail()`,
					`INSERT INTO pin_gaps_commit VALUES (1)`,
				} {
					if _, err := tx.Exec(ctx, sql); err != nil {
						return err
					}
				}
			case 2:
				nested = true
				other, otherErr = g.pinCall(uploadID, sum(x))
				nested = false
			}
			return nil
		})
		got, err := g.pinCall(uploadID, sum(x))
		if otherErr != nil || !other.Won {
			t.Fatalf("the other call: %+v, %v; want it to win", other, otherErr)
		}
		if err != nil || got.Won || got.Key != other.Key || !bytes.Equal(got.Bytes, x) {
			t.Fatalf("pin: %+v, %v; want the other call's snapshot, not won", got, err)
		}
		if r := g.row(uploadID); r.state != "pinned" || r.won != 1 || r.snapKey != other.Key {
			t.Errorf("the upload: %+v; want pinned by the other call alone", r)
		}
	})
}

// TestPin_AfterLosingTheWinnersTransaction — a call that lost to another
// call answers with what it reads after losing: the failure of the read of
// the state, or of the read of the winner's snapshot, read once.
func TestPin_AfterLosingTheWinnersTransaction(t *testing.T) {
	g := newPinGapsEnv(t)
	x := []byte(`{"schema":"skein-import/v1","lost":1}`)

	// loseTo makes another call win inside the first try of this call's
	// winner's transaction, before the transaction reads the upload; then
	// runs after.
	loseTo := func(t *testing.T, uploadID uuid.UUID, after func(ctx context.Context, other Pinned)) {
		t.Helper()
		nested := false
		setSeam(t, &pinTxSeam, func(ctx context.Context, _ pgx.Tx, try int) error {
			if nested || try != 1 {
				return nil
			}
			nested = true
			other, err := g.pinCall(uploadID, sum(x))
			nested = false
			if err != nil || !other.Won {
				return fmt.Errorf("the other call: %+v, %w", other, err)
			}
			after(ctx, other)
			return nil
		})
	}

	t.Run("the winner's snapshot gone", func(t *testing.T) {
		uploadID := g.projectUpload(x)
		var snapshot string
		loseTo(t, uploadID, func(_ context.Context, other Pinned) {
			snapshot = other.Key
			g.mem.mu.Lock()
			delete(g.mem.objs, other.Key)
			g.mem.mu.Unlock()
		})
		got, err := g.pinCall(uploadID, sum(x))
		if !errors.Is(err, ErrUploadSnapshotGone) {
			t.Fatalf("pin: %+v, %v; want upload_snapshot_gone", got, err)
		}
		if n := g.io.readsOf(snapshot); n != 1 {
			t.Errorf("the winner's snapshot was read %d times, want once", n)
		}
	})

	t.Run("the read of the state fails", func(t *testing.T) {
		uploadID := g.projectUpload(x)
		ctx := context.Background()
		// The row of this call's attempt is held, so the settle of the
		// lost attempt waits for it; meanwhile the upload is held, so the
		// read of the state after the settle waits for it and is
		// cancelled.
		attemptHold := make(chan pgx.Tx, 1)
		loseTo(t, uploadID, func(_ context.Context, _ Pinned) {
			tx, err := g.pool.Begin(ctx)
			if err == nil {
				_, err = tx.Exec(ctx, `SELECT 1 FROM import_pin_attempts
 WHERE upload_id = $1 AND state = 'written' FOR UPDATE`, uploadID)
			}
			if err != nil {
				t.Errorf("holding the attempt: %v", err)
			}
			attemptHold <- tx
		})
		answers := make(chan error, 1)
		go func() {
			_, err := g.pinCall(uploadID, sum(x))
			answers <- err
		}()
		var held pgx.Tx
		select {
		case held = <-attemptHold:
		case err := <-answers:
			t.Fatalf("the call answered %v before it lost", err)
		case <-time.After(60 * time.Second):
			t.Fatal("the call did not come to its winner's transaction")
		}
		if held == nil {
			t.FailNow()
		}
		defer func() { _ = held.Rollback(ctx) }()
		pinGapsAwaitLockWait(t, g, `%state IN ('writing', 'written')%`)
		upload, err := g.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = upload.Rollback(ctx) }()
		if _, err := upload.Exec(ctx, `LOCK TABLE import_uploads IN ACCESS EXCLUSIVE MODE`); err != nil {
			t.Fatalf("holding the uploads: %v", err)
		}
		_ = held.Rollback(ctx)
		for deadline := time.Now().Add(30 * time.Second); ; {
			var cancelled int
			if err := g.pool.QueryRow(ctx, `
SELECT count(*) FILTER (WHERE pg_cancel_backend(pid)) FROM (
  SELECT DISTINCT pid FROM pg_locks WHERE NOT granted AND relation = 'import_uploads'::regclass) AS waiting`).
				Scan(&cancelled); err != nil {
				t.Fatalf("cancelling the read of the state: %v", err)
			}
			if cancelled > 0 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("the read of the state did not come to the held uploads")
			}
			time.Sleep(20 * time.Millisecond)
		}
		_ = upload.Rollback(ctx)
		var err2 error
		select {
		case err2 = <-answers:
		case <-time.After(60 * time.Second):
			t.Fatal("the call did not answer after its read of the state failed")
		}
		if pinGapsCode(err2) != pgerrQueryCanceled || errors.Is(err2, ErrUploadMissing) {
			t.Fatalf("pin: %v, want the failure of the read of the state", err2)
		}
	})
}

// pinGapsAwaitLockWait waits until a statement whose text is like pattern
// waits for a lock.
func pinGapsAwaitLockWait(t *testing.T, g *pinGapsEnv, pattern string) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); ; {
		var waiting int
		if err := g.pool.QueryRow(context.Background(), `
SELECT count(*) FROM pg_stat_activity WHERE wait_event_type = 'Lock' AND query LIKE $1`, pattern).
			Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting > 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("no statement like %s came to wait for a lock", pattern)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

var _ attachments.ObjectIO = (*pinGapsIO)(nil)

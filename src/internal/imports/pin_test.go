package imports

// pin_test.go — matrix rows 41–44: pinning the snapshot of an upload
// (INV-23, INV-32, FR-008, SC-013, SC-016). The storage is an in-memory
// ObjectIO; the database is the real migrated schema.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"skein-api/internal/attachments"
	"skein-api/internal/testsupport"
)

// markUsed records an import of the upload and marks the upload used by
// it, as the import that applies the upload does.
func (e *pinEnv) markUsed(uploadID uuid.UUID) {
	e.t.Helper()
	if _, err := e.pool.Exec(context.Background(), `
WITH rec AS (
INSERT INTO imports (project_id, import_id, sha256, atomic, dup_check, call_kind, state,
                     created_by, actor_session_id, defaults, finished_at)
SELECT u.project_id, 'used-' || left(u.id::text, 8), u.snapshot_sha256, 'all', 'off', 'human', 'failed',
       u.created_by, 'test-session', '{}'::jsonb, now()
  FROM import_uploads u WHERE u.id = $1
RETURNING id)
UPDATE import_uploads SET state = 'used', import_record_id = (SELECT id FROM rec) WHERE id = $1`,
		uploadID); err != nil {
		e.t.Fatalf("mark the upload used: %v", err)
	}
}

// memIO is an in-memory attachments.ObjectIO. A read waits for wait, when
// set, until the context of the read ends, and fails with its error as the
// storage client does.
type memIO struct {
	mu    sync.Mutex
	objs  map[string][]byte
	puts  int
	reads int
	wait  bool
}

func (m *memIO) GetObjectExact(ctx context.Context, key string, size int64) ([]byte, error) {
	m.mu.Lock()
	wait := m.wait
	m.reads++
	m.mu.Unlock()
	if wait {
		<-ctx.Done()
		return nil, fmt.Errorf("read %s: %w", key, ctx.Err())
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.objs[key]
	if !ok {
		return nil, attachments.ErrObjectNotFound
	}
	if int64(len(b)) != size {
		return nil, attachments.ErrObjectSizeMismatch
	}
	return append([]byte(nil), b...), nil
}

func (m *memIO) PutObject(ctx context.Context, key string, data []byte, _ string) error {
	if _, ok := ctx.Deadline(); !ok {
		return attachments.ErrNoDeadline
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.objs[key] = append([]byte(nil), data...)
	m.puts++
	return nil
}

func (m *memIO) set(key string, data []byte) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.objs[key] = append([]byte(nil), data...)
}

func (m *memIO) get(key string) []byte {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.objs[key]
}

func (m *memIO) putCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.puts
}

func (m *memIO) readCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.reads
}

func (m *memIO) setWait(t *testing.T) {
	t.Helper()
	m.mu.Lock()
	m.wait = true
	m.mu.Unlock()
	t.Cleanup(func() {
		m.mu.Lock()
		m.wait = false
		m.mu.Unlock()
	})
}

type pinEnv struct {
	*dbEnv
	up     *Uploads
	pin    *Pinner
	mem    *memIO
	store  *attachments.Store
	actor  attachments.Actor
	issueN int
}

func newPinEnv(t *testing.T) *pinEnv {
	e := newDBEnv(t)
	up, _ := newUploads(e)
	store := attachments.NewStore(e.pool)
	mem := &memIO{objs: map[string][]byte{}}
	return &pinEnv{dbEnv: e, up: up, store: store, mem: mem,
		pin:   &Pinner{Pool: e.pool, IO: mem, Store: store},
		actor: attachments.Actor{UserID: e.alice, Role: "human"}}
}

// attachmentUpload permits a path (a) upload of size len(data) on a new
// issue of project and "uploads" data through the form.
func (e *pinEnv) attachmentUpload(project uuid.UUID, prefix string, data []byte) (uuid.UUID, string) {
	e.t.Helper()
	e.issueN++
	issue := e.issue(project, prefix, strconv.Itoa(100+e.issueN), "open")
	got, err := e.up.Permit(context.Background(), PermitInput{UserID: e.alice, IssueID: issue,
		Filename: "plan.json", SizeBytes: int64(len(data))})
	if err != nil {
		e.t.Fatalf("Permit: %v", err)
	}
	e.mem.set(UploadKeyPrefix+got.UploadID.String(), data)
	return got.UploadID, issue
}

func (e *pinEnv) projectUpload(data []byte) uuid.UUID {
	e.t.Helper()
	got, err := e.up.Permit(context.Background(), projectPermit(e.alice, e.p, "plan.json", int64(len(data))))
	if err != nil {
		e.t.Fatalf("Permit: %v", err)
	}
	e.mem.set(UploadKeyPrefix+got.UploadID.String(), data)
	return got.UploadID
}

type uploadRow struct {
	state, attStatus, attKey, snapKey string
	snapSHA                           []byte
	won                               int
}

func (e *pinEnv) row(uploadID uuid.UUID) uploadRow {
	e.t.Helper()
	var r uploadRow
	var attStatus, attKey, snapKey *string
	if err := e.pool.QueryRow(context.Background(), `
SELECT u.state, a.status, a.s3_key, u.snapshot_key, u.snapshot_sha256,
       (SELECT count(*) FROM import_pin_attempts p WHERE p.upload_id = u.id AND p.state = 'won')
  FROM import_uploads u LEFT JOIN attachments a ON a.id = u.attachment_id
 WHERE u.id = $1`, uploadID).Scan(&r.state, &attStatus, &attKey, &snapKey, &r.snapSHA, &r.won); err != nil {
		e.t.Fatalf("upload row: %v", err)
	}
	for dst, src := range map[*string]*string{&r.attStatus: attStatus, &r.attKey: attKey, &r.snapKey: snapKey} {
		if src != nil {
			*dst = *src
		}
	}
	return r
}

// attempts counts the pin attempts of an upload, in any state.
func (e *pinEnv) attempts(uploadID uuid.UUID) int {
	e.t.Helper()
	var n int
	if err := e.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM import_pin_attempts WHERE upload_id = $1`, uploadID).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

func (e *pinEnv) usage(project uuid.UUID) int64 {
	e.t.Helper()
	var n int64
	if err := e.pool.QueryRow(context.Background(), `
SELECT COALESCE((SELECT u.bytes FROM space_storage_usage u JOIN projects p ON p.space_id = u.space_id
                  WHERE p.id = $1), 0)`, project).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

func sum(b []byte) *[32]byte {
	s := sha256.Sum256(b)
	return &s
}

func (e *pinEnv) call(uploadID uuid.UUID, expected *[32]byte) (Pinned, error) {
	ctx, cancel := context.WithTimeout(context.Background(), ResponseWindow)
	defer cancel()
	return e.pin.Pin(ctx, uploadID, e.alice, expected, e.actor)
}

// TestPin_TwoConcurrentPins — row 41.
func TestPin_TwoConcurrentPins(t *testing.T) {
	e := newPinEnv(t)
	x := []byte(`{"schema":"skein-import/v1","x":1}`)
	y := []byte(`{"schema":"skein-import/v1","y":2}`)

	t.Run("one winner, both parse the stored copy", func(t *testing.T) {
		uploadID, _ := e.attachmentUpload(e.p, e.pPrefix, x)
		formKey := UploadKeyPrefix + uploadID.String()
		// Both attempts read before either goes on; the first read is
		// followed by a new POST of the form with other bytes.
		var (
			mu      sync.Mutex
			arrived int
			copied  int
		)
		both := make(chan struct{})
		pinReadSeam = func(id uuid.UUID) {
			if id != uploadID {
				return
			}
			mu.Lock()
			arrived++
			n := arrived
			mu.Unlock()
			if n == 1 {
				e.mem.set(formKey, y)
			} else {
				close(both)
			}
			select {
			case <-both:
			case <-time.After(10 * time.Second):
			}
		}
		t.Cleanup(func() { pinReadSeam = nil })
		bothCopied := make(chan struct{})
		setSeam(t, &pinTxSeam, func(ctx context.Context, _ pgx.Tx, try int) error {
			if try != 1 {
				return nil
			}
			mu.Lock()
			copied++
			if copied == 2 {
				close(bothCopied)
			}
			mu.Unlock()
			select {
			case <-bothCopied:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})

		type res struct {
			p   Pinned
			err error
		}
		out := make(chan res, 2)
		for i := 0; i < 2; i++ {
			go func() {
				p, err := e.call(uploadID, nil)
				out <- res{p, err}
			}()
		}
		a, b := <-out, <-out
		pinReadSeam = nil
		if a.err != nil || b.err != nil {
			t.Fatalf("pins: %v, %v", a.err, b.err)
		}
		r := e.row(uploadID)
		if r.won != 1 || r.state != "pinned" {
			t.Fatalf("won attempts %d, state %s; want exactly one won, pinned", r.won, r.state)
		}
		if lost := countOf(t, e.pool, `SELECT count(*) FROM import_pin_attempts WHERE upload_id = $1 AND state = 'lost'`, uploadID); lost != 1 {
			t.Errorf("the two copies left %d lost attempts, want 1", lost)
		}
		if a.p.Won == b.p.Won {
			t.Errorf("Won flags %v %v: want exactly one winner", a.p.Won, b.p.Won)
		}
		if r.attKey != r.snapKey || r.attStatus != attachments.StatusReady {
			t.Errorf("attachment %s at %s, snapshot %s: want ready at the winner's key", r.attStatus, r.attKey, r.snapKey)
		}
		stored := r.snapSHA
		download := sha256.Sum256(e.mem.get(r.attKey))
		for i, got := range []Pinned{a.p, b.p} {
			parsed := sha256.Sum256(got.Bytes)
			if !bytes.Equal(parsed[:], stored) || got.SHA256 != parsed || got.Key != r.snapKey {
				t.Errorf("call %d parsed %x at %s; stored %x at %s", i, parsed, got.Key, stored, r.snapKey)
			}
		}
		if !bytes.Equal(download[:], stored) {
			t.Errorf("downloaded copy %x, stored %x", download, stored)
		}
	})

	t.Run("a loser with another expectedSha256 writes nothing", func(t *testing.T) {
		uploadID, _ := e.attachmentUpload(e.p, e.pPrefix, x)
		if _, err := e.call(uploadID, sum(x)); err != nil {
			t.Fatalf("winner: %v", err)
		}
		before, puts := e.row(uploadID), e.mem.putCount()
		e.mem.set(UploadKeyPrefix+uploadID.String(), y)
		if _, err := e.call(uploadID, sum(y)); !errors.Is(err, ErrSha256Mismatch) {
			t.Errorf("loser with the sha256 of other bytes: %v, want sha256_mismatch", err)
		}
		if after := e.row(uploadID); after.state != before.state || after.attKey != before.attKey ||
			after.won != before.won || !bytes.Equal(after.snapSHA, before.snapSHA) || e.mem.putCount() != puts {
			t.Errorf("the loser wrote: %+v → %+v, puts %d → %d", before, after, puts, e.mem.putCount())
		}
	})
}

// TestPin_Sha256MismatchWritesNothing — row 42.
func TestPin_Sha256MismatchWritesNothing(t *testing.T) {
	e := newPinEnv(t)
	x := []byte(`{"schema":"skein-import/v1","items":[]}`)
	uploadID, _ := e.attachmentUpload(e.far, e.fPrefix, x)
	usage := e.usage(e.far)

	if _, err := e.call(uploadID, sum([]byte("other bytes"))); !errors.Is(err, ErrSha256Mismatch) {
		t.Fatalf("wrong expectedSha256: %v, want sha256_mismatch", err)
	}
	r := e.row(uploadID)
	if r.state != "waiting" || r.attStatus != attachments.StatusPending || r.won != 0 {
		t.Errorf("after sha256_mismatch: %+v; want waiting, pending, no winner", r)
	}
	if got := e.usage(e.far); got != usage {
		t.Errorf("space storage %d → %d after sha256_mismatch", usage, got)
	}
	// INV-23: the refusal writes no pin attempt, in any state.
	if n := e.attempts(uploadID); n != 0 {
		t.Errorf("%d pin attempts after sha256_mismatch, want none", n)
	}
	if e.mem.putCount() != 0 {
		t.Errorf("%d objects written after sha256_mismatch, want none", e.mem.putCount())
	}

	// A read that refuses — the size or the file — writes no attempt either.
	short := e.projectUpload(x)
	e.mem.set(UploadKeyPrefix+short.String(), x[:len(x)-1])
	if _, err := e.call(short, nil); !errors.Is(err, attachments.ErrObjectSizeMismatch) || errors.Is(err, ErrPinStorage) {
		t.Errorf("an upload of the wrong size: %v, want the size mismatch itself", err)
	}
	gone := e.projectUpload(x)
	e.mem.mu.Lock()
	delete(e.mem.objs, UploadKeyPrefix+gone.String())
	e.mem.mu.Unlock()
	if _, err := e.call(gone, nil); !errors.Is(err, ErrUploadMissing) {
		t.Errorf("an upload without its file: %v, want upload_missing", err)
	}
	if n := e.attempts(short) + e.attempts(gone); n != 0 {
		t.Errorf("%d pin attempts after refused reads, want none", n)
	}

	if got, err := e.call(uploadID, sum(x)); err != nil || !bytes.Equal(got.Bytes, x) {
		t.Fatalf("the same upload with the right sha256: %v", err)
	}
	if r := e.row(uploadID); r.state != "pinned" || r.attStatus != attachments.StatusReady {
		t.Errorf("after the right sha256: %+v", r)
	}

	plain := e.projectUpload(x)
	if got, err := e.call(plain, nil); err != nil || !got.Won {
		t.Errorf("without expectedSha256: %+v, %v", got, err)
	}
}

// TestPin_PostAfterPinChangesNothing — row 43.
func TestPin_PostAfterPinChangesNothing(t *testing.T) {
	e := newPinEnv(t)
	x := []byte(`{"schema":"skein-import/v1","first":true}`)
	z := []byte(`{"schema":"skein-import/v1","later":true}`)
	uploadID, _ := e.attachmentUpload(e.p, e.pPrefix, x)
	first, err := e.call(uploadID, nil)
	if err != nil {
		t.Fatal(err)
	}
	// The form is still valid: a new POST overwrites the form object.
	e.mem.set(UploadKeyPrefix+uploadID.String(), z)

	reads := e.mem.readCount()
	again, err := e.call(uploadID, nil)
	if err != nil || !bytes.Equal(again.Bytes, x) || again.SHA256 != first.SHA256 {
		t.Errorf("after a new POST: %v, %q; want the pinned bytes", err, again.Bytes)
	}
	if got := e.mem.readCount() - reads; got != 1 {
		t.Errorf("the repeat made %d object reads, want only the pinned snapshot", got)
	}
	r := e.row(uploadID)
	if r.attKey == UploadKeyPrefix+uploadID.String() || r.attKey != first.Key {
		t.Errorf("attachment key %s; want the snapshot %s, not the form key", r.attKey, first.Key)
	}
	if !bytes.Equal(e.mem.get(r.attKey), x) {
		t.Errorf("downloadable bytes %q, want the pinned %q", e.mem.get(r.attKey), x)
	}
}

// TestPin_AttachmentConfirmedOnce — row 44.
func TestPin_AttachmentConfirmedOnce(t *testing.T) {
	e := newPinEnv(t)

	t.Run("once, also when the manifest is refused", func(t *testing.T) {
		// Bytes that are no manifest: the import would refuse them after
		// pinning; the attachment is still confirmed exactly once.
		data := []byte(`not a manifest`)
		uploadID, _ := e.attachmentUpload(e.far, e.fPrefix, data)
		events := testsupport.CountEventsForProject(t, e.pool, e.far, attachments.EventAttachmentAdded)
		usage := e.usage(e.far)
		for i := 0; i < 3; i++ {
			if _, err := e.call(uploadID, nil); err != nil {
				t.Fatalf("call %d: %v", i+1, err)
			}
		}
		if got := testsupport.CountEventsForProject(t, e.pool, e.far, attachments.EventAttachmentAdded); got != events+1 {
			t.Errorf("attachment.added %d → %d over three calls, want one", events, got)
		}
		if got := e.usage(e.far); got != usage+int64(len(data)) {
			t.Errorf("space storage %d → %d, want one charge of %d", usage, got, len(data))
		}
	})

	t.Run("quota reached at the confirm", func(t *testing.T) {
		data := []byte(`{"schema":"skein-import/v1"}`)
		uploadID, _ := e.attachmentUpload(e.far, e.fPrefix, data)
		quota := e.usage(e.far)
		e.store.SetStorageQuotas(&quota, &quota)
		t.Cleanup(func() { e.store.SetStorageQuotas(nil, nil) })
		events := testsupport.CountEventsForProject(t, e.pool, e.far, attachments.EventAttachmentAdded)

		_, err := e.call(uploadID, nil)
		var q *attachments.ErrStorageQuota
		if !errors.Is(err, ErrStorageQuotaExceeded) || !errors.As(err, &q) {
			t.Fatalf("at the quota: %v, want storage_quota_exceeded with the quota figures", err)
		}
		r := e.row(uploadID)
		if r.state != "waiting" || r.attStatus != attachments.StatusPending || r.won != 0 {
			t.Errorf("after the quota refusal: %+v; want waiting, pending, no winner", r)
		}
		if got := testsupport.CountEventsForProject(t, e.pool, e.far, attachments.EventAttachmentAdded); got != events {
			t.Errorf("attachment.added %d → %d after the refusal", events, got)
		}
		if got := e.usage(e.far); got != quota {
			t.Errorf("space storage %d → %d after the refusal", quota, got)
		}
	})
}

// TestPin_AfterTheSweep — INV-23, INV-32: once the sweeper removed the
// pending attachment of a path (a) upload, a call is upload_missing, whatever
// its expectedSha256 and although the uploaded object is still stored: the
// object is not read and nothing is written.
func TestPin_AfterTheSweep(t *testing.T) {
	e := newPinEnv(t)
	ctx := context.Background()
	x := []byte(`{"schema":"skein-import/v1","swept":1}`)
	for name, expected := range map[string]*[32]byte{
		"the sha256 of the stored bytes": sum(x),
		"another sha256":                 sum([]byte("other bytes")),
		"no expectedSha256":              nil,
	} {
		t.Run(name, func(t *testing.T) {
			uploadID, _ := e.attachmentUpload(e.p, e.pPrefix, x)
			var attachmentID uuid.UUID
			if err := e.pool.QueryRow(ctx, `SELECT attachment_id FROM import_uploads WHERE id = $1`,
				uploadID).Scan(&attachmentID); err != nil {
				t.Fatal(err)
			}
			if _, deleted, err := e.store.DeleteStalePending(ctx, attachmentID); err != nil || !deleted {
				t.Fatalf("the sweep of the pending attachment: deleted %v, %v", deleted, err)
			}
			reads, puts := e.mem.readCount(), e.mem.putCount()

			if _, err := e.call(uploadID, expected); !errors.Is(err, ErrUploadMissing) {
				t.Errorf("after the sweep: %v, want upload_missing", err)
			}
			if e.mem.readCount() != reads || e.mem.putCount() != puts {
				t.Errorf("after the sweep the call read %d and wrote %d objects, want none",
					e.mem.readCount()-reads, e.mem.putCount()-puts)
			}
			if n := e.attempts(uploadID); n != 0 {
				t.Errorf("%d pin attempts after the sweep, want none", n)
			}
			if r := e.row(uploadID); r.state != "waiting" || r.won != 0 {
				t.Errorf("after the sweep: %+v; want the upload untouched", r)
			}
		})
	}
}

// TestPin_RetryWindow — INV-32: within R a pinned upload is answered with
// its snapshot; past R, by the clock of the database, it is
// upload_not_found, while its snapshot and rows are still stored (the
// sweeper has nothing to do with the bound).
func TestPin_RetryWindow(t *testing.T) {
	e := newPinEnv(t)
	ctx := context.Background()
	x := []byte(`{"schema":"skein-import/v1","r":1}`)
	uploadID, _ := e.attachmentUpload(e.p, e.pPrefix, x)
	first, err := e.call(uploadID, sum(x))
	if err != nil {
		t.Fatal(err)
	}
	setWindow := func(sql string) {
		t.Helper()
		if _, err := e.pool.Exec(ctx, `UPDATE import_uploads SET retry_until = `+sql+` WHERE id = $1`, uploadID); err != nil {
			t.Fatal(err)
		}
	}

	setWindow(`now() + interval '1 minute'`)
	if got, err := e.call(uploadID, sum(x)); err != nil || got.Key != first.Key || !bytes.Equal(got.Bytes, x) {
		t.Errorf("inside R: %+v, %v; want the snapshot", got, err)
	}
	if _, err := FindUpload(ctx, e.pool, uploadID, e.alice); err != nil {
		t.Errorf("FindUpload inside R: %v", err)
	}

	setWindow(`now() - interval '1 second'`)
	if _, err := e.call(uploadID, sum(x)); !errors.Is(err, ErrUploadNotFound) {
		t.Errorf("past R: %v, want upload_not_found", err)
	}
	if _, err := FindUpload(ctx, e.pool, uploadID, e.alice); !errors.Is(err, ErrUploadNotFound) {
		t.Errorf("FindUpload past R: %v, want upload_not_found", err)
	}
	if r := e.row(uploadID); r.state != "pinned" || r.snapKey != first.Key || e.mem.get(first.Key) == nil {
		t.Errorf("past R the stored state changed: %+v", r)
	}

	e.markUsed(uploadID)
	if _, err := e.call(uploadID, nil); !errors.Is(err, ErrUploadNotFound) {
		t.Errorf("used past R: %v, want upload_not_found", err)
	}
}

// TestPin_UsedRepeatsTheRecord — INV-32: a call on a used upload repeats the
// record of the import that used it: expectedSha256 is not compared, no
// byte is read or written, and a snapshot gone since is no refusal; the
// bytes are read only when asked for.
func TestPin_UsedRepeatsTheRecord(t *testing.T) {
	e := newPinEnv(t)
	ctx := context.Background()
	x := []byte(`{"schema":"skein-import/v1","u":1}`)
	uploadID := e.projectUpload(x)
	first, err := e.call(uploadID, sum(x))
	if err != nil {
		t.Fatal(err)
	}
	e.markUsed(uploadID)
	puts := e.mem.putCount()

	got, err := e.call(uploadID, sum([]byte("other bytes")))
	if err != nil {
		t.Fatalf("used upload with another expectedSha256: %v, want the record repeated", err)
	}
	if !got.Used || got.Won || got.Bytes != nil || got.Key != first.Key || got.SHA256 != first.SHA256 {
		t.Errorf("used upload: %+v; want Used, the snapshot named, no bytes", got)
	}
	data, err := e.pin.ReadPinned(ctx, got)
	if err != nil || !bytes.Equal(data, x) {
		t.Errorf("ReadPinned: %q, %v; want the pinned bytes", data, err)
	}

	e.mem.mu.Lock()
	delete(e.mem.objs, first.Key)
	e.mem.mu.Unlock()
	if got, err := e.call(uploadID, nil); err != nil || !got.Used {
		t.Errorf("used upload with its snapshot gone: %+v, %v; want Used, no refusal", got, err)
	}
	if _, err := e.pin.ReadPinned(ctx, got); !errors.Is(err, ErrUploadSnapshotGone) {
		t.Errorf("ReadPinned of a gone snapshot: %v, want upload_snapshot_gone", err)
	}
	if e.mem.putCount() != puts {
		t.Errorf("calls on a used upload wrote %d objects", e.mem.putCount()-puts)
	}
	if r := e.row(uploadID); r.state != "used" || r.won != 1 {
		t.Errorf("used upload after the calls: %+v", r)
	}
}

// TestPin_WindowEnds — INV-19: a call whose window ends before it has its
// answer is import_precheck_timeout whatever step it stopped — the read of
// the object, the wait of the winner's transaction, the read of a used
// upload's snapshot — and sends no request after the window ended: no
// further read or write of the storage, no bookkeeping of its attempt; the
// upload stays waiting with no winner.
func TestPin_WindowEnds(t *testing.T) {
	e := newPinEnv(t)
	ctx := context.Background()
	x := []byte(`{"schema":"skein-import/v1","w":1}`)
	const window = 500 * time.Millisecond

	callIn := func(uploadID uuid.UUID) error {
		wctx, cancel := context.WithTimeout(ctx, window)
		defer cancel()
		_, err := e.pin.Pin(wctx, uploadID, e.alice, nil, e.actor)
		return err
	}

	t.Run("on the read of the object", func(t *testing.T) {
		uploadID, _ := e.attachmentUpload(e.p, e.pPrefix, x)
		e.mem.setWait(t)
		reads, puts := e.mem.readCount(), e.mem.putCount()
		err := callIn(uploadID)
		if !errors.Is(err, ErrPinTimeout) || !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrPinStorage) {
			t.Errorf("window ended on the read: %v, want import_precheck_timeout wrapping the deadline", err)
		}
		if got := e.mem.readCount() - reads; got != 1 || e.mem.putCount() != puts {
			t.Errorf("%d reads and %d writes of the storage; want the one read the window cut, nothing after it",
				got, e.mem.putCount()-puts)
		}
		if r := e.row(uploadID); r.state != "waiting" || r.won != 0 || e.attempts(uploadID) != 0 {
			t.Errorf("after the timeout: %+v, %d attempts; want waiting, none", r, e.attempts(uploadID))
		}
	})

	t.Run("on the read of a used upload's snapshot", func(t *testing.T) {
		uploadID := e.projectUpload(x)
		if _, err := e.call(uploadID, sum(x)); err != nil {
			t.Fatal(err)
		}
		e.markUsed(uploadID)
		used, err := e.call(uploadID, nil)
		if err != nil || !used.Used {
			t.Fatalf("used upload: %+v, %v", used, err)
		}
		e.mem.setWait(t)
		wctx, cancel := context.WithTimeout(ctx, window)
		defer cancel()
		_, err = e.pin.ReadPinned(wctx, used)
		if !errors.Is(err, ErrPinTimeout) || !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrPinStorage) {
			t.Errorf("window ended on the read of the snapshot: %v, want import_precheck_timeout wrapping the deadline", err)
		}
	})

	t.Run("in the winner's transaction", func(t *testing.T) {
		uploadID, _ := e.attachmentUpload(e.p, e.pPrefix, x)
		// Another transaction holds the row of the upload past the window,
		// in a mode the winner's FOR UPDATE waits for and the key check of
		// the attempt's insert does not: the attempt writes its copy, then
		// waits in the winner's transaction.
		tx, err := e.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := tx.Exec(ctx, `SELECT 1 FROM import_uploads WHERE id = $1 FOR NO KEY UPDATE`, uploadID); err != nil {
			t.Fatal(err)
		}
		reads, puts := e.mem.readCount(), e.mem.putCount()
		err = callIn(uploadID)
		if !errors.Is(err, ErrPinTimeout) || !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("window ended in the transaction: %v, want import_precheck_timeout wrapping the deadline", err)
		}
		_ = tx.Rollback(ctx)
		if e.mem.readCount()-reads != 1 || e.mem.putCount()-puts != 1 {
			t.Errorf("%d reads, %d writes; want the object read and its copy written once, nothing after the window",
				e.mem.readCount()-reads, e.mem.putCount()-puts)
		}
		// The attempt is not settled after the window: that would be a
		// request past it. Its stored deadline leaves it to the sweeper.
		var attemptState string
		if err := e.pool.QueryRow(ctx, `SELECT state FROM import_pin_attempts WHERE upload_id = $1`,
			uploadID).Scan(&attemptState); err != nil || attemptState != "written" {
			t.Errorf("the attempt after the window: %q, %v; want it left written", attemptState, err)
		}
		if r := e.row(uploadID); r.state != "waiting" || r.won != 0 || r.attStatus != attachments.StatusPending {
			t.Errorf("after the timeout: %+v; want waiting, pending, no winner", r)
		}
		// The next call in time pins the upload.
		if got, err := e.call(uploadID, sum(x)); err != nil || !got.Won {
			t.Errorf("the call after the timeout: %+v, %v; want it to win", got, err)
		}
	})
}

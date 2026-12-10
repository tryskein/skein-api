package imports

// cleanup_test.go — matrix rows 81, 82, 83, 83a, 84, 86 and 87: the sweeper
// of the import (INV-10, INV-23, INV-25, INV-32, FR-020, SC-015, SC-021).
// The storage is the in-memory memIO; time is shifted by moving the stored
// timestamps back.

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"skein-api/internal/attachments"
	"skein-api/internal/authz"
	"skein-api/internal/testsupport"
)

func (m *memIO) RemoveObject(_ context.Context, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.objs, key)
	return nil
}

func (m *memIO) ListKeys(_ context.Context, prefix string, fn func(key string) error) error {
	m.mu.Lock()
	keys := make([]string, 0, len(m.objs))
	for k := range m.objs {
		if strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
	}
	m.mu.Unlock()
	slices.Sort(keys)
	for _, k := range keys {
		if err := fn(k); err != nil {
			return err
		}
	}
	return nil
}

func (m *memIO) has(key string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.objs[key]
	return ok
}

// cEnv is xEnv with a sweeper over its storage.
type cEnv struct {
	*xEnv
	sweeper *Cleaner
}

func newCEnv(t *testing.T) *cEnv {
	e := newXEnv(t)
	return &cEnv{xEnv: e, sweeper: &Cleaner{Pool: e.pool, Objects: e.mem, PendingMaxAge: time.Hour}}
}

// sweep runs one pass and fails the test on its error.
func (e *cEnv) sweep() {
	e.t.Helper()
	if err := e.sweeper.Pass(context.Background()); err != nil {
		e.t.Fatalf("sweep: %v", err)
	}
}

// pinAttempt reads the state and key of each pin attempt of the upload.
func (e *cEnv) pinAttempts(upload uuid.UUID) map[string]string {
	e.t.Helper()
	rows, err := e.pool.Query(context.Background(),
		`SELECT object_key, state FROM import_pin_attempts WHERE upload_id = $1`, upload)
	if err != nil {
		e.t.Fatal(err)
	}
	out := map[string]string{}
	for rows.Next() {
		var k, s string
		if err := rows.Scan(&k, &s); err != nil {
			e.t.Fatal(err)
		}
		out[k] = s
	}
	if err := rows.Err(); err != nil {
		e.t.Fatal(err)
	}
	return out
}

func (e *cEnv) uploadExists(upload uuid.UUID) bool {
	return countOf(e.t, e.pool, `SELECT count(*) FROM import_uploads WHERE id = $1`, upload) == 1
}

// ageUpload moves the permission of the upload and its form back by d.
func (e *cEnv) ageUpload(upload uuid.UUID, d time.Duration) {
	e.exec(`UPDATE import_uploads SET created_at = created_at - make_interval(secs => $2),
	        form_expires_at = form_expires_at - make_interval(secs => $2) WHERE id = $1`, upload, d.Seconds())
}

// pastRetryWindow moves the pinning of the upload back past R.
func (e *cEnv) pastRetryWindow(upload uuid.UUID) {
	e.exec(`UPDATE import_uploads SET pinned_at = pinned_at - interval '25 hours',
	        retry_until = now() - interval '1 second' WHERE id = $1`, upload)
}

func (e *cEnv) callByUpload(upload uuid.UUID) (Outcome, error) {
	e.t.Helper()
	c := e.byUpload(upload)
	c.Options = xOptions()
	return e.run(c)
}

// gatedIO holds the first PutObject of an attempt until release.
type gatedIO struct {
	*memIO
	once     sync.Once
	entered  chan struct{}
	release  chan struct{}
	disabled bool
}

func (g *gatedIO) PutObject(ctx context.Context, key string, data []byte, ct string) error {
	held := false
	g.once.Do(func() { held = true })
	if held && !g.disabled {
		close(g.entered)
		<-g.release
	}
	return g.memIO.PutObject(ctx, key, data, ct)
}

// TestCleanup_PinAttemptObjects — matrix row 81: the object of a
// pin attempt goes only after its winning-excluding transition; an attempt
// in its term is not touched; a late write after abandoned is swept by the
// repeated removal; a failed removal is retried by the next pass.
func TestCleanup_PinAttemptObjects(t *testing.T) {
	e := newCEnv(t)
	ctx := context.Background()
	const quietTerm = 10 * time.Minute

	t.Run("a live attempt held by a hook: untouched in its term, abandoned after it", func(t *testing.T) {
		data := []byte(`{"schema":"skein-import/v1","held":1}`)
		up := e.projectUpload(data)
		g := &gatedIO{memIO: e.mem, entered: make(chan struct{}), release: make(chan struct{})}
		pinner := &Pinner{Pool: e.pool, IO: g, Store: e.store}
		done := make(chan error, 1)
		var got Pinned
		go func() {
			var err error
			got, err = pinner.Pin(ctx, up, e.alice, nil, e.actor)
			done <- err
		}()
		select {
		case <-g.entered:
		case <-time.After(30 * time.Second):
			t.Fatal("the attempt never wrote")
		}
		held := e.pinAttempts(up)
		if len(held) != 1 {
			t.Fatalf("attempts %v, want the one held", held)
		}
		var heldKey string
		for k := range held {
			heldKey = k
		}
		var termSeconds int64
		err := e.pool.QueryRow(ctx, `SELECT extract(epoch FROM deadline - created_at)::bigint
			FROM import_pin_attempts WHERE object_key = $1`, heldKey).Scan(&termSeconds)
		if err != nil || termSeconds != 60 {
			t.Errorf("the held attempt has a term of %d seconds (%v), want 60 seconds", termSeconds, err)
		}
		e.sweep()
		if s := e.pinAttempts(up)[heldKey]; s != "writing" {
			t.Errorf("the sweeper moved an attempt in its term to %q", s)
		}
		// The term ends while the write is held.
		e.exec(`UPDATE import_pin_attempts SET deadline = now() - interval '1 second' WHERE object_key = $1`, heldKey)
		e.sweep()
		if s := e.pinAttempts(up)[heldKey]; s != "abandoned" {
			t.Fatalf("an attempt past its deadline is %q, want abandoned", s)
		}
		close(g.release)
		if err := <-done; err != nil {
			t.Fatalf("the pin after its first attempt was abandoned: %v", err)
		}
		if got.Key == heldKey {
			t.Error("the abandoned attempt won")
		}
		if s := e.pinAttempts(up)[heldKey]; s != "abandoned" {
			t.Errorf("the abandoned attempt went %q after its late write: its transition must be refused", s)
		}
		// The late write landed after the transition; the next pass of the
		// quiet term removes it.
		e.exec(`UPDATE import_pin_attempts SET state_changed_at = now() - make_interval(secs => $2) WHERE object_key = $1`,
			heldKey, (quietTerm - time.Minute + time.Second).Seconds())
		e.sweep()
		if e.mem.has(heldKey) {
			t.Error("the late write of an abandoned attempt survived the next pass")
		}
		if !e.mem.has(got.Key) {
			t.Error("the winner's copy was removed")
		}
		if state := e.pinAttempts(up)[heldKey]; state != "abandoned" {
			t.Errorf("the tombstone is %q during the quiet term, want abandoned", state)
		}
	})

	t.Run("an attempt that died after its write: removed after its deadline", func(t *testing.T) {
		up := e.projectUpload([]byte(`{"schema":"skein-import/v1","died":1}`))
		key := SnapshotKeyPrefix + up.String() + "/" + uuid.NewString()
		e.mem.set(key, []byte("copy"))
		e.exec(`INSERT INTO import_pin_attempts (upload_id, object_key, state, deadline)
		        VALUES ($1, $2, 'written', now() + interval '1 minute')`, up, key)
		e.sweep()
		if !e.mem.has(key) || e.pinAttempts(up)[key] != "written" {
			t.Fatal("an attempt in its term lost its object or its state")
		}
		e.exec(`UPDATE import_pin_attempts SET deadline = now() - interval '1 second' WHERE object_key = $1`, key)
		e.sweep()
		if e.mem.has(key) || e.pinAttempts(up)[key] != "abandoned" {
			t.Errorf("after the deadline: object kept %v, state %q; want removed, abandoned", e.mem.has(key), e.pinAttempts(up)[key])
		}
		// The row is the tombstone until the quiet term ends.
		e.exec(`UPDATE import_pin_attempts SET state_changed_at = now() - make_interval(secs => $2) WHERE object_key = $1`,
			key, (quietTerm + time.Second).Seconds())
		e.sweep()
		if _, ok := e.pinAttempts(up)[key]; ok {
			t.Error("the tombstone outlived its quiet term")
		}
	})

	t.Run("a failed removal is retried by the next pass", func(t *testing.T) {
		up := e.projectUpload([]byte(`{"schema":"skein-import/v1","fail":1}`))
		key := SnapshotKeyPrefix + up.String() + "/" + uuid.NewString()
		e.mem.set(key, []byte("copy"))
		e.exec(`INSERT INTO import_pin_attempts (upload_id, object_key, state, deadline, state_changed_at)
		        VALUES ($1, $2, 'lost', now(), now() - make_interval(secs => $3))`, up, key, (quietTerm + time.Second).Seconds())
		failing := errors.New("storage down")
		setSeam(t, &removeSeam, func(k string) error {
			if k == key {
				return failing
			}
			return nil
		})
		if err := e.sweeper.Pass(ctx); !errors.Is(err, failing) {
			t.Errorf("the pass with a failed removal answered %v", err)
		}
		if !e.mem.has(key) || e.pinAttempts(up)[key] != "lost" {
			t.Fatal("a failed removal dropped the object or the row")
		}
		removeSeam = nil
		e.sweep()
		if e.mem.has(key) {
			t.Error("the next pass did not remove the object")
		}
		if _, ok := e.pinAttempts(up)[key]; ok {
			t.Error("the row past its quiet term stayed after the removal")
		}
	})
}

// TestCleanup_PinAndExpiry — matrix row 82 (INV-23): pinning and expiry of
// a waiting path (a) upload end in one of two whole states, in either
// order; a ready attachment always has its object.
func TestCleanup_PinAndExpiry(t *testing.T) {
	e := newCEnv(t)
	ctx := context.Background()
	whole := func(t *testing.T, up uuid.UUID) {
		t.Helper()
		r := e.row(up)
		switch r.state {
		case "pinned":
			if r.attStatus != "ready" || !e.mem.has(r.attKey) {
				t.Errorf("pinned: attachment %q, object %v; want ready with its object", r.attStatus, e.mem.has(r.attKey))
			}
		case "expired":
			if r.attStatus != "" || e.mem.has(UploadKeyPrefix+up.String()) {
				t.Errorf("expired: attachment %q, upload object kept %v; want neither", r.attStatus, e.mem.has(UploadKeyPrefix+up.String()))
			}
			for k := range e.pinAttempts(up) {
				if e.mem.has(k) {
					t.Errorf("expired: the copy %s is left", k)
				}
			}
		default:
			t.Errorf("state %q, want pinned or expired", r.state)
		}
	}

	t.Run("pinned first, then the sweeper", func(t *testing.T) {
		up, _ := e.attachmentUpload(e.p, e.pPrefix, []byte(`{"schema":"skein-import/v1","a":1}`))
		if _, err := e.call(up, nil); err != nil {
			t.Fatal(err)
		}
		e.ageUpload(up, 2*time.Hour)
		e.sweep()
		if r := e.row(up); r.state != "pinned" {
			t.Fatalf("the sweeper moved a pinned upload to %s", r.state)
		}
		whole(t, up)
	})

	t.Run("expired first, then the pin: upload_missing", func(t *testing.T) {
		up, _ := e.attachmentUpload(e.p, e.pPrefix, []byte(`{"schema":"skein-import/v1","b":1}`))
		e.ageUpload(up, 2*time.Hour)
		e.sweep()
		if _, err := e.call(up, nil); !errors.Is(err, ErrUploadMissing) {
			t.Errorf("the pin after the expiry: %v, want upload_missing", err)
		}
		whole(t, up)
		if r := e.row(up); r.state != "expired" {
			t.Errorf("state %s, want expired", r.state)
		}
	})

	t.Run("the sweeper between the read and the attempt: the pin loses with upload_missing", func(t *testing.T) {
		up, _ := e.attachmentUpload(e.p, e.pPrefix, []byte(`{"schema":"skein-import/v1","c":1}`))
		e.ageUpload(up, 2*time.Hour)
		setSeam(t, &pinReadSeam, func(id uuid.UUID) {
			if id == up {
				if err := e.sweeper.Pass(ctx); err != nil {
					t.Errorf("sweep: %v", err)
				}
			}
		})
		if _, err := e.call(up, nil); !errors.Is(err, ErrUploadMissing) {
			t.Errorf("the pin that lost to the sweeper: %v, want upload_missing", err)
		}
		e.sweep()
		whole(t, up)
	})

	t.Run("an attempt writing holds the expiry off until it is settled", func(t *testing.T) {
		up, _ := e.attachmentUpload(e.p, e.pPrefix, []byte(`{"schema":"skein-import/v1","d":1}`))
		key := SnapshotKeyPrefix + up.String() + "/" + uuid.NewString()
		e.exec(`INSERT INTO import_pin_attempts (upload_id, object_key, state, deadline)
		        VALUES ($1, $2, 'written', now() + interval '1 minute')`, up, key)
		e.ageUpload(up, 2*time.Hour)
		e.sweep()
		if r := e.row(up); r.state != "waiting" || r.attStatus != "pending" {
			t.Fatalf("an upload with a written attempt: %s / %s, want waiting / pending", r.state, r.attStatus)
		}
		e.exec(`UPDATE import_pin_attempts SET deadline = now() - interval '1 second' WHERE object_key = $1`, key)
		e.sweep()
		whole(t, up)
	})
}

// TestCleanup_PathBLife — matrix row 83 (INV-10, INV-32, SC-015): the
// upload of path (b) is seen by nobody; its bytes go once its import ended,
// the repeat by the upload still answers the stored result; the link lives
// R; an expired row lives the window of INV-32; path (a) attachments are
// never swept.
func TestCleanup_PathBLife(t *testing.T) {
	e := newCEnv(t)

	t.Run("bytes go after the end, the repeat answers the stored result, the link lives R", func(t *testing.T) {
		data := tree("c83-1", e.p, "", []string{it("a", "")}, nil)
		up, pin := e.pinnedUpload(data)
		if n := countOf(t, e.pool, `SELECT count(*) FROM attachments WHERE s3_key = ANY($1)`,
			[]string{UploadKeyPrefix + up.String(), pin.Key}); n != 0 {
			t.Errorf("a path (b) upload is an attachment: %d rows", n)
		}
		out, err := e.callByUpload(up)
		if err != nil || out.Kind != OutcomeAccepted {
			t.Fatalf("the import by the upload: %+v %v", out, err)
		}
		if res := e.wait(e.x.Start(e.ctx, out)); res.State != ResultSucceeded {
			t.Fatalf("the import ended %+v", res)
		}
		e.sweep()
		if e.mem.has(UploadKeyPrefix+up.String()) || e.mem.has(pin.Key) {
			t.Error("the bytes of an ended import are kept")
		}
		again, err := e.callByUpload(up)
		if err != nil || again.Kind != OutcomeResult || again.RecordID != out.RecordID {
			t.Errorf("the repeat by the upload: %+v %v, want the stored result of %s", again, err, out.RecordID)
		}
		e.pastRetryWindow(up)
		e.sweep()
		if _, err := e.callByUpload(up); !errors.Is(err, ErrUploadNotFound) {
			t.Errorf("past R: %v, want upload_not_found", err)
		}
	})

	t.Run("an expired row lives the window of INV-32", func(t *testing.T) {
		up := e.projectUpload([]byte(`{"schema":"skein-import/v1","e":1}`))
		e.ageUpload(up, 2*time.Hour)
		e.sweep()
		if _, err := e.callByUpload(up); !errors.Is(err, ErrUploadMissing) {
			t.Errorf("an expired upload in its window: %v, want upload_missing", err)
		}
		e.ageUpload(up, RetryWindow)
		e.sweep()
		if e.uploadExists(up) {
			t.Error("the expired row outlived its window")
		}
	})

	t.Run("the attachment of path (a) is not swept by the import", func(t *testing.T) {
		data := tree("c83-3", e.p, "", []string{it("a", "")}, nil)
		up, _ := e.attachmentUpload(e.p, e.pPrefix, data)
		out, err := e.callByUpload(up)
		if err != nil || out.Kind != OutcomeAccepted {
			t.Fatalf("the import by the attachment: %+v %v", out, err)
		}
		e.wait(e.x.Start(e.ctx, out))
		r := e.row(up)
		e.sweep()
		e.pastRetryWindow(up)
		e.sweep()
		var status string
		if err := e.pool.QueryRow(context.Background(), `SELECT status FROM attachments WHERE s3_key = $1`, r.attKey).Scan(&status); err != nil ||
			status != "ready" || !e.mem.has(r.attKey) {
			t.Errorf("the attachment after the end and R: %q (%v), object %v; want ready with its object", status, err, e.mem.has(r.attKey))
		}
	})
}

// TestCleanup_FourStatesInOnePass — matrix row 83a: one pass meets a fresh
// upload, a pinned one with only a rejected attempt, the upload of an ended
// import and attachments; it removes the bytes only of the ended import.
func TestCleanup_FourStatesInOnePass(t *testing.T) {
	e := newCEnv(t)
	ctx := context.Background()

	fresh := e.projectUpload([]byte(`{"schema":"skein-import/v1","fresh":1}`))
	bad := tree("c83a-2", e.p, "", []string{item(`"key":"a"`)}, nil)
	rejected, rejPin := e.pinnedUpload(bad)
	first, err := e.callByUpload(rejected)
	if err != nil || first.Kind != OutcomeRejected {
		t.Fatalf("the rejected call: %+v %v", first, err)
	}
	good := tree("c83a-3", e.p, "", []string{it("a", "")}, nil)
	used, usedPin := e.pinnedUpload(good)
	accepted, err := e.callByUpload(used)
	if err != nil || accepted.Kind != OutcomeAccepted {
		t.Fatalf("the accepted call: %+v %v", accepted, err)
	}
	e.wait(e.x.Start(e.ctx, accepted))
	confirmed, _ := e.attachmentUpload(e.p, e.pPrefix, []byte(`{"schema":"skein-import/v1","att":1}`))
	if _, err := e.call(confirmed, nil); err != nil {
		t.Fatal(err)
	}
	attKey := e.row(confirmed).attKey
	issue := e.issue(e.p, e.pPrefix, "983", "open")
	plain := testsupport.SeedAttachment(t, e.pool, issue, e.alice, "ready")

	e.sweep()
	if !e.uploadExists(fresh) || !e.mem.has(UploadKeyPrefix+fresh.String()) {
		t.Error("(1) the fresh upload was touched")
	}
	if !e.mem.has(rejPin.Key) {
		t.Error("(2) the copy of a pinned upload with only a rejected attempt is gone inside R")
	}
	again, err := e.callByUpload(rejected)
	if err != nil || again.Kind != OutcomeRejected || !mapsEqual(again.ErrorCodes, first.ErrorCodes) {
		t.Errorf("(2) the new call by the pinned upload: %+v %v, want the same refusal %v", again, err, first.ErrorCodes)
	}
	if e.mem.has(UploadKeyPrefix+used.String()) || e.mem.has(usedPin.Key) {
		t.Error("(3) the bytes of the ended import are kept")
	}
	byUpload, err := e.callByUpload(used)
	if err != nil || byUpload.Kind != OutcomeResult {
		t.Errorf("(3) the result by the upload: %+v %v", byUpload, err)
	}
	if out, err := e.intake.Again(e.ctx, Repeat{UserID: e.alice, Project: e.p.String(), ImportID: "c83a-3",
		Window: ResponseWindow}); err != nil || out.Kind != OutcomeResult {
		t.Errorf("(3) the result by the importId: %+v %v", out, err)
	}
	if !e.mem.has(attKey) || countOf(t, e.pool, `SELECT count(*) FROM attachments WHERE id = $1 AND status = 'ready'`, plain) != 1 {
		t.Error("(4) an attachment was touched")
	}

	e.pastRetryWindow(rejected)
	if err := e.sweeper.Pass(ctx); err != nil {
		t.Fatal(err)
	}
	if e.mem.has(rejPin.Key) || e.mem.has(UploadKeyPrefix+rejected.String()) {
		t.Error("(2) the bytes outlived R")
	}
	if _, err := e.callByUpload(rejected); !errors.Is(err, ErrUploadNotFound) {
		t.Errorf("(2) past R: %v, want upload_not_found", err)
	}
}

func mapsEqual(a, b map[string]int) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

// TestCleanup_Reconcile — matrix row 84: the walk of imports/ removes the
// keys no row refers to and keeps those of uploads, pin attempts,
// attachments and the queue.
func TestCleanup_Reconcile(t *testing.T) {
	e := newCEnv(t)
	ctx := context.Background()
	orphan := UploadKeyPrefix + uuid.NewString()
	e.mem.set(orphan, []byte("orphan"))
	up := e.projectUpload([]byte(`{"schema":"skein-import/v1","r":1}`))
	attempt := SnapshotKeyPrefix + up.String() + "/" + uuid.NewString()
	e.mem.set(attempt, []byte("copy"))
	e.exec(`INSERT INTO import_pin_attempts (upload_id, object_key, state, deadline) VALUES ($1, $2, 'writing', now() + interval '1 minute')`,
		up, attempt)
	att, _ := e.attachmentUpload(e.p, e.pPrefix, []byte(`{"schema":"skein-import/v1","ra":1}`))
	if _, err := e.call(att, nil); err != nil {
		t.Fatal(err)
	}
	attKey := e.row(att).attKey
	queued := attachments.ImportKeyPrefix + "snap/" + uuid.NewString()
	e.mem.set(queued, []byte("queued"))
	e.exec(`INSERT INTO import_object_sweep (object_key) VALUES ($1)`, queued)
	t.Cleanup(func() {
		_, _ = e.pool.Exec(context.Background(), `DELETE FROM import_object_sweep WHERE object_key = $1`, queued)
	})
	outside := "attachments/" + uuid.NewString()
	e.mem.set(outside, []byte("other"))

	var removals []string
	setSeam(t, &removeSeam, func(key string) error {
		removals = append(removals, key)
		return nil
	})
	if err := e.sweeper.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if len(removals) != 1 || removals[0] != orphan {
		t.Errorf("reconcile attempted to remove %q, want only %q", removals, orphan)
	}
	if e.mem.has(orphan) {
		t.Error("an orphan key stayed")
	}
	for name, key := range map[string]string{"upload": UploadKeyPrefix + up.String(), "pin attempt": attempt,
		"attachment": attKey, "queue": queued, "outside imports/": outside} {
		if !e.mem.has(key) {
			t.Errorf("the key of the %s was removed", name)
		}
	}
}

// TestCleanup_Terms — matrix row 86 (INV-25): the life of a report,
// of a shared rendering and its charge, of tokens, the call log and the
// reservation of an abandoned pass.
func TestCleanup_Terms(t *testing.T) {
	e := newCEnv(t)
	ctx := context.Background()
	results := &Results{Pool: e.pool, LinkTTL: 10 * time.Minute}

	t.Run("a failed report lives 24 hours and gives its slot and storage back", func(t *testing.T) {
		rec := e.seedRecord(e.p, "c86-1", RecordFailed, []byte("c86-1"))
		e.exec(`INSERT INTO import_report_slots (user_id, state, import_record_id) VALUES ($1, 'report', $2)`, e.alice, rec)
		charge := func(n int64) {
			if err := pgx.BeginTxFunc(ctx, e.pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
				return attachments.AdjustStorage(ctx, tx, e.p, n)
			}); err != nil {
				t.Fatal(err)
			}
		}
		charge(2)
		before := e.usage(e.p)
		slots := func() int {
			return countOf(t, e.pool, `SELECT count(*) FROM import_report_slots WHERE user_id = $1`, e.alice)
		}
		held := slots()
		e.exec(`UPDATE imports SET finished_at = now() - interval '23 hours 59 minutes' WHERE id = $1`, rec)
		e.sweep()
		if e.records(e.p, "c86-1") != 1 {
			t.Fatal("the report went before its 24 hours")
		}
		e.exec(`UPDATE imports SET finished_at = now() - interval '24 hours 1 minute' WHERE id = $1`, rec)
		e.sweep()
		if e.records(e.p, "c86-1") != 0 {
			t.Fatal("the report outlived its term by a pass")
		}
		if got := e.usage(e.p); got != before-2 {
			t.Errorf("usage %d after the report went, want %d", got, before-2)
		}
		if slots() != held-1 {
			t.Errorf("slots %d, want %d: the report's slot is not freed", slots(), held-1)
		}
	})

	t.Run("a shared rendering is charged once and goes after its last token, refunded once", func(t *testing.T) {
		out, res := e.execute(tree("c86-2", e.p, "", []string{it("a", "")}, nil))
		if res.State != ResultSucceeded {
			t.Fatalf("the import ended %+v", res)
		}
		src := ResultSource{SnapshotID: e.snapshotOf(out.RecordID)}
		reader := Reader{UserID: e.alice, Scope: authz.ForUser(e.alice)}
		before := e.usage(e.p)
		t1, err := results.Issue(ctx, src, reader)
		if err != nil {
			t.Fatal(err)
		}
		t2, err := results.Issue(ctx, src, reader)
		if err != nil || t2.RenderingID != t1.RenderingID {
			t.Fatalf("the second token: %+v %v, want the same rendering", t2, err)
		}
		var size int64
		if err := e.pool.QueryRow(ctx, `SELECT size_bytes FROM import_renderings WHERE id = $1`, t1.RenderingID).Scan(&size); err != nil {
			t.Fatal(err)
		}
		if got := e.usage(e.p); got != before+size {
			t.Fatalf("usage %d after two tokens, want one charge %d", got, before+size)
		}
		e.exec(`UPDATE import_result_tokens SET expires_at = now() - interval '1 second'
		         WHERE rendering_id = $1 AND created_at = (SELECT min(created_at) FROM import_result_tokens WHERE rendering_id = $1)`,
			t1.RenderingID)
		e.sweep()
		if doc, err := results.Read(ctx, t2.Token); err != nil || len(doc) == 0 {
			t.Fatalf("the live token after the first expired: %v", err)
		}
		e.exec(`UPDATE import_result_tokens SET expires_at = now() - interval '1 second' WHERE rendering_id = $1`, t1.RenderingID)
		e.sweep()
		e.sweep()
		if n := countOf(t, e.pool, `SELECT count(*) FROM import_renderings WHERE id = $1`, t1.RenderingID); n != 0 {
			t.Error("the rendering outlived its last token")
		}
		if got := e.usage(e.p); got != before {
			t.Errorf("usage %d after the rendering went, want %d (refunded exactly once)", got, before)
		}
	})

	t.Run("the call log, attempts and the reservation of an abandoned pass expire", func(t *testing.T) {
		e.exec(`INSERT INTO import_file_calls (user_id, called_at) VALUES ($1, now() - interval '61 minutes')`, e.alice)
		rec := e.seedRecord(e.p, "c86-3", RecordFailed, []byte("c86-3"))
		var space uuid.UUID
		if err := e.pool.QueryRow(ctx, `SELECT space_id FROM projects WHERE id = $1`, e.p).Scan(&space); err != nil {
			t.Fatal(err)
		}
		e.exec(`INSERT INTO import_storage_reservations (space_id, import_record_id, pass_no, bytes) VALUES ($1, $2, 1, 100)`, space, rec)
		var attempt uuid.UUID
		if err := e.pool.QueryRow(ctx, `
INSERT INTO import_attempts (created_by, state, report, expires_at) VALUES ($1, 'rejected', '{}'::jsonb, now() - interval '1 second')
RETURNING id`, e.alice).Scan(&attempt); err != nil {
			t.Fatal(err)
		}
		before := e.usage(e.p)
		const abandoned = "skein_import_storage_reservation_events_total{event=abandoned}"
		beforeMetrics, _ := scrapeImports(t)
		e.sweep()
		afterMetrics, _ := scrapeImports(t)
		if got := afterMetrics[abandoned] - beforeMetrics[abandoned]; got != 1 {
			t.Errorf("the expired reservation moved the abandoned counter by %v, want 1", got)
		}
		if n := countOf(t, e.pool, `SELECT count(*) FROM import_file_calls WHERE user_id = $1 AND called_at <= now() - interval '1 hour'`, e.alice); n != 0 {
			t.Error("the call log outlived its hour")
		}
		if n := countOf(t, e.pool, `SELECT count(*) FROM import_storage_reservations WHERE import_record_id = $1`, rec); n != 0 {
			t.Error("the reservation of an ended pass stayed")
		}
		if n := countOf(t, e.pool, `SELECT count(*) FROM import_attempts WHERE id = $1`, attempt); n != 0 {
			t.Error("an expired attempt stayed")
		}
		if got := e.usage(e.p); got != before {
			t.Errorf("usage %d after the reservation went, want %d: a reservation is not a charge", got, before)
		}
	})
}

// TestCleanup_JanitorEndsALostImport — matrix row 87 (SC-021): with the
// workers running and no call of the client, an import whose executor is
// gone ends failed.
func TestCleanup_JanitorEndsALostImport(t *testing.T) {
	e := newCEnv(t)
	// A short lease: the import is accepted and nothing renews its lease,
	// so it expires within the wait below.
	shortLease(t)
	out := e.accept(tree("c87", e.p, "", []string{it("a", "")}, nil))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go RunJanitor(ctx, e.pool, done)
	t.Cleanup(func() { cancel(); <-done })
	eventually(t, "the janitor ended the import", func() bool { return e.state(out.RecordID) == RecordFailed })
}

package imports

// pin_tx_test.go — the transaction of the winning pin (INV-23): it runs as
// the ordinary confirm runs its own — serializable, its announcement
// signalled to the watchers after commit, the write right of the caller
// checked inside it — and a cycle of locks with the delete of the
// attachment ends in the confirm or in upload_missing, never in the raw
// error.

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	natstest "github.com/nats-io/nats-server/v2/test"
	"github.com/nats-io/nats.go"

	"skein-api/internal/attachments"
	"skein-api/internal/notifications"
	"skein-api/internal/projects"
	"skein-api/internal/signals"
	"skein-api/internal/testsupport"
)

// signalSink receives the personal signals the process publishes, through
// an in-process NATS server.
type signalSink struct {
	mu    sync.Mutex
	areas map[uuid.UUID][]string
}

func startSignalSink(t *testing.T) *signalSink {
	t.Helper()
	opts := natstest.DefaultTestOptions
	opts.Port = -1
	opts.NoLog = true
	srv := natstest.RunServer(&opts)
	t.Cleanup(srv.Shutdown)
	pub, err := nats.Connect(srv.ClientURL())
	if err != nil {
		t.Fatalf("connect publisher: %v", err)
	}
	t.Cleanup(pub.Close)
	sub, err := nats.Connect(srv.ClientURL())
	if err != nil {
		t.Fatalf("connect subscriber: %v", err)
	}
	t.Cleanup(sub.Close)
	s := &signalSink{areas: map[uuid.UUID][]string{}}
	if _, err := sub.Subscribe(signals.SignalSubjectPattern, func(m *nats.Msg) {
		uid, err := uuid.Parse(strings.TrimSuffix(strings.TrimPrefix(m.Subject, "skein.user."), ".signal"))
		if err != nil {
			return
		}
		var body struct {
			Areas []string `json:"areas"`
		}
		if json.Unmarshal(m.Data, &body) != nil {
			return
		}
		s.mu.Lock()
		s.areas[uid] = append(s.areas[uid], body.Areas...)
		s.mu.Unlock()
	}); err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	if err := sub.Flush(); err != nil {
		t.Fatalf("flush: %v", err)
	}
	signals.Configure(pub)
	t.Cleanup(func() { signals.Configure(nil) })
	return s
}

// count is the number of signals of area uid received so far.
func (s *signalSink) count(uid uuid.UUID, area string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, a := range s.areas[uid] {
		if a == area {
			n++
		}
	}
	return n
}

// watched prepares a watcher of issue: bob, with the attachment reason in
// his feed. The watch is added before any sink is connected, so its own
// signal is not received.
func (e *pinEnv) watched(issue string) {
	e.t.Helper()
	ctx := context.Background()
	e.exec(`
INSERT INTO user_notification_reason_prefs (user_id, reason, feed_enabled, push_enabled)
VALUES ($1, $2, true, false)
ON CONFLICT (user_id, reason) DO UPDATE SET feed_enabled = true, push_enabled = false`,
		e.bob, string(notifications.ReasonKeyAttachment))
	if err := signals.BeginTxFunc(ctx, e.pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		return notifications.AddIssueWatcher(ctx, tx, issue, e.bob, "manual")
	}); err != nil {
		e.t.Fatalf("watch the issue: %v", err)
	}
}

// attachmentOf is the pending attachment of a path (a) upload.
func (e *pinEnv) attachmentOf(uploadID uuid.UUID) uuid.UUID {
	e.t.Helper()
	var id uuid.UUID
	if err := e.pool.QueryRow(context.Background(), `SELECT attachment_id FROM import_uploads WHERE id = $1`,
		uploadID).Scan(&id); err != nil {
		e.t.Fatal(err)
	}
	return id
}

// feedRows counts the feed rows of bob for the attachment.added event of
// attachmentID.
func (e *pinEnv) feedRows(attachmentID uuid.UUID) int {
	e.t.Helper()
	var n int
	if err := e.pool.QueryRow(context.Background(), `
SELECT count(*) FROM notifications n JOIN events ev ON ev.id = n.event_id
 WHERE n.user_id = $1 AND ev.type = $2 AND ev.entity_id = $3`,
		e.bob, attachments.EventAttachmentAdded, attachmentID.String()).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

// awaitSignals waits until bob has received want watching signals.
func (s *signalSink) awaitSignals(t *testing.T, uid uuid.UUID, want int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for s.count(uid, string(signals.AreaWatching)) < want {
		if time.Now().After(deadline) {
			t.Fatalf("watching signals of the watcher: %d, want %d", s.count(uid, string(signals.AreaWatching)), want)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestPinTx_SignalsTheWatchers — the confirm of a path (a) upload writes the
// watcher's feed row of its attachment.added event and signals the watcher
// its Watching card, as the ordinary confirm does. The sink is connected
// after the watch, so the only signal it can receive is the pin's.
func TestPinTx_SignalsTheWatchers(t *testing.T) {
	e := newPinEnv(t)
	x := []byte(`{"schema":"skein-import/v1","s":1}`)
	uploadID, issue := e.attachmentUpload(e.p, e.pPrefix, x)
	e.watched(issue)
	attachmentID := e.attachmentOf(uploadID)
	sink := startSignalSink(t)
	if n := sink.count(e.bob, string(signals.AreaWatching)); n != 0 {
		t.Fatalf("%d watching signals before the pin, want none", n)
	}

	if got, err := e.call(uploadID, sum(x)); err != nil || !got.Won {
		t.Fatalf("pin: %+v, %v", got, err)
	}
	if n := e.feedRows(attachmentID); n != 1 {
		t.Fatalf("feed rows of the watcher for the attachment.added of the pin: %d, want 1", n)
	}
	sink.awaitSignals(t, e.bob, 1)
}

// TestPinTx_RetriesItsTransaction — a serialization failure or a deadlock
// raised by the server inside the winner's transaction is retried: the
// upload is confirmed once — one won attempt, one charge of the quota, one
// attachment.added, one feed row, one watching signal — and the failed
// try leaves nothing behind.
func TestPinTx_RetriesItsTransaction(t *testing.T) {
	for _, code := range []string{"serialization_failure", "deadlock_detected"} {
		t.Run(code, func(t *testing.T) {
			e := newPinEnv(t)
			x := []byte(`{"schema":"skein-import/v1","t":"` + code + `"}`)
			uploadID, issue := e.attachmentUpload(e.p, e.pPrefix, x)
			e.watched(issue)
			attachmentID := e.attachmentOf(uploadID)
			events := testsupport.CountEventsForProject(t, e.pool, e.p, attachments.EventAttachmentAdded)
			usage := e.usage(e.p)
			sink := startSignalSink(t)

			tries := 0
			pinTxSeam = func(ctx context.Context, tx pgx.Tx, try int) error {
				tries = try
				if try > 1 {
					return nil
				}
				_, err := tx.Exec(ctx, `DO $$ BEGIN RAISE EXCEPTION 'forced by the test' USING ERRCODE = '`+code+`'; END $$`)
				return err
			}
			t.Cleanup(func() { pinTxSeam = nil })

			got, err := e.call(uploadID, sum(x))
			if err != nil || !got.Won {
				t.Fatalf("pin after a %s: %+v, %v; want the confirm", code, got, err)
			}
			if tries != 2 {
				t.Errorf("tries of the winner's transaction: %d, want 2", tries)
			}
			if r := e.row(uploadID); r.state != "pinned" || r.won != 1 || r.attStatus != attachments.StatusReady {
				t.Errorf("after the retry: %+v; want pinned, one won attempt, ready", r)
			}
			if got := e.usage(e.p); got != usage+int64(len(x)) {
				t.Errorf("space storage %d → %d, want one charge of %d", usage, got, len(x))
			}
			if got := testsupport.CountEventsForProject(t, e.pool, e.p, attachments.EventAttachmentAdded); got != events+1 {
				t.Errorf("attachment.added %d → %d, want one", events, got)
			}
			if n := e.feedRows(attachmentID); n != 1 {
				t.Errorf("feed rows of the watcher: %d, want 1", n)
			}
			sink.awaitSignals(t, e.bob, 1)
			// A signal of the failed try would arrive no later than the one
			// of the committed try: none follows it.
			if n := sink.count(e.bob, string(signals.AreaWatching)); n != 1 {
				t.Errorf("watching signals of the watcher: %d, want 1", n)
			}
		})
	}
}

// TestPinTx_RechecksTheWriteRight — a caller who lost the project between
// the permission and the pin is refused inside the transaction, as by the
// ordinary confirm; nothing is pinned or confirmed.
func TestPinTx_RechecksTheWriteRight(t *testing.T) {
	e := newPinEnv(t)
	ctx := context.Background()
	x := []byte(`{"schema":"skein-import/v1","r":1}`)
	issue := e.issue(e.p, e.pPrefix, "900", "open")
	permit, err := e.up.Permit(ctx, PermitInput{UserID: e.bob, IssueID: issue, Filename: "plan.json",
		SizeBytes: int64(len(x))})
	if err != nil {
		t.Fatalf("Permit for a member: %v", err)
	}
	e.mem.set(UploadKeyPrefix+permit.UploadID.String(), x)
	// Out of the project and of its space: no level on the project is left.
	e.exec(`DELETE FROM project_members WHERE project_id = $1 AND user_id = $2`, e.p, e.bob)
	e.exec(`DELETE FROM space_members WHERE user_id = $2
	          AND space_id = (SELECT space_id FROM projects WHERE id = $1)`, e.p, e.bob)
	if _, err := projects.EnsureProjectVisible(ctx, e.pool, e.p, e.bob); !errors.Is(err, projects.ErrProjectNotVisible) {
		t.Fatalf("the project after the removal: %v, want out of reach", err)
	}

	wctx, cancel := context.WithTimeout(ctx, ResponseWindow)
	defer cancel()
	_, err = e.pin.Pin(wctx, permit.UploadID, e.bob, sum(x), attachments.Actor{UserID: e.bob, Role: "human"})
	if !errors.Is(err, projects.ErrProjectNotVisible) && !errors.Is(err, projects.ErrProjectActionForbidden) {
		t.Fatalf("pin by a caller without the project: %v, want the refusal of the write right", err)
	}
	if r := e.row(permit.UploadID); r.state != "waiting" || r.won != 0 || r.attStatus != attachments.StatusPending {
		t.Errorf("after the refusal: %+v; want waiting, pending, no winner", r)
	}
}

// TestPinTx_LockCycleWithDelete — the delete of the attachment locks the
// attachment, then the upload that names it (ON DELETE SET NULL); the pin
// locks the upload, then the attachment. When the two meet in a cycle, the
// pin ends in the confirm or in upload_missing, never in the raw error of
// the deadlock.
func TestPinTx_LockCycleWithDelete(t *testing.T) {
	e := newPinEnv(t)
	ctx := context.Background()
	x := []byte(`{"schema":"skein-import/v1","d":1}`)
	uploadID, _ := e.attachmentUpload(e.p, e.pPrefix, x)
	var attachmentID uuid.UUID
	if err := e.pool.QueryRow(ctx, `SELECT attachment_id FROM import_uploads WHERE id = $1`, uploadID).Scan(&attachmentID); err != nil {
		t.Fatal(err)
	}

	// The delete holds the attachment first.
	del, err := e.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = del.Rollback(ctx) }()
	if _, err := del.Exec(ctx, `SELECT 1 FROM attachments WHERE id = $1 FOR UPDATE`, attachmentID); err != nil {
		t.Fatal(err)
	}

	type result struct {
		p   Pinned
		err error
	}
	out := make(chan result, 1)
	go func() {
		p, err := e.call(uploadID, sum(x))
		out <- result{p, err}
	}()

	// Wait until the pin holds the upload and waits for the attachment.
	deadline := time.Now().Add(10 * time.Second)
	for {
		var waiting int
		if err := e.pool.QueryRow(ctx, `
SELECT count(*) FROM pg_stat_activity
 WHERE wait_event_type = 'Lock' AND query LIKE '%FROM attachments a JOIN issues i%'`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the pin never waited for the attachment")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// The delete now needs the upload: a cycle, which the server breaks.
	_, delErr := del.Exec(ctx, `DELETE FROM attachments WHERE id = $1`, attachmentID)
	if delErr == nil {
		delErr = del.Commit(ctx)
	}
	var pgErr *pgconn.PgError
	if delErr != nil && !(errors.As(delErr, &pgErr) && pgErr.Code == "40P01") {
		t.Fatalf("the delete: %v, want success or a deadlock", delErr)
	}
	if delErr != nil {
		_ = del.Rollback(ctx)
	}

	res := <-out
	r := e.row(uploadID)
	switch {
	case res.err == nil:
		if !res.p.Won || r.state != "pinned" || r.attStatus != attachments.StatusReady {
			t.Errorf("pin confirmed: %+v, row %+v; want won, pinned, ready", res.p, r)
		}
		if delErr == nil {
			t.Error("both the delete and the confirm committed")
		}
	case errors.Is(res.err, ErrUploadMissing):
		if delErr != nil {
			t.Errorf("pin answered upload_missing, yet the delete failed: %v", delErr)
		}
		if r.state != "waiting" || r.won != 0 {
			t.Errorf("after upload_missing: %+v; want waiting, no winner", r)
		}
	default:
		t.Fatalf("pin in a lock cycle: %v, want the confirm or upload_missing", res.err)
	}
}

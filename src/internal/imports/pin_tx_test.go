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

func (s *signalSink) has(uid uuid.UUID, area string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, a := range s.areas[uid] {
		if a == area {
			return true
		}
	}
	return false
}

// TestPinTx_SignalsTheWatchers — the confirm of a path (a) upload signals
// a watcher of the issue its Watching card, as the ordinary confirm does.
func TestPinTx_SignalsTheWatchers(t *testing.T) {
	e := newPinEnv(t)
	ctx := context.Background()
	sink := startSignalSink(t)
	x := []byte(`{"schema":"skein-import/v1","s":1}`)
	uploadID, issue := e.attachmentUpload(e.p, e.pPrefix, x)

	e.exec(`
INSERT INTO user_notification_reason_prefs (user_id, reason, feed_enabled, push_enabled)
VALUES ($1, $2, true, false)
ON CONFLICT (user_id, reason) DO UPDATE SET feed_enabled = true, push_enabled = false`,
		e.bob, string(notifications.ReasonKeyAttachment))
	if err := signals.BeginTxFunc(ctx, e.pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		return notifications.AddIssueWatcher(ctx, tx, issue, e.bob, "manual")
	}); err != nil {
		t.Fatalf("watch the issue: %v", err)
	}

	if got, err := e.call(uploadID, sum(x)); err != nil || !got.Won {
		t.Fatalf("pin: %+v, %v", got, err)
	}
	var feed int
	if err := e.pool.QueryRow(ctx, `
SELECT count(*) FROM notifications n JOIN events ev ON ev.id = n.event_id
 WHERE n.user_id = $1 AND ev.type = $2`, e.bob, attachments.EventAttachmentAdded).Scan(&feed); err != nil {
		t.Fatal(err)
	}
	if feed != 1 {
		t.Fatalf("feed rows of the watcher for attachment.added: %d, want 1", feed)
	}
	deadline := time.Now().Add(10 * time.Second)
	for !sink.has(e.bob, string(signals.AreaWatching)) {
		if time.Now().After(deadline) {
			t.Fatal("the watcher got no watching signal for the attachment the import confirmed")
		}
		time.Sleep(20 * time.Millisecond)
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

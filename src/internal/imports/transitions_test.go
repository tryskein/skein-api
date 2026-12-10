package imports

// transitions_test.go — the classification of an import call with a file
// by its upload and by the record of its pair (T018), the cells reachable
// before the continuation of a partial import and without the wait of the
// window: matrix rows 53, 53a, 54, 55, 56, 59, 60, 60a. The expected
// outcomes are the literals of the tables of the plan.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"skein-api/internal/apikeys"
	"skein-api/internal/authz"
	"skein-api/internal/errcode"
	"skein-api/internal/issueops"
)

// tEnv: alice calls with a key that writes to p and far.
type tEnv struct {
	*pinEnv
	intake *Intake
	ctx    context.Context
	grant  apikeys.Grant
}

func newTEnv(t *testing.T) *tEnv {
	e := newPinEnv(t)
	g := projectsGrant(e.p, e.far)
	key := seedKey(t, e.pool, e.alice, g)
	te := &tEnv{pinEnv: e, intake: newIntake(e), ctx: callCtx(e.alice, key, g, "mcp-session-transitions"), grant: g}
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = e.pool.Exec(ctx, `DELETE FROM import_attempts WHERE created_by = $1`, e.alice)
		_, _ = e.pool.Exec(ctx, `DELETE FROM imports WHERE project_id = ANY($1::uuid[])`, []uuid.UUID{e.p, e.far})
	})
	return te
}

// doc is a valid manifest of importID for project (a handle).
func doc(importID, project string, keys ...string) []byte {
	items := make([]string, len(keys))
	for i, k := range keys {
		items[i] = okItem(k)
	}
	return []byte(manifest(`"importId":`+quote(importID)+`,"project":`+quote(project), items, nil))
}

func (e *tEnv) docP(importID string, keys ...string) []byte {
	return doc(importID, e.p.String(), keys...)
}

func defaults() CallOptions { return CallOptions{Atomic: "all", DupCheck: "off", Kind: "human"} }

// run runs a call with a fresh hourly log, so the cells of one test do not
// meet the hourly limit.
func (e *tEnv) run(c Call) (Outcome, error) {
	e.t.Helper()
	e.exec(`DELETE FROM import_file_calls WHERE user_id = $1`, c.UserID)
	if c.Window == 0 {
		c.Window = ResponseWindow
	}
	if c.Options == (CallOptions{}) {
		c.Options = defaults()
	}
	return e.intake.Run(e.ctx, c)
}

func (e *tEnv) byUpload(upload uuid.UUID) Call {
	return Call{UserID: e.alice, UploadID: upload, Actor: e.actor}
}
func (e *tEnv) byBytes(data []byte) Call { return Call{UserID: e.alice, Bytes: data} }

// seedRecord stores a record of importID in project for the bytes data, and
// a snapshot when the record is terminal.
func (e *tEnv) seedRecord(project uuid.UUID, importID, state string, data []byte) uuid.UUID {
	e.t.Helper()
	sum := sha256.Sum256(data)
	var id uuid.UUID
	if err := e.pool.QueryRow(context.Background(), `
INSERT INTO imports (project_id, import_id, sha256, atomic, dup_check, call_kind, state, created_by,
                     actor_session_id, defaults, executor_token, finished_at)
VALUES ($1, $2, $3, 'all', 'off', 'human', $4, $5, 'test-session', '{}'::jsonb,
        CASE WHEN $4 = 'running' THEN gen_random_uuid() END, CASE WHEN $4 <> 'running' THEN now() END)
RETURNING id`, project, importID, sum[:], state, e.alice).Scan(&id); err != nil {
		e.t.Fatalf("seed a %s record: %v", state, err)
	}
	if state != RecordRunning {
		e.exec(`INSERT INTO import_result_snapshots (import_record_id, pass_no, document, size_bytes) VALUES ($1, 1, '{}'::jsonb, 2)`, id)
	}
	return id
}

func (e *tEnv) snapshotOf(record uuid.UUID) uuid.UUID {
	e.t.Helper()
	id, found, err := LastSnapshot(context.Background(), e.pool, record)
	if err != nil || !found {
		e.t.Fatalf("the snapshot of %s: %v (found %v)", record, err, found)
	}
	return id
}

func (e *tEnv) records(project uuid.UUID, importID string) int {
	e.t.Helper()
	return countOf(e.t, e.pool, `SELECT count(*) FROM imports WHERE project_id = $1 AND import_id = $2`, project, importID)
}

// pinnedUpload is a project upload of data, pinned.
func (e *tEnv) pinnedUpload(data []byte) (uuid.UUID, Pinned) {
	e.t.Helper()
	up := e.projectUpload(data)
	pin, err := e.pin.Pin(context.Background(), up, e.alice, nil, e.actor)
	if err != nil {
		e.t.Fatalf("pin: %v", err)
	}
	return up, pin
}

func (e *tEnv) dropObject(key string) {
	e.mem.mu.Lock()
	delete(e.mem.objs, key)
	e.mem.mu.Unlock()
}

func (e *tEnv) markUsedBy(upload, record uuid.UUID) {
	e.t.Helper()
	e.exec(`UPDATE import_uploads SET state = 'used', import_record_id = $2 WHERE id = $1`, upload, record)
}

func wantErr(t *testing.T, cell string, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Errorf("%s: %v, want %v", cell, err, want)
	}
}

func wantKind(t *testing.T, cell string, out Outcome, err error, kind OutcomeKind) {
	t.Helper()
	if err != nil || out.Kind != kind {
		t.Errorf("%s: outcome %d (code %q), %v; want outcome %d", cell, out.Kind, out.Code, err, kind)
	}
}

func wantRejected(t *testing.T, cell string, out Outcome, err error, code string) {
	t.Helper()
	if err != nil || out.Kind != OutcomeRejected || out.Code != code || out.AttemptID == uuid.Nil {
		t.Errorf("%s: outcome %d code %q attempt %s, %v; want a rejection %s with a report", cell, out.Kind, out.Code, out.AttemptID, err, code)
	}
}

// TestTransitions_ByUpload — matrix row 53, the table of the upload.
func TestTransitions_ByUpload(t *testing.T) {
	e := newTEnv(t)
	ctx := context.Background()

	t.Run("none, another user's, past the window R: upload_not_found", func(t *testing.T) {
		aliceSlots, bobSlots := slotsOf(t, e.pool, e.alice), slotsOf(t, e.pool, e.bob)
		_, err := e.run(e.byUpload(uuid.Must(uuid.NewRandom())))
		wantErr(t, "no upload", err, ErrUploadNotFound)
		mine := e.projectUpload(e.docP("t53-other"))
		_, err = e.run(Call{UserID: e.bob, UploadID: mine})
		wantErr(t, "another user's upload", err, ErrUploadNotFound)
		late, _ := e.pinnedUpload(e.docP("t53-late"))
		e.exec(`UPDATE import_uploads SET retry_until = now() - interval '1 second' WHERE id = $1`, late)
		_, err = e.run(e.byUpload(late))
		wantErr(t, "pinned past R", err, ErrUploadNotFound)
		if n := slotsOf(t, e.pool, e.alice); n != aliceSlots {
			t.Errorf("the refused calls left %d slots for the uploader, want %d", n, aliceSlots)
		}
		if n := slotsOf(t, e.pool, e.bob); n != bobSlots {
			t.Errorf("the refused call left %d slots for another user, want %d", n, bobSlots)
		}
	})

	t.Run("waiting without the object: upload_missing", func(t *testing.T) {
		got, err := e.up.Permit(ctx, projectPermit(e.alice, e.p, "plan.json", 10))
		if err != nil {
			t.Fatal(err)
		}
		before := slotsOf(t, e.pool, e.alice)
		for _, dry := range []bool{false, true} {
			c := e.byUpload(got.UploadID)
			c.DryRun = dry
			_, err := e.run(c)
			wantErr(t, "waiting without the object", err, ErrUploadMissing)
			if held := slotsOf(t, e.pool, e.alice); held != before {
				t.Errorf("the refusal with dryRun=%v holds %d slots, want %d", dry, held, before)
			}
		}
	})

	t.Run("expired: upload_missing in the window, upload_not_found after the row", func(t *testing.T) {
		up := e.projectUpload(e.docP("t53-expired", "a"))
		e.exec(`UPDATE import_uploads SET state = 'expired' WHERE id = $1`, up)
		for _, dry := range []bool{false, true} {
			c := e.byUpload(up)
			c.DryRun = dry
			_, err := e.run(c)
			wantErr(t, "expired in the window", err, ErrUploadMissing)
		}
		e.exec(`DELETE FROM import_uploads WHERE id = $1`, up)
		_, err := e.run(e.byUpload(up))
		wantErr(t, "expired, row removed", err, ErrUploadNotFound)
	})

	t.Run("waiting with the object: a dry run reads it unpinned, an ordinary call pins", func(t *testing.T) {
		up := e.projectUpload(e.docP("t53-waiting", "a"))
		c := e.byUpload(up)
		c.DryRun = true
		const pinPhase = "skein_import_phase_duration_seconds{phase=pin}"
		before, _ := scrapeImports(t)
		out, err := e.run(c)
		wantKind(t, "dry run on a waiting upload", out, err, OutcomeValid)
		after, _ := scrapeImports(t)
		if n := after[pinPhase] - before[pinPhase]; n != 1 {
			t.Errorf("the dry run observed the pin phase %v times, want one", n)
		}
		if st := e.row(up).state; st != "waiting" {
			t.Errorf("the dry run left the upload %s, want waiting", st)
		}
		out, err = e.run(e.byUpload(up))
		wantKind(t, "ordinary call on a waiting upload", out, err, OutcomeAccepted)
		if st := e.row(up).state; st != "used" {
			t.Errorf("the accepted upload is %s, want used", st)
		}
	})

	t.Run("pinned or used without the copy", func(t *testing.T) {
		data := e.docP("t53-gone", "a")
		up, pin := e.pinnedUpload(data)
		e.dropObject(pin.Key)
		c := e.byUpload(up)
		c.DryRun = true
		_, err := e.run(c)
		wantErr(t, "dry run, pinned without the copy", err, ErrUploadSnapshotGone)
		_, err = e.run(e.byUpload(up))
		wantErr(t, "pinned without the copy, no record, no report", err, ErrUploadSnapshotGone)

		done := e.seedRecord(e.p, "t53-gone", RecordSucceeded, data)
		e.markUsedBy(up, done)
		c = e.byUpload(up)
		c.DryRun = true
		_, err = e.run(c)
		wantErr(t, "dry run, used without the copy", err, ErrUploadSnapshotGone)
		out, err := e.run(e.byUpload(up))
		if wantKind(t, "used without the copy, record succeeded", out, err, OutcomeResult); out.RecordID != done || out.SnapshotID != e.snapshotOf(done) {
			t.Errorf("the stored result of %s: %+v", done, out)
		}

		data2 := e.docP("t53-gone-failed", "a")
		up2, pin2 := e.pinnedUpload(data2)
		e.dropObject(pin2.Key)
		failed := e.seedRecord(e.p, "t53-gone-failed", RecordFailed, data2)
		e.markUsedBy(up2, failed)
		out, err = e.run(e.byUpload(up2))
		if wantKind(t, "used without the copy, record failed", out, err, OutcomeReport); out.SnapshotID != e.snapshotOf(failed) {
			t.Errorf("the report of the failed record %s: %+v", failed, out)
		}
	})

	t.Run("expectedSha256 differs: sha256_mismatch before the parse", func(t *testing.T) {
		up := e.projectUpload([]byte(`not a manifest`))
		other := sha256.Sum256([]byte("other"))
		c := e.byUpload(up)
		c.ExpectedSha256 = &other
		out, err := e.run(c)
		wantRejected(t, "expectedSha256", out, err, errcode.Sha256Mismatch.String())
		e.intake.Results = &Results{Pool: e.pool, LinkTTL: 10 * time.Minute}
		presented, err := e.intake.Present(e.ctx, out, Reader{UserID: e.alice, Scope: authz.FromContext(e.ctx)})
		if err != nil || !presented.Refused || presented.Code != errcode.Sha256Mismatch {
			t.Errorf("the presented refusal: %s (%v), want sha256_mismatch", presented.Code, err)
		}
		var reportSHA string
		if err := e.pool.QueryRow(ctx, `SELECT report->>'sha256' FROM import_attempts WHERE id = $1`, out.AttemptID).
			Scan(&reportSHA); err != nil {
			t.Fatal(err)
		}
		if reportSHA != "" {
			t.Errorf("the refusal without a pinned file reports SHA-256 %q, want empty", reportSHA)
		}
		if out.ErrorCodes[errcode.InvalidJSON.String()] != 0 || out.ErrorCount != 1 {
			t.Errorf("the refusal parsed the file: %v", out.ErrorCodes)
		}
	})
}

// TestTransitions_ByRecord — matrix row 53, the table of the record, and
// the used upload.
func TestTransitions_ByRecord(t *testing.T) {
	e := newTEnv(t)
	perNode := CallOptions{Atomic: "per-node", DupCheck: "off", Kind: "human"}

	t.Run("none or failed: a new record whatever the sha256; a dry run checks", func(t *testing.T) {
		var priorRecordChecks int
		setSeam(t, &windowReadSeam, func(_ context.Context, read string) {
			if read == "may create" {
				priorRecordChecks++
			}
		})
		data := e.docP("t53-new", "a")
		c := e.byBytes(data)
		c.DryRun = true
		out, err := e.run(c)
		wantKind(t, "dry run, no record", out, err, OutcomeValid)
		if n := e.records(e.p, "t53-new"); n != 0 {
			t.Errorf("the dry run made %d records", n)
		}
		out, err = e.run(e.byBytes(data))
		wantKind(t, "no record", out, err, OutcomeAccepted)

		failed := e.seedRecord(e.p, "t53-refail", RecordFailed, e.docP("t53-refail", "a"))
		out, err = e.run(e.byBytes(e.docP("t53-refail", "a", "b")))
		wantKind(t, "failed record, another sha256", out, err, OutcomeAccepted)
		if out.RecordID == failed {
			t.Error("the failed record was reused")
		}
		if priorRecordChecks != 0 {
			t.Errorf("the calls made %d permission checks for returning an existing record, want none", priorRecordChecks)
		}
	})

	t.Run("running", func(t *testing.T) {
		data := e.docP("t53-running", "a")
		running := e.seedRecord(e.p, "t53-running", RecordRunning, data)
		var acceptedAt time.Time
		if err := e.pool.QueryRow(e.ctx, `SELECT accepted_at FROM imports WHERE id = $1`, running).Scan(&acceptedAt); err != nil {
			t.Fatal(err)
		}
		setSeam[Clock](t, &e.intake.Clock, &handClock{fixedNow: acceptedAt})
		before := slotsOf(t, e.pool, e.alice)
		_, err := e.run(e.byBytes(e.docP("t53-running", "a", "b")))
		var busy *ErrInProgress
		if !errors.As(err, &busy) || busy.RecordID != running || busy.RetryAfter != 30*time.Second {
			t.Errorf("another sha256 at a newly accepted record: %+v (%v), want import_in_progress with retryAfter 30 s", busy, err)
		}
		if n := slotsOf(t, e.pool, e.alice); n != before {
			t.Errorf("the refused competing import holds %d slots, want %d", n, before)
		}
		c := e.byBytes(data)
		c.Options = perNode
		out, err := e.run(c)
		wantRejected(t, "same sha256, other options", out, err, errcode.ImportOptionsConflict.String())
	})

	t.Run("succeeded", func(t *testing.T) {
		data := e.docP("t53-done", "a")
		done := e.seedRecord(e.p, "t53-done", RecordSucceeded, data)
		out, err := e.run(e.byBytes(e.docP("t53-done", "a", "b")))
		wantRejected(t, "another sha256", out, err, errcode.ImportIDConflict.String())
		out, err = e.run(e.byBytes(data))
		if wantKind(t, "same sha256, same options", out, err, OutcomeResult); out.RecordID != done {
			t.Errorf("the stored result: %+v", out)
		}
		c := e.byBytes(data)
		c.Options = perNode
		out, err = e.run(c)
		wantRejected(t, "same sha256, other options", out, err, errcode.ImportOptionsConflict.String())
		c = e.byBytes(data)
		c.DryRun = true
		out, err = e.run(c)
		wantKind(t, "dry run", out, err, OutcomeValid)
		c = e.byBytes(e.docP("t53-done", "a", "b"))
		c.Options = perNode
		out, err = e.run(c)
		wantRejected(t, "another sha256 and other options: the sha256 first", out, err, errcode.ImportIDConflict.String())
	})

	t.Run("used: the record of the upload, options not compared", func(t *testing.T) {
		data := e.docP("t53-used", "a")
		up, _ := e.pinnedUpload(data)
		done := e.seedRecord(e.p, "t53-used", RecordSucceeded, data)
		e.markUsedBy(up, done)
		c := e.byUpload(up)
		c.Options = CallOptions{Atomic: "per-node", DupCheck: "warn", Kind: "agent_directed"}
		out, err := e.run(c)
		if wantKind(t, "used, succeeded, other options", out, err, OutcomeResult); out.RecordID != done {
			t.Errorf("the result of the upload's record: %+v", out)
		}

		data2 := e.docP("t53-used-failed", "a")
		up2, _ := e.pinnedUpload(data2)
		failed := e.seedRecord(e.p, "t53-used-failed", RecordFailed, data2)
		e.markUsedBy(up2, failed)
		out, err = e.run(e.byUpload(up2))
		if wantKind(t, "used after a failure", out, err, OutcomeReport); out.SnapshotID != e.snapshotOf(failed) {
			t.Errorf("the report of the failed record: %+v", out)
		}
	})
}

// TestTransitions_RecordKey — matrix row 53a: the record is keyed by the
// project, whatever its handle, and the importId.
func TestTransitions_RecordKey(t *testing.T) {
	e := newTEnv(t)
	var name, prefix string
	if err := e.pool.QueryRow(context.Background(), `SELECT name, id_prefix FROM projects WHERE id = $1`, e.p).Scan(&name, &prefix); err != nil {
		t.Fatal(err)
	}
	byID := doc("t53a", e.p.String(), "a")
	out, err := e.run(e.byBytes(byID))
	wantKind(t, "by UUID", out, err, OutcomeAccepted)
	first := out.RecordID
	for _, handle := range []string{name, prefix} {
		_, err := e.run(e.byBytes(doc("t53a", handle, "a")))
		var busy *ErrInProgress
		if !errors.As(err, &busy) || busy.RecordID != first {
			t.Errorf("another file by handle %q: %v, want import_in_progress of %s", handle, err, first)
		}
	}
	e.exec(`UPDATE imports SET state = 'succeeded', finished_at = now() WHERE id = $1`, first)
	e.exec(`INSERT INTO import_result_snapshots (import_record_id, pass_no, document, size_bytes) VALUES ($1, 1, '{}'::jsonb, 2)`, first)
	for _, handle := range []string{name, prefix} {
		out, err := e.run(e.byBytes(doc("t53a", handle, "a")))
		wantRejected(t, "another file by handle "+handle, out, err, errcode.ImportIDConflict.String())
	}
	out, err = e.run(e.byBytes(byID))
	if wantKind(t, "the same file", out, err, OutcomeResult); out.RecordID != first {
		t.Errorf("the same file: %+v, want the result of %s", out, first)
	}
	if n := e.records(e.p, "t53a"); n != 1 {
		t.Errorf("%d records of the pair, want 1", n)
	}
	out, err = e.run(e.byBytes(doc("t53a", e.far.String(), "a")))
	if wantKind(t, "the same importId in another project", out, err, OutcomeAccepted); out.RecordID == first {
		t.Error("another project shares the record")
	}
}

// TestTransitions_DryRun — matrix row 54.
func TestTransitions_DryRun(t *testing.T) {
	e := newTEnv(t)
	ctx := context.Background()

	t.Run("a dry run changes neither the upload nor the attachment and names no id", func(t *testing.T) {
		data := e.docP("t54-a", "a", "b")
		up, _ := e.attachmentUpload(e.p, e.pPrefix, data)
		before := e.row(up)
		c := e.byUpload(up)
		c.DryRun = true
		out, err := e.run(c)
		wantKind(t, "dry run on path (a)", out, err, OutcomeValid)
		if after := e.row(up); after.state != before.state || after.attStatus != before.attStatus || after.won != 0 {
			t.Errorf("the dry run moved the upload %+v → %+v", before, after)
		}
		results := &Results{Pool: e.pool, LinkTTL: time.Minute}
		tok, err := results.Issue(ctx, ResultSource{AttemptID: out.AttemptID}, Reader{UserID: e.alice, Scope: authz.ForUser(e.alice)})
		if err != nil {
			t.Fatal(err)
		}
		raw, err := results.Read(ctx, tok.Token)
		if err != nil {
			t.Fatal(err)
		}
		var d map[string]any
		if err := json.Unmarshal(raw, &d); err != nil {
			t.Fatal(err)
		}
		if d["state"] != ResultValid || d["items"] != nil || d["nodes"] != nil || strings.Contains(string(raw), e.pPrefix+"-") {
			t.Errorf("the valid report: %s", raw)
		}
		out, err = e.run(e.byUpload(up))
		wantKind(t, "the import after the dry run", out, err, OutcomeAccepted)
	})

	t.Run("a dry run without a file", func(t *testing.T) {
		_, err := e.run(Call{UserID: e.alice, DryRun: true})
		wantErr(t, "dry run by project and importId", err, ErrDryRunRequiresFile)
		if n := slotsOf(t, e.pool, e.alice); n != countOf(t, e.pool,
			`SELECT count(*) FROM import_report_slots WHERE user_id = $1 AND state <> 'admitted'`, e.alice) {
			t.Errorf("the refused dry run holds an admitted slot")
		}
	})

	t.Run("a dry run at a running record", func(t *testing.T) {
		data := e.docP("t54-running", "a")
		e.seedRecord(e.p, "t54-running", RecordRunning, data)
		c := e.byBytes(e.docP("t54-running", "a", "b"))
		c.DryRun = true
		_, err := e.run(c)
		var busy *ErrInProgress
		if !errors.As(err, &busy) {
			t.Errorf("another sha256: %v, want import_in_progress", err)
		}
		c = e.byBytes(data)
		c.DryRun = true
		out, err := e.run(c)
		wantKind(t, "the same sha256", out, err, OutcomeValid)
	})
}

// handClock is a Clock whose timers fire only when the test fires them.
type handClock struct {
	mu       sync.Mutex
	timers   []chan time.Time
	elapsed  time.Duration
	fixedNow time.Time
	// asked are the durations of the timers opened so far, in order.
	asked []time.Duration
}

func (c *handClock) Now() time.Time {
	if !c.fixedNow.IsZero() {
		return c.fixedNow
	}
	return time.Now().UTC()
}

// Elapsed is the time the test moved the clock by (advance).
func (c *handClock) Elapsed() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.elapsed
}

// advance moves the monotonic reading of the clock by d.
func (c *handClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.elapsed += d
}

func (c *handClock) NewTimer(d time.Duration) Timer {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.asked = append(c.asked, d)
	ch := make(chan time.Time, 1)
	c.timers = append(c.timers, ch)
	return handTimer{ch}
}

// fire ends every window opened so far.
func (c *handClock) fire() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, ch := range c.timers {
		select {
		case ch <- time.Now():
		default:
		}
	}
}

type handTimer struct{ c chan time.Time }

func (t handTimer) C() <-chan time.Time { return t.c }
func (t handTimer) Stop() bool          { return true }

// TestTransitions_BeforeAcceptance — matrix row 55 (INV-19): the window of
// the precheck ends while the precheck is held; nothing takes the
// importId. The quota of the snapshot refuses the same way, and path (a)
// is confirmed once.
func TestTransitions_BeforeAcceptance(t *testing.T) {
	e := newTEnv(t)
	clock := &handClock{}
	e.intake.Clock = clock
	precheckSeam = func(window context.Context) {
		clock.fire()
		<-window.Done()
	}
	defer func() { precheckSeam = nil }()

	t.Run("a free importId stays free", func(t *testing.T) {
		_, err := e.run(e.byBytes(e.docP("t55-free", "a")))
		wantErr(t, "the window ends in the precheck", err, ErrPrecheckTimeout)
		var failure *issueops.Failure
		if !errors.As(err, &failure) || failure.Code != errcode.ImportPrecheckTimeout.String() {
			t.Errorf("the timeout lost its precheck failure: %v", err)
		}
		eventually(t, "release of the slot after precheck timeout", func() bool {
			return slotsOf(t, e.pool, e.alice) == 0
		})
		if n := e.records(e.p, "t55-free"); n != 0 {
			t.Errorf("%d records after the timeout", n)
		}
	})

	t.Run("a failed record stays failed with its report", func(t *testing.T) {
		failed := e.seedRecord(e.p, "t55-failed", RecordFailed, e.docP("t55-failed", "a"))
		report := e.snapshotOf(failed)
		_, err := e.run(e.byBytes(e.docP("t55-failed", "a", "b")))
		wantErr(t, "a new file over the failed record", err, ErrPrecheckTimeout)
		rec, err := LoadRecord(context.Background(), e.pool, e.p, "t55-failed")
		if err != nil || rec == nil || rec.ID != failed || rec.State != RecordFailed || e.snapshotOf(failed) != report {
			t.Errorf("the record after the timeout: %+v, %v; want %s failed with report %s", rec, err, failed, report)
		}
	})
	precheckSeam = nil

	t.Run("storage_quota_exceeded: nothing taken, path (a) confirmed once", func(t *testing.T) {
		zero := int64(0)
		e.intake.Quota = Quota{SpaceBytes: &zero}
		defer func() { e.intake.Quota = Quota{} }()
		up, issue := e.attachmentUpload(e.p, e.pPrefix, e.docP("t55-quota", "a"))
		const refusedSeries = "skein_import_storage_reservation_events_total{event=refused}"
		held := slotsOf(t, e.pool, e.alice)
		before, _ := scrapeImports(t)
		_, err := e.run(e.byUpload(up))
		wantErr(t, "the first call", err, ErrStorageQuotaExceeded)
		usage := e.usage(e.p)
		_, err = e.run(e.byUpload(up))
		wantErr(t, "the repeat", err, ErrStorageQuotaExceeded)
		after, _ := scrapeImports(t)
		if got := after[refusedSeries] - before[refusedSeries]; got != 2 {
			t.Errorf("the two refusals moved the reservation counter by %v, want 2", got)
		}
		eventually(t, "release of the slots after the quota refusals", func() bool {
			return slotsOf(t, e.pool, e.alice) == held
		})
		if n := e.records(e.p, "t55-quota"); n != 0 {
			t.Errorf("%d records at the exhausted quota", n)
		}
		if got := e.usage(e.p); got != usage {
			t.Errorf("the repeat charged %d bytes", got-usage)
		}
		ready := countOf(t, e.pool, `SELECT count(*) FROM attachments WHERE issue_id = $1 AND status = 'ready'`, issue)
		if r := e.row(up); ready != 1 || r.won != 1 || r.state != "pinned" {
			t.Errorf("%d confirmed attachments, %d won pins, upload %s; want one, one, pinned", ready, r.won, r.state)
		}
	})
}

// TestTransitions_AllDefects — matrix row 56 (SC-002, SC-016): every defect
// of every phase in one report, nothing written, the dry run gives the same
// list, the fixed file passes, named codes for a missing upload.
func TestTransitions_AllDefects(t *testing.T) {
	e := newTEnv(t)
	hiddenIssue := e.issue(e.hidden, e.hPrefix, "56", "open")
	bad := []byte(manifest(`"importId":"t56","project":`+quote(e.p.String())+`,"root":{"parentId":"`+hiddenIssue+`"}`,
		[]string{okItem("a"), okItem("a"), it("b", `"status":"closed"`),
			it("c", `"componentIds":["`+uuid.Must(uuid.NewRandom()).String()+`"]`), okItem("d")},
		[]string{edge(`"from":"b","to":"zz","type":"blocks"`), edge(`"from":"c","to":"d","type":"blocks"`),
			edge(`"from":"d","to":"c","type":"blocks"`), edge(`"from":"d","toId":"` + hiddenIssue + `","type":"blocks"`)}))
	want := []found{
		{"parent_not_found", "root.parentId", ""},
		{"duplicate_key", "items[1].key", "a"},
		{"validation_error", "items[2].closeOutcome", "b"},
		{"components_wrong_project", "items[3].componentIds", "c"},
		{"unknown_key", "edges[0].to", "b"},
		{"dependency_cycle", "edges[1]", "c"},
		{"issue_not_found", "edges[3].toId", "d"},
	}
	digest := sha256.Sum256(bad)
	wantSHA := hex.EncodeToString(digest[:])
	wantEdges := []SnapshotEdge{
		{Path: "edges[0]", From: "b", Type: "blocks"},
		{Path: "edges[1]", From: "c", Type: "blocks"},
		{Path: "edges[2]", From: "d", Type: "blocks"},
		{Path: "edges[3]", From: "d", Type: "blocks"},
	}
	report := func(out Outcome) []SnapshotDiagnostic {
		t.Helper()
		var raw []byte
		if err := e.pool.QueryRow(context.Background(), `SELECT report FROM import_attempts WHERE id = $1`, out.AttemptID).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var s Snapshot
		if err := json.Unmarshal(raw, &s); err != nil {
			t.Fatal(err)
		}
		if s.State != ResultRejected || s.Project != e.p || s.ImportID != "t56" || s.Sha256 != wantSHA {
			t.Errorf("the rejected report has state %q, project %s, importId %q, SHA-256 %q; want rejected, %s, t56, %s",
				s.State, s.Project, s.ImportID, s.Sha256, e.p, wantSHA)
		}
		if len(s.Edges) != len(wantEdges) {
			t.Errorf("the rejected report has %d edges, want %d", len(s.Edges), len(wantEdges))
		}
		for i, edge := range s.Edges[:min(len(s.Edges), len(wantEdges))] {
			if edge != wantEdges[i] {
				t.Errorf("edge %d: %+v, want %+v", i, edge, wantEdges[i])
			}
		}
		return s.Errors
	}

	tables := readTables(t, e.pool)
	out, err := e.run(e.byBytes(bad))
	wantRejected(t, "the defective file", out, err, errcode.ImportRejected.String())
	wantCounts := make(map[string]int, len(want))
	for _, w := range want {
		wantCounts[w.code]++
	}
	checkCounts := func(label string, out Outcome) {
		t.Helper()
		if out.ErrorCount != len(want) || len(out.ErrorCodes) != len(wantCounts) {
			t.Errorf("%s: %d errors, codes %v, want %d errors and %v", label, out.ErrorCount, out.ErrorCodes, len(want), wantCounts)
		}
		for code, count := range wantCounts {
			if got := out.ErrorCodes[code]; got != count {
				t.Errorf("%s: %d errors with code %s, want %d", label, got, code, count)
			}
		}
	}
	checkCounts("the defective file", out)
	errs := report(out)
	if len(errs) != len(want) {
		t.Fatalf("the report has %d findings, want %d: %+v", len(errs), len(want), errs)
	}
	for i, d := range errs {
		if got := (found{d.Code, d.Path, d.Key}); got != want[i] {
			t.Errorf("finding %d: %+v, want %+v", i, got, want[i])
		}
		if d.Reason == "" {
			t.Errorf("a finding without a reason: %+v", d)
		}
	}
	if after := readTables(t, e.pool); !sameTables(tables, after) {
		t.Errorf("the refused import wrote: %v → %v", tables, after)
	}

	c := e.byBytes(bad)
	c.DryRun = true
	dry, err := e.run(c)
	if err != nil || dry.Kind != OutcomeRejected {
		t.Fatalf("the dry run of the defective file: %+v, %v", dry, err)
	}
	checkCounts("the dry run", dry)
	if a, b := mustJSON(t, errs), mustJSON(t, report(dry)); string(a) != string(b) {
		t.Errorf("the dry run lists\n%s\nthe import lists\n%s", b, a)
	}
	if after := readTables(t, e.pool); !sameTables(tables, after) {
		t.Errorf("the dry run wrote: %v → %v", tables, after)
	}

	fixed := []byte(manifest(`"importId":"t56","project":`+quote(e.p.String()),
		[]string{okItem("a"), okItem("b"), okItem("c"), okItem("d")},
		[]string{edge(`"from":"c","to":"d","type":"blocks"`)}))
	out, err = e.run(e.byBytes(fixed))
	wantKind(t, "the fixed file with the same importId", out, err, OutcomeAccepted)

	_, err = e.run(e.byUpload(uuid.Must(uuid.NewRandom())))
	wantErr(t, "a missing upload", err, ErrUploadNotFound)
	up := e.projectUpload(bad)
	e.exec(`UPDATE import_uploads SET state = 'expired' WHERE id = $1`, up)
	_, err = e.run(e.byUpload(up))
	wantErr(t, "an expired upload", err, ErrUploadMissing)
}

func sameTables(a, b map[string]tableState) bool {
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return len(a) == len(b)
}

// TestTransitions_AttemptWithoutKey — matrix row 59 (INV-25): a file not
// parsed to its project and importId leaves an attempt without a key: its
// report is given by the answer and by a repeat with the upload, never by
// the importId.
func TestTransitions_AttemptWithoutKey(t *testing.T) {
	e := newTEnv(t)
	ctx := context.Background()
	broken := []byte(`{"schema":"skein-import/v1","importId":"t59","project":"` + e.p.String() + `",`)
	up := e.projectUpload(broken)
	out, err := e.run(e.byUpload(up))
	wantRejected(t, "the unparsed file", out, err, errcode.ImportRejected.String())
	var created, expires time.Time
	if err := e.pool.QueryRow(ctx, `SELECT created_at, expires_at FROM import_attempts WHERE id = $1`, out.AttemptID).
		Scan(&created, &expires); err != nil {
		t.Fatal(err)
	}
	if term := expires.Sub(created); term != 25*time.Hour {
		t.Errorf("the refused attempt is due for removal after %s, want 25 h", term)
	}
	results := &Results{Pool: e.pool, LinkTTL: time.Minute}
	reader := Reader{UserID: e.alice, Scope: authz.ForUser(e.alice)}
	if _, err := results.Issue(ctx, ResultSource{AttemptID: out.AttemptID}, reader); err != nil {
		t.Errorf("the report by the answer: %v", err)
	}
	again, err := e.run(e.byUpload(up))
	wantRejected(t, "the repeat with the upload", again, err, errcode.ImportRejected.String())
	if _, err := results.Issue(ctx, ResultSource{AttemptID: again.AttemptID}, reader); err != nil {
		t.Errorf("the report by the repeat: %v", err)
	}
	if n := countOf(t, e.pool, `SELECT count(*) FROM import_attempts WHERE upload_id = $1 AND project_id IS NULL AND import_id IS NULL`, up); n != 2 {
		t.Errorf("%d attempts without a key, want 2", n)
	}
	if n := countOf(t, e.pool, `SELECT count(*) FROM import_attempts WHERE project_id = $1 AND import_id = 't59'`, e.p); n != 0 {
		t.Errorf("the importId finds %d attempts", n)
	}
}

// TestTransitions_ProjectMismatch — matrix row 60.
func TestTransitions_ProjectMismatch(t *testing.T) {
	e := newTEnv(t)
	before := slotsOf(t, e.pool, e.alice)
	up, _ := e.attachmentUpload(e.p, e.pPrefix, doc("t60-a", e.far.String(), "a"))
	_, err := e.run(e.byUpload(up))
	wantErr(t, "path (a), the manifest names another project", err, ErrUploadProjectMismatch)
	up = e.projectUpload(doc("t60-b", e.far.String(), "a"))
	_, err = e.run(e.byUpload(up))
	wantErr(t, "path (b), the manifest names another project", err, ErrProjectMismatch)
	if n := slotsOf(t, e.pool, e.alice); n != before {
		t.Errorf("the mismatched imports left %d slots, want %d", n, before)
	}
}

// TestTransitions_AttachmentDeleted — matrix row 60a: the attachment of
// path (a) removed by a person in the window R, no record.
func TestTransitions_AttachmentDeleted(t *testing.T) {
	e := newTEnv(t)
	ctx := context.Background()
	remove := func(up uuid.UUID, key string) {
		t.Helper()
		var att uuid.UUID
		if err := e.pool.QueryRow(ctx, `SELECT attachment_id FROM import_uploads WHERE id = $1`, up).Scan(&att); err != nil {
			t.Fatal(err)
		}
		if err := e.store.DeleteByID(ctx, att); err != nil {
			t.Fatalf("delete the attachment: %v", err)
		}
		e.dropObject(key)
	}

	t.Run("with the report of the attempt", func(t *testing.T) {
		up, issue := e.attachmentUpload(e.p, e.pPrefix, []byte(manifest(`"importId":"t60a","project":`+quote(e.p.String()),
			[]string{okItem("a"), okItem("a")}, nil)))
		out, err := e.run(e.byUpload(up))
		wantRejected(t, "the refused manifest", out, err, errcode.ImportRejected.String())
		remove(up, e.row(up).snapKey)
		usage := e.usage(e.p)
		again, err := e.run(e.byUpload(up))
		if wantKind(t, "the call after the removal", again, err, OutcomeReport); again.AttemptID != out.AttemptID {
			t.Errorf("the report %s, want the attempt's %s", again.AttemptID, out.AttemptID)
		}
		if n := countOf(t, e.pool, `SELECT count(*) FROM attachments WHERE issue_id = $1`, issue); n != 0 || e.usage(e.p) != usage {
			t.Errorf("the call confirmed again: %d attachments, %d bytes charged", n, e.usage(e.p)-usage)
		}
	})

	t.Run("without a report", func(t *testing.T) {
		up, _ := e.attachmentUpload(e.p, e.pPrefix, e.docP("t60a-cut", "a"))
		pin, err := e.pin.Pin(ctx, up, e.alice, nil, e.actor)
		if err != nil {
			t.Fatal(err)
		}
		remove(up, pin.Key)
		_, err = e.run(e.byUpload(up))
		wantErr(t, "a pinned upload whose attachment is gone", err, ErrUploadSnapshotGone)
	})
}

// partialRecord is a per-node import of importID left partial (the unit
// under a refused), by an upload when byUpload is set: the record, its
// file, the upload ("" — the file was sent with the call) and its pin.
func (e *pnEnv) partialRecord(importID string, byUpload bool) (Outcome, []byte, uuid.UUID, Pinned) {
	e.t.Helper()
	data := tree(importID, e.p, "", []string{it("a", ""), it("b", `"parent":"a"`)}, nil)
	failUnits(e.t, "a")
	defer func() { unitWritesSeam = nil }()
	if !byUpload {
		return e.file(data), data, uuid.Nil, Pinned{}
	}
	up, pin := e.pinnedUpload(data)
	return e.answer(e.byUpload(up)), data, up, pin
}

// unchanged asserts that the partial record of first is as its first pass
// left it: partial, at pass 1, its snapshot the last.
func (e *pnEnv) unchanged(cell string, first Outcome, importID string) {
	e.t.Helper()
	if s, n := e.state(first.RecordID), e.passNo(first.RecordID); s != RecordPartial || n != 1 {
		e.t.Errorf("%s: the record is %s at pass %d, want partial at pass 1", cell, s, n)
	}
	if e.holding(e.p, importID) != 1 {
		e.t.Errorf("%s: the importId is not held", cell)
	}
	if again := e.again(importID); again.SnapshotID != first.SnapshotID {
		e.t.Errorf("%s: the repeat gave %s, want the stored partial %s", cell, again.SnapshotID, first.SnapshotID)
	}
}

// TestTransitions_PartialRecord — matrix row 116a (OST-3-3): the cells
// «partial» of the table of T018.
func TestTransitions_PartialRecord(t *testing.T) {
	e := newPNEnv(t)

	t.Run("another file with the importId", func(t *testing.T) {
		first, _, _, _ := e.partialRecord("tp-sha", false)
		out, err := e.answerIn(e.ctx, e.intake, e.byBytes(tree("tp-sha", e.p, "", []string{it("z", "")}, nil)))
		wantRejected(t, "another sha256", out, err, errcode.ImportIDConflict.String())
		e.unchanged("another sha256", first, "tp-sha")
	})

	t.Run("the same bytes with other parameters", func(t *testing.T) {
		first, data, _, _ := e.partialRecord("tp-opt", false)
		for name, o := range map[string]CallOptions{
			"atomic":   {Atomic: AtomicAll, DupCheck: DupCheckOff, Kind: "agent_directed"},
			"dupCheck": {Atomic: AtomicPerNode, DupCheck: DupCheckWarn, Kind: "agent_directed"},
			"kind":     {Atomic: AtomicPerNode, DupCheck: DupCheckOff, Kind: "human"},
		} {
			c := e.byBytes(data)
			c.Options = o
			out, err := e.answerIn(e.ctx, e.intake, c)
			wantRejected(t, "other "+name, out, err, errcode.ImportOptionsConflict.String())
			e.unchanged("other "+name, first, "tp-opt")
		}
	})

	t.Run("the same bytes and parameters continue", func(t *testing.T) {
		first, data, _, _ := e.partialRecord("tp-same", false)
		out := e.file(data)
		if out.SnapshotID == first.SnapshotID || e.passNo(first.RecordID) != 2 {
			t.Errorf("the same call did not continue: pass %d", e.passNo(first.RecordID))
		}
		wantState(t, "the continuation", e.snap(out.SnapshotID), ResultSucceeded)
	})

	t.Run("a used upload without its copy", func(t *testing.T) {
		first, _, up, pin := e.partialRecord("tp-used", true)
		e.dropObject(pin.Key)
		out := e.answer(e.byUpload(up))
		if out.SnapshotID != first.SnapshotID {
			t.Errorf("the call by the upload gave %s, want the stored partial %s", out.SnapshotID, first.SnapshotID)
		}
		e.unchanged("used without a copy", first, "tp-used")
	})

	t.Run("the copy removed: only a new upload of the same bytes continues", func(t *testing.T) {
		first, data, up, pin := e.partialRecord("tp-gone", true)
		e.dropObject(pin.Key)
		e.exec(`DELETE FROM import_pin_attempts WHERE upload_id = $1`, up)
		if out := e.answer(e.byUpload(up)); out.SnapshotID != first.SnapshotID {
			t.Errorf("the repeat by the uploadId gave %s, want the stored partial", out.SnapshotID)
		}
		e.unchanged("the copy removed", first, "tp-gone")

		other, _ := e.pinnedUpload(tree("tp-gone", e.p, "", []string{it("z", "")}, nil))
		out, err := e.answerIn(e.ctx, e.intake, e.byUpload(other))
		wantRejected(t, "an upload of another file", out, err, errcode.ImportIDConflict.String())
		e.unchanged("an upload of another file", first, "tp-gone")

		again, _ := e.pinnedUpload(data)
		out = e.answer(e.byUpload(again))
		if e.passNo(first.RecordID) != 2 {
			t.Errorf("a new upload of the same bytes did not continue")
		}
		wantState(t, "the continuation by a new upload", e.snap(out.SnapshotID), ResultSucceeded)
	})
}

// TestTransitions_ContinuationCutBeforeAcceptance — matrix row 116b
// (OST-3-3): a continuation cut before its acceptance leaves the partial
// record as it was.
func TestTransitions_ContinuationCutBeforeAcceptance(t *testing.T) {
	e := newPNEnv(t)
	for _, tc := range []struct {
		name string
		cut  func(cancel context.CancelFunc) func(context.Context)
		// want is the error of the cut call; nil — any error.
		want error
	}{
		{"import_precheck_timeout", func(context.CancelFunc) func(context.Context) {
			return func(w context.Context) { <-w.Done() }
		}, ErrPrecheckTimeout},
		{"the transport cancelled", func(cancel context.CancelFunc) func(context.Context) {
			return func(w context.Context) { cancel(); <-w.Done() }
		}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			importID := "tp-cut-" + strings.ReplaceAll(tc.name, " ", "-")
			first, data, _, _ := e.partialRecord(importID, false)
			ctx, cancel := context.WithCancel(e.ctx)
			defer cancel()
			setSeam(t, &precheckSeam, tc.cut(cancel))
			c := e.byBytes(data)
			c.Options, c.Window = pnOptions(), 300*time.Millisecond
			e.exec(`DELETE FROM import_file_calls WHERE user_id = $1`, e.alice)
			_, err := e.intake.Answer(ctx, c)
			if tc.want != nil {
				wantErr(t, "the cut continuation", err, tc.want)
				var failure *issueops.Failure
				if !errors.As(err, &failure) || failure.Code != errcode.ImportPrecheckTimeout.String() {
					t.Errorf("the cut continuation returned %v, want a wrapped import_precheck_timeout failure", err)
				}
			} else if err == nil {
				t.Error("the cancelled continuation answered no error")
			}
			precheckSeam = nil
			eventually(t, "release of the cut continuation's report slot", func() bool {
				return countOf(t, e.pool, `SELECT count(*) FROM import_report_slots WHERE user_id = $1 AND state = 'admitted'`, e.alice) == 0
			})

			e.unchanged("after the cut", first, importID)
			out, err := e.answerIn(e.ctx, e.intake, e.byBytes(tree(importID, e.p, "", []string{it("z", "")}, nil)))
			wantRejected(t, "another file", out, err, errcode.ImportIDConflict.String())
			if n := countOf(t, e.pool, `SELECT count(*) FROM import_storage_reservations WHERE import_record_id = $1 AND NOT charged`,
				first.RecordID); n != 0 {
				t.Errorf("%d active reservations after the cut", n)
			}
		})
	}
}

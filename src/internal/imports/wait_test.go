package imports

import (
	"context"
	"encoding/hex"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"skein-api/internal/apikeys"
	"skein-api/internal/authz"
	"skein-api/internal/errcode"
)

// wEnv: xEnv whose intake answers calls on a hand clock of its own (the
// window ω of a call ends when the test fires it) and issues links.
type wEnv struct {
	*xEnv
	w       *handClock
	waiting chan uuid.UUID
}

func newWEnv(t *testing.T) *wEnv {
	e := &wEnv{xEnv: newXEnv(t), w: &handClock{}, waiting: make(chan uuid.UUID, 1)}
	e.intake.Clock = e.w
	e.intake.Results = &Results{Pool: e.pool, LinkTTL: 10 * time.Minute}
	setSeam(t, &waitPoll, 50*time.Millisecond)
	setSeam(t, &awaitSeam, func(record uuid.UUID) {
		select {
		case e.waiting <- record:
		default:
		}
	})
	t.Cleanup(func() {
		_, _ = e.pool.Exec(context.Background(), `DELETE FROM import_attempts WHERE created_by = ANY($1::uuid[])`,
			[]uuid.UUID{e.alice, e.bob})
	})
	return e
}

type answered struct {
	out Outcome
	err error
}

// answer runs c through Answer in ctx, with a fresh hourly log.
func (e *wEnv) answer(ctx context.Context, c Call) (Outcome, error) {
	e.exec(`DELETE FROM import_file_calls WHERE user_id = $1`, c.UserID)
	if c.Window == 0 {
		c.Window = ResponseWindow
	}
	if c.Options == (CallOptions{}) {
		c.Options = xOptions()
	}
	return e.intake.Answer(ctx, c)
}

// answerAsync runs the call in its own goroutine.
func (e *wEnv) answerAsync(ctx context.Context, c Call) <-chan answered {
	ch := make(chan answered, 1)
	go func() {
		out, err := e.answer(ctx, c)
		ch <- answered{out, err}
	}()
	return ch
}

func (e *wEnv) again(ctx context.Context, user uuid.UUID, importID string) (Outcome, error) {
	return e.intake.Again(ctx, Repeat{UserID: user, Project: e.p.String(), ImportID: importID, Window: ResponseWindow})
}

func (e *wEnv) againAsync(importID string) <-chan answered {
	ch := make(chan answered, 1)
	go func() {
		out, err := e.again(e.ctx, e.alice, importID)
		ch <- answered{out, err}
	}()
	return ch
}

// untilWaiting returns once a call is in its wait.
func (e *wEnv) untilWaiting() {
	e.t.Helper()
	select {
	case <-e.waiting:
	default:
	}
	select {
	case <-e.waiting:
	case <-time.After(60 * time.Second):
		e.t.Fatal("no call came to its wait")
	}
}

func (e *wEnv) got(ch <-chan answered) answered {
	e.t.Helper()
	select {
	case a := <-ch:
		return a
	case <-time.After(60 * time.Second):
		e.t.Fatal("the call did not answer")
	}
	return answered{}
}

// holdWrites holds every pass at its writes until release (or the end of
// its execution).
func (e *wEnv) holdWrites() (chan struct{}, func()) {
	held, rel := make(chan struct{}), make(chan struct{})
	var once sync.Once
	setSeam(e.t, &allWritesSeam, func(ctx context.Context, _ uuid.UUID) error {
		closeOnce(held)
		select {
		case <-rel:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	return held, func() { once.Do(func() { close(rel) }) }
}

func (e *wEnv) untilHeld(held chan struct{}) {
	e.t.Helper()
	select {
	case <-held:
	case <-time.After(60 * time.Second):
		e.t.Fatal("the pass was never held")
	}
}

// recordOf is the newest record of importID in p.
func (e *wEnv) recordOf(importID string) uuid.UUID {
	e.t.Helper()
	var id uuid.UUID
	if err := e.pool.QueryRow(context.Background(), `SELECT id FROM imports WHERE project_id = $1 AND import_id = $2
 ORDER BY accepted_at DESC LIMIT 1`, e.p, importID).Scan(&id); err != nil {
		e.t.Fatal(err)
	}
	return id
}

func wantRunning(t *testing.T, cell string, a answered, importID string) {
	t.Helper()
	o := a.out
	if a.err != nil || o.Kind != OutcomeRunning || o.ImportID != importID || o.RetryAfter < MinRetryAfter ||
		o.RetryAfter > MaxRetryAfter || o.SnapshotID != uuid.Nil || o.AttemptID != uuid.Nil {
		t.Errorf("%s: %+v, %v; want «in progress» of %s with retryAfter 1…30 s and no report", cell, o, a.err, importID)
	}
}

func wantResult(t *testing.T, cell string, a answered, record uuid.UUID) {
	t.Helper()
	if a.err != nil || a.out.Kind != OutcomeResult || a.out.RecordID != record || a.out.SnapshotID == uuid.Nil {
		t.Errorf("%s: %+v, %v; want the result of %s", cell, a.out, a.err, record)
	}
}

// TestWait_InProgressWithinWindow — matrix row 76 (SC-012, INV-19).
func TestWait_InProgressWithinWindow(t *testing.T) {
	e := newWEnv(t)
	held, release := e.holdWrites()
	data := tree("w76", e.p, "", []string{it("a", ""), it("b", `"parent":"a"`)}, nil)

	first := e.answerAsync(e.ctx, e.byBytes(data))
	e.untilHeld(held)
	e.untilWaiting()
	e.w.fire()
	running := e.got(first)
	wantRunning(t, "the first call at ω", running, "w76")
	presented, err := e.intake.Present(e.ctx, running.out, Reader{UserID: e.alice, Scope: authz.FromContext(e.ctx)})
	if err != nil || !presented.Running || presented.ImportID != "w76" || presented.RetryAfter != running.out.RetryAfter ||
		presented.Link.Token != "" || len(presented.Document) != 0 {
		t.Errorf("the presentation: %+v, %v; want the running response and no report", presented, err)
	}
	record := e.recordOf("w76")

	repeat := e.againAsync("w76")
	e.untilWaiting()
	e.w.fire()
	wantRunning(t, "the repeat by project and importId at ω", e.got(repeat), "w76")

	same := e.answerAsync(e.ctx, e.byBytes(data))
	e.untilWaiting()
	e.w.fire()
	wantRunning(t, "the same file while running, at ω", e.got(same), "w76")

	within := e.answerAsync(e.ctx, e.byBytes(data))
	e.untilWaiting()
	release()
	wantResult(t, "the same file, the hook released within the window", e.got(within), record)

	out, err := e.again(e.ctx, e.alice, "w76")
	wantResult(t, "the repeat after the release", answered{out, err}, record)
	if ids := e.imported("w76"); len(ids) != 2 {
		t.Errorf("the import created %v, want 2 issues", ids)
	}
	if n := e.records(e.p, "w76"); n != 1 {
		t.Errorf("%d records of the importId, want 1", n)
	}
}

// TestWait_CallerGone — matrix row 76a (INV-19).
func TestWait_CallerGone(t *testing.T) {
	e := newWEnv(t)
	held, release := e.holdWrites()
	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	call := e.answerAsync(ctx, e.byBytes(tree("w76a", e.p, "", []string{it("a", ""), it("b", ""), it("c", "")}, nil)))
	e.untilHeld(held)
	e.untilWaiting()
	cancel()
	a := e.got(call)
	if !errors.Is(a.err, context.Canceled) {
		t.Errorf("the cancelled call answered %+v, %v; want its cancellation", a.out, a.err)
	}
	record := e.recordOf("w76a")
	if s := e.state(record); s != RecordRunning {
		t.Fatalf("the record is %s while the pass is held, want running", s)
	}
	release()
	eventually(t, "the import came to its outcome", func() bool { return e.state(record) != RecordRunning })
	out, err := e.again(e.ctx, e.alice, "w76a")
	wantResult(t, "the repeat", answered{out, err}, record)
	if ids := e.imported("w76a"); len(ids) != 3 {
		t.Errorf("the import created %v, want the 3 issues of the manifest", ids)
	}
	if n := e.records(e.p, "w76a"); n != 1 {
		t.Errorf("%d records, want 1: no second execution", n)
	}
}

// TestWait_ConcurrentCalls — matrix row 77 (SC-017, INV-32).
func TestWait_ConcurrentCalls(t *testing.T) {
	e := newWEnv(t)
	for _, c := range []struct {
		name string
		call func(data []byte) (Call, Call)
	}{
		{"the same bytes", func(data []byte) (Call, Call) { return e.byBytes(data), e.byBytes(data) }},
		{"one upload", func(data []byte) (Call, Call) {
			up := e.projectUpload(data)
			return e.byUpload(up), e.byUpload(up)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			importID := "w77-" + c.name[len(c.name)-5:]
			data := tree(importID, e.p, "", []string{it("a", ""), it("b", `"parent":"a"`)}, nil)
			one, two := c.call(data)
			start := make(chan struct{})
			results := make(chan answered, 2)
			for _, call := range []Call{one, two} {
				go func() {
					<-start
					call.Window, call.Options = ResponseWindow, xOptions()
					out, err := e.intake.Answer(e.ctx, call)
					results <- answered{out, err}
				}()
			}
			e.exec(`DELETE FROM import_file_calls WHERE user_id = $1`, e.alice)
			close(start)
			a, b := e.got(results), e.got(results)
			record := e.recordOf(importID)
			wantResult(t, "the first call", a, record)
			wantResult(t, "the second call", b, record)
			if ids := e.imported(importID); len(ids) != 2 {
				t.Errorf("the calls created %v, want one tree of 2", ids)
			}
			if n := e.records(e.p, importID); n != 1 {
				t.Errorf("%d records, want 1", n)
			}
		})
	}
}

// TestWait_RepeatOfOutcome — matrix row 78 (SC-004, SC-014, SC-015, INV-11).
func TestWait_RepeatOfOutcome(t *testing.T) {
	e := newWEnv(t)
	ctx := context.Background()
	root := e.issue(e.p, e.pPrefix, "78r", "open")
	data := tree("w78", e.p, `"root":{"parentId":`+quote(root)+`}`, []string{it("a", ""), it("b", "")}, nil)
	up := e.projectUpload(data)
	first, err := e.answer(e.ctx, e.byUpload(up))
	if err != nil || first.Kind != OutcomeResult {
		t.Fatalf("the import: %+v, %v", first, err)
	}
	record := first.RecordID
	counts := func() [2]int {
		return [2]int{
			countOf(t, e.pool, `SELECT count(*) FROM events WHERE project_id = $1`, e.p),
			countOf(t, e.pool, `SELECT count(*) FROM notifications n JOIN events v ON v.id = n.event_id WHERE v.project_id = $1`, e.p),
		}
	}
	before := counts()

	out, err := e.answer(e.ctx, e.byBytes(data))
	if wantResult(t, "the same file", answered{out, err}, record); out.SnapshotID != first.SnapshotID {
		t.Errorf("the same file got snapshot %s, want %s", out.SnapshotID, first.SnapshotID)
	}

	bobKey := seedKey(t, e.pool, e.bob, projectsGrant(e.p))
	bob := callCtx(e.bob, bobKey, projectsGrant(e.p), "mcp-session-bob")
	out, err = e.again(bob, e.bob, "w78")
	wantResult(t, "another user who may create issues, without the file", answered{out, err}, record)
	bobLink, err := e.intake.Link(ctx, out, Reader{UserID: e.bob, Scope: authz.FromContext(bob)})
	if err != nil || bobLink.Token == "" {
		t.Errorf("no link for the other user: %v", err)
	}
	aliceLink, err := e.intake.Link(ctx, out, Reader{UserID: e.alice, Scope: authz.FromContext(e.ctx)})
	if err != nil || aliceLink.Token == bobLink.Token {
		t.Errorf("the second answer did not get a fresh link: %v", err)
	}

	e.dropObject(e.row(up).snapKey)
	out, err = e.again(e.ctx, e.alice, "w78")
	wantResult(t, "the repeat after the bytes of path (b) are gone", answered{out, err}, record)

	slots, calls := slotsOf(t, e.pool, e.alice), callsOf(t, e.pool, e.alice)
	wrong := [32]byte{1}
	c := e.byUpload(up)
	c.Options, c.ExpectedSha256, c.Window = CallOptions{Atomic: "per-node", DupCheck: "warn", Kind: "agent_autonomous"}, &wrong, ResponseWindow
	out, err = e.intake.Answer(e.ctx, c)
	wantResult(t, "the used upload with other atomic, dupCheck, kind and expectedSha256", answered{out, err}, record)
	if s, n := slotsOf(t, e.pool, e.alice), callsOf(t, e.pool, e.alice); s != slots || n != calls+1 {
		t.Errorf("the repeat by the used upload left slots %d -> %d, calls %d -> %d", slots, s, calls, n)
	}

	s := e.lastSnapshot(record)
	gone := idOf(t, s, "b")
	e.exec(`DELETE FROM dependencies WHERE from_id = $1 OR to_id = $1`, gone)
	e.exec(`DELETE FROM issues WHERE id = $1`, gone)
	e.closeIssue(root)
	out, err = e.answer(e.ctx, e.byBytes(data))
	wantResult(t, "the same file after the graph changed", answered{out, err}, record)
	out, err = e.again(e.ctx, e.alice, "w78")
	wantResult(t, "the repeat after the graph changed", answered{out, err}, record)
	if n := countOf(t, e.pool, `SELECT count(*) FROM issues WHERE id = $1`, gone); n != 0 {
		t.Errorf("the repeat created the deleted issue again")
	}
	if ids := e.imported("w78"); len(ids) != 2 {
		t.Errorf("the import created %v, want 2", ids)
	}
	after := counts()
	if after[1] != before[1] {
		t.Errorf("the repeats added notifications: %d -> %d", before[1], after[1])
	}
	if after[0] != before[0] {
		t.Errorf("the repeats changed the events: %d -> %d", before[0], after[0])
	}
}

// TestWait_UsedWhileRunning — matrix row 78a (OST-3-3).
func TestWait_UsedWhileRunning(t *testing.T) {
	e := newWEnv(t)
	held, release := e.holdWrites()
	up := e.projectUpload(tree("w78a", e.p, "", []string{it("a", "")}, nil))
	first := e.answerAsync(e.ctx, e.byUpload(up))
	e.untilHeld(held)
	e.untilWaiting()
	e.w.fire()
	wantRunning(t, "the first call", e.got(first), "w78a")
	record := e.recordOf("w78a")

	other := func() Call {
		c := e.byUpload(up)
		c.Options, c.Window = CallOptions{Atomic: "per-node", DupCheck: "warn", Kind: "human"}, ResponseWindow
		return c
	}
	slots := slotsOf(t, e.pool, e.alice)
	e.exec(`DELETE FROM import_file_calls WHERE user_id = $1`, e.alice)
	used := make(chan answered, 1)
	go func() {
		out, err := e.intake.Answer(e.ctx, other())
		used <- answered{out, err}
	}()
	e.untilWaiting()
	e.w.fire()
	wantRunning(t, "the used upload with other options at ω", e.got(used), "w78a")
	if s := slotsOf(t, e.pool, e.alice); s != slots {
		t.Errorf("the call by the used upload kept a slot: %d -> %d", slots, s)
	}

	go func() {
		out, err := e.intake.Answer(e.ctx, other())
		used <- answered{out, err}
	}()
	e.untilWaiting()
	release()
	wantResult(t, "the used upload, the hook released", e.got(used), record)
}

// TestWait_ReportChoice — matrix row 79 (INV-25, SC-025).
func TestWait_ReportChoice(t *testing.T) {
	e := newWEnv(t)
	setSeam(t, &allInsertSeam, func(context.Context, uuid.UUID, int) error {
		return errors.New("a failure forced at the first insert")
	})
	failed, err := e.answer(e.ctx, e.byBytes(tree("w79", e.p, "", []string{it("a", "")}, nil)))
	if err != nil || failed.Kind != OutcomeReport || failed.SnapshotID == uuid.Nil {
		t.Fatalf("the failed import: %+v, %v", failed, err)
	}
	allInsertSeam = nil

	out, err := e.again(e.ctx, e.alice, "w79")
	if err != nil || out.Kind != OutcomeReport || out.SnapshotID != failed.SnapshotID {
		t.Errorf("the author got %+v, %v; want the report of the failed record", out, err)
	}

	rejected, err := e.answer(e.ctx, e.byBytes(tree("w79", e.p, "", []string{it("a", "")},
		[]string{edge(`"from":"a","to":"nowhere","type":"blocks"`)})))
	if err != nil || rejected.Kind != OutcomeRejected || rejected.AttemptID == uuid.Nil {
		t.Fatalf("the rejected attempt: %+v, %v", rejected, err)
	}
	out, err = e.again(e.ctx, e.alice, "w79")
	if err != nil || out.Kind != OutcomeReport || out.AttemptID != rejected.AttemptID {
		t.Fatalf("the author got %+v, %v; want the newer own attempt", out, err)
	}
	var created time.Time
	if err := e.pool.QueryRow(e.ctx, `SELECT created_at FROM import_attempts WHERE id = $1`, out.AttemptID).Scan(&created); err != nil {
		t.Fatal(err)
	}
	expires := created.Add(ReportAvailable)
	e.intake.Results.now = func() time.Time { return expires.Add(-2 * time.Minute) }
	tok, err := e.intake.Link(e.ctx, out, Reader{UserID: e.alice, Scope: authz.FromContext(e.ctx)})
	if err != nil || !tok.ExpiresAt.Equal(expires) {
		t.Errorf("the author's attempt link expires at %s (%v), want %s", tok.ExpiresAt, err, expires)
	}
	e.intake.Results.now = nil

	g := projectsGrant(e.p)
	bob := callCtx(e.bob, seedKey(t, e.pool, e.bob, g), g, "mcp-session-bob")
	out, err = e.again(bob, e.bob, "w79")
	if err != nil || out.Kind != OutcomeReport || out.SnapshotID != failed.SnapshotID || out.AttemptID != uuid.Nil {
		t.Errorf("another user who may create issues got %+v, %v; want the report of the failed record only", out, err)
	}
	if _, err := e.intake.Present(context.Background(), Outcome{AttemptID: rejected.AttemptID},
		Reader{UserID: e.bob, Scope: authz.FromContext(bob)}); !errors.Is(err, ErrResultSourceNotFound) {
		t.Errorf("presenting another user's attempt for bob: %v, want result source not found", err)
	}

	og := projectsGrant(e.far)
	outsider := callCtx(e.bob, seedKey(t, e.pool, e.bob, og), og, "mcp-session-outsider")
	if _, err := e.again(outsider, e.bob, "w79"); !errors.Is(err, ErrImportNotFound) {
		t.Errorf("a caller who may not create issues in the project got %v, want ErrImportNotFound", err)
	}
	if code := errcode.ImportNotFound.String(); code != "import_not_found" {
		t.Errorf("the code of the refusal is %s", code)
	}

	if n := countOf(t, e.pool, `SELECT count(*) FROM import_result_snapshots WHERE id = $1`, failed.SnapshotID); n != 1 {
		t.Errorf("the report of the failed record is gone")
	}
	if n := countOf(t, e.pool, `SELECT count(*) FROM import_attempts WHERE id = $1`, rejected.AttemptID); n != 1 {
		t.Errorf("the attempt is gone")
	}
}

// TestWait_EarlyTerminalization — matrix row 80 (INV-20).
func TestWait_EarlyTerminalization(t *testing.T) {
	e := newWEnv(t)
	shortLease(t)
	var record uuid.UUID
	stallPulse(t, &record)
	held, release := e.holdWrites()
	defer release()
	out := e.accept(tree("w80", e.p, "", []string{it("a", "")}, nil))
	record = out.RecordID
	ex := e.x.Start(e.ctx, out)
	e.untilHeld(held)
	eventually(t, "the lease expired", func() bool { return e.leaseExpired(record) })

	before, _ := scrapeImports(t)
	got, err := e.again(e.ctx, e.alice, "w80")
	if err != nil || got.Kind != OutcomeReport || got.RecordID != record {
		t.Fatalf("the repeat got %+v, %v; want the report of the record it ended", got, err)
	}
	if s := e.state(record); s != RecordFailed {
		t.Errorf("the record is %s, want failed", s)
	}
	if n := countOf(t, e.pool, `SELECT count(*) FROM import_leases WHERE import_record_id = $1`, record); n != 0 {
		t.Errorf("the repeat left %d expired leases after ending the pass, want none", n)
	}
	snapshot := e.lastSnapshot(record)
	if want := hex.EncodeToString(out.Sha256[:]); snapshot.Sha256 != want {
		t.Errorf("the repeat stored digest %q, want %q", snapshot.Sha256, want)
	}
	if codes := errorCodesOf(snapshot); len(codes) != 1 || codes[0] != DiagExecutorLost().Code {
		t.Errorf("the report names %v, want the code of a lost executor as the janitor gives it", codes)
	}
	release()
	if res := e.wait(ex); !res.Lost {
		t.Errorf("the stalled executor ended %+v, want lost", res)
	}
	// The repeat ended the pass: its outcome and the release of its
	// reservation are counted once, by the repeat, not by the lost executor.
	after, _ := scrapeImports(t)
	for _, key := range []string{
		"skein_import_outcomes_total{outcome=failed}",
		"skein_import_storage_reservation_events_total{event=released}",
	} {
		if d := after[key] - before[key]; d != 1 {
			t.Errorf("%s moved by %v over the repeat and the lost executor, want 1", key, d)
		}
	}
	if ids := e.imported("w80"); len(ids) != 0 {
		t.Errorf("the lost pass wrote %v", ids)
	}
}

// TestWait_OutcomeNeedsTheRightToCreate — INV-30: the outcome of a record
// is given only to a caller who may create issues in its project now, on
// every way to it: the same file, the used upload and the repeat without a
// file answer import_not_found to a reader of the project and to the owner
// of the upload whose key no longer writes there.
func TestWait_OutcomeNeedsTheRightToCreate(t *testing.T) {
	e := newWEnv(t)
	data := tree("w30", e.p, "", []string{it("a", "")}, nil)
	up := e.projectUpload(data)
	first, err := e.answer(e.ctx, e.byUpload(up))
	if err != nil || first.Kind != OutcomeResult {
		t.Fatalf("the import: %+v, %v", first, err)
	}
	read := apikeys.Grant{Level: apikeys.LevelRead, Scope: apikeys.Scope{Mode: apikeys.ScopeProjects, Projects: []uuid.UUID{e.p}}}
	notFound := func(t *testing.T, cell string, out Outcome, err error) {
		t.Helper()
		if !errors.Is(err, ErrImportNotFound) {
			t.Errorf("%s: %+v, %v; want import_not_found", cell, out, err)
		}
	}

	t.Run("a reader of the project with the same file", func(t *testing.T) {
		key := seedKey(t, e.pool, e.bob, read)
		bob := callCtx(e.bob, key, read, "mcp-session-reader")
		before := slotsOf(t, e.pool, e.bob)
		out, err := e.answer(bob, Call{UserID: e.bob, Bytes: data})
		notFound(t, "the same file", out, err)
		if n := slotsOf(t, e.pool, e.bob); n != before {
			t.Errorf("the refused reader holds %d slots, want %d", n, before)
		}
		out, err = e.again(bob, e.bob, "w30")
		notFound(t, "the repeat without a file", out, err)
	})

	t.Run("the owner of the upload whose key no longer writes", func(t *testing.T) {
		key := seedKey(t, e.pool, e.alice, read)
		alice := callCtx(e.alice, key, read, "mcp-session-narrowed")
		before := slotsOf(t, e.pool, e.alice)
		out, err := e.answer(alice, e.byUpload(up))
		notFound(t, "the used upload", out, err)
		if got := slotsOf(t, e.pool, e.alice); got != before {
			t.Errorf("the refused call by the used upload holds %d slots, want %d", got, before)
		}
		out, err = e.answer(alice, e.byBytes(data))
		notFound(t, "the same file", out, err)
		out, err = e.again(alice, e.alice, "w30")
		notFound(t, "the repeat without a file", out, err)
	})

	t.Run("the author of an attempt of the taken importId, by a key that only reads", func(t *testing.T) {
		conflict, err := e.answer(e.ctx, e.byBytes(tree("w30", e.p, "", []string{it("a", ""), it("b", "")}, nil)))
		if err != nil || conflict.AttemptID == uuid.Nil {
			t.Fatalf("the attempt of another file with the importId: %+v, %v", conflict, err)
		}
		key := seedKey(t, e.pool, e.alice, read)
		alice := callCtx(e.alice, key, read, "mcp-session-attempt")
		out, err := e.again(alice, e.alice, "w30")
		notFound(t, "the repeat of the author of the attempt", out, err)
	})
}

// TestWait_UploadAcceptedMeanwhile — INV-32: a call by an upload reads
// the file while the upload is still pinned; another call by the same
// upload is accepted before the first reads the record of the pair. The
// record is the upload's own, so the first call gets its outcome as a call
// by the used upload — its other parameters are not compared.
func TestWait_UploadAcceptedMeanwhile(t *testing.T) {
	e := newWEnv(t)
	data := tree("w11", e.p, "", []string{it("a", "")}, nil)
	up := e.projectUpload(data)
	entered, release := holdFirstRead(t, up)
	other := e.byUpload(up)
	other.Options = CallOptions{Atomic: "all", DupCheck: "warn", Kind: "agent_autonomous"}
	late := e.answerAsync(e.ctx, other)
	waitClosed(t, entered, "the first call did not read its file")
	first, err := e.answer(e.ctx, e.byUpload(up))
	if err != nil || first.Kind != OutcomeResult {
		t.Fatalf("the call accepted meanwhile: %+v, %v", first, err)
	}
	release()
	select {
	case a := <-late:
		wantResult(t, "the call that read the pinned upload", a, first.RecordID)
	case <-time.After(60 * time.Second):
		t.Fatal("the first call did not answer")
	}
}

// holdFirstRead holds the first call that reads the file of upload, until
// release; other calls by it go on. release runs at the end of the test as
// well, so a test that stops early leaves no call held.
func holdFirstRead(t *testing.T, upload uuid.UUID) (entered chan struct{}, release func()) {
	return holdFirstAt(t, &pinnedSeam, upload)
}

// holdFirstAt holds the first call by upload that reaches seam until
// release; the calls after it pass.
func holdFirstAt(t *testing.T, seam *func(uuid.UUID), upload uuid.UUID) (entered chan struct{}, release func()) {
	entered = make(chan struct{})
	gate := make(chan struct{})
	var picked atomic.Bool
	var once sync.Once
	release = func() { once.Do(func() { close(gate) }) }
	t.Cleanup(release)
	setSeam(t, seam, func(id uuid.UUID) {
		if id != upload || !picked.CompareAndSwap(false, true) {
			return
		}
		close(entered)
		<-gate
	})
	return entered, release
}

func waitClosed(t *testing.T, ch chan struct{}, failure string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(30 * time.Second):
		t.Fatal(failure)
	}
}

// TestWait_UsedUploadAnswersItsOwnRecord — INV-32: a call by an upload
// that became a record meanwhile repeats that record, even when the
// record failed since and the importId of the file is now held by another
// import: the answer is the report of the upload's record, not the other
// import.
func TestWait_UsedUploadAnswersItsOwnRecord(t *testing.T) {
	e := newWEnv(t)
	data := tree("w4-own", e.p, "", []string{it("a", "")}, nil)
	up := e.projectUpload(data)
	entered, release := holdFirstRead(t, up)
	late := e.answerAsync(e.ctx, e.byUpload(up))
	waitClosed(t, entered, "the first call did not read its file")
	own, err := e.answer(e.ctx, e.byUpload(up))
	if err != nil || own.Kind != OutcomeResult {
		t.Fatalf("the call accepted meanwhile: %+v, %v", own, err)
	}
	e.exec(`UPDATE imports SET state = 'failed' WHERE id = $1`, own.RecordID)
	another, err := e.answer(e.ctx, e.byBytes(tree("w4-own", e.p, "", []string{it("a", ""), it("b", "")}, nil)))
	if err != nil || another.Kind != OutcomeResult || another.RecordID == own.RecordID {
		t.Fatalf("the other import of the importId: %+v, %v", another, err)
	}
	release()
	select {
	case a := <-late:
		if a.err != nil || a.out.Kind != OutcomeReport || a.out.RecordID != own.RecordID {
			t.Errorf("the call by the used upload answered %+v, %v; want the report of %s", a.out, a.err, own.RecordID)
		}
	case <-time.After(60 * time.Second):
		t.Fatal("the first call did not answer")
	}
}

// TestWait_UploadUsedBeforeThePairIsRead — INV-32: a call by an upload
// found the upload unused and is about to read the record of its pair when
// another call by the same upload is accepted, and that record fails and
// the importId is taken by another file. The first call answers as a repeat
// of the upload's own record — neither a conflict of parameters nor the
// other import.
func TestWait_UploadUsedBeforeThePairIsRead(t *testing.T) {
	e := newWEnv(t)
	up := e.projectUpload(tree("w3-pair", e.p, "", []string{it("a", "")}, nil))
	entered, release := holdFirstAt(t, &pairSeam, up)
	late := e.answerAsync(e.ctx, e.byUpload(up))
	waitClosed(t, entered, "the first call did not come to the pair")
	own, err := e.answer(e.ctx, e.byUpload(up))
	if err != nil || own.Kind != OutcomeResult {
		t.Fatalf("the call accepted meanwhile: %+v, %v", own, err)
	}
	e.exec(`UPDATE imports SET state = 'failed' WHERE id = $1`, own.RecordID)
	another, err := e.answer(e.ctx, e.byBytes(tree("w3-pair", e.p, "", []string{it("a", ""), it("b", "")}, nil)))
	if err != nil || another.Kind != OutcomeResult || another.RecordID == own.RecordID {
		t.Fatalf("the other import of the importId: %+v, %v", another, err)
	}
	release()
	select {
	case a := <-late:
		if a.err != nil || a.out.Kind != OutcomeReport || a.out.RecordID != own.RecordID {
			t.Errorf("the call by the upload used meanwhile answered %+v, %v; want the report of %s", a.out, a.err, own.RecordID)
		}
	case <-time.After(60 * time.Second):
		t.Fatal("the first call did not answer")
	}
}

// TestWait_DryRunByUsedUpload — INV-32: a dry run by an upload, in any
// state, only checks the file: by a used upload, and by an upload accepted
// while the dry run reads it, it answers the check, never the outcome of
// the record.
func TestWait_DryRunByUsedUpload(t *testing.T) {
	e := newWEnv(t)
	dry := func(up uuid.UUID) Call {
		c := e.byUpload(up)
		c.DryRun = true
		return c
	}

	t.Run("used", func(t *testing.T) {
		up := e.projectUpload(tree("w3-dry", e.p, "", []string{it("a", "")}, nil))
		if first, err := e.answer(e.ctx, e.byUpload(up)); err != nil || first.Kind != OutcomeResult {
			t.Fatalf("the import: %+v, %v", first, err)
		}
		out, err := e.answer(e.ctx, dry(up))
		wantKind(t, "a dry run by the used upload", out, err, OutcomeValid)
		if out.RecordID != uuid.Nil || out.SnapshotID != uuid.Nil {
			t.Errorf("the dry run was given the record %s, snapshot %s", out.RecordID, out.SnapshotID)
		}
	})

	t.Run("accepted while the dry run reads it", func(t *testing.T) {
		up := e.projectUpload(tree("w3-dry-race", e.p, "", []string{it("a", "")}, nil))
		entered, release := holdFirstRead(t, up)
		late := e.answerAsync(e.ctx, dry(up))
		waitClosed(t, entered, "the dry run did not read its file")
		first, err := e.answer(e.ctx, e.byUpload(up))
		if err != nil || first.Kind != OutcomeResult {
			t.Fatalf("the import accepted meanwhile: %+v, %v", first, err)
		}
		release()
		select {
		case a := <-late:
			wantKind(t, "the dry run", a.out, a.err, OutcomeValid)
			if a.out.RecordID != uuid.Nil {
				t.Errorf("the dry run was given the record %s", a.out.RecordID)
			}
		case <-time.After(60 * time.Second):
			t.Fatal("the dry run did not answer")
		}
	})
}

// TestWait_AcceptanceWithinTheWindow — INV-19: the acceptance of a call
// falls within its window. A call whose acceptance waits for the quota of
// the space past the window answers import_precheck_timeout and accepts
// nothing.
func TestWait_AcceptanceWithinTheWindow(t *testing.T) {
	e := newWEnv(t)
	ctx := context.Background()
	var space uuid.UUID
	if err := e.pool.QueryRow(ctx, `SELECT space_id FROM projects WHERE id = $1`, e.p).Scan(&space); err != nil {
		t.Fatal(err)
	}
	holder, err := e.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback(ctx) }()
	if _, err := holder.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('skein.import_quota:' || $1::text, 0))`, space); err != nil {
		t.Fatal(err)
	}

	call := e.answerAsync(e.ctx, e.byBytes(tree("w3-window", e.p, "", []string{it("a", "")}, nil)))
	eventually(t, "the acceptance waits for the quota of the space", func() bool {
		return countOf(t, e.pool, `SELECT count(*) FROM pg_locks WHERE NOT granted AND locktype = 'advisory'`) > 0
	})
	e.w.fire()
	select {
	case a := <-call:
		if !errors.Is(a.err, ErrPrecheckTimeout) {
			t.Errorf("the call answered %+v, %v; want import_precheck_timeout", a.out, a.err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the call did not answer at the end of its window")
	}
	if err := holder.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if n := countOf(t, e.pool, `SELECT count(*) FROM imports WHERE project_id = $1 AND import_id = 'w3-window'`, e.p); n != 0 {
		t.Errorf("%d records accepted after the window ended, want none", n)
	}
}

// TestWait_WindowEndsTheReadsBeforeAcceptance — INV-19: the reads a call
// makes within its window before it accepts — the reach of the call's
// scope to the project of its upload, the binding of its upload,
// the record of the pair, the record of a used upload and its outcome, the
// right to create — end with the window: the call answers
// import_precheck_timeout and writes no record.
func TestWait_WindowEndsTheReadsBeforeAcceptance(t *testing.T) {
	e := newWEnv(t)
	holdAt := func(t *testing.T, read string) {
		var once sync.Once
		setSeam(t, &windowReadSeam, func(window context.Context, r string) {
			if r != read {
				return
			}
			once.Do(func() {
				e.w.fire()
				<-window.Done()
			})
		})
	}
	records := func(importID string) int {
		return countOf(t, e.pool, `SELECT count(*) FROM imports WHERE project_id = $1 AND import_id = $2`, e.p, importID)
	}
	timedOut := func(t *testing.T, out Outcome, err error) {
		t.Helper()
		if !errors.Is(err, ErrPrecheckTimeout) {
			t.Errorf("the call answered %+v, %v; want import_precheck_timeout", out, err)
		}
		eventually(t, "release of the timed-out call's slot", func() bool {
			return countOf(t, e.pool, `SELECT count(*) FROM import_report_slots WHERE user_id = $1 AND state = 'admitted'`, e.alice) == 0
		})
	}

	for _, read := range []string{"upload in scope", "used by", "project", "pair"} {
		t.Run("a new upload, "+read, func(t *testing.T) {
			id := "w9-new-" + strings.ReplaceAll(read, " ", "-")
			up := e.projectUpload(tree(id, e.p, "", []string{it("a", "")}, nil))
			holdAt(t, read)
			out, err := e.answer(e.ctx, e.byUpload(up))
			timedOut(t, out, err)
			if n := records(id); n != 0 {
				t.Errorf("the call wrote %d records", n)
			}
		})
	}
	for _, read := range []string{"upload record", "by used upload", "stored"} {
		t.Run("a used upload, "+read, func(t *testing.T) {
			id := "w9-used-" + strings.ReplaceAll(read, " ", "-")
			up := e.projectUpload(tree(id, e.p, "", []string{it("a", "")}, nil))
			if first, err := e.answer(e.ctx, e.byUpload(up)); err != nil || first.Kind != OutcomeResult {
				t.Fatalf("the import: %+v, %v", first, err)
			}
			holdAt(t, read)
			out, err := e.answer(e.ctx, e.byUpload(up))
			timedOut(t, out, err)
			if n := records(id); n != 1 {
				t.Errorf("%d records of the importId, want the one of the upload", n)
			}
		})
	}
	t.Run("the same file, stored", func(t *testing.T) {
		data := tree("w9-stored", e.p, "", []string{it("a", "")}, nil)
		if first, err := e.answer(e.ctx, e.byBytes(data)); err != nil || first.Kind != OutcomeResult {
			t.Fatalf("the import: %+v, %v", first, err)
		}
		holdAt(t, "stored")
		out, err := e.answer(e.ctx, e.byBytes(data))
		timedOut(t, out, err)
	})
	t.Run("a new upload, project, the read held", func(t *testing.T) {
		// The read of the project waits on the held projects table while
		// the caller's context lives: only a read made within the window
		// is cut when the window ends.
		id := "w9-new-project-held"
		up := e.projectUpload(tree(id, e.p, "", []string{it("a", "")}, nil))
		out, err := e.cutInReadOn(t, "project", []string{"projects"}, func() (Outcome, error) {
			return e.answer(e.ctx, e.byUpload(up))
		})
		timedOut(t, out, err)
		if n := records(id); n != 0 {
			t.Errorf("the call wrote %d records", n)
		}
	})
	t.Run("the same file, may create", func(t *testing.T) {
		data := tree("w9-may", e.p, "", []string{it("a", "")}, nil)
		if first, err := e.answer(e.ctx, e.byBytes(data)); err != nil || first.Kind != OutcomeResult {
			t.Fatalf("the import: %+v, %v", first, err)
		}
		holdAt(t, "may create")
		out, err := e.answer(e.ctx, e.byBytes(data))
		timedOut(t, out, err)
		if n := records("w9-may"); n != 1 {
			t.Errorf("%d records of the importId, want the first", n)
		}
	})
}

// TestWait_WindowEndsTheReadsOfARepeat — INV-19: every read of a repeat
// falls within its window. A window that ends in a read before a running
// record is met (resolving the project, the right to create, the record of
// the pair, the stored outcome, the caller's own attempt) answers
// import_precheck_timeout. A read of the wait for a running record held
// on the import tables while the caller's context lives (the record, its
// lease, the end of a lost lease, the stored outcome of a record ended
// meanwhile) is cut by the end of the window and answers «in progress» by
// the record last read, with its importId and a retryAfter. Red when a
// read of the wait runs under the caller's context: it waits on the held
// tables past the end of the window.
func TestWait_WindowEndsTheReadsOfARepeat(t *testing.T) {
	e := newWEnv(t)
	holdAt := func(t *testing.T, read string) {
		var once sync.Once
		setSeam(t, &windowReadSeam, func(window context.Context, r string) {
			if r != read {
				return
			}
			once.Do(func() {
				e.w.fire()
				<-window.Done()
			})
		})
	}
	done, err := e.answer(e.ctx, e.byBytes(tree("w10-done", e.p, "", []string{it("a", "")}, nil)))
	if err != nil || done.Kind != OutcomeResult {
		t.Fatalf("the finished import: %+v, %v", done, err)
	}
	for _, c := range []struct{ read, importID string }{
		{"again project", "w10-done"},
		{"again may create", "w10-done"},
		{"again record", "w10-done"},
		{"again stored", "w10-done"},
		{"again own attempt", "w10-none"},
	} {
		t.Run("before a running record: "+c.read, func(t *testing.T) {
			holdAt(t, c.read)
			out, err := e.again(e.ctx, e.alice, c.importID)
			if !errors.Is(err, ErrPrecheckTimeout) {
				t.Errorf("the repeat answered %+v, %v; want import_precheck_timeout", out, err)
			}
		})
	}

	for _, c := range []struct {
		read, importID string
		// prepare runs on the accepted record before the repeat.
		prepare func(t *testing.T, accepted Outcome)
	}{
		{read: "await record", importID: "w10-record"},
		{read: "await lease", importID: "w10-lease"},
		{read: "await terminalize", importID: "w10-lost", prepare: func(t *testing.T, accepted Outcome) {
			// The lease is gone: the wait ends the record itself.
			e.exec(`DELETE FROM import_leases WHERE import_record_id = $1`, accepted.RecordID)
		}},
		{read: "await stored", importID: "w10-ended", prepare: func(t *testing.T, accepted Outcome) {
			// The record ends after the repeat met it running, before the
			// wait reads it.
			var once sync.Once
			setSeam(t, &awaitSeam, func(record uuid.UUID) {
				once.Do(func() {
					if ended, err := Terminalize(context.Background(), e.pool, record, TerminalizeBy{
						Token: accepted.ExecutorToken, Errors: []Diagnostic{DiagExecutorLost()}}); err != nil || !ended {
						t.Errorf("ending the record: %v %v", ended, err)
					}
				})
			})
		}},
	} {
		t.Run("in the wait: "+c.read, func(t *testing.T) {
			accepted := e.accept(tree(c.importID, e.p, "", []string{it("a", "")}, nil))
			if c.prepare != nil {
				c.prepare(t, accepted)
			}
			out, err := e.cutInRead(t, c.read, func() (Outcome, error) { return e.again(e.ctx, e.alice, c.importID) })
			if err != nil || out.Kind != OutcomeRunning || out.RecordID != accepted.RecordID ||
				out.ImportID != c.importID || out.RetryAfter < MinRetryAfter || out.RetryAfter > MaxRetryAfter {
				t.Errorf("the repeat answered %+v, %v; want «in progress» by the record of %s", out, err, c.importID)
			}
		})
	}
}

// cutReadPatience is how long a call whose window ended may take to
// answer while its read waits on the held import tables.
const cutReadPatience = 10 * time.Second

// cutInRead runs call and ends its window in its read named read while
// that read waits: the seam of the read takes ACCESS EXCLUSIVE locks on the
// import tables before the read, the read waits for them, and the test
// ends the window once a backend waits. The caller's context stays live
// throughout, so only a read made within the window is cut; a read made
// under the caller's context waits for the locks, and the call does not
// answer within cutReadPatience (the locks are then released and the test
// fails).
func (e *wEnv) cutInRead(t *testing.T, read string, call func() (Outcome, error)) (Outcome, error) {
	t.Helper()
	return e.cutInReadOn(t, read, []string{"imports", "import_leases", "import_result_snapshots"}, call)
}

// cutInReadOn is cutInRead with the read waiting on tables.
func (e *wEnv) cutInReadOn(t *testing.T, read string, tables []string, call func() (Outcome, error)) (Outcome, error) {
	t.Helper()
	locked := make(chan pgx.Tx, 1)
	var once sync.Once
	setSeam(t, &windowReadSeam, func(_ context.Context, r string) {
		if r != read {
			return
		}
		once.Do(func() {
			tx, err := e.pool.Begin(context.Background())
			if err == nil {
				_, err = tx.Exec(context.Background(),
					`LOCK TABLE `+strings.Join(tables, ", ")+` IN ACCESS EXCLUSIVE MODE`)
			}
			if err != nil {
				t.Errorf("holding the tables %v: %v", tables, err)
			}
			locked <- tx
		})
	})
	answers := make(chan answered, 1)
	go func() {
		out, err := call()
		answers <- answered{out, err}
	}()
	var tx pgx.Tx
	select {
	case tx = <-locked:
	case a := <-answers:
		t.Fatalf("the call answered %+v, %v before its read %s", a.out, a.err, read)
	case <-time.After(60 * time.Second):
		t.Fatalf("the call did not come to its read %s", read)
	}
	if tx == nil {
		t.FailNow()
	}
	release := func() { _ = tx.Rollback(context.Background()) }
	defer release()
	for deadline := time.Now().Add(30 * time.Second); ; {
		var waiting bool
		if err := e.pool.QueryRow(context.Background(), `
SELECT EXISTS (SELECT 1 FROM pg_locks WHERE NOT granted
   AND relation = ANY (SELECT to_regclass(n) FROM unnest($1::text[]) AS n))`, tables).
			Scan(&waiting); err != nil {
			t.Fatalf("reading the waits on the tables %v: %v", tables, err)
		}
		if waiting {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the read %s did not come to the held tables %v", read, tables)
		}
		time.Sleep(20 * time.Millisecond)
	}
	e.w.fire()
	select {
	case a := <-answers:
		return a.out, a.err
	case <-time.After(cutReadPatience):
	}
	release()
	select {
	case a := <-answers:
		t.Fatalf("the read %s outlived the window: the call answered %+v, %v only once the tables were released",
			read, a.out, a.err)
	case <-time.After(60 * time.Second):
		t.Fatalf("the call did not answer after the tables were released")
	}
	return Outcome{}, nil
}

// TestWait_WindowEndsAtTheFirstReadOfARecordMetRunning — a call with a
// file that meets the record of its importId running, and whose window
// ends in the first read of its wait, answers «in progress» with the
// retryAfter of the age of that record, read when the call met it: an
// import accepted E + T_lease − 10s ago is answered with 10s.
func TestWait_WindowEndsAtTheFirstReadOfARecordMetRunning(t *testing.T) {
	e := newWEnv(t)
	data := tree("w10-old", e.p, "", []string{it("a", "")}, nil)
	accepted := e.accept(data)
	e.w.fixedNow = time.Now().UTC().Truncate(time.Microsecond)
	e.exec(`UPDATE imports SET accepted_at = $2 WHERE id = $1`, accepted.RecordID,
		e.w.fixedNow.Add(-(ExecutionLimit + LeaseTerm - 10*time.Second)))
	out, err := e.cutInRead(t, "await record", func() (Outcome, error) { return e.answer(e.ctx, e.byBytes(data)) })
	if err != nil || out.Kind != OutcomeRunning || out.RecordID != accepted.RecordID || out.ImportID != "w10-old" {
		t.Fatalf("the call answered %+v, %v; want «in progress» by the record it met", out, err)
	}
	if out.RetryAfter != 10*time.Second {
		t.Errorf("retryAfter %s, want the rest of the record's term, 10s", out.RetryAfter)
	}
}

// TestWait_WindowEndsAtTheFirstReadAfterAcceptance — INV-8, US-3: a call
// that accepts a new record and whose window ends in the first read of its
// wait answers «in progress» with the importId of its file, so the agent
// can repeat by project and importId, and with the retryAfter of a record
// accepted just now, 30s.
func TestWait_WindowEndsAtTheFirstReadAfterAcceptance(t *testing.T) {
	e := newWEnv(t)
	held, release := e.holdWrites()
	defer release()
	var once sync.Once
	setSeam(t, &windowReadSeam, func(window context.Context, r string) {
		if r != "await record" {
			return
		}
		once.Do(func() {
			e.w.fire()
			<-window.Done()
		})
	})
	out, err := e.answer(e.ctx, e.byBytes(tree("w19-accepted", e.p, "", []string{it("a", "")}, nil)))
	if err != nil || out.Kind != OutcomeRunning || out.RecordID != e.recordOf("w19-accepted") ||
		out.ImportID != "w19-accepted" || out.SnapshotID != uuid.Nil || out.AttemptID != uuid.Nil {
		t.Fatalf("the call answered %+v, %v; want «in progress» by the record it accepted, of importId w19-accepted", out, err)
	}
	if out.RetryAfter != 30*time.Second {
		t.Errorf("retryAfter %s, want 30s for a record accepted just now", out.RetryAfter)
	}
	e.untilHeld(held)
}

// TestWait_ReclassifiedCallTimesItsPinOnce — a call by an upload that loses
// its pair to a concurrent call between its precheck and its acceptance is
// classified again and pins its upload again; its pin phase is observed
// once, and the size of its file once.
func TestWait_ReclassifiedCallTimesItsPinOnce(t *testing.T) {
	e := newWEnv(t)
	up := e.projectUpload(tree("w3-again-pin", e.p, "", []string{it("a", "")}, nil))
	var (
		mu     sync.Mutex
		pinned int
		held   bool
	)
	setSeam(t, &pinnedSeam, func(id uuid.UUID) {
		if id == up {
			mu.Lock()
			pinned++
			mu.Unlock()
		}
	})
	// The held call waits in the seam for the release or the end of its
	// window; every exit of the test cancels it and takes its answer, so
	// no call is left blocked after the seams are restored.
	entered, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	free := func() { releaseOnce.Do(func() { close(release) }) }
	setSeam(t, &precheckSeam, func(window context.Context) {
		mu.Lock()
		first := !held
		held = true
		mu.Unlock()
		if first {
			close(entered)
			select {
			case <-release:
			case <-window.Done():
			}
		}
	})
	ctx, cancel := context.WithCancel(e.ctx)
	var late <-chan answered
	t.Cleanup(func() {
		cancel()
		free()
		if late != nil {
			select {
			case <-late:
			case <-time.After(60 * time.Second):
				t.Error("the call by the upload did not end after its cancellation")
			}
		}
	})
	moved := movedBy(t, func() {
		late = e.answerAsync(ctx, e.byUpload(up))
		waitClosed(t, entered, "the call by the upload did not come to its precheck")
		other, err := e.answer(e.ctx, e.byBytes(tree("w3-again-pin", e.p, "", []string{it("a", ""), it("b", "")}, nil)))
		if err != nil || other.Kind != OutcomeResult {
			t.Fatalf("the other file of the importId: %+v, %v", other, err)
		}
		free()
		select {
		case a := <-late:
			late = nil
			if a.err != nil {
				t.Errorf("the call by the upload: %v", a.err)
			}
		case <-time.After(60 * time.Second):
			t.Fatal("the call by the upload did not answer")
		}
	})
	mu.Lock()
	defer mu.Unlock()
	if pinned < 2 {
		t.Fatalf("the upload was pinned %d times: the call was not classified again", pinned)
	}
	if n := moved["skein_import_phase_duration_seconds{phase=pin}"]; n != 1 {
		t.Errorf("the pin phase was observed %v times, want once for the call", n)
	}
	// One size for each of the two calls.
	if n := moved["skein_import_manifest_bytes"]; n != 2 {
		t.Errorf("the manifest size was observed %v times, want 2", n)
	}
}

// failInReadOn runs call and fails its read named read with a database
// error while its window lasts: the seam of the read takes ACCESS EXCLUSIVE
// locks on tables before the read, the read waits for them, and the test
// cancels the waiting statement (query_canceled). The window and the
// caller's context stay live, so the call meets a failure of the database,
// not the end of its window.
func (e *wEnv) failInReadOn(t *testing.T, read string, tables []string, call func() (Outcome, error)) (Outcome, error) {
	t.Helper()
	return failRead(t, e.pool, read, tables, call)
}

// failRead is failInReadOn against pool. An empty read holds the tables
// before the call starts: the first read of the call that touches them
// fails, for reads that have no seam of their own.
func failRead(t *testing.T, pool *pgxpool.Pool, read string, tables []string, call func() (Outcome, error)) (Outcome, error) {
	t.Helper()
	if read == "" {
		return failAt(t, pool, "of the held tables", tables, nil, call)
	}
	return failAt(t, pool, read, tables, func(hold func()) {
		var once sync.Once
		setSeam(t, &windowReadSeam, func(_ context.Context, r string) {
			if r == read {
				once.Do(hold)
			}
		})
	}, call)
}

// failAt runs call and fails the first statement of it that waits on
// tables: arm installs the seam that holds them (by calling hold) where the
// step read of the call starts; a nil arm holds them before the call.
func failAt(t *testing.T, pool *pgxpool.Pool, read string, tables []string, arm func(hold func()),
	call func() (Outcome, error)) (Outcome, error) {
	t.Helper()
	locked := make(chan pgx.Tx, 1)
	hold := func() {
		tx, err := pool.Begin(context.Background())
		if err == nil {
			_, err = tx.Exec(context.Background(),
				`LOCK TABLE `+strings.Join(tables, ", ")+` IN ACCESS EXCLUSIVE MODE`)
		}
		if err != nil {
			t.Errorf("holding the tables %v: %v", tables, err)
		}
		locked <- tx
	}
	if arm == nil {
		hold()
	} else {
		arm(hold)
	}
	answers := make(chan answered, 1)
	go func() {
		out, err := call()
		answers <- answered{out, err}
	}()
	var tx pgx.Tx
	select {
	case tx = <-locked:
	case a := <-answers:
		t.Fatalf("the call answered %+v, %v before its read %s", a.out, a.err, read)
	case <-time.After(60 * time.Second):
		t.Fatalf("the call did not come to its read %s", read)
	}
	if tx == nil {
		t.FailNow()
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	for deadline := time.Now().Add(30 * time.Second); ; {
		var cancelled int
		if err := pool.QueryRow(context.Background(), `
SELECT count(*) FILTER (WHERE pg_cancel_backend(pid)) FROM (
  SELECT DISTINCT pid FROM pg_locks WHERE NOT granted
     AND relation = ANY (SELECT to_regclass(n) FROM unnest($1::text[]) AS n)) AS waiting`, tables).
			Scan(&cancelled); err != nil {
			t.Fatalf("cancelling the reads waiting on %v: %v", tables, err)
		}
		if cancelled > 0 {
			// The step failed: the tables are free again, so the rest of
			// the call (and a step that would go on past the failure) runs
			// against them as it would after a passing failure.
			_ = tx.Rollback(context.Background())
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the read %s did not come to the held tables %v", read, tables)
		}
		time.Sleep(20 * time.Millisecond)
	}
	select {
	case a := <-answers:
		return a.out, a.err
	case <-time.After(60 * time.Second):
		t.Fatalf("the call did not answer after its read %s failed", read)
	}
	return Outcome{}, nil
}

// wantReadFailure: the call answered the failure of its read itself — the
// cancelled statement is the cause of its error — with no outcome, no link
// and neither import_not_found nor import_precheck_timeout in its place.
func wantReadFailure(t *testing.T, read string, out Outcome, err error) {
	t.Helper()
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "57014" || errors.Is(err, ErrImportNotFound) ||
		errors.Is(err, ErrPrecheckTimeout) {
		t.Errorf("the read %s failed and the call answered %v; want the cancelled statement as its cause", read, err)
	}
	if out.Kind != 0 || out.SnapshotID != uuid.Nil || out.AttemptID != uuid.Nil {
		t.Errorf("the read %s failed and the call answered the outcome %+v; want none", read, out)
	}
}

// failedImport runs an import of importID whose pass fails at its first
// insert: the record is failed and its report is stored.
func (e *wEnv) failedImport(t *testing.T, importID string) Outcome {
	t.Helper()
	setSeam(t, &allInsertSeam, func(context.Context, uuid.UUID, int) error {
		return errors.New("a failure forced at the first insert")
	})
	failed, err := e.answer(e.ctx, e.byBytes(tree(importID, e.p, "", []string{it("a", "")}, nil)))
	allInsertSeam = nil
	if err != nil || failed.Kind != OutcomeReport || failed.SnapshotID == uuid.Nil {
		t.Fatalf("the failed import: %+v, %v", failed, err)
	}
	return failed
}

// TestWait_ReadFailuresOfARepeat — a repeat whose read fails while its
// window lasts answers that failure, with its cause: the resolution of the
// project, the right to create, the record of the pair, the report of a
// failed record, the caller's own attempt, the lease of an awaited record.
// No later read, no other report and no «not found» stands in for it.
func TestWait_ReadFailuresOfARepeat(t *testing.T) {
	e := newWEnv(t)
	done, err := e.answer(e.ctx, e.byBytes(tree("w11-done", e.p, "", []string{it("a", "")}, nil)))
	if err != nil || done.Kind != OutcomeResult {
		t.Fatalf("the finished import: %+v, %v", done, err)
	}
	e.failedImport(t, "w11-failed")
	e.accept(tree("w11-running", e.p, "", []string{it("a", "")}, nil))
	for _, c := range []struct {
		read, importID string
		tables         []string
	}{
		{"again project", "w11-done", []string{"projects"}},
		{"again may create", "w11-done", []string{"projects", "project_members"}},
		{"again record", "w11-done", []string{"imports"}},
		{"again failed report", "w11-failed", []string{"import_result_snapshots"}},
		{"again own attempt", "w11-none", []string{"import_attempts"}},
		{"await lease", "w11-running", []string{"import_leases"}},
	} {
		t.Run(c.read, func(t *testing.T) {
			out, err := e.failInReadOn(t, c.read, c.tables, func() (Outcome, error) {
				return e.again(e.ctx, e.alice, c.importID)
			})
			wantReadFailure(t, c.read, out, err)
		})
	}
}

// TestWait_RepeatChoosesTheNewerLiveReport — INV-25: a repeat of a free
// importId answers the newer of the report of the last failed record and
// the caller's own last attempt, each only within its term: the term of a
// report less the least remainder. With neither, the importId is not
// found.
func TestWait_RepeatChoosesTheNewerLiveReport(t *testing.T) {
	e := newWEnv(t)
	life := ReportAvailable - MinReportRemainder
	ageReport := func(t *testing.T, snapshot uuid.UUID, age time.Duration) {
		t.Helper()
		e.exec(`UPDATE import_result_snapshots SET created_at = now() - make_interval(secs => $2) WHERE id = $1`,
			snapshot, age.Seconds())
	}
	ageAttempt := func(t *testing.T, attempt uuid.UUID, age time.Duration) {
		t.Helper()
		e.exec(`UPDATE import_attempts SET created_at = now() - make_interval(secs => $2) WHERE id = $1`,
			attempt, age.Seconds())
	}
	rejected := func(t *testing.T, importID string) Outcome {
		t.Helper()
		out, err := e.answer(e.ctx, e.byBytes(tree(importID, e.p, "", []string{it("a", "")},
			[]string{edge(`"from":"a","to":"nowhere","type":"blocks"`)})))
		if err != nil || out.Kind != OutcomeRejected || out.AttemptID == uuid.Nil {
			t.Fatalf("the rejected attempt: %+v, %v", out, err)
		}
		return out
	}

	t.Run("an older own attempt, a newer report", func(t *testing.T) {
		attempt := rejected(t, "w12-newer-report")
		ageAttempt(t, attempt.AttemptID, time.Hour)
		failed := e.failedImport(t, "w12-newer-report")
		out, err := e.again(e.ctx, e.alice, "w12-newer-report")
		if err != nil || out.Kind != OutcomeReport || out.SnapshotID != failed.SnapshotID || out.AttemptID != uuid.Nil {
			t.Errorf("the repeat answered %+v, %v; want the newer report of the failed record", out, err)
		}
	})
	t.Run("the report of a failed record to a caller who may not create", func(t *testing.T) {
		// INV-30: the report of the pair goes only to a caller who may
		// create issues in the project; a key that only reads, with no own
		// attempt of the importId, learns nothing of it.
		e.failedImport(t, "w12-reader")
		g := apikeys.Grant{Level: apikeys.LevelRead, Scope: apikeys.Scope{Mode: apikeys.ScopeProjects, Projects: []uuid.UUID{e.p}}}
		reader := callCtx(e.alice, seedKey(t, e.pool, e.alice, g), g, "mcp-session-w12-reader")
		out, err := e.again(reader, e.alice, "w12-reader")
		if !errors.Is(err, ErrImportNotFound) || out.Kind != 0 || out.SnapshotID != uuid.Nil {
			t.Errorf("the repeat by a key that only reads answered %+v, %v; want import_not_found", out, err)
		}
	})
	t.Run("a known project, an importId of nothing", func(t *testing.T) {
		out, err := e.again(e.ctx, e.alice, "w12-nothing")
		if !errors.Is(err, ErrImportNotFound) || out.Kind != 0 || out.SnapshotID != uuid.Nil || out.AttemptID != uuid.Nil {
			t.Errorf("the repeat answered %+v, %v; want import_not_found and no report", out, err)
		}
	})
	t.Run("a report within its term", func(t *testing.T) {
		failed := e.failedImport(t, "w12-live")
		ageReport(t, failed.SnapshotID, life-time.Minute)
		out, err := e.again(e.ctx, e.alice, "w12-live")
		if err != nil || out.Kind != OutcomeReport || out.SnapshotID != failed.SnapshotID {
			t.Errorf("the repeat answered %+v, %v; want the report a minute within its term", out, err)
		}
	})
	t.Run("a report past its term less the least remainder", func(t *testing.T) {
		failed := e.failedImport(t, "w12-late")
		ageReport(t, failed.SnapshotID, life+30*time.Second)
		out, err := e.again(e.ctx, e.alice, "w12-late")
		if !errors.Is(err, ErrImportNotFound) || out.SnapshotID != uuid.Nil {
			t.Errorf("the repeat answered %+v, %v; want import_not_found for a report within the least remainder", out, err)
		}
	})
	t.Run("an expired report and a live own attempt", func(t *testing.T) {
		attempt := rejected(t, "w12-expired")
		failed := e.failedImport(t, "w12-expired")
		ageReport(t, failed.SnapshotID, ReportAvailable+time.Hour)
		out, err := e.again(e.ctx, e.alice, "w12-expired")
		if err != nil || out.Kind != OutcomeReport || out.AttemptID != attempt.AttemptID || out.SnapshotID != uuid.Nil {
			t.Errorf("the repeat answered %+v, %v; want the own attempt, the report being expired", out, err)
		}
	})
}

// TestWait_RecordGoneWhileAwaited — a record that is gone (deleted with its
// project) while a repeat awaits it ends the wait with an error, not with
// an outcome and not with a crash.
func TestWait_RecordGoneWhileAwaited(t *testing.T) {
	e := newWEnv(t)
	accepted := e.accept(tree("w13-gone", e.p, "", []string{it("a", "")}, nil))
	var once sync.Once
	setSeam(t, &awaitSeam, func(record uuid.UUID) {
		once.Do(func() {
			if _, err := e.pool.Exec(context.Background(), `DELETE FROM import_leases WHERE import_record_id = $1`, record); err != nil {
				t.Errorf("deleting the lease: %v", err)
			}
			if _, err := e.pool.Exec(context.Background(), `DELETE FROM imports WHERE id = $1`, record); err != nil {
				t.Errorf("deleting the record: %v", err)
			}
		})
	})
	out, err := e.again(e.ctx, e.alice, "w13-gone")
	if err == nil || errors.Is(err, ErrImportNotFound) || errors.Is(err, ErrPrecheckTimeout) || out.Kind != 0 {
		t.Errorf("the repeat answered %+v, %v; want an error for the record %s gone while awaited", out, err, accepted.RecordID)
	}
}

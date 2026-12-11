package imports

import (
	"bytes"
	"context"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"skein-api/internal/apikeys"
	"skein-api/internal/errcode"
	"skein-api/internal/issues"
	"skein-api/internal/testsupport"
)

// lockedBuffer is a buffer the handler of a test logger writes to from the
// goroutines of an execution.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// captureLog sends the default logger to a buffer for the test: the
// executor tells the cause of a failed pass only in its log.
func captureLog(t *testing.T) *lockedBuffer {
	t.Helper()
	b := &lockedBuffer{}
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(b, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(old) })
	return b
}

// armAt holds the tables at the first call of seam.
func armAt[T any](t *testing.T, seam *T, at func(hold func()) T) func(hold func()) {
	return func(hold func()) {
		var once sync.Once
		setSeam(t, seam, at(func() { once.Do(hold) }))
	}
}

// TestExecutor_AtomicStepFailures — a statement of an atomic pass that
// fails, before its write or inside it, ends the pass as failed with
// nothing written: the cause is the failed statement (in the log of the
// executor), the report names the loss of the execution, and no issue of
// the import exists.
func TestExecutor_AtomicStepFailures(t *testing.T) {
	e := newXEnv(t)
	target := e.issue(e.p, e.pPrefix, "951", "open")
	for _, tc := range []struct {
		name   string
		tables []string
		cause  string
		arm    func(hold func())
		// internal links only: no existing issue to check the reach of.
		internal bool
	}{
		{name: "the target project", tables: []string{"projects"}, cause: "loading the target project"},
		{name: "the reservation of the ids", tables: []string{"project_counters"}, cause: "counter_hold_expired",
			arm: armAt(t, &reserveSeam, func(hold func()) func(context.Context) {
				return func(context.Context) { hold() }
			})},
		{name: "the authority before the write", tables: []string{"api_keys"}, cause: "reading the key of the import's original call",
			arm: armAt(t, &allPlanSeam, func(hold func()) func(uuid.UUID, []string) {
				return func(uuid.UUID, []string) { hold() }
			})},
		{name: "the projects of the links", tables: []string{"issues"}, cause: "reading the projects the import links to",
			arm: armAt(t, &allAttemptSeam, func(hold func()) func(uuid.UUID) { return func(uuid.UUID) { hold() } })},
		{name: "the authority inside the write", tables: []string{"users"}, cause: "reading the key of the import's original call",
			internal: true,
			arm:      armAt(t, &allAttemptSeam, func(hold func()) func(uuid.UUID) { return func(uuid.UUID) { hold() } })},
		{name: "the items applied", tables: []string{"import_items"}, cause: "recording the items applied",
			arm: armAt(t, &allInsertSeam, func(hold func()) func(context.Context, uuid.UUID, int) error {
				return func(context.Context, uuid.UUID, int) error { hold(); return nil }
			})},
		{name: "the edges written", tables: []string{"import_edges"}, cause: "recording the edges written",
			arm: armAt(t, &allInsertSeam, func(hold func()) func(context.Context, uuid.UUID, int) error {
				return func(context.Context, uuid.UUID, int) error { hold(); return nil }
			})},
		{name: "the snapshot of the pass", tables: []string{"import_result_snapshots"}, cause: "recording the snapshot of pass",
			arm: armAt(t, &allWritesSeam, func(hold func()) func(context.Context, uuid.UUID) error {
				return func(context.Context, uuid.UUID) error { hold(); return nil }
			})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			importID := "xf-" + strings.ReplaceAll(tc.name, " ", "-")
			link := edge(`"from":"b","toId":` + quote(target) + `,"type":"related"`)
			if tc.internal {
				link = edge(`"from":"b","to":"a","type":"related"`)
			}
			out := e.accept(tree(importID, e.p, "", []string{it("a", ""), it("b", `"parent":"a"`)}, []string{link}))
			log := captureLog(t)
			var res ExecutionResult
			_, _ = failAt(t, e.pool, tc.name, tc.tables, tc.arm, func() (Outcome, error) {
				res = e.wait(e.x.Start(e.ctx, out))
				return Outcome{}, nil
			})
			if !strings.Contains(log.String(), tc.cause) {
				t.Errorf("the log of the execution does not name the failed step %q:\n%s", tc.cause, log.String())
			}
			if res.State != ResultFailed {
				t.Errorf("the execution ended %+v, want failed", res)
			}
			s := e.lastSnapshot(out.RecordID)
			if len(s.Errors) != 1 || s.Errors[0].Code != errcode.ImportFailed.String() || s.Errors[0].Reason != DiagExecutorLost().Reason {
				t.Errorf("the report has the findings %+v, want the loss of the execution", s.Errors)
			}
			if ids := e.imported(importID); len(ids) != 0 {
				t.Errorf("the failed pass left the issues %v", ids)
			}
		})
	}
}

// TestExecutor_PerNodeTimeoutKeepsItsUnits — a per-node pass cut by its
// execution limit after a unit committed says that the units it committed
// stay: its finding is the timeout of the units not committed, not a
// rollback of the whole import.
func TestExecutor_PerNodeTimeoutKeepsItsUnits(t *testing.T) {
	e := newPNEnv(t)
	out, ex, release := e.midPass(t, "xf-pernode-timeout")
	e.clock.fire()
	release()
	res := e.wait(ex)
	s := e.snap(e.lastSnapshot(out.RecordID))
	var timeout *SnapshotDiagnostic
	for i := range s.Errors {
		if s.Errors[i].Code == errcode.ImportTimeout.String() {
			timeout = &s.Errors[i]
		}
	}
	if timeout == nil || !strings.Contains(timeout.Reason, "the units it had not committed were not written") ||
		strings.Contains(timeout.Reason, "nothing was written") {
		t.Errorf("the pass ended %+v with the findings %+v, want the timeout of the units not committed", res, s.Errors)
	}
	if s.State != ResultPartial {
		t.Errorf("the pass ended %s, want partial with its committed units", s.State)
	}
}

// TestExecutor_StartAfterTheStop — a record accepted while the executor
// stops is not executed: Start ends it at once as failed with the loss of
// its execution, and nothing of the manifest is written.
func TestExecutor_StartAfterTheStop(t *testing.T) {
	e := newXEnv(t)
	x := NewExecutor(e.pool, issues.NewStore(e.pool), apikeys.New(e.pool), e.clock)
	sctx, cancel := context.WithTimeout(e.ctx, 30*time.Second)
	defer cancel()
	if err := x.Stop(sctx); err != nil {
		t.Fatal(err)
	}
	out := e.accept(tree("xf-after-stop", e.p, "", []string{it("a", "")}, nil))
	const failedEnds = "skein_import_outcomes_total{outcome=failed}"
	before, _ := scrapeImports(t)
	res := e.wait(x.Start(e.ctx, out))
	after, _ := scrapeImports(t)
	if res.State != ResultFailed || res.Code != errcode.ImportFailed.String() {
		t.Errorf("the execution ended %+v, want failed with %s", res, errcode.ImportFailed)
	}
	if n := after[failedEnds] - before[failedEnds]; n != 1 {
		t.Errorf("the end after the stop was counted %v times, want once", n)
	}
	// The stopped executor stays free for the next start: it ends that
	// record at once too.
	next := e.accept(tree("xf-after-stop-next", e.p, "", []string{it("a", "")}, nil))
	started := make(chan *Execution, 1)
	go func() { started <- x.Start(e.ctx, next) }()
	select {
	case ex := <-started:
		if r := e.wait(ex); r.State != ResultFailed {
			t.Errorf("the next start after the stop ended %+v, want failed", r)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the next start after the stop did not return")
	}
	if s := e.state(out.RecordID); s != RecordFailed {
		t.Errorf("the record is %s, want failed", s)
	}
	findings := e.lastSnapshot(out.RecordID).Errors
	if len(findings) != 1 || findings[0].Reason != DiagExecutorLost().Reason {
		t.Errorf("the snapshot has findings %+v, want the loss of the execution", findings)
	}
	if ids := e.imported("xf-after-stop"); len(ids) != 0 {
		t.Errorf("the issues %v written after the stop", ids)
	}
}

// TestExecutor_RetryStopsWhenTheRecordWasTaken — an attempt of the write
// of an atomic pass repeated after a serialization failure stops at its
// first statement when the record is no longer the execution's: it
// inserts nothing, and the import writes no issue.
func TestExecutor_RetryStopsWhenTheRecordWasTaken(t *testing.T) {
	e := newXEnv(t)
	out := e.accept(tree("xf-retry-taken", e.p, "", []string{it("a", "")}, nil))
	setSeam(t, &writeAttemptSeam, func(id uuid.UUID, n int) error {
		if id != out.RecordID || n != 1 {
			return nil
		}
		e.exec(`UPDATE imports SET executor_token = gen_random_uuid() WHERE id = $1`, id)
		return &pgconn.PgError{Code: "40001", Message: "forced serialization failure"}
	})
	var inserts atomic.Int32
	setSeam(t, &allInsertSeam, func(_ context.Context, id uuid.UUID, _ int) error {
		if id == out.RecordID {
			inserts.Add(1)
		}
		return nil
	})
	res := e.wait(e.x.Start(e.ctx, out))
	if n := inserts.Load(); n != 0 {
		t.Errorf("the repeated attempt inserted %d items after the record was taken (ended %+v)", n, res)
	}
	if ids := e.imported("xf-retry-taken"); len(ids) != 0 {
		t.Errorf("the import left the issues %v", ids)
	}
}

// TestExecutor_PlannedIDTaken — an issue that takes a planned id between the
// plan and the write: only the id of a top item in a project of hash ids is
// planned again, at most hashPlanAttempts times; a taken counter id, the id
// of a child and an id under root.parentId refuse the pass without a new
// plan.
func TestExecutor_PlannedIDTaken(t *testing.T) {
	e := newXEnv(t)
	ctx := context.Background()
	// take seeds an issue with the id the plan gives, on the plans the test
	// names, and counts the plans.
	// SeedIssue raises the project counter to the leading digits of the id;
	// the counter of a project of hash ids is put back.
	take := func(t *testing.T, project uuid.UUID, hash bool, id func(tops []string) string, on func(plan int) bool) *int {
		var counter int
		if err := e.pool.QueryRow(ctx, `SELECT counter FROM project_counters WHERE project_id = $1`, project).Scan(&counter); err != nil {
			t.Fatal(err)
		}
		plans := 0
		setSeam(t, &allPlanSeam, func(_ uuid.UUID, tops []string) {
			plans++
			if on(plans) {
				testsupport.SeedIssue(t, e.pool, project, e.alice, id(tops), "taken", "open", 2)
				if hash {
					e.exec(`UPDATE project_counters SET counter = $2 WHERE project_id = $1`, project, counter)
				}
			}
		})
		return &plans
	}
	first := func(tops []string) string { return tops[0] }
	once := func(plan int) bool { return plan == 1 }

	t.Run("every plan of hash ids taken", func(t *testing.T) {
		hp, _ := e.project("hash")
		plans := take(t, hp, true, first, func(int) bool { return true })
		out, res := e.execute(tree("xf-taken-hash", hp, "", []string{it("a", "")}, nil))
		if *plans != hashPlanAttempts {
			t.Errorf("%d plans, want %d", *plans, hashPlanAttempts)
		}
		wantFailed(t, "every plan taken", res, errcode.IDTaken.String())
		if f := e.lastSnapshot(out.RecordID).Errors; len(f) != 1 || f[0].Code != errcode.IDTaken.String() ||
			f[0].Path != "items[0]" || f[0].Key != "a" {
			t.Errorf("the findings %+v, want id_taken at items[0] (key a)", f)
		}
		if ids := e.imported("xf-taken-hash"); len(ids) != 0 {
			t.Errorf("the pass left the issues %v", ids)
		}
	})
	t.Run("every plan of the hash id of a later top item taken", func(t *testing.T) {
		// The first top item is written and the second collides: the
		// finding names the item whose id kept being taken.
		hp, _ := e.project("hash")
		second := func(tops []string) string { return tops[1] }
		plans := take(t, hp, true, second, func(int) bool { return true })
		out, res := e.execute(tree("xf-taken-later", hp, "", []string{it("a", ""), it("b", "")}, nil))
		if *plans != hashPlanAttempts {
			t.Errorf("%d plans, want %d", *plans, hashPlanAttempts)
		}
		wantFailed(t, "every plan of the later item taken", res, errcode.IDTaken.String())
		if f := e.lastSnapshot(out.RecordID).Errors; len(f) != 1 || f[0].Code != errcode.IDTaken.String() ||
			f[0].Path != "items[1]" || f[0].Key != "b" {
			t.Errorf("the findings %+v, want id_taken at items[1] (key b)", f)
		}
		if ids := e.imported("xf-taken-later"); len(ids) != 0 {
			t.Errorf("the pass left the issues %v", ids)
		}
	})
	for _, tc := range []struct {
		name, mode, top string
		items           []string
		id              func(tops []string) string
	}{
		{name: "a counter id", items: []string{it("a", "")}, id: first},
		{name: "an id under root.parentId", mode: "hash", items: []string{it("a", "")}, top: "root", id: first},
	} {
		t.Run(tc.name, func(t *testing.T) {
			project, prefix := e.project(tc.mode)
			importID := "xf-taken-" + strings.ReplaceAll(tc.name, " ", "-")
			top := ""
			if tc.top != "" {
				top = `"root":{"parentId":` + quote(e.issue(project, prefix, "1", "open")) + `}`
			}
			plans := take(t, project, tc.mode == "hash", tc.id, once)
			_, res := e.execute(tree(importID, project, top, tc.items, nil))
			wantFailed(t, tc.name, res, errcode.IDTaken.String())
			if *plans != 1 {
				t.Errorf("%d plans, want 1: the pass is refused, not planned again", *plans)
			}
			if ids := e.imported(importID); len(ids) != 0 {
				t.Errorf("the pass left the issues %v", ids)
			}
		})
	}
}

// TestExecutor_EndOfARecordNotExecuted — the end of a record the executor
// does not execute (it stops): a record another executor took meanwhile is
// left to it, and a lease that could not be given up does not keep the
// executor from ending the record itself, with the failed statement in its
// log.
func TestExecutor_EndOfARecordNotExecuted(t *testing.T) {
	e := newXEnv(t)
	stopped := func(t *testing.T) *Executor {
		x := NewExecutor(e.pool, issues.NewStore(e.pool), apikeys.New(e.pool), e.clock)
		sctx, cancel := context.WithTimeout(e.ctx, 30*time.Second)
		defer cancel()
		if err := x.Stop(sctx); err != nil {
			t.Fatal(err)
		}
		return x
	}

	t.Run("taken by another executor", func(t *testing.T) {
		x := stopped(t)
		out := e.accept(tree("xf-end-taken", e.p, "", []string{it("a", "")}, nil))
		setSeam(t, &handOverSeam, func(id uuid.UUID) {
			if id == out.RecordID {
				e.exec(`UPDATE imports SET executor_token = gen_random_uuid() WHERE id = $1`, id)
			}
		})
		res := e.wait(x.Start(e.ctx, out))
		if !res.Lost || res.HandedOver || res.State != "" {
			t.Errorf("the end ended %+v, want lost: the record is another's", res)
		}
		if s := e.state(out.RecordID); s != RecordRunning {
			t.Errorf("the record is %s, want running under the other executor", s)
		}
	})

	t.Run("the lease not given up", func(t *testing.T) {
		x := stopped(t)
		out := e.accept(tree("xf-end-lease", e.p, "", []string{it("a", "")}, nil))
		log := captureLog(t)
		var res ExecutionResult
		_, _ = failAt(t, e.pool, "the lease", []string{"import_leases"},
			armAt(t, &handOverSeam, func(hold func()) func(uuid.UUID) { return func(uuid.UUID) { hold() } }),
			func() (Outcome, error) {
				res = e.wait(x.Start(e.ctx, out))
				return Outcome{}, nil
			})
		if !strings.Contains(log.String(), "giving up the lease of the import") {
			t.Errorf("the log does not name the failed hand-over:\n%s", log.String())
		}
		if res.State != ResultFailed {
			t.Errorf("the end ended %+v, want failed by the executor itself", res)
		}
		if s := e.state(out.RecordID); s != RecordFailed {
			t.Errorf("the record is %s, want failed", s)
		}
	})
}

// TestExecutor_ChildIDTaken — the id of a child is reserved after its
// parent is written; an issue that takes it before the child is written
// refuses the pass without a new plan, in a project of hash ids as well.
func TestExecutor_ChildIDTaken(t *testing.T) {
	e := newXEnv(t)
	hp, _ := e.project("hash")
	var counter int
	if err := e.pool.QueryRow(e.ctx, `SELECT counter FROM project_counters WHERE project_id = $1`, hp).Scan(&counter); err != nil {
		t.Fatal(err)
	}
	var root string
	plans := 0
	setSeam(t, &allPlanSeam, func(_ uuid.UUID, tops []string) { plans++; root = tops[0] })
	setSeam(t, &allInsertSeam, func(_ context.Context, _ uuid.UUID, n int) error {
		if n == 1 && plans == 1 {
			testsupport.SeedIssue(t, e.pool, hp, e.alice, root+".1", "taken", "open", 2)
			e.exec(`UPDATE project_counters SET counter = $2 WHERE project_id = $1`, hp, counter)
		}
		return nil
	})
	_, res := e.execute(tree("xf-taken-child", hp, "", []string{it("r", ""), it("a", `"parent":"r"`)}, nil))
	wantFailed(t, "the child", res, errcode.IDTaken.String())
	if plans != 1 {
		t.Errorf("%d plans, want 1: the pass is refused, not planned again", plans)
	}
	if ids := e.imported("xf-taken-child"); len(ids) != 0 {
		t.Errorf("the pass left the issues %v", ids)
	}
}

// TestExecutor_CloseLinkFailure — a failed statement of the close link of
// an atomic pass ends the pass as failed with nothing written, and the log
// names that statement: the connection of the write is ended after its
// last item, so the close link runs the first statement that fails.
func TestExecutor_CloseLinkFailure(t *testing.T) {
	e := newXEnv(t)
	out := e.accept(tree("xf-close-link", e.p, "",
		[]string{it("a", ""), it("d", `"status":"closed","closeOutcome":"duplicate","closeTarget":"a"`)}, nil))
	var ended atomic.Bool
	setSeam(t, &allInsertSeam, func(_ context.Context, id uuid.UUID, n int) error {
		if id != out.RecordID || n != 2 || !ended.CompareAndSwap(false, true) {
			return nil
		}
		if n := countOf(t, e.pool, `
SELECT count(*) FROM (SELECT pg_terminate_backend(pid) FROM pg_stat_activity
 WHERE datname = current_database() AND state = 'idle in transaction' AND backend_xid IS NOT NULL
   AND pid <> pg_backend_pid()) t`); n != 1 {
			t.Errorf("%d writing transactions ended, want the one of the pass", n)
		}
		return nil
	})
	log := captureLog(t)
	res := e.wait(e.x.Start(e.ctx, out))
	if !strings.Contains(log.String(), "loading the project of") {
		t.Errorf("the log does not name the statement of the close link:\n%s", log.String())
	}
	if res.State != ResultFailed {
		t.Errorf("the pass ended %+v, want failed", res)
	}
	if ids := e.imported("xf-close-link"); len(ids) != 0 {
		t.Errorf("the failed pass left the issues %v", ids)
	}
}

// TestExecutor_CloseTargetCountsForTheAuthority — a close target by id is
// one of the existing issues whose projects the authority of each write
// attempt is checked against, as a toId or root.parentId is.
func TestExecutor_CloseTargetCountsForTheAuthority(t *testing.T) {
	e := newPNEnv(t)
	q, qPrefix := e.withQ(t)
	far := e.issue(q, qPrefix, "xco", "open")
	out := e.accept(tree("x-close-far", e.p, "", []string{it("a", ""),
		it("d", `"status":"closed","closeOutcome":"duplicate","closeTargetId":`+quote(far))}, nil))
	projects, err := visibleExternalProjects(e.ctx, e.pool, out.Manifest, e.alice)
	if want := []uuid.UUID{q}; err != nil || !slices.Equal(projects, want) {
		t.Errorf("the close target in q gave authority projects %v (%v), want %v", projects, err, want)
	}
}

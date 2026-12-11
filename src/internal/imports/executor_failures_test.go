package imports

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"

	"skein-api/internal/errcode"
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

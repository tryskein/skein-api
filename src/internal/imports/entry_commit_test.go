package imports

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
)

// TestEntry_EndOfTheAcceptance — the transaction that accepts a new record
// commits only within the window of the call: a window that ends after its
// last statement rolls it back and the call answers
// import_precheck_timeout, and a commit that fails is a failure of the
// server. Neither leaves a record.
func TestEntry_EndOfTheAcceptance(t *testing.T) {
	e := newWEnv(t)
	records := func(importID string) int {
		return countOf(t, e.pool, `SELECT count(*) FROM imports WHERE project_id = $1 AND import_id = $2`, e.p, importID)
	}
	// atCommit runs end at the commit of the accepting transaction only.
	atCommit := func(t *testing.T, end func(window context.Context)) {
		var accepted, ended atomic.Bool
		setSeam(t, &acceptedSeam, func(uuid.UUID) { accepted.Store(true) })
		setSeam(t, &windowReadSeam, func(window context.Context, read string) {
			if read == "commit" && accepted.Load() && ended.CompareAndSwap(false, true) {
				end(window)
			}
		})
	}

	t.Run("the window ends after the last statement", func(t *testing.T) {
		atCommit(t, func(window context.Context) {
			// The window ends by its own goroutine: the check after the
			// last statement meets it ended.
			e.w.fire()
			<-window.Done()
		})
		out, err := e.answer(e.ctx, e.byBytes(tree("ec-window", e.p, "", []string{it("a", "")}, nil)))
		if !errors.Is(err, ErrPrecheckTimeout) {
			t.Errorf("the call answered %+v, %v; want import_precheck_timeout", out, err)
		}
		if n := records("ec-window"); n != 0 {
			t.Errorf("the acceptance past the window left %d records", n)
		}
	})

	t.Run("the commit fails", func(t *testing.T) {
		atCommit(t, func(context.Context) {
			if n := countOf(t, e.pool, `
SELECT count(*) FROM (SELECT pg_terminate_backend(pid) FROM pg_stat_activity
 WHERE datname = current_database() AND state = 'idle in transaction' AND backend_xid IS NOT NULL
   AND pid <> pg_backend_pid()) t`); n != 1 {
				t.Errorf("%d writing transactions ended, want the one of the acceptance", n)
			}
		})
		out, err := e.answer(e.ctx, e.byBytes(tree("ec-commit", e.p, "", []string{it("a", "")}, nil)))
		if err == nil || !strings.Contains(err.Error(), "committing the transaction of the call") ||
			errors.Is(err, ErrPrecheckTimeout) {
			t.Errorf("the call answered %+v, %v; want the failed commit", out, err)
		}
		if n := records("ec-commit"); n != 0 {
			t.Errorf("the failed commit left %d records", n)
		}
	})
}

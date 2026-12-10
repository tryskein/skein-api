package imports

// admission_test.go — matrix rows 57 and 58 (INV-25): the hourly limit of
// import calls with a file and the report slots of a user.

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"skein-api/internal/errcode"
	"skein-api/internal/testsupport"
)

func countOf(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func slotsOf(t *testing.T, pool *pgxpool.Pool, user uuid.UUID) int {
	t.Helper()
	return countOf(t, pool, `SELECT count(*) FROM import_report_slots WHERE user_id = $1`, user)
}

func callsOf(t *testing.T, pool *pgxpool.Pool, user uuid.UUID) int {
	t.Helper()
	return countOf(t, pool, `SELECT count(*) FROM import_file_calls WHERE user_id = $1`, user)
}

// newIntake builds the entry over the pin environment.
func newIntake(e *pinEnv) *Intake {
	return &Intake{Pool: e.pool, Pinner: e.pin, Checker: e.checker, Clock: SystemClock{}}
}

func intakeCall(user, upload uuid.UUID) Call {
	return Call{UserID: user, UploadID: upload, Window: ResponseWindow,
		Options: CallOptions{Atomic: "all", DupCheck: "off", Kind: "human"}}
}

// TestAdmission_HourlyLimit — matrix row 57: HourlyFileCalls calls with a
// file in a sliding hour per user, across keys; the refusal comes before
// any read of the file; a call without a file spends nothing.
func TestAdmission_HourlyLimit(t *testing.T) {
	const fileCallsPerHour = 60 // Public API import limit.
	e := newPinEnv(t)
	ctx := context.Background()
	for i := range fileCallsPerHour {
		adm, err := Admit(ctx, e.pool, e.alice)
		if err != nil {
			t.Fatalf("call %d of %d: %v", i+1, fileCallsPerHour, err)
		}
		// Each call ends without a report: the slot is freed, only the
		// hourly log counts.
		if err := adm.Release(ctx, e.pool); err != nil {
			t.Fatal(err)
		}
	}
	var limited *ErrRateLimited
	moved := movedBy(t, func() {
		if _, err := Admit(ctx, e.pool, e.alice); !errors.As(err, &limited) {
			t.Fatalf("call %d: %v, want import_rate_limited", fileCallsPerHour+1, err)
		}
	})
	wantMoved(t, "an hourly refusal", moved, importSeries{"skein_import_report_slot_events_total{event=refused}": 1})
	var remainingSeconds float64
	if err := e.pool.QueryRow(ctx, `SELECT extract(epoch FROM min(called_at) + interval '1 hour' - now())::float8
 FROM import_file_calls WHERE user_id = $1`, e.alice).Scan(&remainingSeconds); err != nil {
		t.Fatal(err)
	}
	if limited.RetryAfter.Seconds() < remainingSeconds || limited.RetryAfter > time.Hour || limited.RetryAfter%time.Second != 0 {
		t.Errorf("retryAfter %s, want whole seconds between %.3f s and 1 h", limited.RetryAfter, remainingSeconds)
	}

	t.Run("the refusal reads no byte of the file", func(t *testing.T) {
		upload := e.projectUpload([]byte(`{}`))
		reads := e.mem.reads
		_, err := newIntake(e).Run(ctx, intakeCall(e.alice, upload))
		if !errors.As(err, &limited) {
			t.Fatalf("a call at the limit: %v, want import_rate_limited", err)
		}
		if e.mem.reads != reads {
			t.Errorf("the refused call read the storage %d times", e.mem.reads-reads)
		}
		if got := e.row(upload).state; got != "waiting" {
			t.Errorf("the upload is %s after the refusal, want waiting", got)
		}
	})

	t.Run("a call without a file spends nothing", func(t *testing.T) {
		before := callsOf(t, e.pool, e.bob)
		_, err := newIntake(e).Run(ctx, Call{UserID: e.bob, DryRun: true, Window: ResponseWindow})
		if !errors.Is(err, ErrDryRunRequiresFile) {
			t.Fatalf("a dry run without a file: %v", err)
		}
		if after := callsOf(t, e.pool, e.bob); after != before || slotsOf(t, e.pool, e.bob) != 0 {
			t.Errorf("the call without a file logged %d calls and holds %d slots", after-before, slotsOf(t, e.pool, e.bob))
		}
	})

	t.Run("a call naming no upload spends nothing", func(t *testing.T) {
		// The all-zero upload id names no upload: upload_not_found before
		// any admission, not a failure of the server after one.
		before := callsOf(t, e.pool, e.bob)
		_, err := newIntake(e).Run(ctx, Call{UserID: e.bob, UploadID: uuid.Nil, Window: ResponseWindow})
		if !errors.Is(err, ErrUploadNotFound) {
			t.Fatalf("a call naming the all-zero upload: %v, want upload_not_found", err)
		}
		if r, ok := RefusalOf(err); !ok || r.Code != errcode.UploadNotFound {
			t.Errorf("the refusal of the call: %+v %v, want upload_not_found", r, ok)
		}
		if after := callsOf(t, e.pool, e.bob); after != before || slotsOf(t, e.pool, e.bob) != 0 {
			t.Errorf("the call naming no upload logged %d calls and holds %d slots", after-before, slotsOf(t, e.pool, e.bob))
		}
	})

	t.Run("another user in the same hour is admitted", func(t *testing.T) {
		adm, err := Admit(ctx, e.pool, e.bob)
		if err != nil {
			t.Fatalf("another user: %v", err)
		}
		if err := adm.Release(ctx, e.pool); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("the window slides: the oldest call past the hour lets exactly one more in", func(t *testing.T) {
		e.exec(`UPDATE import_file_calls SET called_at = now() - interval '61 minutes'
 WHERE id = (SELECT min(id) FROM import_file_calls WHERE user_id = $1)`, e.alice)
		adm, err := Admit(ctx, e.pool, e.alice)
		if err != nil {
			t.Fatalf("after the oldest call left the hour: %v", err)
		}
		if err := adm.Release(ctx, e.pool); err != nil {
			t.Fatal(err)
		}
		if _, err := Admit(ctx, e.pool, e.alice); !errors.As(err, &limited) {
			t.Errorf("the next call: %v, want import_rate_limited", err)
		}
	})
}

// TestAdmission_ReportSlots — matrix row 58: repeats of a finished import do
// not keep slots, a refusal without a report frees its slot, two replicas
// at the ceiling admit exactly one call, a dead replica's slot frees after
// D, and another user is not held.
func TestAdmission_ReportSlots(t *testing.T) {
	e := newPinEnv(t)
	ctx := context.Background()
	intake := newIntake(e)

	t.Run("repeats of a finished import keep no slot", func(t *testing.T) {
		data := []byte(`{"importId":"slots-done"}`)
		upload := e.projectUpload(data)
		if _, err := e.pin.Pin(ctx, upload, e.alice, nil, e.actor); err != nil {
			t.Fatalf("pin: %v", err)
		}
		var record uuid.UUID
		if err := e.pool.QueryRow(ctx, `
INSERT INTO imports (project_id, import_id, sha256, atomic, dup_check, call_kind, state, created_by,
                     actor_session_id, defaults, finished_at)
SELECT project_id, 'slots-done', snapshot_sha256, 'all', 'off', 'human', 'succeeded', created_by,
       'test-session', '{}'::jsonb, now()
  FROM import_uploads WHERE id = $1
RETURNING id`, upload).Scan(&record); err != nil {
			t.Fatal(err)
		}
		e.exec(`INSERT INTO import_result_snapshots (import_record_id, pass_no, document, size_bytes)
VALUES ($1, 1, '{}'::jsonb, 2)`, record)
		e.exec(`UPDATE import_uploads SET state = 'used', import_record_id = $2 WHERE id = $1`, upload, record)
		t.Cleanup(func() { _, _ = e.pool.Exec(context.Background(), `DELETE FROM imports WHERE id = $1`, record) })

		// The outcome of a record goes to a caller who may create issues in
		// its project (INV-30): alice, with a key that writes there.
		g := projectsGrant(e.p)
		actx := callCtx(e.alice, seedKey(t, e.pool, e.alice, g), g, "mcp-session-slots")
		for i := range 3 {
			out, err := intake.Run(actx, intakeCall(e.alice, upload))
			if err != nil || out.Kind != OutcomeResult || out.RecordID != record {
				t.Fatalf("repeat %d: %+v, %v; want the stored result of %s", i, out, err, record)
			}
		}
		if n := slotsOf(t, e.pool, e.alice); n != 0 {
			t.Errorf("three repeats hold %d slots", n)
		}
	})

	t.Run("upload_snapshot_gone frees its slot", func(t *testing.T) {
		upload := e.projectUpload([]byte(`{"importId":"slots-gone"}`))
		pinned, err := e.pin.Pin(ctx, upload, e.alice, nil, e.actor)
		if err != nil {
			t.Fatalf("pin: %v", err)
		}
		e.mem.mu.Lock()
		delete(e.mem.objs, pinned.Key)
		e.mem.mu.Unlock()
		// The call is the user's own, with a key that reaches the project.
		g := projectsGrant(e.p)
		actx := callCtx(e.alice, seedKey(t, e.pool, e.alice, g), g, "mcp-session-slots-gone")
		if _, err := intake.Run(actx, intakeCall(e.alice, upload)); !errors.Is(err, ErrUploadSnapshotGone) {
			t.Fatalf("a pinned upload without its copy: %v", err)
		}
		if n := slotsOf(t, e.pool, e.alice); n != 0 {
			t.Errorf("the refusal holds %d slots", n)
		}
	})

	fill := func(user uuid.UUID, n int, deadline string) {
		t.Helper()
		e.exec(`INSERT INTO import_report_slots (user_id, state, deadline)
SELECT $1, 'admitted', `+deadline+` FROM generate_series(1, $2)`, user, n)
	}

	t.Run("two replicas at the ceiling admit exactly one", func(t *testing.T) {
		carol := e.carol
		fill(carol, reportSlotCeiling-1, "now() + interval '1 hour'")
		pools := []*pgxpool.Pool{e.pool, testsupport.NewTestPool(t)}
		start := make(chan struct{})
		errs := make([]error, 2)
		var wg sync.WaitGroup
		for i, pool := range pools {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				_, errs[i] = Admit(ctx, pool, carol)
			}()
		}
		close(start)
		wg.Wait()
		admitted, limited := 0, 0
		for _, err := range errs {
			var rl *ErrRateLimited
			switch {
			case err == nil:
				admitted++
			case errors.As(err, &rl):
				limited++
				if rl.RetryAfter < time.Second || rl.RetryAfter >= time.Hour {
					t.Errorf("retry after %s, want the earlier admitted slot deadline", rl.RetryAfter)
				}
			default:
				t.Errorf("admission: %v", err)
			}
		}
		if admitted != 1 || limited != 1 {
			t.Errorf("admitted %d, limited %d at the ceiling; want one each", admitted, limited)
		}
		if n := slotsOf(t, e.pool, carol); n != reportSlotCeiling {
			t.Errorf("%d slots held, want the ceiling %d", n, reportSlotCeiling)
		}

		t.Run("another user is not held", func(t *testing.T) {
			adm, err := Admit(ctx, e.pool, e.bob)
			if err != nil {
				t.Fatalf("another user beside a full one: %v", err)
			}
			if err := adm.Release(ctx, e.pool); err != nil {
				t.Fatal(err)
			}
		})
	})

	t.Run("the admitted slots of a dead replica free after D", func(t *testing.T) {
		const expired = "skein_import_report_slot_events_total{event=expired}"
		user, _ := testsupport.SeedUser(t, e.pool, "user")
		fill(user, reportSlotCeiling, "now() - interval '1 second'")
		before, _ := scrapeImports(t)
		adm, err := Admit(ctx, e.pool, user)
		if err != nil {
			t.Fatalf("an admission past the deadline of the full slots: %v", err)
		}
		if n := slotsOf(t, e.pool, user); n != 1 {
			t.Errorf("%d slots held after the expired ones were freed, want the new one", n)
		}
		after, _ := scrapeImports(t)
		if got := after[expired] - before[expired]; got != float64(reportSlotCeiling) {
			t.Errorf("expired slot counter increased by %v, want %d", got, reportSlotCeiling)
		}
		if err := adm.Release(ctx, e.pool); err != nil {
			t.Fatal(err)
		}
	})
}

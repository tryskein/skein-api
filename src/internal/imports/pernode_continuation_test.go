package imports

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
)

// TestPerNode_ContinuationStepFailures — a step of the transaction that
// reopens a partial record which fails fails the call with its cause: the
// record stays partial at its pass with its stored outcome, and the slot
// the call was admitted with is released, not left to the sweep.
func TestPerNode_ContinuationStepFailures(t *testing.T) {
	e := newPNEnv(t)
	atContinued := func(hold func()) {
		var once sync.Once
		setSeam(t, &continuedSeam, func(uuid.UUID, int) { once.Do(hold) })
	}
	for _, tc := range []struct {
		name     string
		byUpload bool
		tables   []string
		arm      func(hold func())
		cause    string
	}{
		{name: "the reopen of the record", tables: []string{"imports"}, cause: "reopening the partial import",
			arm: func(hold func()) {
				var once sync.Once
				setSeam(t, &precheckSeam, func(context.Context) { once.Do(hold) })
			}},
		{name: "the lease of the last pass", tables: []string{"import_leases"}, arm: atContinued,
			cause: "removing the lease of the last pass"},
		{name: "the quota of the space", tables: []string{"spaces"}, arm: atContinued,
			cause: "reading the space of project"},
		{name: "the upload marked used", byUpload: true, tables: []string{"import_uploads"}, arm: atContinued,
			cause: "marking the upload used"},
		{name: "the report slot of the record", tables: []string{"import_report_slots"}, arm: atContinued,
			cause: "taking the report slot of the partial import"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			importID := "pcf-" + strings.ReplaceAll(tc.name, " ", "-")
			first, data, up, _ := e.partialRecord(importID, tc.byUpload)
			c := e.byBytes(data)
			if tc.byUpload {
				c = e.byUpload(up)
			}
			_, err := failAt(t, e.pool, tc.name, tc.tables, tc.arm, func() (Outcome, error) { return e.answerIn(e.ctx, e.intake, c) })
			continuedSeam, precheckSeam = nil, nil
			if err == nil || !strings.Contains(err.Error(), tc.cause) {
				t.Errorf("the continuation answered %v, want the cause %q", err, tc.cause)
			}
			e.unchanged(tc.name, first, importID)
			eventually(t, "release of the slot of the failed continuation", func() bool {
				return countOf(t, e.pool, `SELECT count(*) FROM import_report_slots WHERE user_id = $1 AND state = 'admitted'`, e.alice) == 0
			})
		})
	}

	t.Run("the warnings of the pass", func(t *testing.T) {
		first, data, _, _ := e.partialRecord("pcf-warnings", false)
		var once sync.Once
		setSeam(t, &continuedSeam, func(uuid.UUID, int) {
			once.Do(func() {
				// The transaction has reopened the record: ending its
				// connection fails the statement after, the warnings.
				if n := countOf(t, e.pool, `
SELECT count(*) FROM (SELECT pg_terminate_backend(pid) FROM pg_stat_activity
 WHERE datname = current_database() AND state = 'idle in transaction' AND backend_xid IS NOT NULL
   AND pid <> pg_backend_pid()) t`); n != 1 {
					t.Errorf("%d writing transactions ended, want the one of the continuation", n)
				}
			})
		})
		_, err := e.answerIn(e.ctx, e.intake, e.byBytes(data))
		continuedSeam = nil
		if err == nil || !strings.Contains(err.Error(), "recording the warnings of the pass") {
			t.Errorf("the continuation answered %v, want the cause of the warnings", err)
		}
		e.unchanged("the warnings of the pass", first, "pcf-warnings")
	})

	t.Run("the upload taken before the commit", func(t *testing.T) {
		first, _, up, _ := e.partialRecord("pcf-upload-taken", true)
		var once sync.Once
		setSeam(t, &continuedSeam, func(uuid.UUID, int) {
			once.Do(func() {
				// The upload is no longer the call's to use: the
				// continuation is classified again, not committed.
				e.exec(`UPDATE import_uploads SET state = 'expired' WHERE id = $1`, up)
			})
		})
		out, err := e.answerIn(e.ctx, e.intake, e.byUpload(up))
		continuedSeam = nil
		if err == nil && out.Kind == OutcomeAccepted {
			t.Errorf("the continuation of a taken upload was accepted: %+v", out)
		}
		if errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("the continuation of a taken upload ran out of its window: %v", err)
		}
		if s, n := e.state(first.RecordID), e.passNo(first.RecordID); s != RecordPartial || n != 1 {
			t.Errorf("the record is %s at pass %d, want partial at pass 1", s, n)
		}
	})

	t.Run("the slot of the call gone", func(t *testing.T) {
		first, data, _, _ := e.partialRecord("pcf-slot-gone", false)
		var once sync.Once
		setSeam(t, &continuedSeam, func(uuid.UUID, int) {
			once.Do(func() {
				e.exec(`DELETE FROM import_report_slots WHERE user_id = $1 AND state = 'admitted'`, e.alice)
			})
		})
		_, err := e.answerIn(e.ctx, e.intake, e.byBytes(data))
		continuedSeam = nil
		if !errors.Is(err, ErrSlotGone) {
			t.Errorf("the continuation without its slot answered %v, want %v", err, ErrSlotGone)
		}
		e.unchanged("the slot of the call gone", first, "pcf-slot-gone")
	})

	t.Run("the authority of the record unreadable", func(t *testing.T) {
		first, data, _, _ := e.partialRecord("pcf-authority", false)
		e.exec(`UPDATE imports SET defaults = '[]'::jsonb WHERE id = $1`, first.RecordID)
		_, err := e.answerIn(e.ctx, e.intake, e.byBytes(data))
		if err == nil || !strings.Contains(err.Error(), "decoding the defaults of import") {
			t.Errorf("the continuation answered %v, want the cause of the authority", err)
		}
		e.unchanged("the authority of the record unreadable", first, "pcf-authority")
	})
}

// TestPerNode_CopyOfTheUploadUnread — a call by the used upload of a
// partial record whose copy cannot be read fails with the cause of the
// read: the record is not continued with no file.
func TestPerNode_CopyOfTheUploadUnread(t *testing.T) {
	e := newPNEnv(t)
	for _, tc := range []struct{ name, table, cause string }{
		{name: "the upload", table: "import_uploads", cause: "loading the upload"},
		{name: "the pin attempt", table: "import_pin_attempts", cause: "reading the copy of the upload"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			importID := "pcu-" + strings.ReplaceAll(tc.name, " ", "-")
			first, _, up, _ := e.partialRecord(importID, true)
			_, err := failRead(t, e.pool, "upload copy", []string{tc.table}, func() (Outcome, error) {
				return e.answerIn(e.ctx, e.intake, e.byUpload(up))
			})
			if err == nil || !strings.Contains(err.Error(), tc.cause) {
				t.Errorf("the call answered %v, want the cause %q", err, tc.cause)
			}
			e.unchanged(tc.name, first, importID)
		})
	}
}

// TestPerNode_PrecheckOfTheContinuationFails — a precheck of the rest of
// a partial record that fails for a reason other than its window answers
// that failure: the record is not continued.
func TestPerNode_PrecheckOfTheContinuationFails(t *testing.T) {
	e := newPNEnv(t)
	first, _, up, _ := e.partialRecord("pcp-fails", true)
	_, err := failAt(t, e.pool, "precheck", []string{"projects"}, func(hold func()) {
		var once sync.Once
		setSeam(t, &precheckSeam, func(context.Context) { once.Do(hold) })
	}, func() (Outcome, error) {
		return e.answerIn(e.ctx, e.intake, e.byUpload(up))
	})
	precheckSeam = nil
	if err == nil || errors.Is(err, ErrPrecheckTimeout) {
		t.Errorf("the call answered %v, want the failure of the precheck", err)
	}
	e.unchanged("the precheck failed", first, "pcp-fails")
}

// TestPerNode_CopyOfTheUploadGone — a call by the used upload of a partial
// record whose copy is no longer kept (the winning pin attempt that holds
// it was removed) answers the outcome the record stored: there is no file
// to continue with.
func TestPerNode_CopyOfTheUploadGone(t *testing.T) {
	e := newPNEnv(t)
	first, _, up, _ := e.partialRecord("pcg-gone", true)
	e.exec(`DELETE FROM import_pin_attempts WHERE upload_id = $1 AND state = 'won'`, up)
	out, err := e.answerIn(e.ctx, e.intake, e.byUpload(up))
	if err != nil || out.Kind != OutcomeResult || out.RecordID != first.RecordID {
		t.Errorf("the call answered %+v, %v; want the stored outcome of %s", out, err, first.RecordID)
	}
	e.unchanged("the copy gone", first, "pcg-gone")
}

// TestPerNode_ProgressOfTheRecordUnread — a continuation whose read of the
// progress of the record fails fails the call with its cause: the record
// is not reopened.
func TestPerNode_ProgressOfTheRecordUnread(t *testing.T) {
	e := newPNEnv(t)
	first, data, _, _ := e.partialRecord("pcp-progress", false)
	_, err := failRead(t, e.pool, "progress", []string{"import_items"}, func() (Outcome, error) {
		return e.answerIn(e.ctx, e.intake, e.byBytes(data))
	})
	if err == nil || !strings.Contains(err.Error(), "reading the items of the import") {
		t.Errorf("the call answered %v, want the failed read of the progress", err)
	}
	e.unchanged("the progress unread", first, "pcp-progress")
}

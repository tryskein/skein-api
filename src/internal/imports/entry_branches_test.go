package imports

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"

	"github.com/google/uuid"

	"skein-api/internal/errcode"
)

// TestEntry_UsedUploadBranches — a call by an upload is answered by the
// record the upload became when the call first read it, and by the record
// another call made of it before the record of the pair was read; a call
// by a used upload observes its pin phase once.
func TestEntry_UsedUploadBranches(t *testing.T) {
	e := newTEnv(t)

	t.Run("the record read first answers", func(t *testing.T) {
		data := e.docP("eb-first", "a")
		up, _ := e.pinnedUpload(data)
		first := e.seedRecord(e.p, "eb-first-one", RecordSucceeded, e.docP("eb-first-one", "a"))
		other := e.seedRecord(e.p, "eb-first-other", RecordSucceeded, e.docP("eb-first-other", "a"))
		// The upload turns used by first after it was pinned, when the
		// call reads its record; only a call that read the link again,
		// at the pair, would meet the other record.
		var once sync.Once
		setSeam(t, &windowReadSeam, func(_ context.Context, read string) {
			if read == "used by" {
				once.Do(func() { e.markUsedBy(up, first) })
			}
		})
		setSeam(t, &pairSeam, func(uuid.UUID) {
			e.exec(`UPDATE import_uploads SET import_record_id = $2 WHERE id = $1`, up, other)
		})
		out, err := e.run(e.byUpload(up))
		windowReadSeam, pairSeam = nil, nil
		if err != nil || out.Kind != OutcomeResult || out.RecordID != first {
			t.Errorf("the call by the upload used meanwhile: %+v, %v; want the result of %s", out, err, first)
		}
	})

	t.Run("used by another call before the pair was read", func(t *testing.T) {
		data := e.docP("eb-bound", "a")
		up, _ := e.pinnedUpload(data)
		record := e.seedRecord(e.p, "eb-bound-other", RecordSucceeded, e.docP("eb-bound-other", "a"))
		var once sync.Once
		setSeam(t, &pairSeam, func(uuid.UUID) { once.Do(func() { e.markUsedBy(up, record) }) })
		out, err := e.run(e.byUpload(up))
		pairSeam = nil
		if err != nil || out.Kind != OutcomeResult || out.RecordID != record {
			t.Errorf("the call by an upload used meanwhile: %+v, %v; want the result of %s", out, err, record)
		}
		if n := e.records(e.p, "eb-bound"); n != 0 {
			t.Errorf("the call accepted %d records of its file", n)
		}
	})

	t.Run("the pin phase of a used upload", func(t *testing.T) {
		up, record := e.usedUpload("eb-pin")
		const pinPhase = "skein_import_phase_duration_seconds{phase=pin}"
		before, _ := scrapeImports(t)
		out, err := e.run(e.byUpload(up))
		after, _ := scrapeImports(t)
		if err != nil || out.RecordID != record {
			t.Fatalf("the call by the used upload: %+v, %v", out, err)
		}
		if n := after[pinPhase] - before[pinPhase]; n != 1 {
			t.Errorf("the call observed the pin phase %v times, want once", n)
		}
	})
}

// TestEntry_ProjectAndRecordBranches — a file naming a project the caller
// does not see is refused with a report that has no key; a call that meets
// a running record frees its slot; a repeat by a caller who lost the
// project between its reads is import_not_found.
func TestEntry_ProjectAndRecordBranches(t *testing.T) {
	e := newTEnv(t)

	t.Run("a project the caller does not see", func(t *testing.T) {
		// The item has a finding of the parse too: the report keeps the
		// rows of the file and gives the project first.
		bad := item(`"key":"b","type":"bad","title":"T"`)
		data := []byte(manifest(`"importId":"eb-hidden","project":`+quote(e.hidden.String()), []string{okItem("a"), bad}, nil))
		out, err := e.run(e.byBytes(data))
		if err != nil || out.Kind != OutcomeRejected || out.Code == errcode.ImportRejected.String() {
			t.Fatalf("the file of a hidden project: %+v, %v; want the refusal of its project", out, err)
		}
		var keyed bool
		if err := e.pool.QueryRow(e.ctx, `SELECT project_id IS NOT NULL FROM import_attempts WHERE id = $1`,
			out.AttemptID).Scan(&keyed); err != nil {
			t.Fatal(err)
		}
		if keyed {
			t.Error("the refusal of a hidden project is keyed by a project")
		}
		var raw []byte
		if err := e.pool.QueryRow(e.ctx, `SELECT report FROM import_attempts WHERE id = $1`, out.AttemptID).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var report Snapshot
		if err := json.Unmarshal(raw, &report); err != nil {
			t.Fatal(err)
		}
		if len(report.Items) != 2 {
			t.Errorf("the report has %d items, want the 2 of the file", len(report.Items))
		}
		if len(report.Errors) < 2 || report.Errors[0].Path != "project" {
			t.Errorf("the findings %+v, want the project first, then the item", report.Errors)
		}
	})

	t.Run("the project finding keeps the place of its member", func(t *testing.T) {
		// INV-22: top-level findings follow the members in the file, so the
		// finding of the project sits between the unknown member written
		// before "project" and the one written after it.
		data := []byte(manifest(`"importId":"eb-order","before":1,"project":`+quote(e.hidden.String())+`,"after":2`,
			[]string{okItem("a")}, nil))
		out, err := e.run(e.byBytes(data))
		if err != nil || out.Kind != OutcomeRejected || out.Code != errcode.ProjectNotFound.String() {
			t.Fatalf("the file of a hidden project: %+v, %v; want project_not_found", out, err)
		}
		var raw []byte
		if err := e.pool.QueryRow(e.ctx, `SELECT report FROM import_attempts WHERE id = $1`, out.AttemptID).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var report Snapshot
		if err := json.Unmarshal(raw, &report); err != nil {
			t.Fatal(err)
		}
		want := []struct{ code, path string }{
			{"unknown_field", "before"},
			{"project_not_found", "project"},
			{"unknown_field", "after"},
		}
		if len(report.Errors) != len(want) {
			t.Fatalf("the findings %+v, want %v", report.Errors, want)
		}
		for i, w := range want {
			if got := report.Errors[i]; got.Code != w.code || got.Path != w.path {
				t.Errorf("finding %d is %s at %s, want %s at %s", i, got.Code, got.Path, w.code, w.path)
			}
		}
	})

	t.Run("a running record frees the slot of the call", func(t *testing.T) {
		data := e.docP("eb-running", "a")
		record := e.seedRecord(e.p, "eb-running", RecordRunning, data)
		out, err := e.run(e.byBytes(data))
		if err != nil || out.Kind != OutcomeRunning || out.RecordID != record {
			t.Fatalf("the call while running: %+v, %v", out, err)
		}
		eventually(t, "release of the slot of the call", func() bool {
			return countOf(t, e.pool, `SELECT count(*) FROM import_report_slots WHERE user_id = $1 AND state = 'admitted'`, e.alice) == 0
		})
	})

	t.Run("a repeat by a caller who lost the project", func(t *testing.T) {
		e.seedRecord(e.p, "eb-lost", RecordSucceeded, e.docP("eb-lost", "a"))
		g := projectsGrant(e.p)
		ctx := callCtx(e.bob, seedKey(t, e.pool, e.bob, g), g, "mcp-session-entry-branches")
		var once sync.Once
		setSeam(t, &windowReadSeam, func(_ context.Context, read string) {
			if read == "again may create" {
				once.Do(func() {
					e.exec(`DELETE FROM project_members WHERE project_id = $1 AND user_id = $2`, e.p, e.bob)
				})
			}
		})
		out, err := e.intake.Again(ctx, Repeat{UserID: e.bob, Project: e.p.String(), ImportID: "eb-lost", Window: ResponseWindow})
		windowReadSeam = nil
		if !errors.Is(err, ErrImportNotFound) {
			t.Errorf("the repeat after losing the project: %+v, %v; want import_not_found", out, err)
		}
	})
}

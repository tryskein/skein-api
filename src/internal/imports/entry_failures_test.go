package imports

import (
	"context"
	"crypto/sha256"
	"errors"
	"maps"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"skein-api/internal/apikeys"
	"skein-api/internal/auth"
	"skein-api/internal/errcode"
)

// runIn is run in ctx instead of the context of the environment.
func (e *tEnv) runIn(ctx context.Context, c Call) (Outcome, error) {
	e.t.Helper()
	e.exec(`DELETE FROM import_file_calls WHERE user_id = $1`, c.UserID)
	if c.Window == 0 {
		c.Window = ResponseWindow
	}
	if c.Options == (CallOptions{}) {
		c.Options = defaults()
	}
	return e.intake.Run(ctx, c)
}

// attemptsOf counts the attempts user stored.
func attemptsOf(e *tEnv, user uuid.UUID) int {
	e.t.Helper()
	return countOf(e.t, e.pool, `SELECT count(*) FROM import_attempts WHERE created_by = $1`, user)
}

// usedUpload is a pinned upload of a new file of importID that became a
// succeeded record of it.
func (e *tEnv) usedUpload(importID string) (uuid.UUID, uuid.UUID) {
	e.t.Helper()
	data := e.docP(importID, "a")
	up, _ := e.pinnedUpload(data)
	record := e.seedRecord(e.p, importID, RecordSucceeded, data)
	e.markUsedBy(up, record)
	return up, record
}

// TestEntry_ReadFailuresKeepTheirCause — a read of the entry that fails
// while the window lasts is a failure of the server: the call answers the
// failed statement itself (not import_not_found, not a timeout, not another
// outcome) and frees its slot. A step without a seam of its own is failed
// by holding its tables before the call; cause names the step then.
func TestEntry_ReadFailuresKeepTheirCause(t *testing.T) {
	e := newTEnv(t)
	for _, tc := range []struct {
		name, read string
		tables     []string
		// cause is a part of the message of the failed step, when the step
		// has no seam that names it.
		cause string
		call  func() Call
	}{
		{name: "the upload", tables: []string{"import_uploads"}, cause: "upload",
			call: func() Call { return e.byUpload(e.projectUpload(e.docP("ef-upload", "a"))) }},
		{name: "the scope of the upload", read: "upload in scope", tables: []string{"projects"},
			call: func() Call { return e.byUpload(e.projectUpload(e.docP("ef-scope", "a"))) }},
		{name: "the record of the pinned upload", read: "used by", tables: []string{"import_uploads"},
			call: func() Call { return e.byUpload(e.projectUpload(e.docP("ef-used-by", "a"))) }},
		{name: "the record of the used upload", read: "upload record", tables: []string{"import_uploads"},
			call: func() Call { up, _ := e.usedUpload("ef-upload-record"); return e.byUpload(up) }},
		{name: "the record by the used upload", read: "by used upload", tables: []string{"imports"},
			call: func() Call { up, _ := e.usedUpload("ef-by-used"); return e.byUpload(up) }},
		{name: "the right to the record of the used upload", read: "may create",
			tables: []string{"projects", "project_members"},
			call:   func() Call { up, _ := e.usedUpload("ef-used-may"); return e.byUpload(up) }},
		// The admission reads the attempts as well: the tables are held
		// from the read of the scope, which comes after it.
		{name: "the last attempt of the upload whose copy is gone", read: "upload in scope",
			tables: []string{"import_attempts"}, cause: "reading the attempts of the upload",
			call: func() Call {
				up, pin := e.pinnedUpload(e.docP("ef-last-attempt", "a"))
				e.dropObject(pin.Key)
				return e.byUpload(up)
			}},
		{name: "the project of the file", read: "project", tables: []string{"projects"},
			call: func() Call { return e.byBytes(e.docP("ef-project", "a")) }},
		{name: "the binding of the upload in the pair", read: "pair", tables: []string{"import_uploads"},
			call: func() Call { return e.byUpload(e.projectUpload(e.docP("ef-pair-upload", "a"))) }},
		{name: "the record of the pair", read: "pair", tables: []string{"imports"},
			call: func() Call { return e.byBytes(e.docP("ef-pair-record", "a")) }},
		{name: "the right to the record of the pair", read: "may create",
			tables: []string{"projects", "project_members"},
			call: func() Call {
				data := e.docP("ef-may", "a")
				e.seedRecord(e.p, "ef-may", RecordSucceeded, data)
				return e.byBytes(data)
			}},
		{name: "the snapshot of the record", read: "stored", tables: []string{"import_result_snapshots"},
			call: func() Call {
				data := e.docP("ef-stored", "a")
				e.seedRecord(e.p, "ef-stored", RecordSucceeded, data)
				return e.byBytes(data)
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := tc.call()
			slots, attempts := slotsOf(t, e.pool, e.alice), attemptsOf(e, e.alice)
			out, err := failRead(t, e.pool, tc.read, tc.tables, func() (Outcome, error) { return e.run(c) })
			wantReadFailure(t, tc.name, out, err)
			if tc.cause != "" && (err == nil || !strings.Contains(err.Error(), tc.cause)) {
				t.Errorf("the call failed with %v, want the failure of the step %q", err, tc.cause)
			}
			if n := slotsOf(t, e.pool, e.alice); n != slots {
				t.Errorf("the failed call holds %d slots, want %d", n, slots)
			}
			if n := attemptsOf(e, e.alice); n != attempts {
				t.Errorf("the failed call stored %d attempts", n-attempts)
			}
		})
	}
}

// TestEntry_AcceptanceStageFailures — a statement of the acceptance that
// fails rolls the whole acceptance back: no record, no plan, no lease, no
// reservation, the upload still pinned and the slot freed, and the call
// answers the failed statement.
func TestEntry_AcceptanceStageFailures(t *testing.T) {
	e := newTEnv(t)
	for _, tc := range []struct {
		name     string
		tables   []string
		byUpload bool
	}{
		{name: "the plan", tables: []string{"import_items"}},
		{name: "the lease", tables: []string{"import_leases"}},
		{name: "the reservation of the quota", tables: []string{"import_storage_reservations"}},
		{name: "the upload turned used", tables: []string{"import_uploads"}, byUpload: true},
		{name: "the slot given to the record", tables: []string{"import_report_slots"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			importID := "ef-accept-" + strings.ReplaceAll(tc.name, " ", "-")
			data := e.docP(importID, "a")
			c := e.byBytes(data)
			var up uuid.UUID
			if tc.byUpload {
				up, _ = e.pinnedUpload(data)
				c = e.byUpload(up)
			}
			slots := slotsOf(t, e.pool, e.alice)
			reservations := countOf(t, e.pool, `SELECT count(*) FROM import_storage_reservations`)
			out, err := failAt(t, e.pool, "the acceptance", tc.tables, func(hold func()) {
				var once sync.Once
				setSeam(t, &acceptedSeam, func(uuid.UUID) { once.Do(hold) })
			}, func() (Outcome, error) { return e.run(c) })
			wantReadFailure(t, tc.name, out, err)
			if n := e.records(e.p, importID); n != 0 {
				t.Errorf("the failed acceptance left %d records", n)
			}
			if n := countOf(t, e.pool, `SELECT count(*) FROM import_storage_reservations`); n != reservations {
				t.Errorf("the failed acceptance left %d reservations", n-reservations)
			}
			if n := slotsOf(t, e.pool, e.alice); n != slots {
				t.Errorf("the failed acceptance holds %d slots, want %d", n, slots)
			}
			if tc.byUpload {
				if st := e.row(up).state; st != "pinned" {
					t.Errorf("the upload of the failed acceptance is %s, want pinned", st)
				}
			}
		})
	}

	t.Run("the record itself", func(t *testing.T) {
		data := e.docP("ef-accept-record", "a")
		slots := slotsOf(t, e.pool, e.alice)
		out, err := failAt(t, e.pool, "the record", []string{"imports"}, func(hold func()) {
			var once sync.Once
			setSeam(t, &precheckSeam, func(context.Context) { once.Do(hold) })
		}, func() (Outcome, error) { return e.run(e.byBytes(data)) })
		precheckSeam = nil
		wantReadFailure(t, "the record", out, err)
		if err == nil || !strings.Contains(err.Error(), "accepting the import") {
			t.Errorf("the failed insert answered %v, want its cause", err)
		}
		if n := e.records(e.p, "ef-accept-record"); n != 0 {
			t.Errorf("the failed acceptance left %d records", n)
		}
		if n := slotsOf(t, e.pool, e.alice); n != slots {
			t.Errorf("the failed acceptance holds %d slots, want %d", n, slots)
		}
	})

	t.Run("the authority of the call", func(t *testing.T) {
		// A call that carries no key has no identity to fix on the record.
		ctx := auth.WithSessionID(auth.WithUserRole(auth.WithUserID(context.Background(), e.alice), "user"), "no-key")
		slots := slotsOf(t, e.pool, e.alice)
		out, err := e.runIn(ctx, e.byBytes(e.docP("ef-authority", "a")))
		if !errors.Is(err, ErrNoCallIdentity) || out.Kind != 0 {
			t.Errorf("the call without a key: %+v, %v; want ErrNoCallIdentity", out, err)
		}
		if n := e.records(e.p, "ef-authority"); n != 0 {
			t.Errorf("the refused acceptance left %d records", n)
		}
		if n := slotsOf(t, e.pool, e.alice); n != slots {
			t.Errorf("the refused acceptance holds %d slots, want %d", n, slots)
		}
	})
}

// TestEntry_ReportStoreFailures — the report of a refusal or of a valid dry
// run that cannot be stored is no outcome: the call answers the failed
// insert, stores nothing and frees its slot.
func TestEntry_ReportStoreFailures(t *testing.T) {
	e := newTEnv(t)
	for _, tc := range []struct {
		name string
		call Call
	}{
		{name: "a refusal", call: e.byBytes(tree("ef-store-rejected", e.p, "",
			[]string{it("a", ""), it("b", `"parent":"missing"`)}, nil))},
		{name: "a valid dry run", call: Call{UserID: e.alice, DryRun: true, Bytes: e.docP("ef-store-valid", "a")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			slots, attempts := slotsOf(t, e.pool, e.alice), attemptsOf(e, e.alice)
			// The admission reads the attempts as well: the table is held
			// from the precheck, which comes after it.
			out, err := failAt(t, e.pool, "the report", []string{"import_attempts"}, func(hold func()) {
				var once sync.Once
				setSeam(t, &precheckSeam, func(context.Context) { once.Do(hold) })
			}, func() (Outcome, error) { return e.run(tc.call) })
			wantReadFailure(t, tc.name, out, err)
			if err == nil || !strings.Contains(err.Error(), "storing the import attempt") {
				t.Errorf("the call failed with %v, want the failed insert of its report", err)
			}
			if n := attemptsOf(e, e.alice); n != attempts {
				t.Errorf("the failed store left %d attempts", n-attempts)
			}
			if n := slotsOf(t, e.pool, e.alice); n != slots {
				t.Errorf("the failed store holds %d slots, want %d", n, slots)
			}
		})
	}
}

// TestEntry_Classification — the answers of the entry that depend on what
// the call carries and on what changed while it ran.
func TestEntry_Classification(t *testing.T) {
	e := newTEnv(t)
	ctx := context.Background()

	t.Run("a dry run without a file takes no admission", func(t *testing.T) {
		slots, calls := slotsOf(t, e.pool, e.alice), callsOf(t, e.pool, e.alice)
		_, err := e.intake.Run(e.ctx, Call{UserID: e.alice, DryRun: true, Window: ResponseWindow, Options: defaults()})
		wantErr(t, "a dry run without a file", err, ErrDryRunRequiresFile)
		if s, c := slotsOf(t, e.pool, e.alice), callsOf(t, e.pool, e.alice); s != slots || c != calls {
			t.Errorf("the refused dry run holds %d slots and %d calls, want %d and %d", s, c, slots, calls)
		}
	})

	t.Run("an admitted call with both an upload and a file", func(t *testing.T) {
		data := e.docP("ef-both", "a")
		up := e.projectUpload(data)
		e.exec(`DELETE FROM import_file_calls WHERE user_id = $1`, e.alice)
		slots := slotsOf(t, e.pool, e.alice)
		adm, err := Admit(e.ctx, e.pool, e.alice)
		if err != nil {
			t.Fatalf("Admit: %v", err)
		}
		out, err := e.intake.Enter(e.ctx, adm, Call{UserID: e.alice, UploadID: up, Bytes: data, Actor: e.actor,
			Window: ResponseWindow, Options: defaults()})
		if !errors.Is(err, ErrNoFile) || out.Kind != 0 {
			t.Errorf("both sources: %+v, %v; want ErrNoFile", out, err)
		}
		// A dry run with both sources has a file: it is refused for the two
		// sources, not for a missing file.
		adm, err = Admit(e.ctx, e.pool, e.alice)
		if err != nil {
			t.Fatalf("Admit: %v", err)
		}
		out, err = e.intake.Enter(e.ctx, adm, Call{UserID: e.alice, UploadID: up, Bytes: data, Actor: e.actor,
			Window: ResponseWindow, Options: defaults(), DryRun: true})
		if !errors.Is(err, ErrNoFile) || out.Kind != 0 {
			t.Errorf("a dry run with both sources: %+v, %v; want ErrNoFile", out, err)
		}
		if n := slotsOf(t, e.pool, e.alice); n != slots {
			t.Errorf("the refused call holds %d slots, want %d", n, slots)
		}
		if st := e.row(up).state; st != "waiting" {
			t.Errorf("the upload of the refused call is %s, want waiting", st)
		}
	})

	t.Run("expectedSha256 of a file sent in the call", func(t *testing.T) {
		data := e.docP("ef-sha-bytes", "a")
		other := sha256.Sum256([]byte("other"))
		c := e.byBytes(data)
		c.ExpectedSha256 = &other
		out, err := e.run(c)
		wantRejected(t, "another sha256", out, err, errcode.Sha256Mismatch.String())
		if out.Sha256 != sha256.Sum256(data) {
			t.Errorf("the refusal names the sha256 %x, want the sha256 of the file", out.Sha256)
		}
		if n := e.records(e.p, "ef-sha-bytes"); n != 0 {
			t.Errorf("the refused file left %d records", n)
		}
		sum := sha256.Sum256(data)
		c.ExpectedSha256 = &sum
		out, err = e.run(c)
		wantKind(t, "the sha256 of the file", out, err, OutcomeAccepted)
	})

	t.Run("expectedSha256 of a dry run by an upload", func(t *testing.T) {
		data := e.docP("ef-sha-dry", "a")
		up := e.projectUpload(data)
		puts := e.mem.putCount()
		other := sha256.Sum256([]byte("other"))
		c := e.byUpload(up)
		c.DryRun = true
		c.ExpectedSha256 = &other
		out, err := e.run(c)
		wantRejected(t, "another sha256", out, err, errcode.Sha256Mismatch.String())
		sum := sha256.Sum256(data)
		if out.Sha256 != sum {
			t.Errorf("the refusal of the dry run names the sha256 %x, want the sha256 of the upload", out.Sha256)
		}
		c.ExpectedSha256 = &sum
		out, err = e.run(c)
		wantKind(t, "the sha256 of the file", out, err, OutcomeValid)
		if st := e.row(up).state; st != "waiting" || e.mem.putCount() != puts {
			t.Errorf("the dry runs left the upload %s and wrote %d objects; want waiting and none", st, e.mem.putCount()-puts)
		}
	})

	t.Run("a key that does not reach the project of the upload", func(t *testing.T) {
		up := e.projectUpload(e.docP("ef-scope-out", "a"))
		g := projectsGrant(e.far)
		other := callCtx(e.alice, seedKey(t, e.pool, e.alice, g), g, "mcp-session-far")
		reads := e.mem.readCount()
		for _, dry := range []bool{false, true} {
			c := e.byUpload(up)
			c.DryRun = dry
			_, err := e.runIn(other, c)
			wantErr(t, "out of the scope", err, ErrUploadNotFound)
		}
		if st := e.row(up).state; st != "waiting" || e.mem.readCount() != reads {
			t.Errorf("the refused calls left the upload %s and read %d objects; want waiting and none", st, e.mem.readCount()-reads)
		}
	})

	t.Run("a dry run by a waiting upload whose attachment is gone", func(t *testing.T) {
		up, _ := e.attachmentUpload(e.p, e.pPrefix, e.docP("ef-att-gone", "a"))
		var att uuid.UUID
		if err := e.pool.QueryRow(ctx, `SELECT attachment_id FROM import_uploads WHERE id = $1`, up).Scan(&att); err != nil {
			t.Fatal(err)
		}
		if err := e.store.DeleteByID(ctx, att); err != nil {
			t.Fatalf("delete the attachment: %v", err)
		}
		reads := e.mem.readCount()
		c := e.byUpload(up)
		c.DryRun = true
		_, err := e.run(c)
		wantErr(t, "the attachment is gone", err, ErrUploadMissing)
		if n := e.mem.readCount() - reads; n != 0 {
			t.Errorf("the dry run read %d objects, want none", n)
		}
	})

	t.Run("a new import and a dry run are checked by the precheck, not by the right to a record", func(t *testing.T) {
		// The key only reads: the outcome of a record would be refused to
		// it (INV-30), but a new import and a dry run are judged by the
		// precheck of the caller, and the writes by the authority recheck.
		g := apikeys.Grant{Level: apikeys.LevelRead, Scope: apikeys.Scope{Mode: apikeys.ScopeProjects, Projects: []uuid.UUID{e.p}}}
		reader := callCtx(e.alice, seedKey(t, e.pool, e.alice, g), g, "mcp-session-read")
		dry := e.byBytes(e.docP("ef-new-read", "a"))
		dry.DryRun = true
		out, err := e.runIn(reader, dry)
		wantKind(t, "a dry run", out, err, OutcomeValid)
		out, err = e.runIn(reader, e.byBytes(e.docP("ef-new-read", "a")))
		wantKind(t, "a new import", out, err, OutcomeAccepted)
	})

	t.Run("an upload used by another record while the call was checked", func(t *testing.T) {
		data := e.docP("ef-reclassify", "a")
		up, _ := e.pinnedUpload(data)
		other := e.seedRecord(e.p, "ef-reclassify-other", RecordSucceeded, data)
		var once sync.Once
		setSeam(t, &precheckSeam, func(context.Context) {
			once.Do(func() { e.markUsedBy(up, other) })
		})
		out, err := e.run(e.byUpload(up))
		precheckSeam = nil
		if wantKind(t, "the call classified again", out, err, OutcomeResult); out.RecordID != other {
			t.Errorf("the call answered the record %s, want the record %s the upload became", out.RecordID, other)
		}
		if n := e.records(e.p, "ef-reclassify"); n != 0 {
			t.Errorf("the call accepted %d records of its own", n)
		}
	})

	t.Run("a parent request cancelled during a read keeps its cause", func(t *testing.T) {
		parent, cancel := context.WithCancel(e.ctx)
		defer cancel()
		var once sync.Once
		setSeam(t, &windowReadSeam, func(_ context.Context, read string) {
			if read == "project" {
				once.Do(cancel)
			}
		})
		out, err := e.runIn(parent, e.byBytes(e.docP("ef-cancelled", "a")))
		windowReadSeam = nil
		if !errors.Is(err, context.Canceled) || errors.Is(err, ErrPrecheckTimeout) || out.Kind != 0 {
			t.Errorf("the cancelled call: %+v, %v; want the cancellation, not a timeout", out, err)
		}
	})

	t.Run("a terminal record without its snapshot", func(t *testing.T) {
		data := e.docP("ef-no-snapshot", "a")
		record := e.seedRecord(e.p, "ef-no-snapshot", RecordSucceeded, data)
		e.exec(`DELETE FROM import_result_snapshots WHERE import_record_id = $1`, record)
		// Slots of earlier calls may be freed meanwhile: count only the
		// slots taken since the call began.
		var began time.Time
		if err := e.pool.QueryRow(e.ctx, `SELECT clock_timestamp()`).Scan(&began); err != nil {
			t.Fatal(err)
		}
		out, err := e.run(e.byBytes(data))
		if err == nil || !strings.Contains(err.Error(), "has no snapshot") || out.Kind != 0 || out.SnapshotID != uuid.Nil {
			t.Errorf("the record without a snapshot: %+v, %v; want the loss reported", out, err)
		}
		if n := countOf(t, e.pool, `SELECT count(*) FROM import_report_slots WHERE user_id = $1 AND created_at >= $2`,
			e.alice, began); n != 0 {
			t.Errorf("the failed call holds %d slots of its own, want none", n)
		}
	})

	t.Run("a used upload answers its record without a second read of its link", func(t *testing.T) {
		up, record := e.usedUpload("ef-used-once")
		var removed bool
		setSeam(t, &windowReadSeam, func(_ context.Context, read string) {
			// The link of a used upload is read once, by its pin: a call
			// that read it again would meet the record removed here.
			if read == "used by" && !removed {
				removed = true
				e.exec(`DELETE FROM imports WHERE id = $1`, record)
			}
		})
		out, err := e.run(e.byUpload(up))
		windowReadSeam = nil
		if err != nil || out.RecordID != record || removed {
			t.Errorf("the call by the used upload: %+v, %v (link read again: %v); want the repeat of record %s",
				out, err, removed, record)
		}
	})

	t.Run("a failed pin is answered for itself, not by a record of the upload", func(t *testing.T) {
		_, record := e.usedUpload("ef-pin-failed-other")
		up := e.projectUpload(e.docP("ef-pin-failed", "a"))
		wrong := sha256.Sum256([]byte("other"))
		var looked bool
		setSeam(t, &windowReadSeam, func(_ context.Context, read string) {
			// After a failed pin the call does not look for a record of
			// the upload: one that took it here would answer otherwise.
			if read == "used by" && !looked {
				looked = true
				e.exec(`UPDATE import_uploads SET state = 'used', import_record_id = $2 WHERE id = $1`, up, record)
			}
		})
		c := e.byUpload(up)
		c.ExpectedSha256 = &wrong
		out, err := e.run(c)
		windowReadSeam = nil
		if err != nil || out.Kind != OutcomeRejected || out.Code != errcode.Sha256Mismatch.String() || looked {
			t.Errorf("the call with a wrong sha256: %+v, %v (record looked up: %v); want the report of the mismatch",
				out, err, looked)
		}
	})

	t.Run("the record of a used upload removed between its reads", func(t *testing.T) {
		up, record := e.usedUpload("ef-record-gone")
		var once sync.Once
		setSeam(t, &windowReadSeam, func(_ context.Context, read string) {
			if read == "by used upload" {
				once.Do(func() { e.exec(`DELETE FROM imports WHERE id = $1`, record) })
			}
		})
		out, err := e.run(e.byUpload(up))
		windowReadSeam = nil
		if !errors.Is(err, ErrUploadNotFound) || out.Kind != 0 {
			t.Errorf("the call by the upload of a removed record: %+v, %v; want upload_not_found", out, err)
		}
		if n := e.records(e.p, "ef-record-gone"); n != 0 {
			t.Errorf("the call accepted %d records again", n)
		}
	})
}

// TestEntry_KeylessReports — a file that names no importId, or no project,
// is refused with the findings of its parse alone, stores an attempt with
// no key and keeps in its report the rows the parse read.
func TestEntry_KeylessReports(t *testing.T) {
	e := newTEnv(t)
	for _, tc := range []struct{ name, top string }{
		{name: "no importId", top: `"project":` + quote(e.p.String())},
		{name: "no project", top: `"importId":"ef-no-project"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := []byte(manifest(tc.top, []string{okItem("a"), okItem("b")}, nil))
			_, parsed := Parse(data)
			codes := make([]string, len(parsed))
			for i, d := range parsed {
				codes[i] = d.Code
			}
			out, err := e.run(e.byBytes(data))
			wantRejected(t, tc.name, out, err, errcode.ImportRejected.String())
			if want := ErrorCodes(codes); len(want) == 0 || !maps.Equal(out.ErrorCodes, want) {
				t.Errorf("the refusal has the findings %v, want those of the parse %v", out.ErrorCodes, want)
			}
			var keyed bool
			var items int
			if err := e.pool.QueryRow(context.Background(), `
SELECT project_id IS NOT NULL OR import_id IS NOT NULL, jsonb_array_length(report->'items')
  FROM import_attempts WHERE id = $1`, out.AttemptID).Scan(&keyed, &items); err != nil {
				t.Fatal(err)
			}
			if keyed || items != 2 {
				t.Errorf("the attempt is keyed %v with %d items in its report; want no key and the 2 items read", keyed, items)
			}
		})
	}
}

// TestEntry_ReportsKeepWarnings — the warnings of the precheck stay in the
// stored report of a refusal and of a valid dry run.
func TestEntry_ReportsKeepWarnings(t *testing.T) {
	e := newTEnv(t)
	same := `"externalRef":"EF-REF"`
	for _, tc := range []struct {
		name   string
		dry    bool
		items  []string
		errors int
	}{
		{name: "a refusal", items: []string{it("a", same), it("b", same), it("c", `"parent":"missing"`)}, errors: 1},
		{name: "a valid dry run", dry: true, items: []string{it("a", same), it("b", same)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := e.byBytes(tree("ef-warn-"+strings.ReplaceAll(tc.name, " ", "-"), e.p, "", tc.items, nil))
			c.DryRun = tc.dry
			out, err := e.run(c)
			if err != nil || out.AttemptID == uuid.Nil {
				t.Fatalf("the call: %+v, %v; want a stored report", out, err)
			}
			var warning string
			var errs int
			if err := e.pool.QueryRow(context.Background(), `
SELECT coalesce(report->'warnings'->0->>'code', ''), jsonb_array_length(report->'errors')
  FROM import_attempts WHERE id = $1`, out.AttemptID).Scan(&warning, &errs); err != nil {
				t.Fatal(err)
			}
			if warning != WarningExternalRefDuplicate || (errs > 0) != (tc.errors > 0) {
				t.Errorf("the report has the warning %q and %d errors; want %s and %d errors", warning, errs,
					WarningExternalRefDuplicate, tc.errors)
			}
		})
	}
}

// TestEntry_DryRunOfAPartialRecord — a dry run of the file of a partial
// record checks the units left; a failed read of its progress or of the
// live state of those units is the answer of the call, with no report.
func TestEntry_DryRunOfAPartialRecord(t *testing.T) {
	e := newPNEnv(t)
	for _, tc := range []struct {
		read   string
		tables []string
	}{
		{read: "progress", tables: []string{"import_items"}},
		{read: "remaining units", tables: []string{"projects"}},
	} {
		t.Run(tc.read, func(t *testing.T) {
			_, data, _, _ := e.partialRecord("ef-partial-"+strings.ReplaceAll(tc.read, " ", "-"), false)
			c := e.byBytes(data)
			c.DryRun = true
			slots := slotsOf(t, e.pool, e.alice)
			attempts := countOf(t, e.pool, `SELECT count(*) FROM import_attempts WHERE created_by = $1`, e.alice)
			out, err := failRead(t, e.pool, tc.read, tc.tables, func() (Outcome, error) { return e.answerIn(e.ctx, e.intake, c) })
			wantReadFailure(t, tc.read, out, err)
			if n := countOf(t, e.pool, `SELECT count(*) FROM import_attempts WHERE created_by = $1`, e.alice); n != attempts {
				t.Errorf("the failed dry run stored %d attempts", n-attempts)
			}
			if n := slotsOf(t, e.pool, e.alice); n != slots {
				t.Errorf("the failed dry run holds %d slots, want %d", n, slots)
			}
		})
	}
}

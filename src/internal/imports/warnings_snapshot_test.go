package imports

import (
	"context"
	"slices"
	"testing"
)

// TestSnapshot_FailedPassCarriesTheWarnings — INV-33: the warnings of the
// check that accepted a record are in the snapshot of a pass the janitor
// ends as failed, as they are in the snapshot of a pass that succeeds.
func TestSnapshot_FailedPassCarriesTheWarnings(t *testing.T) {
	e := newXEnv(t)
	ctx := context.Background()
	existing := e.issue(e.p, e.pPrefix, "w9e", "open")
	if _, err := e.pool.Exec(ctx, `UPDATE issues SET external_ref = 'EXT-W9' WHERE id = $1`, existing); err != nil {
		t.Fatal(err)
	}
	want := SnapshotDiagnostic{ReportDiagnostic: ReportDiagnostic{Code: WarningExternalRefDuplicate,
		Path: "items[0].externalRef", Key: "a", Reason: "an issue of the project has the same externalRef",
		Existing: []string{existing}}}
	check := func(t *testing.T, s Snapshot) {
		t.Helper()
		if len(s.Warnings) != 1 {
			t.Fatalf("the snapshot has warnings %+v, want the one of the check", s.Warnings)
		}
		w := s.Warnings[0]
		if w.Code != want.Code || w.Path != want.Path || w.Key != want.Key || w.Reason != want.Reason ||
			!slices.Equal(w.Existing, want.Existing) {
			t.Errorf("the warning is %+v, want %+v", w, want)
		}
	}

	t.Run("a pass the janitor ends", func(t *testing.T) {
		out := e.accept(tree("x9-failed", e.p, "", []string{it("a", `"externalRef":"EXT-W9"`)}, nil))
		if _, err := e.pool.Exec(ctx, `UPDATE import_leases SET expires_at = clock_timestamp() - interval '1 second'
		                                WHERE import_record_id = $1`, out.RecordID); err != nil {
			t.Fatal(err)
		}
		ended, err := JanitorPass(ctx, e.pool)
		if err != nil || !slices.Contains(ended, out.RecordID) {
			t.Fatalf("the janitor ended %v (%v)", ended, err)
		}
		s := e.lastSnapshot(out.RecordID)
		if s.State != ResultFailed {
			t.Fatalf("the snapshot is %s, want failed", s.State)
		}
		check(t, s)
	})

	t.Run("a pass that succeeds", func(t *testing.T) {
		out, res := e.execute(tree("x9-ok", e.p, "", []string{it("a", `"externalRef":"EXT-W9"`)}, nil))
		if res.State != ResultSucceeded {
			t.Fatalf("the import ended %+v", res)
		}
		check(t, e.lastSnapshot(out.RecordID))
	})
}

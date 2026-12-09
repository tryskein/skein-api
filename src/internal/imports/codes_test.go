package imports

import (
	"encoding/json"
	"testing"

	"skein-api/internal/errcode"
)

// servedCatalogue parses the bytes the listener serves as errors.json.
func servedCatalogue(t *testing.T) map[string]Entry {
	t.Helper()
	var doc struct {
		Codes []Entry `json:"codes"`
	}
	if err := json.Unmarshal(CatalogueJSON(), &doc); err != nil {
		t.Fatalf("served catalogue does not parse: %v", err)
	}
	if len(doc.Codes) == 0 {
		t.Fatal("served catalogue lists no codes")
	}
	out := make(map[string]Entry, len(doc.Codes))
	for _, e := range doc.Codes {
		if _, dup := out[e.Code]; dup {
			t.Errorf("served catalogue lists %q twice", e.Code)
		}
		out[e.Code] = e
	}
	return out
}

// TestCatalogue_MatchesErrcode — FR-010: every errcode code the import
// answers with is in the served catalogue with a class, retryable and an
// action, retryable equal to the transience of the code; every entry of the
// catalogue is such a code or a warning of the import.
func TestCatalogue_MatchesErrcode(t *testing.T) {
	served := servedCatalogue(t)
	classes := map[string]bool{
		"input": true, "format": true, "semantic": true,
		"conflict": true, "execution": true, "warning": true,
	}

	set := Codes()
	if len(set) == 0 {
		t.Fatal("the import answers with no code")
	}
	inSet := make(map[string]bool, len(set))
	for _, c := range set {
		name := c.String()
		inSet[name] = true
		if reg, ok := errcode.Lookup(name); !ok || reg != c {
			t.Errorf("code %q of the import is not the errcode code of that name", name)
		}
		e, ok := served[name]
		if !ok {
			t.Errorf("code %q of the import is missing from the catalogue", name)
			continue
		}
		if !classes[e.Class] || e.Class == "warning" {
			t.Errorf("catalogue entry %q: class %q, want an error class", name, e.Class)
		}
		if e.Action == "" {
			t.Errorf("catalogue entry %q has no action", name)
		}
		if e.Retryable != c.Transient() {
			t.Errorf("catalogue entry %q: retryable=%t, errcode transient=%t", name, e.Retryable, c.Transient())
		}
	}

	for name, e := range served {
		if inSet[name] {
			continue
		}
		if e.Class != "warning" {
			t.Errorf("catalogue entry %q (class %q) is not a code the import answers with", name, e.Class)
			continue
		}
		if _, isCode := errcode.Lookup(name); isCode {
			t.Errorf("warning %q is an errcode code", name)
		}
		if e.Action == "" {
			t.Errorf("catalogue entry %q has no action", name)
		}
	}
}

// TestCatalogue_SpecCodes — the codes the specification names for the import,
// each with the class of finding it names (warning or error) and, where it
// says so, retryable. The reference is the specification, not the code: a
// code dropped from both the catalogue and errcode turns this red.
func TestCatalogue_SpecCodes(t *testing.T) {
	served := servedCatalogue(t)
	type want struct {
		warning   bool
		retryable *bool
	}
	yes := true
	err := want{}
	cases := map[string]want{
		"dry_run_requires_file": err, "upload_not_found": err, "upload_missing": err,
		"upload_snapshot_gone": err, "upload_size_mismatch": err, "upload_project_mismatch": err,
		"upload_limit_exceeded": err, "import_too_large": err, "import_rate_limited": err,
		"sha256_mismatch": err, "project_mismatch": err, "import_not_found": err,
		"result_not_found": err, "attachment_import_pending": err,
		"schema_unsupported": err, "unknown_field": err, "duplicate_json_field": err,
		"parent_cycle": err, "unit_order_cycle": err, "gate_not_allowed": err,
		"dependency_self_reference": err, "duplicate_edge": err, "close_target_conflict": err,
		"id_not_allowed": err, "id_required": err, "id_taken": err, "parent_closed": err,
		"nested_standing_forbidden": err, "blocker_target_standing": err,
		"attachment_limit_exceeded": err, "import_rejected": err,
		"import_in_progress":      {retryable: &yes},
		"import_id_conflict":      err,
		"import_options_conflict": err,
		"import_failed":           err,
		"import_timeout":          err,
		"import_precheck_timeout": {retryable: &yes},
		"import_grant_revoked":    err, "storage_quota_exceeded": err,
		"target_deleted": err, "link_changed_after_import": err,
		"result_unavailable":     {retryable: &yes},
		"dup_check_degraded":     {warning: true},
		"external_ref_duplicate": {warning: true},
	}
	for code, w := range cases {
		e, ok := served[code]
		if !ok {
			t.Errorf("code %q named by the specification is missing from the catalogue", code)
			continue
		}
		if got := e.Class == "warning"; got != w.warning {
			t.Errorf("code %q: warning=%t, the specification says %t", code, got, w.warning)
		}
		if w.retryable != nil && e.Retryable != *w.retryable {
			t.Errorf("code %q: retryable=%t, the specification says %t", code, e.Retryable, *w.retryable)
		}
	}
}

// TestMustCoverCatalogue — FR-010, the validator alone: it does not panic on
// the codes of the import and panics while a code outside the catalogue is in
// the set.
func TestMustCoverCatalogue(t *testing.T) {
	panics := func() (p bool) {
		defer func() { p = recover() != nil }()
		MustCoverCatalogue()
		return false
	}

	if panics() {
		t.Fatal("MustCoverCatalogue panics on the codes of the import")
	}

	// reminder_not_found is a code of errcode the import never answers with.
	if _, inCatalogue := servedCatalogue(t)[errcode.ReminderNotFound.String()]; inCatalogue {
		t.Fatal("the probe code is in the catalogue; pick a code outside it")
	}
	restore := WithCodeOutsideCatalogue(errcode.ReminderNotFound)
	if !panics() {
		t.Error("MustCoverCatalogue does not panic with a code outside the catalogue")
	}
	restore()

	if panics() {
		t.Error("MustCoverCatalogue panics after the code outside the catalogue was removed")
	}
}

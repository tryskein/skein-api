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

// TestCatalogue_SpecCodes — FR-010: the codes the specification names for the
// import, each in the served catalogue with retryable present in the JSON,
// the class of finding the specification or the catalogue definition gives
// and, where the specification says so, retryable. The reference is the
// specification, not the code: a code dropped from both the catalogue and
// errcode turns this red.
func TestCatalogue_SpecCodes(t *testing.T) {
	served := servedCatalogue(t)
	type want struct {
		class     string // empty: any error class
		retryable *bool
	}
	yes := true
	err := want{}
	warning := want{class: ClassWarning}
	cases := map[string]want{
		// Codes of the import.
		"dry_run_requires_file": err, "upload_not_found": err, "upload_missing": err,
		"upload_snapshot_gone": err, "upload_size_mismatch": err, "upload_project_mismatch": err,
		"upload_limit_exceeded": err, "import_too_large": err,
		"sha256_mismatch": err, "project_mismatch": err, "import_not_found": err,
		"result_not_found": err, "attachment_import_pending": err,
		"schema_unsupported": err, "unknown_field": err, "duplicate_json_field": err, "invalid_json": err, "duplicate_key": err, "unknown_key": err,
		"parent_cycle": err, "unit_order_cycle": err, "gate_not_allowed": err,
		"dependency_self_reference": err, "duplicate_edge": err, "close_target_conflict": err,
		"id_not_allowed": err, "id_required": err, "import_rejected": err,
		"import_id_conflict": err, "import_options_conflict": err,
		"import_timeout": err, "import_grant_revoked": err,
		"target_deleted": err, "link_changed_after_import": err,
		// "retryable" in the specification: the hourly limit (with
		// retryAfter), another file of the importId still running, a failed
		// import, the unavailable snapshot store.
		"import_rate_limited": {retryable: &yes},
		"import_in_progress":  {retryable: &yes},
		"import_failed":       {class: ClassExecution, retryable: &yes},
		"result_unavailable":  {retryable: &yes},
		// Refusals before a record or a pass is accepted: class input.
		"import_precheck_timeout": {class: ClassInput, retryable: &yes},
		"storage_quota_exceeded":  {class: ClassInput, retryable: &yes},
		// The body of a REST call that did not arrive within its read
		// limit: refused before anything is read into the import.
		"request_body_timeout":    {class: ClassInput, retryable: &yes},
		"import_admission_closed": {class: ClassInput},
		// Reused codes the import answers with.
		"validation_error": err, "project_not_found": err, "insufficient_scope": err,
		"forbidden": err, "parent_not_found": err, "issue_not_found": err,
		"id_taken": err, "parent_closed": err, "nested_standing_forbidden": err,
		"blocker_target_standing": err, "dependency_cycle": err,
		"close_outcome_link_required": err, "assignee_not_allowed": err,
		"components_wrong_project": err, "attachment_limit_exceeded": err,
		// Warnings.
		"dup_check_degraded":     warning,
		"external_ref_duplicate": warning,
		"possible_duplicate":     warning,
	}
	raw := rawCatalogue(t)
	for code, w := range cases {
		e, ok := served[code]
		if !ok {
			t.Errorf("code %q named by the specification is missing from the catalogue", code)
			continue
		}
		if _, has := raw[code]["retryable"]; !has {
			t.Errorf("code %q: the served entry has no retryable field", code)
		}
		switch {
		case w.class != "" && e.Class != w.class:
			t.Errorf("code %q: class %q, want %q", code, e.Class, w.class)
		case w.class == "" && e.Class == ClassWarning:
			t.Errorf("code %q: class warning, want an error class", code)
		}
		if w.retryable != nil && e.Retryable != *w.retryable {
			t.Errorf("code %q: retryable=%t, the specification says %t", code, e.Retryable, *w.retryable)
		}
	}
}

// rawCatalogue is the served catalogue as raw fields per code, to tell a
// field set to false from a missing one.
func rawCatalogue(t *testing.T) map[string]map[string]json.RawMessage {
	t.Helper()
	var doc struct {
		Codes []map[string]json.RawMessage `json:"codes"`
	}
	if err := json.Unmarshal(CatalogueJSON(), &doc); err != nil {
		t.Fatalf("served catalogue does not parse: %v", err)
	}
	out := make(map[string]map[string]json.RawMessage, len(doc.Codes))
	for _, e := range doc.Codes {
		var code string
		if err := json.Unmarshal(e["code"], &code); err != nil {
			t.Fatalf("catalogue entry without a code: %v", err)
		}
		out[code] = e
	}
	return out
}

// TestMustCoverCatalogue — FR-010: the validator accepts the shipped
// catalogue with the codes of the import, and refuses a set holding a code
// the catalogue does not list.
func TestMustCoverCatalogue(t *testing.T) {
	func() {
		defer func() {
			if p := recover(); p != nil {
				t.Fatalf("MustCoverCatalogue panics on the shipped catalogue: %v", p)
			}
		}()
		MustCoverCatalogue()
	}()

	// reminder_not_found is a code of errcode the import never answers with.
	if _, inCatalogue := servedCatalogue(t)[errcode.ReminderNotFound.String()]; inCatalogue {
		t.Fatal("the probe code is in the catalogue; pick a code outside it")
	}
	set := append(Codes(), errcode.ReminderNotFound)
	if err := checkCatalogue(Catalogue(), set, Warnings()); err == nil {
		t.Error("checkCatalogue accepts a code outside the catalogue")
	}
}

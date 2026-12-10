package main

// import_budget_integ_test.go — matrix row 126 (SC-009, FR-016): the context
// budgets of skein_import on the production registration (mcpRegisterToolsFn
// behind the agent listener), at the final limits and the largest inputs of
// FR-016. A response is the compact text content of the CallToolResult the
// client receives. The agent listener's address is measured as 40
// characters: every occurrence of the stand's address is counted at that
// length. The measurement harness (TestMeasureToolResponses) prints the same
// rows.

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"testing"
	"unicode/utf8"

	"skein-api/internal/imports"
	"skein-api/internal/testsupport"
)

const (
	// budgetAddressLen is the length of SKEIN_AGENT_PUBLIC_URL the budgets
	// of FR-016 are stated for.
	budgetAddressLen = 40
	// budgetTokenPathLen, budgetHelperPathLen, budgetManifestPathLen and
	// budgetResultPathLen are the lengths of the paths in the print profile
	// of FR-016.
	budgetTokenPathLen    = 40
	budgetHelperPathLen   = 40
	budgetManifestPathLen = 60
	budgetResultPathLen   = 60
	// budgetPartial is the budget of the answer partial (FR-016); the
	// answer succeeded keeps 650.
	budgetPartial = 900
)

// importBudgetRow is one measured object: its label, its text at the
// budget's address length, and its budget in bytes.
type importBudgetRow struct {
	label  string
	text   string
	budget int
	// part marks a figure that is not one tool response (the tools/list
	// entry, a part of the print profile).
	part bool
}

// budgetKey is the i-th key of the largest size: 100 characters of two
// bytes and more each.
func budgetKey(i int) string {
	return strings.Repeat("ключ", 24) + fmt.Sprintf("%04d", i)
}

// budgetImportID is an importId of 64 characters for label.
func budgetImportID(label string) string {
	return label + strings.Repeat("0", 64-len(label))
}

// importBudgetRows runs every scenario of FR-016 on a production stand and
// returns its rows, in the order the budgets list them.
func importBudgetRows(t *testing.T) []importBudgetRow {
	t.Helper()
	s := newImportStack(t)
	addr40 := "http://" + strings.Repeat("a", budgetAddressLen-len("http://"))
	at40 := func(text string) string { return strings.ReplaceAll(text, s.agent.URL, addr40) }
	var rows []importBudgetRow
	add := func(label, text string, budget int, part bool) {
		rows = append(rows, importBudgetRow{label: label, text: at40(text), budget: budget, part: part})
	}
	answer := func(label string, args map[string]any, state string) toolResult {
		t.Helper()
		res := s.tool(args)
		if state != "" {
			if a := decodeAnswer(t, res); res.isError || a.State != state {
				t.Fatalf("%s: answered %s, want %s", label, res.text, state)
			}
		}
		return res
	}

	// The tools/list entry of skein_import, as the client receives it.
	_, list, err := s.rpc(context.Background(), "tools/list", map[string]any{})
	if err != nil {
		t.Fatalf("tools/list: %v", err)
	}
	var tools struct {
		Result struct {
			Tools []json.RawMessage `json:"tools"`
		} `json:"result"`
	}
	raw, _ := json.Marshal(list)
	if err := json.Unmarshal(raw, &tools); err != nil {
		t.Fatal(err)
	}
	entries := 0
	for _, tool := range tools.Result.Tools {
		var named struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal(tool, &named); err != nil {
			t.Fatalf("a tools/list entry does not decode: %v", err)
		}
		if named.Name == "skein_import" {
			entries++
			add("tools_list_entry", string(tool), 3000, true)
		}
	}
	if entries != 1 {
		t.Fatalf("tools/list has %d entries of skein_import, want exactly 1: its budget would go unchecked", entries)
	}

	// The permission: the longest filename and the largest file.
	permitArgs := map[string]any{"action": "permit", "project": s.project.String(),
		"filename":  strings.Repeat("p", imports.UploadFilenameMaxLength-len(".json")) + ".json",
		"sizeBytes": float64(imports.MaxManifestBytes)}
	permitRes := s.tool(permitArgs)
	if permitRes.isError {
		t.Fatalf("permit: %s", permitRes.text)
	}
	add("permit", permitRes.text, 450, false)
	var permit importPermit
	if err := json.Unmarshal([]byte(permitRes.text), &permit); err != nil {
		t.Fatal(err)
	}

	// The success: every edge type in the summary, keys of the largest
	// size, an importId of 64 characters.
	k := func(i int) string { return budgetKey(i) }
	okID := budgetImportID("budget-ok")
	okData := s.manifest(okID, []string{
		fmt.Sprintf(`{"key":%q,"type":"epic","title":"Epic"}`, k(0)),
		fmt.Sprintf(`{"key":%q,"parent":%q,"type":"feature","title":"Feature"}`, k(1), k(0)),
		fmt.Sprintf(`{"key":%q,"parent":%q,"type":"task","title":"Validate"}`, k(2), k(1)),
		fmt.Sprintf(`{"key":%q,"parent":%q,"type":"task","title":"Pay"}`, k(3), k(1)),
		fmt.Sprintf(`{"key":%q,"parent":%q,"type":"task","title":"Old","status":"closed","closeOutcome":"superseded","closedReason":"replaced","closeTarget":%q}`, k(4), k(0), k(1)),
		fmt.Sprintf(`{"key":%q,"parent":%q,"type":"task","title":"Twin","status":"closed","closeOutcome":"duplicate","closedReason":"same","closeTarget":%q}`, k(5), k(0), k(2)),
		fmt.Sprintf(`{"key":%q,"parent":%q,"type":"chore","title":"Roll out"}`, k(6), k(0)),
		fmt.Sprintf(`{"key":%q,"parent":%q,"type":"task","title":"Follow up"}`, k(7), k(0)),
	}, []string{
		fmt.Sprintf(`{"from":%q,"to":%q,"type":"blocks"}`, k(3), k(2)),
		fmt.Sprintf(`{"from":%q,"to":%q,"type":"waits-for","gate":"all-children"}`, k(6), k(1)),
		fmt.Sprintf(`{"from":%q,"to":%q,"type":"related"}`, k(7), k(2)),
		fmt.Sprintf(`{"from":%q,"to":%q,"type":"discovered-from"}`, k(7), k(3)),
	})
	importArgs := s.importArgs(s.upload(okData), map[string]any{"kind": "autonomous"})
	okRes := answer("success", importArgs, imports.ResultSucceeded)
	add("success", okRes.text, 650, false)
	var ok importAnswer
	if err := json.Unmarshal([]byte(okRes.text), &ok); err != nil {
		t.Fatal(err)
	}

	// The repeat of the finished import, without a file: a separate result.
	add("repeat", answer("repeat", map[string]any{"action": "import", "project": s.project.String(),
		"importId": okID}, imports.ResultSucceeded).text, 650, false)

	// partial with link_changed_after_import: a per-node pass leaves a unit
	// failed (its waits-for target turns standing when the first unit
	// inserts its root), people remove an edge the pass wrote, and the
	// continuation reports the changed link.
	pnID := budgetImportID("budget-pn")
	target := testsupport.SeedIssue(t, s.pool, s.project, s.user, fmt.Sprintf("%s-%d", s.prefix, 7300), "target", "open", 2)
	budgetHook(t, s, "pn", "Root "+pnID, target)
	// Every edge type of the summary: the closed items k(4) and k(5) add
	// the supersedes and duplicates links of their close targets.
	pnUpload := s.upload(s.manifest(pnID, []string{
		fmt.Sprintf(`{"key":%q,"type":"task","title":%q}`, k(0), "Root "+pnID),
		fmt.Sprintf(`{"key":%q,"type":"task","title":"Other"}`, k(1)),
		fmt.Sprintf(`{"key":%q,"parent":%q,"type":"task","title":"Child"}`, k(2), k(0)),
		fmt.Sprintf(`{"key":%q,"type":"task","title":"Extra"}`, k(3)),
		fmt.Sprintf(`{"key":%q,"type":"task","title":"Old","status":"closed","closeOutcome":"superseded","closedReason":"replaced","closeTarget":%q}`, k(4), k(3)),
		fmt.Sprintf(`{"key":%q,"type":"task","title":"Twin","status":"closed","closeOutcome":"duplicate","closedReason":"same","closeTarget":%q}`, k(5), k(3)),
	}, []string{
		fmt.Sprintf(`{"from":%q,"to":%q,"type":"related"}`, k(1), k(0)),
		fmt.Sprintf(`{"from":%q,"toId":%q,"type":"waits-for"}`, k(2), target),
		fmt.Sprintf(`{"from":%q,"to":%q,"type":"blocks"}`, k(3), k(1)),
		fmt.Sprintf(`{"from":%q,"to":%q,"type":"discovered-from"}`, k(3), k(1)),
	}))
	pnArgs := s.importArgs(pnUpload, map[string]any{"atomic": imports.AtomicPerNode, "kind": "autonomous"})
	first := decodeAnswer(t, answer("per-node first pass", pnArgs, imports.ResultPartial))
	ids := map[string]string{}
	for _, it := range s.result(first.ResultURL, first.ResultToken).Items {
		ids[it.Key] = it.ID
	}
	if _, err := s.pool.Exec(context.Background(), `DELETE FROM dependencies WHERE from_id = $1 AND to_id = $2 AND type = 'related'`,
		ids[k(1)], ids[k(0)]); err != nil {
		t.Fatal(err)
	}
	if _, err := s.pool.Exec(context.Background(), `UPDATE issues SET status = 'open' WHERE id = $1`, target); err != nil {
		t.Fatal(err)
	}
	pnRes := answer("partial with a changed link", pnArgs, imports.ResultPartial)
	if a := decodeAnswer(t, pnRes); a.ErrorCodes["link_changed_after_import"] != 1 {
		t.Fatalf("the continuation answered %s, want link_changed_after_import", pnRes.text)
	}
	add("partial_link_changed", pnRes.text, budgetPartial, false)

	// The worst partial: the findings of the last pass extended to the ten
	// longest codes of the catalogue plus one more (summed under other),
	// each code more frequent than the findings the pass itself made, so
	// that the answer names exactly those ten. The answer is the one a
	// repeat renders from the stored snapshot, on the wire.
	worst := longestCodes(imports.MaxErrorCodes + 1)
	extendLastSnapshot(t, s, pnID, worstFindings(k))
	worstRes := answer("the worst partial", map[string]any{"action": "import", "project": s.project.String(),
		"importId": pnID}, imports.ResultPartial)
	assertWorstPartial(t, worstRes.text, worst)
	add("partial_worst", worstRes.text, budgetPartial, false)

	// Refusals with a report: one finding; the worst precheck, eleven
	// different codes, the longest of the graph check among them, on keys
	// of the largest size; the same with 189 more findings (200 in all).
	orphan := func(i int) string {
		return fmt.Sprintf(`{"key":%q,"parent":%q,"type":"task","title":"Orphan"}`, k(i), budgetKey(9000+i))
	}
	worstItems := []string{
		fmt.Sprintf(`{"key":%q,"type":"task","title":"A"}`, k(0)),
		fmt.Sprintf(`{"key":%q,"type":"task","title":"B","status":"closed","closeOutcome":"superseded","closedReason":"r"}`, k(1)),
		fmt.Sprintf(`{"key":%q,"type":"task","title":"C","status":"closed","closeOutcome":"duplicate","closedReason":"r","closeTarget":%q}`, k(2), k(2)),
		fmt.Sprintf(`{"key":%q,"type":"task","title":"D","status":"standing"}`, k(3)),
		fmt.Sprintf(`{"key":%q,"parent":%q,"type":"task","title":"E","status":"standing"}`, k(4), k(3)),
		fmt.Sprintf(`{"key":%q,"type":"task","title":"F","status":"closed","closeOutcome":"done","closedReason":"r","closeTarget":%q}`, k(5), k(0)),
		fmt.Sprintf(`{"key":%q,"type":"task","title":"G","id":"X-1"}`, k(6)),
		orphan(7),
		fmt.Sprintf(`{"key":%q,"type":"task","title":"I"}`, k(8)),
		fmt.Sprintf(`{"key":%q,"type":"task","title":"J"}`, k(9)),
		fmt.Sprintf(`{"key":%q,"parent":%q,"type":"task","title":"K"}`, k(10), k(11)),
		fmt.Sprintf(`{"key":%q,"parent":%q,"type":"task","title":"L"}`, k(11), k(10)),
	}
	worstEdges := []string{
		fmt.Sprintf(`{"from":%q,"to":%q,"type":"blocks"}`, k(0), k(3)),
		fmt.Sprintf(`{"from":%q,"to":%q,"type":"related"}`, k(0), k(0)),
		fmt.Sprintf(`{"from":%q,"to":%q,"type":"related"}`, k(0), k(1)),
		fmt.Sprintf(`{"from":%q,"to":%q,"type":"related"}`, k(0), k(1)),
		fmt.Sprintf(`{"from":%q,"to":%q,"type":"blocks","gate":"all-children"}`, k(0), k(9)),
		fmt.Sprintf(`{"from":%q,"to":%q,"type":"blocks"}`, k(8), k(9)),
		fmt.Sprintf(`{"from":%q,"to":%q,"type":"blocks"}`, k(9), k(8)),
	}
	worstCodes := []string{"close_outcome_link_required", "dependency_self_reference", "nested_standing_forbidden",
		"close_target_conflict", "id_not_allowed", "unknown_key", "blocker_target_standing", "duplicate_edge",
		"gate_not_allowed", "dependency_cycle", "parent_cycle"}
	refusals := []struct {
		label string
		items []string
		edges []string
		min   int
		named []string
		other bool
	}{
		{"refusal_1", []string{orphan(0)}, nil, 1, []string{"unknown_key"}, false},
		// Which ten of the eleven codes are named depends on their counts
		// and the order of the findings; each one is asserted by the count.
		{"refusal_worst", worstItems, worstEdges, len(worstCodes), nil, true},
		{"refusal_200", append(append([]string{}, worstItems...), func() []string {
			more := make([]string, 0, 200-len(worstCodes))
			for i := len(worstItems); len(more) < 200-len(worstCodes); i++ {
				more = append(more, orphan(i))
			}
			return more
		}()...), worstEdges, 200, []string{"unknown_key"}, true},
	}
	for _, r := range refusals {
		id := budgetImportID("budget-" + strings.ReplaceAll(r.label, "_", "-"))
		res := s.tool(s.importArgs(s.upload(s.manifest(id, r.items, r.edges)), map[string]any{"kind": "autonomous"}))
		if !res.isError {
			t.Fatalf("%s: answered %s, want a refusal", r.label, res.text)
		}
		assertRefusal(t, r.label, res.text, "import_rejected", r.min, r.named, r.other, false)
		add(r.label, res.text, 2000, false)
	}

	// A refusal without a report: the project of the permission is unknown.
	noReport := s.tool(map[string]any{"action": "permit", "project": "no-such-project-" + strings.Repeat("z", 48),
		"filename": "m.json", "sizeBytes": float64(100)})
	var bare struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal([]byte(noReport.text), &bare); err != nil || !noReport.isError || bare.Error != "project_not_found" {
		t.Fatalf("refusal without a report: answered %s, want project_not_found", noReport.text)
	}
	add("refusal_no_report", noReport.text, 2000, false)

	// import_failed with retryable: a per-node import whose only unit is
	// refused when it writes (the insert of its item turns the target of its
	// waits-for edge standing), so no pass commits a unit; its findings are
	// then extended to the worst set and the repeat answers on the wire.
	failID := budgetImportID("budget-failed")
	failTarget := testsupport.SeedIssue(t, s.pool, s.project, s.user, fmt.Sprintf("%s-%d", s.prefix, 7400), "target", "open", 2)
	budgetHook(t, s, "fail", "Root "+failID, failTarget)
	failArgs := s.importArgs(s.upload(s.manifest(failID, []string{
		fmt.Sprintf(`{"key":%q,"type":"task","title":%q}`, k(0), "Root "+failID),
	}, []string{
		fmt.Sprintf(`{"from":%q,"toId":%q,"type":"waits-for"}`, k(0), failTarget),
	})), map[string]any{"atomic": imports.AtomicPerNode, "kind": "autonomous"})
	if res := s.tool(failArgs); !res.isError {
		t.Fatalf("the failing import answered %s, want import_failed", res.text)
	}
	extendLastSnapshot(t, s, failID, worstFindings(k))
	failed := s.tool(map[string]any{"action": "import", "project": s.project.String(), "importId": failID})
	if !failed.isError {
		t.Fatalf("the repeat of the failed import answered %s, want import_failed", failed.text)
	}
	assertRefusal(t, "import_failed", failed.text, "import_failed", 2*(imports.MaxErrorCodes+1),
		longestCodes(imports.MaxErrorCodes), true, true)
	add("import_failed_worst", failed.text, 2000, false)

	// «In progress»: the import waits for the locked parent past W.
	s.useWindowClock()
	runID := budgetImportID("budget-running")
	runUpload := s.upload(s.manifest(runID, []string{importItem("a", "")}, nil))
	_, release := s.lockParent()
	done := make(chan toolResult, 1)
	go func() { done <- s.tool(s.importArgs(runUpload, map[string]any{"kind": "autonomous"})) }()
	s.waitBlocked(runID)
	s.clock.fire()
	running := <-done
	release()
	if a := decodeAnswer(t, running); running.isError || a.State != imports.RecordRunning {
		t.Fatalf("running: answered %s", running.text)
	}
	add("running", running.text, 150, false)

	// The print of the path of US-1 (FR-016), part by part: what the model
	// writes, built of the largest values; the budget is on their sum.
	compact := func(v any) string {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	path := func(n int) string { return "/" + strings.Repeat("t", n-1) }
	parts := []struct{ label, text string }{
		{"print.permit_args", compact(permitArgs)},
		{"print.import_args", compact(map[string]any{"action": "import", "uploadId": permit.UploadID, "kind": "autonomous"})},
		{"print.upload_token_file", path(budgetTokenPathLen) + permit.Token},
		// The result token goes into a file as the whole header line, so
		// that curl reads it with -H @file and it never enters an argv.
		{"print.result_header_file", path(budgetTokenPathLen) + imports.TokenHeader + ": " + ok.ResultToken},
		// The command of the tool description: python3 <helper>
		// <descriptorUrl> <tokenFile> <manifest>.
		{"print.upload_command", strings.Join([]string{"python3", path(budgetHelperPathLen), permit.DescriptorURL,
			path(budgetTokenPathLen), path(budgetManifestPathLen)}, " ")},
		// The download of the result file: the header line read by curl
		// from its file, never expanded into the command line.
		{"print.download_command", fmt.Sprintf(`curl -sf -H @%s -o %s %s`,
			path(budgetTokenPathLen), path(budgetResultPathLen), ok.ResultURL)},
	}
	var sum strings.Builder
	for _, p := range parts {
		// Tokens go through files and headers, never an argv.
		if strings.HasSuffix(p.label, "_command") &&
			(strings.Contains(p.text, permit.Token) || strings.Contains(p.text, ok.ResultToken)) {
			t.Fatalf("%s carries a token in its command line: %s", p.label, p.text)
		}
		add(p.label, p.text, 0, true)
		sum.WriteString(at40(p.text))
	}
	add("print.us1_total", sum.String(), 990, true)
	return rows
}

// longestCodes is the n longest codes of the catalogue of the import, a
// tie going to the code that sorts first.
func longestCodes(n int) []string {
	var all []string
	for _, c := range imports.Codes() {
		all = append(all, c.String())
	}
	sort.Slice(all, func(i, j int) bool {
		if len(all[i]) != len(all[j]) {
			return len(all[i]) > len(all[j])
		}
		return all[i] < all[j]
	})
	return all[:n]
}

// assertWorstPartial checks on the wire that the answer partial carries
// every field of its form, in order, every edge type in its summary, and
// errorCodes naming the first ten of worst plus other.
func assertWorstPartial(t *testing.T, text string, worst []string) {
	t.Helper()
	keys := jsonKeys(t, text)
	want := []string{"state", "importId", "summary", "sha256", "warnings", "errorCodes",
		"resultUrl", "resultToken", "resultExpiresAt"}
	if strings.Join(keys, ",") != strings.Join(want, ",") {
		t.Errorf("the worst partial has the fields %v, want %v", keys, want)
	}
	var a struct {
		Summary struct {
			Edges map[string]int `json:"edges"`
		} `json:"summary"`
		ErrorCodes map[string]int `json:"errorCodes"`
	}
	if err := json.Unmarshal([]byte(text), &a); err != nil {
		t.Fatal(err)
	}
	for _, typ := range []string{"blocks", "waits-for", "related", "discovered-from", "supersedes", "duplicates"} {
		if a.Summary.Edges[typ] == 0 {
			t.Errorf("the summary of the worst partial has no %s edge: %s", typ, text)
		}
	}
	if len(a.ErrorCodes) != imports.MaxErrorCodes+1 || a.ErrorCodes[imports.ErrorCodesOther] == 0 {
		t.Errorf("errorCodes of the worst partial = %v, want %d codes and %s", a.ErrorCodes,
			imports.MaxErrorCodes, imports.ErrorCodesOther)
	}
	for _, code := range worst[:imports.MaxErrorCodes] {
		if a.ErrorCodes[code] == 0 {
			t.Errorf("errorCodes of the worst partial does not name %s: %v", code, a.ErrorCodes)
		}
	}
	if a.ErrorCodes["link_changed_after_import"] == 0 {
		t.Errorf("errorCodes of the worst partial lost link_changed_after_import: %v", a.ErrorCodes)
	}
}

// worstFindings is the set of findings of the largest answer: two of each
// of the eleven longest codes of the catalogue, on keys of the largest
// size, so that errorCodes names the ten longest and sums the last under
// other however the findings of the pass itself rank.
func worstFindings(k func(int) string) []imports.SnapshotDiagnostic {
	var out []imports.SnapshotDiagnostic
	for i, code := range longestCodes(imports.MaxErrorCodes + 1) {
		for range 2 {
			out = append(out, imports.SnapshotDiagnostic{ReportDiagnostic: imports.ReportDiagnostic{
				Code: code, Path: fmt.Sprintf("items[%d]", i%6), Key: k(i % 6), Reason: "budget"}})
		}
	}
	return out
}

// extendLastSnapshot appends extra to the findings of the last snapshot of
// the import importID: what a repeat renders and answers with.
func extendLastSnapshot(t *testing.T, s *importStack, importID string, extra []imports.SnapshotDiagnostic) {
	t.Helper()
	raw, err := json.Marshal(extra)
	if err != nil {
		t.Fatal(err)
	}
	tag, err := s.pool.Exec(context.Background(), `
UPDATE import_result_snapshots r
   SET document = jsonb_set(r.document, '{errors}', r.document->'errors' || $3::jsonb)
  FROM imports i
 WHERE i.id = r.import_record_id AND i.project_id = $1 AND i.import_id = $2
   AND r.pass_no = (SELECT max(pass_no) FROM import_result_snapshots WHERE import_record_id = i.id)`,
		s.project, importID, string(raw))
	if err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("extending the findings of the last snapshot of %s: %v (%d rows)", importID, err, tag.RowsAffected())
	}
}

// assertRefusal checks on the wire the form of a refusal with a report:
// its fields in order, its code, errorCount at least least, errorCodes with
// at most ten codes plus other summing to errorCount, naming every code of
// named and carrying other when other is set, at most five brief findings
// each within its size and marked truncated when its key was cut, and
// retryable exactly on import_failed.
func assertRefusal(t *testing.T, label, text, code string, least int, named []string, other, retryable bool) {
	t.Helper()
	keys := jsonKeys(t, text)
	order := []string{"error", "message", "importId", "errorCount", "errorCodes", "errors",
		"resultUrl", "resultToken", "resultExpiresAt"}
	if retryable {
		order = append(order, "retryable")
	}
	if strings.Join(keys, ",") != strings.Join(order, ",") {
		t.Errorf("%s has the fields %v, want %v", label, keys, order)
	}
	var a struct {
		Error      string                    `json:"error"`
		ErrorCount int                       `json:"errorCount"`
		ErrorCodes map[string]int            `json:"errorCodes"`
		Errors     []imports.BriefDiagnostic `json:"errors"`
		Retryable  *bool                     `json:"retryable"`
	}
	if err := json.Unmarshal([]byte(text), &a); err != nil {
		t.Fatalf("%s: %v", label, err)
	}
	if a.Error != code || a.ErrorCount < least {
		t.Errorf("%s: error %s with %d findings, want %s with at least %d", label, a.Error, a.ErrorCount, code, least)
	}
	if len(a.ErrorCodes) > imports.MaxErrorCodes+1 {
		t.Errorf("%s names %d codes: %v", label, len(a.ErrorCodes), a.ErrorCodes)
	}
	total := 0
	for _, n := range a.ErrorCodes {
		total += n
	}
	if total != a.ErrorCount {
		t.Errorf("%s: errorCodes %v sum to %d, errorCount is %d", label, a.ErrorCodes, total, a.ErrorCount)
	}
	for _, c := range named {
		if a.ErrorCodes[c] == 0 {
			t.Errorf("%s: errorCodes %v does not name %s", label, a.ErrorCodes, c)
		}
	}
	if other && (a.ErrorCodes[imports.ErrorCodesOther] == 0 || len(a.ErrorCodes) != imports.MaxErrorCodes+1) {
		t.Errorf("%s: errorCodes %v, want %d codes and %s", label, a.ErrorCodes, imports.MaxErrorCodes,
			imports.ErrorCodesOther)
	}
	if len(a.Errors) != min(a.ErrorCount, imports.MaxResponseDiagnostics) {
		t.Errorf("%s carries %d findings of %d, want %d", label, len(a.Errors), a.ErrorCount,
			min(a.ErrorCount, imports.MaxResponseDiagnostics))
	}
	for i, d := range a.Errors {
		b, err := json.Marshal(d)
		if err != nil {
			t.Fatal(err)
		}
		if len(b) > imports.MaxBriefBytes {
			t.Errorf("%s: finding %d is %d bytes, over %d", label, i, len(b), imports.MaxBriefBytes)
		}
		if d.Key != "" && !isBudgetKey(d.Key) && !d.Truncated {
			t.Errorf("%s: finding %d has a cut key %q without truncated", label, i, d.Key)
		}
	}
	if (a.Retryable != nil) != retryable {
		t.Errorf("%s: retryable present %t, want %t", label, a.Retryable != nil, retryable)
	}
}

// isBudgetKey reports whether key is a whole key of budgetKey.
func isBudgetKey(key string) bool {
	return len(key) == len(budgetKey(0)) && strings.HasPrefix(key, strings.Repeat("ключ", 24))
}

func min(a, b int) int { return min(a, b) }

// jsonKeys is the top-level keys of the JSON object text, in order.
func jsonKeys(t *testing.T, text string) []string {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(text))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		t.Fatalf("not a JSON object: %s", text)
	}
	var keys []string
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			t.Fatalf("reading %s: %v", text, err)
		}
		keys = append(keys, tok.(string))
		var skip json.RawMessage
		if err := dec.Decode(&skip); err != nil {
			t.Fatalf("reading %s: %v", text, err)
		}
	}
	return keys
}

// budgetHook makes the insert of an issue titled title turn target
// standing, until the test ends. tag tells the hooks of one test apart.
func budgetHook(t *testing.T, s *importStack, tag, title, target string) {
	t.Helper()
	name := "budget126_hook_" + tag + "_" + strings.ReplaceAll(s.prefix, "-", "_")
	for _, q := range []string{
		fmt.Sprintf(`CREATE FUNCTION %[1]s() RETURNS trigger LANGUAGE plpgsql AS $f$
BEGIN
  IF NEW.title = %[2]s THEN
    UPDATE issues SET status = 'standing' WHERE id = %[3]s;
  END IF;
  RETURN NEW;
END $f$`, name, quoteSQL(title), quoteSQL(target)),
		fmt.Sprintf(`CREATE TRIGGER %[1]s AFTER INSERT ON issues FOR EACH ROW EXECUTE FUNCTION %[1]s()`, name),
	} {
		if _, err := s.pool.Exec(context.Background(), q); err != nil {
			t.Fatalf("installing the hook: %v", err)
		}
	}
	t.Cleanup(func() {
		_, _ = s.pool.Exec(context.Background(), fmt.Sprintf(`DROP TRIGGER IF EXISTS %[1]s ON issues`, name))
		_, _ = s.pool.Exec(context.Background(), fmt.Sprintf(`DROP FUNCTION IF EXISTS %[1]s()`, name))
	})
}

// TestImportBudget_FR016 — matrix row 126 (SC-009, FR-016): every response
// of skein_import, its tools/list entry and the print of the path of US-1
// are within the budgets of FR-016 at the final limits and the largest
// inputs. Red on any row over its budget.
func TestImportBudget_FR016(t *testing.T) {
	for _, r := range importBudgetRows(t) {
		t.Logf("%s: %d bytes, %d characters (budget %d)", r.label, len(r.text), utf8.RuneCountInString(r.text), r.budget)
		if r.budget > 0 && len(r.text) > r.budget {
			t.Errorf("%s is %d bytes, over the budget of %d: %s", r.label, len(r.text), r.budget, r.text)
		}
	}
}

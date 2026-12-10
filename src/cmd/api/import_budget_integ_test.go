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
	"reflect"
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
	repeatArgs := map[string]any{"action": "import", "project": s.project.String(), "importId": okID}
	add("repeat", answer("repeat", repeatArgs, imports.ResultSucceeded).text, 650, false)

	// The worst success: the repeat rendered from the snapshot of the
	// success raised to the largest summary (maximizeSummary).
	maximizeSummary(t, s, okID)
	worstOK := answer("the worst success", repeatArgs, imports.ResultSucceeded)
	assertMaxSummary(t, "the worst success", worstOK.text)
	add("success_worst", worstOK.text, 650, false)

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

	// The worst partial: the findings of the last pass replaced by the
	// worst findings — the eleven longest codes of the catalogue, the
	// eleventh summed under other (worstErrorCodes). The answer is the one a
	// repeat renders from the stored snapshot, on the wire.
	// Its summary and warnings are raised to counts of the largest size
	// the limits of a manifest allow (maximizeSummary).
	assertLongestCodes(t)
	replaceFindings(t, s, pnID, worstFindings(k, worstPer))
	maximizeSummary(t, s, pnID)
	worstRes := answer("the worst partial", map[string]any{"action": "import", "project": s.project.String(),
		"importId": pnID}, imports.ResultPartial)
	assertWorstPartial(t, worstRes.text, worstErrorCodes())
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
	// refuse makes the import of items and edges, which must be refused,
	// and returns its answer with the report its link downloads: every
	// finding of the report, up to 200, is what the answer is checked
	// against.
	refuse := func(label string, items, edges []string) (toolResult, imports.ResultDocument) {
		id := budgetImportID("budget-" + strings.ReplaceAll(label, "_", "-"))
		res := s.tool(s.importArgs(s.upload(s.manifest(id, items, edges)), map[string]any{"kind": "autonomous"}))
		if !res.isError {
			t.Fatalf("%s: answered %s, want a refusal", label, res.text)
		}
		return res, reportOf(t, s, label, res.text)
	}

	one, oneReport := refuse("refusal_1", []string{orphan(0)}, nil)
	assertRefusal(t, "refusal_1", one.text, "import_rejected", 1, map[string]int{"unknown_key": 1}, false,
		oneReport.Errors, false)
	add("refusal_1", one.text, 2000, false)

	worstRes1, worstReport := refuse("refusal_worst", worstItems, worstEdges)
	if worstReport.ErrorCount != len(worstReport.Errors) {
		t.Fatalf("refusal_worst: the report carries %d of %d findings", len(worstReport.Errors), worstReport.ErrorCount)
	}
	found := map[string]bool{}
	for _, d := range worstReport.Errors {
		found[d.Code] = true
	}
	for _, c := range worstCodes {
		if !found[c] {
			t.Errorf("refusal_worst: the input gives no %s finding", c)
		}
	}
	if len(found) != len(worstCodes) {
		t.Errorf("refusal_worst: the findings have the codes %v, want exactly %v", found, worstCodes)
	}
	// The findings of the worst input, in the order of the report (items
	// by index, then edges by index): close_outcome_link_required (items[1]),
	// dependency_self_reference (items[2]), nested_standing_forbidden
	// (items[4]), close_target_conflict (items[5]), id_not_allowed
	// (items[6]), unknown_key (items[7]), parent_cycle (items[10]),
	// blocker_target_standing (edges[0]), dependency_self_reference again
	// (edges[1]), duplicate_edge (edges[3]), gate_not_allowed (edges[4]),
	// dependency_cycle (edges[5]). errorCodes names the most frequent first,
	// ties in the order of their first finding: dependency_cycle, the last,
	// goes under other.
	worstWant := map[string]int{"dependency_self_reference": 2, "close_outcome_link_required": 1,
		"nested_standing_forbidden": 1, "close_target_conflict": 1, "id_not_allowed": 1, "unknown_key": 1,
		"parent_cycle": 1, "blocker_target_standing": 1, "duplicate_edge": 1, "gate_not_allowed": 1,
		imports.ErrorCodesOther: 1}
	const worstCount = 12
	assertRefusal(t, "refusal_worst", worstRes1.text, "import_rejected", worstCount, worstWant, false,
		worstReport.Errors, false)
	add("refusal_worst", worstRes1.text, 2000, false)

	// Exactly 200 findings: the worst input plus one orphan for each
	// finding it lacks.
	items200 := append([]string{}, worstItems...)
	for i := len(worstItems); len(items200)-len(worstItems) < 200-worstCount; i++ {
		items200 = append(items200, orphan(i))
	}
	r200, r200Report := refuse("refusal_200", items200, worstEdges)
	if len(r200Report.Errors) != 200 {
		t.Fatalf("refusal_200: the report carries %d findings, want 200", len(r200Report.Errors))
	}
	// 188 more orphans: unknown_key leads; of the codes found once, the
	// first eight by their first finding are named and dependency_cycle,
	// the last, goes under other.
	assertRefusal(t, "refusal_200", r200.text, "import_rejected", 200, map[string]int{"unknown_key": 1 + 200 - worstCount,
		"dependency_self_reference": 2, "close_outcome_link_required": 1, "nested_standing_forbidden": 1,
		"close_target_conflict": 1, "id_not_allowed": 1, "parent_cycle": 1, "blocker_target_standing": 1,
		"duplicate_edge": 1, "gate_not_allowed": 1, imports.ErrorCodesOther: 1}, false, r200Report.Errors, false)
	add("refusal_200", r200.text, 2000, false)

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
	replaceFindings(t, s, failID, worstFindings(k, worstPer))
	failed := s.tool(map[string]any{"action": "import", "project": s.project.String(), "importId": failID})
	if !failed.isError {
		t.Fatalf("the repeat of the failed import answered %s, want import_failed", failed.text)
	}
	assertRefusal(t, "import_failed", failed.text, "import_failed", len(worstCodeNames)*worstPer, worstErrorCodes(), true,
		reportOf(t, s, "import_failed", failed.text).Errors, true)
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

// worstCodeNames are the eleven longest codes of the catalogue of the
// import, longest first, ties alphabetically (assertLongestCodes): the
// codes of the worst findings.
var worstCodeNames = []string{"close_outcome_link_required", "attachment_import_pending",
	"attachment_limit_exceeded", "dependency_self_reference", "link_changed_after_import",
	"nested_standing_forbidden", "components_wrong_project", "attachments_unavailable",
	"blocker_target_standing", "import_admission_closed", "import_options_conflict"}

// worstErrorCodes is the errorCodes of worstFindings: worstPer findings of
// each code, so the ten first by their first finding are named and the
// eleventh goes under other.
func worstErrorCodes() map[string]int {
	return map[string]int{"close_outcome_link_required": 100, "attachment_import_pending": 100,
		"attachment_limit_exceeded": 100, "dependency_self_reference": 100, "link_changed_after_import": 100,
		"nested_standing_forbidden": 100, "components_wrong_project": 100, "attachments_unavailable": 100,
		"blocker_target_standing": 100, "import_admission_closed": 100, imports.ErrorCodesOther: 100}
}

// assertLongestCodes checks that worstCodeNames are the eleven longest
// codes of the catalogue, so that the worst findings stay the longest.
func assertLongestCodes(t *testing.T) {
	t.Helper()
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
	if got := all[:len(worstCodeNames)]; !reflect.DeepEqual(got, worstCodeNames) {
		t.Fatalf("the longest codes of the catalogue are %v, the worst findings use %v", got, worstCodeNames)
	}
}

// assertWorstPartial checks on the wire that the answer partial carries
// every field of its form, in order, the summary and the warnings
// maximizeSummary set, and exactly the errorCodes want, which names the
// first ten of worst.
func assertWorstPartial(t *testing.T, text string, want map[string]int) {
	t.Helper()
	keys := jsonKeys(t, text)
	fields := []string{"state", "importId", "summary", "sha256", "warnings", "errorCodes",
		"resultUrl", "resultToken", "resultExpiresAt"}
	if strings.Join(keys, ",") != strings.Join(fields, ",") {
		t.Errorf("the worst partial has the fields %v, want %v", keys, fields)
	}
	assertMaxSummary(t, "the worst partial", text)
	var a struct {
		ErrorCodes map[string]int `json:"errorCodes"`
	}
	if err := json.Unmarshal([]byte(text), &a); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(a.ErrorCodes, want) {
		t.Errorf("errorCodes of the worst partial = %v, want %v", a.ErrorCodes, want)
	}
}

// assertMaxSummary checks on the wire that the answer text carries the
// summary and the warnings maximizeSummary set.
func assertMaxSummary(t *testing.T, label, text string) {
	t.Helper()
	var a struct {
		Summary  imports.ResultSummary `json:"summary"`
		Warnings int                   `json:"warnings"`
	}
	if err := json.Unmarshal([]byte(text), &a); err != nil {
		t.Fatal(err)
	}
	want := imports.ResultSummary{Nodes: maxNodes, Items: imports.MaxItems, Edges: maxEdgesByType()}
	if !reflect.DeepEqual(a.Summary, want) || a.Warnings != imports.MaxItems {
		t.Errorf("%s has summary %+v and %d warnings, want %+v and %d", label, a.Summary, a.Warnings, want,
			imports.MaxItems)
	}
}

// worstPer is how many findings of each code the worst inputs carry: a
// count of three digits for every named code.
const worstPer = 100

// worstFindings is the set of findings of the largest answer: per of each
// of the eleven longest codes of the catalogue (worstCodeNames), so that
// errorCodes names the first ten with counts of three digits and sums the
// last under other (worstErrorCodes). Each finding
// is longer than a brief finding may be — a long path, a key of the
// largest size, a long reason — so every brief one is cut to its limit.
func worstFindings(k func(int) string, per int) []imports.SnapshotDiagnostic {
	reason := strings.Repeat("причина находки ", 20)
	var out []imports.SnapshotDiagnostic
	for i, code := range worstCodeNames {
		for j := range per {
			n := i*per + j
			out = append(out, imports.SnapshotDiagnostic{ReportDiagnostic: imports.ReportDiagnostic{
				Code: code, Path: fmt.Sprintf("items[%d].closeTargetId", imports.MaxItems-1-n%imports.MaxItems),
				Key: k(n % 6), Reason: reason}})
		}
	}
	return out
}

// reportOf downloads the report of a refusal by the link of its answer.
func reportOf(t *testing.T, s *importStack, label, text string) imports.ResultDocument {
	t.Helper()
	var link struct {
		ResultURL   string `json:"resultUrl"`
		ResultToken string `json:"resultToken"`
	}
	if err := json.Unmarshal([]byte(text), &link); err != nil || link.ResultURL == "" {
		t.Fatalf("%s: no result link in %s: %v", label, text, err)
	}
	return s.result(link.ResultURL, link.ResultToken)
}

// replaceFindings makes findings the findings of the last snapshot of the
// import importID, what a repeat renders and answers with: the expected
// counts of the answer are then those of findings alone.
func replaceFindings(t *testing.T, s *importStack, importID string, findings []imports.SnapshotDiagnostic) {
	t.Helper()
	raw, err := json.Marshal(findings)
	if err != nil {
		t.Fatal(err)
	}
	tag, err := s.pool.Exec(context.Background(), `
UPDATE import_result_snapshots r
   SET document = jsonb_set(r.document, '{errors}', $3::jsonb)
  FROM imports i
 WHERE i.id = r.import_record_id AND i.project_id = $1 AND i.import_id = $2
   AND r.pass_no = (SELECT max(pass_no) FROM import_result_snapshots WHERE import_record_id = i.id)`,
		s.project, importID, string(raw))
	if err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("replacing the findings of the last snapshot of %s: %v (%d rows)", importID, err, tag.RowsAffected())
	}
}

// maxNodes is the most items with children of a manifest of MaxItems
// items, each child under the item of half its number: items 1 … 500.
const maxNodes = imports.MaxItems / 2

// maxEdgesByType is the summary of edges with the most digits a manifest
// gives, every type present. The MaxEdges manifest edges of four types: at
// most two can count four digits (1000 each), and the other two then share
// 1000 — 500 each, three digits apiece, 14 digits in all, where any other
// split gives fewer (1000/1000/999/1 gives 12). The links of the close
// targets of all MaxItems items split the same way: 500 supersedes and 500
// duplicates, three digits each, more than 1000 of one type and none of the
// other.
func maxEdgesByType() map[string]int {
	return map[string]int{"blocks": 1000, "waits-for": 1000, "related": 500, "discovered-from": 500,
		"supersedes": imports.MaxItems / 2, "duplicates": imports.MaxItems / 2}
}

// maximizeSummary rewrites the items, the edges and the warnings of the
// last snapshot of the import importID to the counts of the largest size
// a manifest allows: MaxItems items with ids, maxNodes of them with
// children, the edges of maxEdgesByType and a warning on every item. Only
// the counts of the answer read them.
func maximizeSummary(t *testing.T, s *importStack, importID string) {
	t.Helper()
	edges := maxEdgesByType()
	var types []string
	var counts []int32
	for typ, n := range edges {
		types = append(types, typ)
		counts = append(counts, int32(n))
	}
	tag, err := s.pool.Exec(context.Background(), `
UPDATE import_result_snapshots r
   SET document = r.document || jsonb_build_object(
       'items', (SELECT jsonb_agg(jsonb_build_object('key', 'm' || g, 'parent',
                        CASE WHEN g > 1 THEN 'm' || (g / 2) ELSE '' END, 'id', 'M-' || g) ORDER BY g)
                   FROM generate_series(1, $3::int) g),
       'edges', (SELECT jsonb_agg(jsonb_build_object('path', 'edges[' || (e.n - 1) || ']',
                        'from', 'm' || (1 + (e.n - 1) % $3::int), 'type', e.t, 'state', 'written') ORDER BY e.n)
                   FROM (SELECT row_number() OVER (ORDER BY u.t, g) AS n, u.t
                           FROM unnest($4::text[], $5::int[]) AS u(t, c), generate_series(1, u.c) g) e),
       'warnings', (SELECT jsonb_agg(jsonb_build_object('code', $6::text, 'path', 'items[' || (g - 1) || ']',
                           'key', 'm' || g, 'reason', 'r') ORDER BY g)
                      FROM generate_series(1, $3::int) g))
  FROM imports i
 WHERE i.id = r.import_record_id AND i.project_id = $1 AND i.import_id = $2
   AND r.pass_no = (SELECT max(pass_no) FROM import_result_snapshots WHERE import_record_id = i.id)`,
		s.project, importID, imports.MaxItems, types, counts, imports.WarningPossibleDuplicate)
	if err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("raising the summary of the last snapshot of %s: %v (%d rows)", importID, err, tag.RowsAffected())
	}
}

// assertRefusal checks on the wire the form of a refusal with a report:
// its fields in order, its code, exactly count findings, exactly the
// errorCodes codes, the first findings of report in brief form — each of
// the same code, within its size, and marked truncated exactly when it
// differs from the finding of the report — and retryable exactly on
// import_failed. long tells that the findings are longer than a brief
// one may be: each brief one is then cut to within a character of the
// limit.
func assertRefusal(t *testing.T, label, text, code string, count int, codes map[string]int, retryable bool,
	report []imports.ReportDiagnostic, long bool) {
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
	if a.Error != code || a.ErrorCount != count {
		t.Errorf("%s: error %s with %d findings, want %s with %d", label, a.Error, a.ErrorCount, code, count)
	}
	if !reflect.DeepEqual(a.ErrorCodes, codes) {
		t.Errorf("%s: errorCodes %v, want %v", label, a.ErrorCodes, codes)
	}
	total := 0
	for _, c := range a.ErrorCodes {
		total += c
	}
	if total != a.ErrorCount {
		t.Errorf("%s: errorCodes %v sum to %d, errorCount is %d", label, a.ErrorCodes, total, a.ErrorCount)
	}
	want := min(count, imports.MaxResponseDiagnostics)
	if len(a.Errors) != want || len(report) < want {
		t.Fatalf("%s carries %d findings and its report %d, want %d", label, len(a.Errors), len(report), want)
	}
	for i, b := range a.Errors {
		raw, err := json.Marshal(b)
		if err != nil {
			t.Fatal(err)
		}
		r := report[i]
		if b.Code != r.Code {
			t.Errorf("%s: finding %d is %s, the report's %s", label, i, b.Code, r.Code)
		}
		if len(raw) > imports.MaxBriefBytes {
			t.Errorf("%s: finding %d is %d bytes, over %d", label, i, len(raw), imports.MaxBriefBytes)
		}
		cut := b.Path != r.Path || b.Key != r.Key || b.Reason != r.Reason || !reflect.DeepEqual(b.Cycle, r.Cycle) ||
			b.CycleMore > 0
		if b.Truncated != cut {
			t.Errorf("%s: finding %d is marked truncated %t, but it differs from the report's: %t (%s)",
				label, i, b.Truncated, cut, raw)
		}
		if long && (!b.Truncated || len(raw) < imports.MaxBriefBytes-utf8.UTFMax) {
			t.Errorf("%s: the long finding %d is %d bytes, truncated %t; want it cut to its limit", label, i, len(raw),
				b.Truncated)
		}
	}
	if (a.Retryable != nil) != retryable {
		t.Errorf("%s: retryable present %t, want %t", label, a.Retryable != nil, retryable)
	}
}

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

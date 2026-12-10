package main

// import_scale_integ_test.go — matrix row 125 (SC-001, SC-011, FR-012): the
// scale reference of the import on the production assembly, through MCP
// (the tools of mcpRegisterToolsFn on the agent listener, the served helper
// as a child process uploading to the storage stub) and through REST
// multipart on a live server of publicAPIServer; and the measurement of a
// manifest at the published limits. Times are printed as MEASURE_IMPORT
// lines, never asserted.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"

	"skein-api/internal/auth"
	"skein-api/internal/config"
	"skein-api/internal/imports"
	"skein-api/internal/issues"
	"skein-api/internal/testsupport"
)

// scaleStand is importStack with a live public API server of
// publicAPIServer over the same import service.
type scaleStand struct {
	*importStack
	cfg  *config.Config
	rest string
}

func newScaleStand(t *testing.T) *scaleStand {
	t.Helper()
	t.Setenv("SKEIN_PUBLIC_API_ENABLED", "true")
	t.Setenv("SKEIN_PUBLIC_API_RATE_LIMIT_PER_MINUTE", "1000")
	s := newImportStack(t)
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	deps := classDeps(s.pool)
	deps.Imports = publicImportDeps(cfg, s.routers.imports)
	srv, err := publicAPIServer(cfg, s.pool, deps, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil || srv == nil {
		t.Fatalf("publicAPIServer: %v (server %v)", err, srv)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return &scaleStand{importStack: s, cfg: cfg, rest: "http://" + ln.Addr().String()}
}

// in is a copy of the stand that reports to t: a subtest works on its own
// copy, so no subtest rebinds the t of another one.
func (s *scaleStand) in(t *testing.T) *scaleStand {
	stack := *s.importStack
	stack.t = t
	c := *s
	c.importStack = &stack
	return &c
}

// restAnswer is the status and the body of a REST import call.
type restAnswer struct {
	status int
	body   []byte
}

// restImport posts data as a multipart import with the part params.
func (s *scaleStand) restImport(data []byte, params string) restAnswer {
	s.t.Helper()
	ct, body := importMultipart(s.t, params, data)
	req, err := http.NewRequest(http.MethodPost, s.rest+"/api/v1/imports", bytes.NewReader(body))
	if err != nil {
		s.t.Fatal(err)
	}
	req.Header.Set("Content-Type", ct)
	req.Header.Set(auth.HeaderAPIKey, s.key)
	client := &http.Client{Timeout: 3 * time.Minute}
	resp, err := client.Do(req)
	if err != nil {
		s.t.Fatalf("POST /api/v1/imports: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		s.t.Fatalf("reading the REST answer: %v", err)
	}
	return restAnswer{status: resp.StatusCode, body: raw}
}

// rawResult downloads the result file a token names, as raw JSON.
func (s *scaleStand) rawResult(url, token string) []byte {
	s.t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		s.t.Fatal(err)
	}
	req.Header.Set(imports.TokenHeader, token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		s.t.Fatalf("GET the result: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK {
		s.t.Fatalf("GET the result = %d, %v: %s", resp.StatusCode, err, raw)
	}
	return raw
}

// helperUpload permits an upload of data over MCP, writes the token to a
// file and uploads the file with the served helper as a child process; it
// returns the upload id.
func (s *scaleStand) helperUpload(python string, data []byte) string {
	s.t.Helper()
	p := s.permit(len(data))
	dir := s.t.TempDir()
	helper := filepath.Join(dir, "skein-import-upload.py")
	resp, err := http.Get(p.HelperURL)
	if err != nil || resp.StatusCode != http.StatusOK {
		s.t.Fatalf("GET the helper: %v", err)
	}
	src, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		s.t.Fatalf("reading the helper: %v", err)
	}
	tokenFile, manifestFile := filepath.Join(dir, "token"), filepath.Join(dir, "plan.json")
	for path, content := range map[string][]byte{helper: src, tokenFile: []byte(p.Token), manifestFile: data} {
		if err := os.WriteFile(path, content, 0o600); err != nil {
			s.t.Fatal(err)
		}
	}
	out, err := exec.Command(python, helper, p.DescriptorURL, tokenFile, manifestFile).CombinedOutput()
	if err != nil {
		s.t.Fatalf("the helper: %v\n%s", err, out)
	}
	return p.UploadID
}

// referenceManifest is the scale reference of T002 (sc001-scale.json) with
// the project and the importId replaced in memory.
func (s *scaleStand) referenceManifest(importID string) []byte {
	s.t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "internal", "imports", "testdata", "sc001-scale.json"))
	if err != nil {
		s.t.Fatalf("reading the reference: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		s.t.Fatalf("decoding the reference: %v", err)
	}
	m["project"], m["importId"] = s.project.String(), importID
	out, err := json.Marshal(m)
	if err != nil {
		s.t.Fatal(err)
	}
	return out
}

// referenceShape is what the reference sets out: its keys in order, the
// children of each parent key, and the keys blocked by a blocks edge.
type referenceShape struct {
	keys     []string
	children map[string][]string
	blocked  map[string]bool
	edges    map[string]int
}

func shapeOf(t *testing.T, data []byte) referenceShape {
	t.Helper()
	var m struct {
		Items []struct {
			Key    string `json:"key"`
			Parent string `json:"parent"`
		} `json:"items"`
		Edges []struct {
			From string `json:"from"`
			Type string `json:"type"`
		} `json:"edges"`
	}
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatal(err)
	}
	sh := referenceShape{children: map[string][]string{}, blocked: map[string]bool{}, edges: map[string]int{}}
	for _, it := range m.Items {
		sh.keys = append(sh.keys, it.Key)
		if it.Parent != "" {
			sh.children[it.Parent] = append(sh.children[it.Parent], it.Key)
		}
	}
	for _, e := range m.Edges {
		sh.edges[e.Type]++
		if e.Type == "blocks" {
			sh.blocked[e.From] = true
		}
	}
	return sh
}

// wantReferenceMap checks the result document against the reference: the
// summary of T002, the items in manifest order with distinct ids, and one
// node per parent with its children, blocked and unblocked.
func wantReferenceMap(t *testing.T, cell string, doc imports.ResultDocument, sh referenceShape) {
	t.Helper()
	if doc.Summary.Items != 160 || doc.Summary.Nodes != 20 || !reflect.DeepEqual(doc.Summary.Edges, map[string]int{"blocks": 450}) {
		t.Errorf("%s: summary %+v, want 160 items, 20 nodes, 450 blocks edges", cell, doc.Summary)
	}
	if len(doc.Items) != len(sh.keys) {
		t.Fatalf("%s: %d items, want %d", cell, len(doc.Items), len(sh.keys))
	}
	seen := map[string]bool{}
	idOf := map[string]string{}
	for i, it := range doc.Items {
		if it.Key != sh.keys[i] || it.ID == "" || seen[it.ID] {
			t.Errorf("%s: item %d is %q with id %q, want %q with a distinct id", cell, i, it.Key, it.ID, sh.keys[i])
		}
		seen[it.ID] = true
		idOf[it.Key] = it.ID
	}
	if len(doc.Nodes) != len(sh.children) {
		t.Errorf("%s: %d nodes, want %d", cell, len(doc.Nodes), len(sh.children))
	}
	// The nodes are exactly the parent keys, each once, each with the id
	// the map of items gives its key.
	nodeKeys := map[string]bool{}
	for _, n := range doc.Nodes {
		if _, parent := sh.children[n.Key]; !parent || nodeKeys[n.Key] {
			t.Errorf("%s: node %q is not a parent key of the reference or comes twice", cell, n.Key)
		}
		nodeKeys[n.Key] = true
		if n.ID != idOf[n.Key] {
			t.Errorf("%s: node %q has id %q, the items give it %q", cell, n.Key, n.ID, idOf[n.Key])
		}
	}
	for parent := range sh.children {
		if !nodeKeys[parent] {
			t.Errorf("%s: the parent key %q has no node", cell, parent)
		}
	}
	for _, n := range doc.Nodes {
		kids := sh.children[n.Key]
		blocked := 0
		for _, k := range kids {
			if sh.blocked[k] {
				blocked++
			}
		}
		if n.Children != len(kids) || n.Blocked != blocked || n.Unblocked != len(kids)-blocked || n.UnavailableBlockingLinks != 0 {
			t.Errorf("%s: node %s is %+v, want %d children, %d blocked", cell, n.Key, n, len(kids), blocked)
		}
	}
}

// phaseSums are the sums and counts of skein_import_phase_duration_seconds
// by phase, as a scrape sees them.
type phaseSums map[string][2]float64

func scrapePhases(t *testing.T) phaseSums {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("gathering the metrics: %v", err)
	}
	out := phaseSums{}
	for _, f := range families {
		if f.GetName() != "skein_import_phase_duration_seconds" {
			continue
		}
		for _, m := range f.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() == "phase" {
					out[l.GetValue()] = [2]float64{m.GetHistogram().GetSampleSum(), float64(m.GetHistogram().GetSampleCount())}
				}
			}
		}
	}
	return out
}

// printPhases prints the time each phase took between two scrapes.
func printPhases(t *testing.T, what string, before, after phaseSums) {
	t.Helper()
	var names []string
	for name := range after {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		n := after[name][1] - before[name][1]
		if n == 0 {
			continue
		}
		t.Logf("MEASURE_IMPORT %s phase=%s seconds=%.3f observations=%.0f", what, name, after[name][0]-before[name][0], n)
	}
}

// terminalState waits until the record of the import importID is terminal
// and returns its state.
func (s *scaleStand) terminalState(importID string, wait time.Duration) string {
	s.t.Helper()
	deadline := time.Now().Add(wait)
	for {
		var state string
		err := s.pool.QueryRow(context.Background(), `
SELECT state FROM imports WHERE project_id = $1 AND import_id = $2 ORDER BY accepted_at DESC LIMIT 1`,
			s.project, importID).Scan(&state)
		if err != nil {
			s.t.Fatalf("reading the record of %s: %v", importID, err)
		}
		if state != imports.RecordRunning {
			return state
		}
		if time.Now().After(deadline) {
			s.t.Fatalf("the import %s is still %s", importID, state)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// withoutLink is a REST answer 200 without its link members: the result
// document whole.
func withoutLink(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("decoding the REST answer: %v\n%s", err, raw)
	}
	for _, k := range []string{"resultUrl", "resultToken", "resultExpiresAt"} {
		if _, ok := m[k]; !ok {
			t.Errorf("the REST answer has no %s", k)
		}
		delete(m, k)
	}
	return m
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// TestImportScale_ReferenceBothChannels — matrix row 125 (SC-001, SC-011):
// the scale reference answers succeeded first on MCP (helper upload) and on
// REST multipart, with the summary and the map of the reference; REST, the
// downloaded file and MCP agree on a small input and on the reference.
func TestImportScale_ReferenceBothChannels(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 is needed to run the upload helper")
	}
	s := newScaleStand(t)
	mcpRef := s.referenceManifest("scale-ref-mcp")
	restRef := s.referenceManifest("scale-ref-rest")
	shape := shapeOf(t, mcpRef)
	small := s.manifest("scale-small", []string{importItem("a", "")}, nil)

	mcpAnswers := map[string]importAnswer{}
	mcpTexts := map[string]string{}

	t.Run("the reference through MCP: succeeded first", func(t *testing.T) {
		s := s.in(t)
		upload := s.helperUpload(python, mcpRef)
		before := scrapePhases(t)
		called := time.Now()
		res := s.tool(s.importArgs(upload, nil))
		t.Logf("MEASURE_IMPORT reference_mcp call_seconds=%.3f bytes=%d", time.Since(called).Seconds(), len(mcpRef))
		printPhases(t, "reference_mcp", before, scrapePhases(t))
		if res.isError {
			t.Fatalf("import: %s", res.text)
		}
		a := decodeAnswer(t, res)
		if a.State != imports.ResultSucceeded {
			t.Fatalf("the first answer is %s, want succeeded: %s", a.State, res.text)
		}
		var summary imports.ResultSummary
		if err := json.Unmarshal(a.SummaryRaw, &summary); err != nil {
			t.Fatal(err)
		}
		raw := s.rawResult(a.ResultURL, a.ResultToken)
		var doc imports.ResultDocument
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatalf("decoding the result file: %v", err)
		}
		if !reflect.DeepEqual(summary, doc.Summary) {
			t.Errorf("the MCP summary %+v differs from the file's %+v", summary, doc.Summary)
		}
		wantReferenceMap(t, "the MCP import", doc, shape)
		mcpAnswers["reference"], mcpTexts["reference"] = a, res.text
	})

	t.Run("the reference through REST multipart: succeeded first", func(t *testing.T) {
		s := s.in(t)
		before := scrapePhases(t)
		called := time.Now()
		ans := s.restImport(restRef, `{}`)
		t.Logf("MEASURE_IMPORT reference_rest call_seconds=%.3f bytes=%d", time.Since(called).Seconds(), len(restRef))
		printPhases(t, "reference_rest", before, scrapePhases(t))
		if ans.status != http.StatusOK {
			t.Fatalf("the first answer is %d, want 200 succeeded: %s", ans.status, ans.body)
		}
		var doc struct {
			imports.ResultDocument
			ResultURL   string `json:"resultUrl"`
			ResultToken string `json:"resultToken"`
		}
		if err := json.Unmarshal(ans.body, &doc); err != nil {
			t.Fatalf("decoding the REST answer: %v", err)
		}
		if doc.State != imports.ResultSucceeded {
			t.Fatalf("the first answer is %s, want succeeded", doc.State)
		}
		wantReferenceMap(t, "the REST import", doc.ResultDocument, shape)
		var file imports.ResultDocument
		if err := json.Unmarshal(s.rawResult(doc.ResultURL, doc.ResultToken), &file); err != nil {
			t.Fatalf("decoding the result file of the REST import: %v", err)
		}
		wantReferenceMap(t, "the file of the REST import", file, shape)
	})

	t.Run("a small input through MCP", func(t *testing.T) {
		s := s.in(t)
		res := s.tool(s.importArgs(s.upload(small), nil))
		a := decodeAnswer(t, res)
		if res.isError || a.State != imports.ResultSucceeded {
			t.Fatalf("the small import: %s", res.text)
		}
		mcpAnswers["small"], mcpTexts["small"] = a, res.text
	})

	t.Run("SC-011: REST, the downloaded file and MCP agree", func(t *testing.T) {
		s := s.in(t)
		if len(mcpAnswers) != 2 {
			t.Fatal("the MCP imports did not both succeed")
		}
		keysSmall, keysRef := answerKeys(t, mcpTexts["small"]), answerKeys(t, mcpTexts["reference"])
		if !reflect.DeepEqual(keysSmall, keysRef) {
			t.Errorf("the MCP answers differ in members: %v and %v", keysSmall, keysRef)
		}
		for _, k := range keysRef {
			if k == "items" || k == "nodes" {
				t.Errorf("the MCP answer carries the map member %s", k)
			}
		}
		for name, data := range map[string][]byte{"small": small, "reference": mcpRef} {
			a := mcpAnswers[name]
			// The options of the MCP import: the same file with the same
			// options is a repeat of that import.
			ans := s.restImport(data, `{"kind":"directed"}`)
			if ans.status != http.StatusOK {
				t.Fatalf("%s: REST answered %d: %s", name, ans.status, ans.body)
			}
			rest := withoutLink(t, ans.body)
			var link struct {
				ResultURL   string `json:"resultUrl"`
				ResultToken string `json:"resultToken"`
			}
			if err := json.Unmarshal(ans.body, &link); err != nil {
				t.Fatal(err)
			}
			var file map[string]any
			if err := json.Unmarshal(s.rawResult(link.ResultURL, link.ResultToken), &file); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(rest, file) {
				t.Errorf("%s: the REST document differs from the downloaded file", name)
			}
			var restSummary imports.ResultSummary
			raw, _ := json.Marshal(rest["summary"])
			if err := json.Unmarshal(raw, &restSummary); err != nil {
				t.Fatal(err)
			}
			var mcpSummary imports.ResultSummary
			if err := json.Unmarshal(a.SummaryRaw, &mcpSummary); err != nil {
				t.Fatal(err)
			}
			var mcpSha struct {
				Sha256 string `json:"sha256"`
			}
			if err := json.Unmarshal([]byte(mcpTexts[name]), &mcpSha); err != nil {
				t.Fatal(err)
			}
			if rest["state"] != a.State || !reflect.DeepEqual(restSummary, mcpSummary) ||
				rest["sha256"] != mcpSha.Sha256 || mcpSha.Sha256 != sha256Hex(data) {
				t.Errorf("%s: REST state %v summary %+v sha256 %v; MCP %s %+v %s; file sha256 %s",
					name, rest["state"], restSummary, rest["sha256"], a.State, mcpSummary, mcpSha.Sha256, sha256Hex(data))
			}
		}
	})
}

// limitManifest is a manifest of project at the content limits: MaxItems
// items in a tree MaxDepth deep (a chain of MaxDepth items, the rest leaves
// under the chain above its last level), MaxEdges blocks edges between
// leaves, each from a later leaf to an earlier one, and descriptions that
// bring the file to within 4 KiB of MaxManifestBytes.
func limitManifest(project uuid.UUID, importID string) []byte {
	type item struct {
		Key         string `json:"key"`
		Parent      string `json:"parent,omitempty"`
		Type        string `json:"type"`
		Title       string `json:"title"`
		Description string `json:"description"`
	}
	type edge struct {
		From string `json:"from"`
		To   string `json:"to"`
		Type string `json:"type"`
	}
	items := make([]item, 0, imports.MaxItems)
	for d := 1; d <= imports.MaxDepth; d++ {
		it := item{Key: fmt.Sprintf("c%02d", d), Type: "feature", Title: fmt.Sprintf("Level %d", d)}
		if d > 1 {
			it.Parent = fmt.Sprintf("c%02d", d-1)
		}
		items = append(items, it)
	}
	var leaves []string
	for i := 0; len(items) < imports.MaxItems; i++ {
		key := fmt.Sprintf("l%04d", i)
		leaves = append(leaves, key)
		items = append(items, item{Key: key, Parent: fmt.Sprintf("c%02d", i%(imports.MaxDepth-1)+1),
			Type: "task", Title: "Leaf " + key})
	}
	edges := make([]edge, 0, imports.MaxEdges)
	for i := 1; i < len(leaves) && len(edges) < imports.MaxEdges; i++ {
		for back := 1; back <= 4 && back <= i && len(edges) < imports.MaxEdges; back++ {
			edges = append(edges, edge{From: leaves[i], To: leaves[i-back], Type: "blocks"})
		}
	}
	doc := map[string]any{"schema": imports.SchemaV1, "importId": importID, "project": project.String(),
		"items": items, "edges": edges}
	skeleton, _ := json.Marshal(doc)
	per := (imports.MaxManifestBytes - 4096 - len(skeleton)) / len(items)
	filler := strings.Repeat("Bounded import of a plan written in advance. ", per/45+1)[:per]
	for i := range items {
		items[i].Description = filler
	}
	out, _ := json.Marshal(doc)
	return out
}

// TestImportScale_LimitManifest — the measurement of FR-012: a manifest at
// the content limits imported atomically through REST multipart on the
// live server succeeds; the parse, the phases, the server time and the
// reservation of counter values are printed as MEASURE_IMPORT lines.
func TestImportScale_LimitManifest(t *testing.T) {
	s := newScaleStand(t)

	// The reference volume of the load stand: 10 000 issues of another
	// project in the database the reservations read.
	other, otherPrefix := testsupport.SeedProject(t, s.pool, s.user, "scalebulk")
	if _, err := s.pool.Exec(context.Background(), `
INSERT INTO issues (id, project_id, version, title, description, type, priority, status, pinned, source,
                    design, acceptance_criteria, notes, created_by, created_at, updated_at, metadata)
SELECT $2 || '-' || g, $1, 1, 'Bulk ' || g, '', 'task', 2, 'open', false, 'human', '', '', '', $3, now(), now(), '{}'::jsonb
  FROM generate_series(1, 10000) g`, other, otherPrefix, s.user); err != nil {
		t.Fatalf("seeding the issues of the load stand: %v", err)
	}
	measureReserve(t, s, "stand")

	data := limitManifest(s.project, "scale-limit")
	runtime.GC()
	var m0, m1 runtime.MemStats
	runtime.ReadMemStats(&m0)
	parseStart := time.Now()
	m, diags := imports.Parse(data)
	parseTook := time.Since(parseStart)
	runtime.ReadMemStats(&m1)
	if len(diags) != 0 || m == nil {
		t.Fatalf("the limit manifest does not parse: %+v", diags)
	}
	t.Logf("MEASURE_IMPORT limit bytes=%d items=%d edges=%d depth=%d", len(data), len(m.Items), len(m.Edges), imports.MaxDepth)
	t.Logf("MEASURE_IMPORT limit parse_seconds=%.3f parse_alloc_bytes=%d parse_mallocs=%d",
		parseTook.Seconds(), m1.TotalAlloc-m0.TotalAlloc, m1.Mallocs-m0.Mallocs)

	before := scrapePhases(t)
	called := time.Now()
	ans := s.restImport(data, `{}`)
	t.Logf("MEASURE_IMPORT limit rest_status=%d call_seconds=%.3f", ans.status, time.Since(called).Seconds())
	if ans.status != http.StatusOK && ans.status != http.StatusAccepted {
		t.Fatalf("the limit import answered %d: %s", ans.status, ans.body)
	}
	state := s.terminalState("scale-limit", 3*time.Minute)
	printPhases(t, "limit", before, scrapePhases(t))
	t.Logf("MEASURE_IMPORT limit state=%s e_half_seconds=%.0f", state, imports.ExecutionLimit.Seconds()/2)
	if state != imports.RecordSucceeded {
		t.Fatalf("the limit import ended %s, want succeeded", state)
	}
	measureReserve(t, s, "after_limit")
}

// TestImportScale_ExternalRefsAtLimit — the measurement of the externalRef
// check of FR-016 at the limit: MaxItems items, each with an externalRef an
// issue of the project already has, in a project of 10 000 issues, imported
// through REST multipart; the precheck (one query per item) and the call
// are printed against W. The import succeeds with one warning per item.
func TestImportScale_ExternalRefsAtLimit(t *testing.T) {
	s := newScaleStand(t)
	if _, err := s.pool.Exec(context.Background(), `
INSERT INTO issues (id, project_id, version, title, description, type, priority, status, pinned, source,
                    design, acceptance_criteria, notes, external_ref, created_by, created_at, updated_at, metadata)
SELECT $2 || '-' || (100000 + g), $1, 1, 'Existing ' || g, '', 'task', 2, 'open', false, 'human', '', '', '',
       'ext-' || g, $3, now(), now(), '{}'::jsonb
  FROM generate_series(1, 10000) g`, s.project, s.prefix, s.user); err != nil {
		t.Fatalf("seeding the issues of the project: %v", err)
	}
	items := make([]string, imports.MaxItems)
	for i := range items {
		items[i] = fmt.Sprintf(`{"key":"k%04d","type":"task","title":"Item %d","externalRef":"ext-%d"}`, i, i, 1+i*10)
	}
	data := []byte(fmt.Sprintf(`{"schema":%q,"importId":"scale-extref","project":%q,"items":[%s]}`,
		imports.SchemaV1, s.project, strings.Join(items, ",")))

	before := scrapePhases(t)
	called := time.Now()
	ans := s.restImport(data, `{}`)
	t.Logf("MEASURE_IMPORT extref rest_status=%d call_seconds=%.3f w_seconds=%.0f", ans.status,
		time.Since(called).Seconds(), imports.ResponseWindow.Seconds())
	printPhases(t, "extref", before, scrapePhases(t))
	if ans.status != http.StatusOK {
		t.Fatalf("the import answered %d, want 200: %.500s", ans.status, ans.body)
	}
	var doc imports.ResultDocument
	if err := json.Unmarshal(ans.body, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.State != imports.ResultSucceeded || len(doc.Warnings) != imports.MaxItems {
		t.Errorf("the import ended %s with %d warnings, want succeeded with %d", doc.State, len(doc.Warnings), imports.MaxItems)
	}
}

// measureReserve prints the time of a reservation of MaxItems values of the
// project counter and of the child counter of the stack's parent, and the
// plan of the read of taken numbers, at the current volume of issues.
func measureReserve(t *testing.T, s *scaleStand, what string) {
	t.Helper()
	ctx := context.Background()
	var total int
	if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM issues`).Scan(&total); err != nil {
		t.Fatal(err)
	}
	opts := issues.ReserveOptions{Budget: imports.LockHoldRenew}
	for i := 0; i < 3; i++ {
		start := time.Now()
		if _, err := issues.ReserveCounterRange(ctx, s.pool, s.project, imports.MaxItems, opts); err != nil {
			t.Fatalf("reserving the project counter: %v", err)
		}
		counter := time.Since(start)
		start = time.Now()
		if _, err := issues.ReserveChildRange(ctx, s.pool, s.project, s.parent, imports.MaxItems, opts); err != nil {
			t.Fatalf("reserving the child counter: %v", err)
		}
		t.Logf("MEASURE_IMPORT reserve %s issues=%d try=%d counter_seconds=%.4f child_seconds=%.4f budget_seconds=%.1f",
			what, total, i+1, counter.Seconds(), time.Since(start).Seconds(), imports.LockHoldRenew.Seconds())
	}
	// The plan the database picks, then the plan without index scans: a
	// collation that gives no range for the anchored prefix reads the whole
	// table.
	explainTaken(t, s, what, false)
	explainTaken(t, s, what+"_seqscan", true)
}

// explainTaken prints the plan and the execution time of the read of taken
// numbers of the project counter; seq forbids index scans for it.
func explainTaken(t *testing.T, s *scaleStand, what string, seq bool) {
	t.Helper()
	ctx := context.Background()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if seq {
		for _, set := range []string{`SET LOCAL enable_indexscan = off`, `SET LOCAL enable_bitmapscan = off`,
			`SET LOCAL enable_indexonlyscan = off`} {
			if _, err := tx.Exec(ctx, set); err != nil {
				t.Fatal(err)
			}
		}
	}
	rows, err := tx.Query(ctx, `EXPLAIN (ANALYZE, COSTS OFF, TIMING OFF, SUMMARY ON)
SELECT COALESCE(MAX(CAST(substring(id from $1) AS bigint)), 0) FROM issues WHERE id ~ $1`,
		"^"+s.prefix+`-([1-9][0-9]{0,9})$`)
	if err != nil {
		t.Fatalf("explaining the read of taken numbers: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		t.Logf("MEASURE_IMPORT reserve_plan %s %s", what, strings.TrimSpace(line))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
}

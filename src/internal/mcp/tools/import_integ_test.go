package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	mcpgo "github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"skein-api/internal/apikeys"
	"skein-api/internal/attachments"
	"skein-api/internal/auth"
	"skein-api/internal/dependencies"
	"skein-api/internal/errcode"
	"skein-api/internal/imports"
	"skein-api/internal/issues"
	"skein-api/internal/projects"
	"skein-api/internal/testsupport"
)

// importForms is the fixture of the response forms of skein_import: the
// production tool over the real import service, an object store in memory,
// a key of the caller stored in the database and a project with an issue
// the manifests hang under.
type importForms struct {
	t      *testing.T
	pool   *pgxpool.Pool
	ctx    context.Context
	client interface {
		call(*testing.T, map[string]any) (string, bool)
	}
	objects  *memObjects
	executor *imports.Executor
	clock    *windowClock
	project  uuid.UUID
	prefix   string
	parent   string
}

// memObjects is the object storage of the fixture: the upload form writes
// into it through put.
type memObjects struct {
	mu   sync.Mutex
	objs map[string][]byte
}

func (m *memObjects) GetObjectExact(_ context.Context, key string, size int64) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	data, ok := m.objs[key]
	if !ok {
		return nil, attachments.ErrObjectNotFound
	}
	if int64(len(data)) != size {
		return nil, attachments.ErrObjectSizeMismatch
	}
	return append([]byte(nil), data...), nil
}

func (m *memObjects) PutObject(_ context.Context, key string, data []byte, _ string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.objs[key] = append([]byte(nil), data...)
	return nil
}

// formS3 mints the upload form; the fixture writes the file itself.
type formS3 struct{}

func (formS3) PresignedPostPolicy(_ context.Context, key, _ string, _ int64, _ time.Duration) (attachments.PostPolicy, error) {
	return attachments.PostPolicy{URL: "http://storage.invalid/bucket", Fields: map[string]string{"key": key}}, nil
}

func (formS3) PresignedGetURL(_ context.Context, key, _ string, _ time.Duration) (string, error) {
	return "http://storage.invalid/bucket/" + key, nil
}

func (formS3) RemoveObject(context.Context, string) error { return nil }
func (formS3) StatObject(context.Context, string) error   { return nil }
func (formS3) ListKeys(context.Context, string, func(string) error) error {
	return nil
}

// windowClock is the system clock whose response window W the test ends:
// every timer of length W fires when fire is called, other timers are the
// system's.
type windowClock struct {
	imports.SystemClock
	mu    sync.Mutex
	fired chan time.Time
}

func newWindowClock() *windowClock { return &windowClock{fired: make(chan time.Time)} }

type manualTimer struct{ c <-chan time.Time }

func (m manualTimer) C() <-chan time.Time { return m.c }
func (manualTimer) Stop() bool            { return true }

type systemTimer struct{ t *time.Timer }

func (s systemTimer) C() <-chan time.Time { return s.t.C }
func (s systemTimer) Stop() bool          { return s.t.Stop() }

func (c *windowClock) NewTimer(d time.Duration) imports.Timer {
	if d != imports.ResponseWindow {
		return systemTimer{time.NewTimer(d)}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return manualTimer{c.fired}
}

// fire ends the windows open now: a closed channel fires every timer that
// reads it, and the next windows get a new one.
func (c *windowClock) fire() {
	c.mu.Lock()
	defer c.mu.Unlock()
	close(c.fired)
	c.fired = make(chan time.Time)
}

type inProcess struct {
	ctx    context.Context
	server *server.MCPServer
}

// call sends one skein_import call through the dispatch of the registered
// tool and returns its text and whether it is an error.
func (p inProcess) call(t *testing.T, args map[string]any) (string, bool) {
	t.Helper()
	st, ok := p.server.ListTools()["skein_import"]
	if !ok {
		t.Fatal("skein_import is not registered")
	}
	req := mcpgo.CallToolRequest{}
	req.Params.Name = "skein_import"
	req.Params.Arguments = args
	res, err := st.Handler(p.ctx, req)
	if err != nil {
		return "transport error: " + err.Error(), true
	}
	var b strings.Builder
	for _, c := range res.Content {
		if text, ok := c.(mcpgo.TextContent); ok {
			b.WriteString(text.Text)
		}
	}
	return b.String(), res.IsError
}

func newImportForms(t *testing.T) *importForms {
	t.Helper()
	pool := testsupport.NewTestPool(t)
	user, _ := testsupport.SeedUser(t, pool, "user")
	project, prefix := testsupport.SeedProject(t, pool, user, "impmcp")
	parent := testsupport.SeedIssue(t, pool, project, user, prefix+"-1", "Parent of the imports", "open", 2)
	seedChildCounter(t, pool, parent)
	t.Cleanup(func() {
		ctx := context.Background()
		for _, q := range []string{
			`DELETE FROM import_attempts WHERE project_id = $1 OR owner_project_id = $1`,
			`DELETE FROM imports WHERE project_id = $1`,
			`DELETE FROM import_uploads WHERE project_id = $1`,
		} {
			if _, err := pool.Exec(ctx, q, project); err != nil {
				t.Errorf("removing the imports of the test project: %v", err)
			}
		}
	})
	_, keyPrefix, hash, err := auth.GenerateAPIKey(auth.MinBcryptCost)
	if err != nil {
		t.Fatal(err)
	}
	keyID, _, err := testsupport.CreateOwnerKey(context.Background(), pool, user, "import forms", keyPrefix, hash)
	if err != nil {
		t.Fatalf("create a key: %v", err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM api_keys WHERE id = $1`, keyID) })
	ctx := auth.WithUserID(context.Background(), user)
	ctx = auth.WithUserRole(ctx, "user")
	ctx = auth.WithAPIKeyID(ctx, keyID)
	ctx = auth.WithKeyGrant(ctx, apikeys.Grant{Level: apikeys.LevelManage, Scope: apikeys.Scope{Mode: apikeys.ScopeAll}})
	ctx = auth.WithSessionID(ctx, "mcp-session-import-forms")

	objects := &memObjects{objs: map[string][]byte{}}
	clock := newWindowClock()
	projectsStore := projects.NewStore(pool)
	executor := imports.NewExecutor(pool, issues.NewStore(pool), apikeys.New(pool), imports.SystemClock{})
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = executor.Stop(ctx)
	})
	deps := ImportDeps{
		Projects: projectsStore,
		Uploads: &imports.Uploads{Pool: pool, S3: formS3{}, Bucket: "forms", FormTTL: time.Minute,
			AgentPublicURL: "https://agents.example.test/base"},
		Intake: &imports.Intake{
			Pool:     pool,
			Pinner:   &imports.Pinner{Pool: pool, IO: objects, Store: attachments.NewStore(pool)},
			Checker:  imports.DBChecker{Pool: pool, Projects: projectsStore, Deps: dependencies.NewStore(pool)},
			Clock:    clock,
			Executor: executor,
			Results:  &imports.Results{Pool: pool, LinkTTL: time.Minute},
		},
		AgentPublicURL: "https://agents.example.test/base",
	}
	s := server.NewMCPServer("test", "0.1.0", server.WithToolCapabilities(false))
	RegisterImport(s, deps)
	return &importForms{t: t, pool: pool, ctx: ctx, client: inProcess{ctx: ctx, server: s},
		objects: objects, executor: executor, clock: clock, project: project, prefix: prefix, parent: parent}
}

// upload permits an upload of data on the project and stores the file as
// the form would.
func (f *importForms) upload(data []byte) string {
	f.t.Helper()
	text, isErr := f.client.call(f.t, map[string]any{"action": "permit", "project": f.project.String(),
		"filename": "plan.json", "sizeBytes": float64(len(data))})
	if isErr {
		f.t.Fatalf("permit: %s", text)
	}
	var permit struct {
		UploadID string `json:"uploadId"`
	}
	if err := json.Unmarshal([]byte(text), &permit); err != nil || permit.UploadID == "" {
		f.t.Fatalf("permit answer %s: %v", text, err)
	}
	_ = f.objects.PutObject(context.Background(), imports.UploadKeyPrefix+permit.UploadID, data, "")
	return permit.UploadID
}

// importOf imports upload uploadID with the extra arguments.
func (f *importForms) importOf(uploadID string, extra map[string]any) (string, bool) {
	f.t.Helper()
	args := map[string]any{"action": "import", "uploadId": uploadID, "kind": "directed"}
	for k, v := range extra {
		args[k] = v
	}
	return f.client.call(f.t, args)
}

// formsManifest is a manifest under the fixture's parent issue.
func (f *importForms) formsManifest(importID string, items, edges []string) []byte {
	var b strings.Builder
	fmt.Fprintf(&b, `{"schema":"skein-import/v1","importId":%q,"project":%q,"root":{"parentId":%q},"items":[%s]`,
		importID, f.project.String(), f.parent, strings.Join(items, ","))
	if edges != nil {
		b.WriteString(`,"edges":[` + strings.Join(edges, ",") + "]")
	}
	b.WriteString("}")
	return []byte(b.String())
}

func task(key, members string) string {
	s := fmt.Sprintf(`{"key":%q,"type":"task","title":"Task %s"`, key, key)
	if members != "" {
		s += "," + members
	}
	return s + "}"
}

// topKeys is the order of the top-level members of a JSON object.
func topKeys(t *testing.T, text string) []string {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(text))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		t.Fatalf("not a JSON object: %s", text)
	}
	var keys []string
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			t.Fatalf("decode %s: %v", text, err)
		}
		keys = append(keys, tok.(string))
		var skip json.RawMessage
		if err := dec.Decode(&skip); err != nil {
			t.Fatalf("decode %s: %v", text, err)
		}
	}
	return keys
}

// inCatalogue fails the test for a code the published catalogue lacks.
func inCatalogue(t *testing.T, code string) {
	t.Helper()
	for _, e := range imports.Catalogue() {
		if e.Code == code {
			return
		}
	}
	t.Errorf("the answer carries the code %q, which the catalogue does not list", code)
}

// TestImportTool_ResponseForms — matrix row 100 (INV-8, INV-22): the forms
// of the answers of skein_import, read in the order their members come.
func TestImportTool_ResponseForms(t *testing.T) {
	f := newImportForms(t)

	t.Run("success: fixed members, no map of issues", func(t *testing.T) {
		up := f.upload(f.formsManifest("forms-success", []string{task("a", ""), task("b", `"parent":"a"`)},
			[]string{`{"from":"b","to":"a","type":"related"}`}))
		text, isErr := f.importOf(up, nil)
		if isErr {
			t.Fatalf("import: %s", text)
		}
		want := []string{"state", "importId", "summary", "sha256", "warnings", "resultUrl", "resultToken", "resultExpiresAt"}
		if got := topKeys(t, text); strings.Join(got, ",") != strings.Join(want, ",") {
			t.Errorf("members %v, want %v", got, want)
		}
		var out struct {
			State     string `json:"state"`
			ResultURL string `json:"resultUrl"`
			Summary   struct {
				Nodes, Items int
				Edges        map[string]int
			} `json:"summary"`
		}
		if err := json.Unmarshal([]byte(text), &out); err != nil {
			t.Fatal(err)
		}
		if out.State != imports.ResultSucceeded || out.Summary.Items != 2 || out.Summary.Edges["related"] != 1 {
			t.Errorf("answer %s: want succeeded, 2 items, one related edge", text)
		}
		var atomic, dupCheck string
		if err := f.pool.QueryRow(context.Background(), `SELECT atomic, dup_check FROM imports
 WHERE project_id = $1 AND import_id = 'forms-success'`, f.project).Scan(&atomic, &dupCheck); err != nil {
			t.Fatalf("read the import options: %v", err)
		}
		if atomic != "all" || dupCheck != "off" {
			t.Errorf("default options are atomic=%q and dupCheck=%q, want all and off", atomic, dupCheck)
		}
		if out.ResultURL != "https://agents.example.test/base"+imports.ResultPath {
			t.Errorf("resultUrl = %s, want it on the public origin with its base path", out.ResultURL)
		}
		if summary := topKeys(t, string(mustRaw(t, text, "summary"))); strings.Join(summary, ",") != "nodes,items,edges" {
			t.Errorf("summary members %v, want nodes, items, edges", summary)
		}
	})

	t.Run("valid dry run: the same form, no issue written", func(t *testing.T) {
		before := issueCount(t, f.pool, f.project)
		up := f.upload(f.formsManifest("forms-dry", []string{task("a", "")}, nil))
		text, isErr := f.importOf(up, map[string]any{"dryRun": true})
		if isErr {
			t.Fatalf("dry run: %s", text)
		}
		if got := topKeys(t, text); got[0] != "state" || strings.Contains(text, f.prefix+"-") {
			t.Errorf("dry run answer %s: want state first and no issue id", text)
		}
		var out struct{ State string }
		_ = json.Unmarshal([]byte(text), &out)
		if out.State != imports.ResultValid {
			t.Errorf("state = %s, want %s", out.State, imports.ResultValid)
		}
		if after := issueCount(t, f.pool, f.project); after != before {
			t.Errorf("the dry run wrote %d issues", after-before)
		}
	})

	t.Run("refusal: counts, a map of codes, at most five brief errors", func(t *testing.T) {
		items := []string{task("a", ""), task("a", ""), task("b", `"status":"closed"`), task("c", `"parent":"zz"`),
			task("d", `"x":1`), task("e", `"status":"closed","closeOutcome":"duplicate"`), task("g", "")}
		edges := []string{`{"from":"g","to":"g","type":"related"}`, `{"from":"g","to":"e","type":"blocks","gate":"all-children"}`,
			`{"from":"g","to":"e","type":"related"}`, `{"from":"g","to":"e","type":"related"}`}
		text, isErr := f.importOf(f.upload(f.formsManifest("forms-rejected", items, edges)), nil)
		if !isErr {
			t.Fatalf("a defective file was accepted: %s", text)
		}
		want := []string{"error", "message", "importId", "errorCount", "errorCodes", "errors", "resultUrl", "resultToken", "resultExpiresAt"}
		if got := topKeys(t, text); strings.Join(got, ",") != strings.Join(want, ",") {
			t.Errorf("members %v, want %v", got, want)
		}
		var out struct {
			Error      string                    `json:"error"`
			ErrorCount int                       `json:"errorCount"`
			ErrorCodes map[string]int            `json:"errorCodes"`
			Errors     []imports.BriefDiagnostic `json:"errors"`
		}
		if err := json.Unmarshal([]byte(text), &out); err != nil {
			t.Fatalf("errorCodes is not a map of code to count: %v\n%s", err, text)
		}
		if out.Error != errcode.ImportRejected.String() || out.ErrorCount <= imports.MaxResponseDiagnostics {
			t.Fatalf("answer %s: want import_rejected with more than %d errors", text, imports.MaxResponseDiagnostics)
		}
		if len(out.Errors) != imports.MaxResponseDiagnostics {
			t.Errorf("%d errors in the answer, want the first %d", len(out.Errors), imports.MaxResponseDiagnostics)
		}
		sum := 0
		for code, n := range out.ErrorCodes {
			sum += n
			if code != "other" {
				inCatalogue(t, code)
			}
		}
		if sum != out.ErrorCount || len(out.ErrorCodes) > 11 {
			t.Errorf("errorCodes %v sum to %d over %d keys, want errorCount %d over at most 11", out.ErrorCodes, sum, len(out.ErrorCodes), out.ErrorCount)
		}
		for _, e := range out.Errors {
			raw, _ := json.Marshal(e)
			if len(raw) > imports.MaxBriefBytes {
				t.Errorf("an error of %d bytes, want at most %d: %s", len(raw), imports.MaxBriefBytes, raw)
			}
			inCatalogue(t, e.Code)
		}
		inCatalogue(t, out.Error)
		if strings.Contains(text, `"retryable"`) {
			t.Errorf("a rejection carries retryable: %s", text)
		}
	})

	t.Run("the all-zero uploadId: upload_not_found, not a failure", func(t *testing.T) {
		text, isErr := f.importOf(uuid.Nil.String(), nil)
		if !isErr || !strings.Contains(text, `"error":"`+errcode.UploadNotFound.String()+`"`) {
			t.Errorf("the all-zero uploadId answered %s (error %v), want upload_not_found", text, isErr)
		}
	})

	t.Run("in progress: state, importId and retryAfter only", func(t *testing.T) {
		tx := lockIssue(t, f.pool, f.parent)
		defer func() { _ = tx.Rollback(context.Background()) }()
		up := f.upload(f.formsManifest("forms-running", []string{task("a", "")}, nil))
		done := make(chan [2]any, 1)
		go func() {
			text, isErr := f.importOf(up, nil)
			done <- [2]any{text, isErr}
		}()
		waitRunningBlocked(t, f.pool, f.project, "forms-running")
		f.clock.fire()
		got := <-done
		text, isErr := got[0].(string), got[1].(bool)
		if isErr {
			t.Fatalf("in progress answered as an error: %s", text)
		}
		if keys := topKeys(t, text); strings.Join(keys, ",") != "state,importId,retryAfter" {
			t.Errorf("members %v, want state, importId, retryAfter: %s", keys, text)
		}
		var running importRunning
		if err := json.Unmarshal([]byte(text), &running); err != nil {
			t.Fatalf("read the in-progress answer: %v", err)
		}
		if running.State != "running" || running.ImportID != "forms-running" || running.RetryAfter != 30 {
			t.Errorf("answer %s: want running for forms-running with retryAfter 30", text)
		}
	})

	t.Run("failure: import_failed with retryable", func(t *testing.T) {
		tx := lockIssue(t, f.pool, f.parent)
		defer func() { _ = tx.Rollback(context.Background()) }()
		up := f.upload(f.formsManifest("forms-failed", []string{task("a", "")}, nil))
		done := make(chan [2]any, 1)
		go func() {
			text, isErr := f.importOf(up, nil)
			done <- [2]any{text, isErr}
		}()
		waitRunningBlocked(t, f.pool, f.project, "forms-failed")
		// A stopped executor ends its pass as lost (import_failed): the
		// same file may be imported again.
		stop, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := f.executor.Stop(stop); err != nil {
			t.Fatalf("stopping the executor: %v", err)
		}
		got := <-done
		text, isErr := got[0].(string), got[1].(bool)
		if !isErr {
			t.Fatalf("a failed import answered as a success: %s", text)
		}
		keys := topKeys(t, text)
		if keys[0] != "error" || keys[len(keys)-1] != "retryable" {
			t.Errorf("members %v, want error first and retryable last", keys)
		}
		var out struct {
			Error      string         `json:"error"`
			ErrorCodes map[string]int `json:"errorCodes"`
			Retryable  *bool          `json:"retryable"`
		}
		if err := json.Unmarshal([]byte(text), &out); err != nil {
			t.Fatalf("decode %s: %v", text, err)
		}
		if out.Error != errcode.ImportFailed.String() || out.Retryable == nil || !*out.Retryable {
			t.Errorf("answer %s: want import_failed, retryable true", text)
		}
	})
}

func mustRaw(t *testing.T, text, member string) json.RawMessage {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal([]byte(text), &m); err != nil {
		t.Fatal(err)
	}
	return m[member]
}

func issueCount(t *testing.T, pool *pgxpool.Pool, project uuid.UUID) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM issues WHERE project_id = $1`, project).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// lockIssue holds issue FOR UPDATE in a transaction the caller ends: an
// import under it waits in its write.
func lockIssue(t *testing.T, pool *pgxpool.Pool, issue string) pgx.Tx {
	t.Helper()
	tx, err := pool.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(context.Background(), `SELECT 1 FROM issues WHERE id = $1 FOR UPDATE`, issue); err != nil {
		t.Fatal(err)
	}
	return tx
}

// waitRunningBlocked waits until the import importID of project is
// accepted and some session waits for a lock.
func waitRunningBlocked(t *testing.T, pool *pgxpool.Pool, project uuid.UUID, importID string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		var running, waiting int
		if err := pool.QueryRow(context.Background(), `
SELECT (SELECT count(*) FROM imports WHERE project_id = $1 AND import_id = $2 AND state = 'running'),
       (SELECT count(*) FROM pg_locks WHERE NOT granted)`, project, importID).Scan(&running, &waiting); err != nil {
			t.Fatal(err)
		}
		if running == 1 && waiting > 0 {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("the import %s did not start waiting for the locked parent", importID)
}

// seedChildCounter creates the child counter of parent: the reservation of
// child ids then updates it without checking the parent, so a test holding
// the parent FOR UPDATE stops the import only in its write transaction.
func seedChildCounter(t *testing.T, pool *pgxpool.Pool, parent string) {
	t.Helper()
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO child_counters (parent_id, last_child) VALUES ($1, 0) ON CONFLICT (parent_id) DO NOTHING`, parent); err != nil {
		t.Fatalf("child counter of %s: %v", parent, err)
	}
}

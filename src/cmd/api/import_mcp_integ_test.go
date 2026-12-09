package main

// import_mcp_integ_test.go — matrix rows 101, 102 and 103 (US-1, SC-001,
// SC-002, SC-007, SC-011, SC-018, FR-009, INV-19, INV-25): skein_import on
// the published MCP entry of the production router, over a storage stub that
// speaks the S3 calls the server and the upload form make.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"skein-api/internal/apikeys"
	"skein-api/internal/auth"
	"skein-api/internal/config"
	"skein-api/internal/dependencies"
	"skein-api/internal/handler"
	"skein-api/internal/imports"
	"skein-api/internal/issues"
	"skein-api/internal/notifications"
	"skein-api/internal/projects"
	"skein-api/internal/search"
	"skein-api/internal/storage"
	"skein-api/internal/testsupport"
	"skein-api/internal/users"
)

// ---------------------------------------------------------------- storage

const s3StubBucket = "import-stub"

// s3Stub is an object storage over HTTP for the S3 calls of this server:
// the probe and the bucket calls of the start, the POST of an upload form,
// and PUT, ranged GET, HEAD and DELETE of objects. It checks no signature.
type s3Stub struct {
	srv  *httptest.Server
	mu   sync.Mutex
	objs map[string][]byte
	// gets counts the reads (GET and HEAD) of each key.
	gets map[string]int
}

func newS3Stub(t *testing.T) *s3Stub {
	t.Helper()
	s := &s3Stub{objs: map[string][]byte{}, gets: map[string]int{}}
	s.srv = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *s3Stub) object(key string) ([]byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	data, ok := s.objs[key]
	return data, ok
}

// reads is how many times key was read (GET or HEAD) so far.
func (s *s3Stub) reads(key string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.gets[key]
}

func (s *s3Stub) serve(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/")
	bucket, key, _ := strings.Cut(path, "/")
	switch {
	case bucket == "":
		w.Header().Set("Content-Type", "application/xml")
		_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?><ListAllMyBucketsResult><Owner><ID>stub</ID></Owner>`+
			`<Buckets><Bucket><Name>`+s3StubBucket+`</Name><CreationDate>2026-01-01T00:00:00.000Z</CreationDate></Bucket></Buckets></ListAllMyBucketsResult>`)
	case key == "" && r.Method == http.MethodPost:
		s.postForm(w, r)
	case key == "" && r.Method == http.MethodGet && r.URL.Query().Has("location"):
		w.Header().Set("Content-Type", "application/xml")
		_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?><LocationConstraint>us-east-1</LocationConstraint>`)
	case key == "":
		w.WriteHeader(http.StatusOK)
	case r.Method == http.MethodPut:
		data, err := readS3Body(r)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		s.mu.Lock()
		s.objs[key] = data
		s.mu.Unlock()
		w.Header().Set("ETag", `"stub"`)
		w.WriteHeader(http.StatusOK)
	case r.Method == http.MethodGet || r.Method == http.MethodHead:
		s.mu.Lock()
		s.gets[key]++
		s.mu.Unlock()
		data, ok := s.object(key)
		if !ok {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusNotFound)
			if r.Method == http.MethodGet {
				_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>NoSuchKey</Code><Message>no such key</Message></Error>`)
			}
			return
		}
		w.Header().Set("ETag", `"stub"`)
		w.Header().Set("Last-Modified", time.Now().UTC().Format(http.TimeFormat))
		body, status := data, http.StatusOK
		if from, to, ok := byteRange(r.Header.Get("Range")); ok && len(data) > 0 && from < len(data) {
			to = min(to, len(data)-1)
			body, status = data[from:to+1], http.StatusPartialContent
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", from, to, len(data)))
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.WriteHeader(status)
		if r.Method == http.MethodGet {
			_, _ = w.Write(body)
		}
	case r.Method == http.MethodDelete:
		s.mu.Lock()
		delete(s.objs, key)
		s.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusBadRequest)
	}
}

// postForm stores the file of a POST upload form under its key field.
func (s *s3Stub) postForm(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	key := r.FormValue("key")
	file, _, err := r.FormFile("file")
	if key == "" || err != nil {
		http.Error(w, "a form needs key and file", http.StatusBadRequest)
		return
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(file)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	s.objs[key] = data
	s.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

// readS3Body reads the body of a PUT, decoding the aws-chunked encoding of
// a streaming signature.
func readS3Body(r *http.Request) ([]byte, error) {
	if !strings.HasPrefix(r.Header.Get("X-Amz-Content-Sha256"), "STREAMING-") &&
		!strings.Contains(r.Header.Get("Content-Encoding"), "aws-chunked") {
		return io.ReadAll(r.Body)
	}
	br := bufio.NewReader(r.Body)
	var out []byte
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			return nil, fmt.Errorf("chunk header: %w", err)
		}
		sizeHex, _, _ := strings.Cut(strings.TrimSpace(line), ";")
		size, err := strconv.ParseInt(sizeHex, 16, 64)
		if err != nil {
			return nil, fmt.Errorf("chunk size %q: %w", sizeHex, err)
		}
		if size == 0 {
			return out, nil
		}
		chunk := make([]byte, size)
		if _, err := io.ReadFull(br, chunk); err != nil {
			return nil, fmt.Errorf("chunk body: %w", err)
		}
		out = append(out, chunk...)
		if _, err := br.ReadString('\n'); err != nil {
			return nil, fmt.Errorf("chunk end: %w", err)
		}
	}
}

// byteRange parses "bytes=a-b".
func byteRange(h string) (int, int, bool) {
	spec, ok := strings.CutPrefix(h, "bytes=")
	if !ok {
		return 0, 0, false
	}
	a, b, ok := strings.Cut(spec, "-")
	if !ok {
		return 0, 0, false
	}
	from, err1 := strconv.Atoi(a)
	to, err2 := strconv.Atoi(b)
	if err1 != nil || err2 != nil || to < from {
		return 0, 0, false
	}
	return from, to, true
}

// s3StubEnv is the configuration of the server for the stub.
func s3StubEnv(s *s3Stub) []string {
	return []string{"S3_URL=" + s.srv.URL, "S3_ACCESS_KEY=stub-access", "S3_SECRET_KEY=stub-secret-key",
		"S3_BUCKET=" + s3StubBucket, "S3_REGION=us-east-1"}
}

// ---------------------------------------------------------------- clock

// importWindowClock is the system clock whose response window W the test
// ends on demand; other timers are the system's.
type importWindowClock struct {
	imports.SystemClock
	mu    sync.Mutex
	fired chan time.Time
}

type importManualTimer struct{ c <-chan time.Time }

func (m importManualTimer) C() <-chan time.Time { return m.c }
func (importManualTimer) Stop() bool            { return true }

type importSystemTimer struct{ t *time.Timer }

func (s importSystemTimer) C() <-chan time.Time { return s.t.C }
func (s importSystemTimer) Stop() bool          { return s.t.Stop() }

func (c *importWindowClock) NewTimer(d time.Duration) imports.Timer {
	if d != imports.ResponseWindow {
		return importSystemTimer{time.NewTimer(d)}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return importManualTimer{c.fired}
}

// fire ends every response window open now.
func (c *importWindowClock) fire() {
	c.mu.Lock()
	defer c.mu.Unlock()
	close(c.fired)
	c.fired = make(chan time.Time)
}

// ---------------------------------------------------------------- stack

// importStack is the production router with storage on the stub, its MCP
// listener served over HTTP at the agent public URL, and a user with a key,
// a project and an issue the manifests hang under.
type importStack struct {
	t       *testing.T
	pool    *pgxpool.Pool
	s3      *s3Stub
	agent   *httptest.Server
	routers servingRouters
	clock   *importWindowClock
	user    uuid.UUID
	key     string
	session string
	project uuid.UUID
	prefix  string
	parent  string
}

func newImportStack(t *testing.T) *importStack {
	t.Helper()
	pool := testsupport.NewTestPool(t)
	ctx := context.Background()
	stub := newS3Stub(t)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	agent := &httptest.Server{Listener: ln, Config: &http.Server{}}
	t.Setenv("DATABASE_URL", os.Getenv(testsupport.TestDatabaseURL))
	t.Setenv("SKEIN_INTERNAL_SECRET", wiringInternalSecret)
	t.Setenv("ENVIRONMENT", "development")
	t.Setenv("SKEIN_AGENT_PUBLIC_URL", "http://"+ln.Addr().String())
	for _, kv := range s3StubEnv(stub) {
		k, v, _ := strings.Cut(kv, "=")
		t.Setenv(k, v)
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	s3Client, err := storage.NewS3Client(ctx, storage.S3Config{Endpoint: cfg.S3URL, AccessKey: cfg.S3AccessKey,
		SecretKey: cfg.S3SecretKey, Bucket: cfg.S3Bucket, Region: cfg.S3Region})
	if err != nil {
		t.Fatalf("S3 client on the stub: %v", err)
	}

	user, _ := testsupport.SeedUser(t, pool, "user")
	project, prefix := testsupport.SeedProject(t, pool, user, "impmcp")
	parent := testsupport.SeedIssue(t, pool, project, user, prefix+"-1", "Parent of the imports", "open", 2)
	seedImportChildCounter(t, pool, parent)
	t.Cleanup(func() {
		for _, q := range []string{
			`DELETE FROM import_attempts WHERE project_id = $1 OR owner_project_id = $1`,
			`DELETE FROM imports WHERE project_id = $1`,
			`DELETE FROM import_uploads WHERE project_id = $1`,
		} {
			if _, err := pool.Exec(context.Background(), q, project); err != nil {
				t.Errorf("removing the imports of the test project: %v", err)
			}
		}
	})
	plain, keyPrefix, hash, err := auth.GenerateAPIKey(auth.MinBcryptCost)
	if err != nil {
		t.Fatal(err)
	}
	keyID, _, err := testsupport.CreateOwnerKey(ctx, pool, user, "import over mcp", keyPrefix, hash)
	if err != nil {
		t.Fatalf("create a key: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM api_keys WHERE id = $1`, keyID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM agents WHERE user_id = $1`, user)
	})

	issuesStore := issues.NewStore(pool)
	depsStore := dependencies.NewStore(pool)
	projectsStore := projects.NewStore(pool)
	searchSvc, err := search.NewService(search.NewStore(pool), nil, 0)
	if err != nil {
		t.Fatalf("search.NewService: %v", err)
	}
	routers := buildRouter(
		pool, cfg,
		nil, handler.NewProjectsHandler(pool, nil), nil,
		handler.NewIssuesHandler(pool, projectsStore, depsStore),
		handler.NewDependenciesHandler(pool, depsStore, issuesStore),
		handler.NewReadyHandler(pool, depsStore),
		handler.NewSearchHandler(searchSvc),
		nil, handler.NewBulkHandler(pool, issuesStore),
		nil, nil, nil,
		handler.NewIssuesAllHandler(pool, issuesStore, nil),
		nil, nil,
		users.NewStore(pool, auth.MinBcryptCost, apikeys.New(pool), "local", "", nil),
		issuesStore, depsStore, projectsStore, notifications.NewStore(pool), nil, searchSvc,
		s3Client,
		nil, nil, nil, nil, nil, nil, nil, nil, nil,
	)
	clock := &importWindowClock{fired: make(chan time.Time)}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := routers.imports.Executor.Stop(ctx); err != nil {
			t.Errorf("stopping the import executor: %v", err)
		}
	})
	agent.Config.Handler = routers.mcp
	agent.Start()
	t.Cleanup(agent.Close)

	s := &importStack{t: t, pool: pool, s3: stub, agent: agent, routers: routers, clock: clock,
		user: user, key: plain, project: project, prefix: prefix, parent: parent}
	s.session = s.initialize()
	return s
}

// useWindowClock puts the test's clock on the intake /mcp uses.
func (s *importStack) useWindowClock() { s.routers.imports.Intake.Clock = s.clock }

// rpc posts one JSON-RPC message to /mcp of the listener.
func (s *importStack) rpc(ctx context.Context, method string, params any) (*http.Response, map[string]any, error) {
	raw, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	if err != nil {
		return nil, nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.agent.URL+"/mcp", bytes.NewReader(raw))
	if err != nil {
		return nil, nil, err
	}
	mcpHeaders(s.key, s.session)(req.Header)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp, nil, err
	}
	var out map[string]any
	if resp.StatusCode == http.StatusOK && len(body) > 0 {
		if err := json.Unmarshal(body, &out); err != nil {
			return resp, nil, fmt.Errorf("%s: not JSON: %w\n%s", method, err, body)
		}
	}
	return resp, out, nil
}

func (s *importStack) initialize() string {
	s.t.Helper()
	resp, out, err := s.rpc(context.Background(), "initialize", map[string]any{"protocolVersion": "2025-06-18",
		"capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "import-test", "version": "1"}})
	if err != nil || resp.StatusCode != http.StatusOK || out["error"] != nil {
		s.t.Fatalf("initialize: %v %v", err, out)
	}
	sid := resp.Header.Get("Mcp-Session-Id")
	if sid == "" {
		s.t.Fatal("initialize gave no session")
	}
	return sid
}

// toolCtx calls skein_import within ctx; ok is false when the call did not
// come back (the caller went away).
func (s *importStack) toolCtx(ctx context.Context, args map[string]any) (toolResult, bool) {
	s.t.Helper()
	resp, out, err := s.rpc(ctx, "tools/call", map[string]any{"name": "skein_import", "arguments": args})
	if err != nil {
		if ctx.Err() != nil {
			return toolResult{}, false
		}
		s.t.Fatalf("tools/call skein_import: %v", err)
	}
	if resp.StatusCode != http.StatusOK || out["error"] != nil {
		s.t.Fatalf("tools/call skein_import: %d %v", resp.StatusCode, out)
	}
	result, _ := out["result"].(map[string]any)
	isErr, _ := result["isError"].(bool)
	content, _ := result["content"].([]any)
	var text string
	if len(content) > 0 {
		if c, ok := content[0].(map[string]any); ok {
			text, _ = c["text"].(string)
		}
	}
	return toolResult{text: text, isError: isErr}, true
}

func (s *importStack) tool(args map[string]any) toolResult {
	s.t.Helper()
	res, _ := s.toolCtx(context.Background(), args)
	return res
}

// importPermit is the answer of action permit.
type importPermit struct {
	UploadID      string `json:"uploadId"`
	DescriptorURL string `json:"descriptorUrl"`
	Token         string `json:"token"`
	HelperURL     string `json:"helperUrl"`
}

func (s *importStack) permit(size int) importPermit {
	s.t.Helper()
	res := s.tool(map[string]any{"action": "permit", "project": s.project.String(),
		"filename": "plan.json", "sizeBytes": float64(size)})
	if res.isError {
		s.t.Fatalf("permit: %s", res.text)
	}
	var p importPermit
	if err := json.Unmarshal([]byte(res.text), &p); err != nil || p.UploadID == "" {
		s.t.Fatalf("permit answer %s: %v", res.text, err)
	}
	return p
}

// upload uploads data the way the helper does: the form from the
// descriptor, then a POST of the form to the storage.
func (s *importStack) upload(data []byte) string {
	s.t.Helper()
	p := s.permit(len(data))
	req, err := http.NewRequest(http.MethodGet, p.DescriptorURL, nil)
	if err != nil {
		s.t.Fatal(err)
	}
	req.Header.Set(imports.TokenHeader, p.Token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		s.t.Fatalf("GET the descriptor: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	var form imports.Descriptor
	if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&form) != nil {
		s.t.Fatalf("GET the descriptor = %d", resp.StatusCode)
	}
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	for k, v := range form.Fields {
		_ = mw.WriteField(k, v)
	}
	fw, _ := mw.CreateFormFile("file", "plan.json")
	_, _ = fw.Write(data)
	_ = mw.Close()
	post, err := http.Post(form.URL, mw.FormDataContentType(), &body)
	if err != nil {
		s.t.Fatalf("POST the form: %v", err)
	}
	_ = post.Body.Close()
	if post.StatusCode/100 != 2 {
		s.t.Fatalf("POST the form = %d", post.StatusCode)
	}
	return p.UploadID
}

func (s *importStack) importArgs(uploadID string, extra map[string]any) map[string]any {
	args := map[string]any{"action": "import", "uploadId": uploadID, "kind": "directed"}
	for k, v := range extra {
		args[k] = v
	}
	return args
}

// result downloads the result file a token names.
func (s *importStack) result(url, token string) imports.ResultDocument {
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
	var doc imports.ResultDocument
	if resp.StatusCode != http.StatusOK {
		s.t.Fatalf("GET the result = %d", resp.StatusCode)
	}
	if err := json.NewDecoder(resp.Body).Decode(&doc); err != nil {
		s.t.Fatalf("decode the result: %v", err)
	}
	return doc
}

// manifest is a manifest of the project under the stack's parent issue.
func (s *importStack) manifest(importID string, items, edges []string) []byte {
	var b strings.Builder
	fmt.Fprintf(&b, `{"schema":"skein-import/v1","importId":%q,"project":%q,"root":{"parentId":%q},"items":[%s]`,
		importID, s.project.String(), s.parent, strings.Join(items, ","))
	if edges != nil {
		b.WriteString(`,"edges":[` + strings.Join(edges, ",") + "]")
	}
	b.WriteString("}")
	return []byte(b.String())
}

func importItem(key, members string) string {
	s := fmt.Sprintf(`{"key":%q,"type":"task","title":"Task %s"`, key, key)
	if members != "" {
		s += "," + members
	}
	return s + "}"
}

func (s *importStack) count(sql string, args ...any) int {
	s.t.Helper()
	var n int
	if err := s.pool.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		s.t.Fatalf("%s: %v", sql, err)
	}
	return n
}

// rows is the count of the rows of issues, edges and events of the project.
func (s *importStack) rows() [3]int {
	return [3]int{
		s.count(`SELECT count(*) FROM issues WHERE project_id = $1`, s.project),
		s.count(`SELECT count(*) FROM dependencies d JOIN issues i ON i.id = d.from_id WHERE i.project_id = $1`, s.project),
		s.count(`SELECT count(*) FROM events WHERE project_id = $1`, s.project),
	}
}

// lockParent holds the parent issue FOR UPDATE until the returned function
// runs: an import under it waits in its write.
func (s *importStack) lockParent() (pgx.Tx, func()) {
	s.t.Helper()
	tx, err := s.pool.Begin(context.Background())
	if err != nil {
		s.t.Fatal(err)
	}
	if _, err := tx.Exec(context.Background(), `SELECT 1 FROM issues WHERE id = $1 FOR UPDATE`, s.parent); err != nil {
		s.t.Fatal(err)
	}
	once := sync.Once{}
	release := func() { once.Do(func() { _ = tx.Rollback(context.Background()) }) }
	s.t.Cleanup(release)
	return tx, release
}

// waitFor polls cond until it holds, at most d.
func (s *importStack) waitFor(d time.Duration, what string, cond func() bool) {
	s.t.Helper()
	deadline := time.Now().Add(d)
	for !cond() {
		if time.Now().After(deadline) {
			s.t.Fatalf("%s did not happen within %v", what, d)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// waitBlocked waits until the import importID is running and some session
// waits for a lock.
func (s *importStack) waitBlocked(importID string) uuid.UUID {
	s.t.Helper()
	var record uuid.UUID
	s.waitFor(15*time.Second, "the import "+importID+" waiting for the locked parent", func() bool {
		err := s.pool.QueryRow(context.Background(),
			`SELECT id FROM imports WHERE project_id = $1 AND import_id = $2 AND state = 'running'`,
			s.project, importID).Scan(&record)
		return err == nil && s.count(`SELECT count(*) FROM pg_locks WHERE NOT granted`) > 0
	})
	return record
}

// admittedSlots is the number of slots of calls admitted and not yet given
// to a record or a report.
func (s *importStack) admittedSlots() int {
	return s.count(`SELECT count(*) FROM import_report_slots WHERE user_id = $1 AND state = 'admitted'`, s.user)
}

// importAnswer decodes the members of an answer the tests read.
type importAnswer struct {
	State           string                    `json:"state"`
	Error           string                    `json:"error"`
	ImportID        string                    `json:"importId"`
	Warnings        *int                      `json:"warnings"`
	ErrorCount      int                       `json:"errorCount"`
	ErrorCodes      map[string]int            `json:"errorCodes"`
	Errors          []imports.BriefDiagnostic `json:"errors"`
	ResultURL       string                    `json:"resultUrl"`
	ResultToken     string                    `json:"resultToken"`
	RetryAfter      *int                      `json:"retryAfter"`
	SummaryRaw      json.RawMessage           `json:"summary"`
	ResultExpiresAt *time.Time                `json:"resultExpiresAt"`
}

func decodeAnswer(t *testing.T, res toolResult) importAnswer {
	t.Helper()
	var a importAnswer
	if err := json.Unmarshal([]byte(res.text), &a); err != nil {
		t.Fatalf("decode the answer %s: %v", res.text, err)
	}
	return a
}

// answerKeys is the order of the top-level members of an answer.
func answerKeys(t *testing.T, text string) []string {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(text))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		t.Fatalf("not a JSON object: %s", text)
	}
	var keys []string
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			t.Fatal(err)
		}
		keys = append(keys, tok.(string))
		var skip json.RawMessage
		if err := dec.Decode(&skip); err != nil {
			t.Fatal(err)
		}
	}
	return keys
}

// ---------------------------------------------------------------- row 101

// TestImportMCP_WholeScenario — matrix row 101 (US-1): through MCP, a
// permission, the token in a file, the served helper as a child process
// uploading to the storage, the import, and the result file by its token:
// the tree is created with its edges and statuses.
func TestImportMCP_WholeScenario(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 is needed to run the upload helper")
	}
	s := newImportStack(t)
	data := s.manifest("whole-scenario", []string{
		`{"key":"epic","type":"epic","title":"Redesign the checkout","priority":1}`,
		`{"key":"form","parent":"epic","type":"feature","title":"Single-page form","status":"in_progress"}`,
		`{"key":"validation","parent":"form","type":"task","title":"Validate inline"}`,
		`{"key":"payment","parent":"form","type":"task","title":"Payment methods","unassigned":true}`,
		`{"key":"old","parent":"epic","type":"task","title":"Old wizard","status":"closed","closeOutcome":"superseded","closedReason":"replaced","closeTarget":"form"}`,
		`{"key":"rollout","parent":"epic","type":"chore","title":"Roll out","status":"deferred"}`,
	}, []string{
		`{"from":"payment","to":"validation","type":"blocks"}`,
		`{"from":"rollout","to":"form","type":"waits-for","gate":"all-children"}`,
	})
	p := s.permit(len(data))

	dir := t.TempDir()
	helper := filepath.Join(dir, "skein-import-upload.py")
	resp, err := http.Get(p.HelperURL)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET the helper: %v", err)
	}
	src, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	tokenFile, manifestFile := filepath.Join(dir, "token"), filepath.Join(dir, "plan.json")
	for path, content := range map[string][]byte{helper: src, tokenFile: []byte(p.Token), manifestFile: data} {
		if err := os.WriteFile(path, content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	out, err := exec.Command(python, helper, p.DescriptorURL, tokenFile, manifestFile).CombinedOutput()
	if err != nil {
		t.Fatalf("the helper: %v\n%s", err, out)
	}
	if strings.Contains(string(out), p.Token) {
		t.Errorf("the helper printed the token: %s", out)
	}

	res := s.tool(s.importArgs(p.UploadID, nil))
	if res.isError {
		t.Fatalf("import: %s", res.text)
	}
	a := decodeAnswer(t, res)
	if a.State != imports.ResultSucceeded {
		t.Fatalf("state = %s, want succeeded: %s", a.State, res.text)
	}
	doc := s.result(a.ResultURL, a.ResultToken)
	ids := map[string]string{}
	for _, it := range doc.Items {
		ids[it.Key] = it.ID
	}
	if len(ids) != 6 {
		t.Fatalf("the result names %d items, want 6: %+v", len(doc.Items), doc.Items)
	}
	parentOf := func(key string) string {
		// The parent-child edge holds the parent (issues.parent_id is frozen).
		var parent string
		err := s.pool.QueryRow(context.Background(),
			`SELECT to_id FROM dependencies WHERE from_id = $1 AND type = 'parent-child'`, ids[key]).Scan(&parent)
		if errors.Is(err, pgx.ErrNoRows) {
			return ""
		}
		if err != nil {
			t.Fatalf("parent of %s: %v", key, err)
		}
		return parent
	}
	status := func(key string) string {
		var st string
		if err := s.pool.QueryRow(context.Background(), `SELECT status FROM issues WHERE id = $1`, ids[key]).Scan(&st); err != nil {
			t.Fatal(err)
		}
		return st
	}
	for key, parent := range map[string]string{"epic": s.parent, "form": ids["epic"], "validation": ids["form"],
		"payment": ids["form"], "old": ids["epic"], "rollout": ids["epic"]} {
		if got := parentOf(key); got != parent {
			t.Errorf("parent of %s = %q, want %q", key, got, parent)
		}
	}
	for key, want := range map[string]string{"epic": "open", "form": "in_progress", "old": "closed", "rollout": "deferred"} {
		if got := status(key); got != want {
			t.Errorf("status of %s = %s, want %s", key, got, want)
		}
	}
	for _, e := range []struct{ from, to, typ string }{
		{ids["payment"], ids["validation"], "blocks"}, {ids["rollout"], ids["form"], "waits-for"}, {ids["form"], ids["old"], "supersedes"}, // the successor supersedes the closed item
	} {
		if n := s.count(`SELECT count(*) FROM dependencies WHERE from_id = $1 AND to_id = $2 AND type = $3`, e.from, e.to, e.typ); n != 1 {
			t.Errorf("edge %s -%s-> %s: %d rows, want 1", e.from, e.typ, e.to, n)
		}
	}
}

// ---------------------------------------------------------------- row 102

// TestImportMCP_PublishedEntry — matrix row 102 (SC-011, SC-002, FR-009,
// SC-018): the answers of an import by uploadId on the published MCP entry.
func TestImportMCP_PublishedEntry(t *testing.T) {
	s := newImportStack(t)

	t.Run("one item and the reference import: one form", func(t *testing.T) {
		s.t = t
		small := s.tool(s.importArgs(s.upload(s.manifest("one-item", []string{importItem("a", "")}, nil)), nil))
		big := s.tool(s.importArgs(s.upload(s.manifest("reference", []string{
			`{"key":"epic","type":"epic","title":"Epic"}`,
			`{"key":"f1","parent":"epic","type":"feature","title":"F1"}`,
			`{"key":"f2","parent":"epic","type":"feature","title":"F2"}`,
			`{"key":"t1","parent":"f1","type":"task","title":"T1"}`,
			`{"key":"t2","parent":"f1","type":"task","title":"T2"}`,
			`{"key":"t3","parent":"f2","type":"task","title":"T3"}`,
		}, []string{`{"from":"t2","to":"t1","type":"blocks"}`, `{"from":"t3","to":"t1","type":"related"}`})), nil))
		for _, res := range []toolResult{small, big} {
			if res.isError {
				t.Fatalf("import: %s", res.text)
			}
		}
		if a, b := answerKeys(t, small.text), answerKeys(t, big.text); strings.Join(a, ",") != strings.Join(b, ",") {
			t.Errorf("the answers differ in members: %v and %v", a, b)
		}
		for _, res := range []toolResult{small, big} {
			if strings.Contains(res.text, s.prefix+"-") {
				t.Errorf("an answer carries issue ids: %s", res.text)
			}
			a := decodeAnswer(t, res)
			if doc := s.result(a.ResultURL, a.ResultToken); doc.State != imports.ResultSucceeded {
				t.Errorf("the result file of %s is %s", a.ImportID, doc.State)
			}
		}
	})

	defects := func(importID string, n int) []byte {
		items := []string{importItem("a", "")}
		for i := range n {
			items = append(items, importItem(fmt.Sprintf("bad%d", i), fmt.Sprintf(`"parent":"missing%d"`, i)))
		}
		return s.manifest(importID, items, nil)
	}
	t.Run("up to five defects all, more the first five and errorCount", func(t *testing.T) {
		s.t = t
		for _, n := range []int{5, 7} {
			a := decodeAnswer(t, s.tool(s.importArgs(s.upload(defects(fmt.Sprintf("defects-%d", n), n)), nil)))
			if a.Error != "import_rejected" || a.ErrorCount != n || len(a.Errors) != min(n, 5) {
				t.Errorf("%d defects: %s, errorCount %d, %d errors; want import_rejected, %d, %d",
					n, a.Error, a.ErrorCount, len(a.Errors), n, min(n, 5))
			}
		}
	})

	// The defects of every phase in one file: parse, graph and database.
	hidden := uuid.NewString()
	multiphase := s.manifest("multiphase", []string{
		importItem("a", ""), importItem("a", ""), importItem("b", `"status":"closed"`),
		importItem("c", `"componentIds":["`+hidden+`"]`), importItem("d", ""), importItem("e", `"x":1`),
		importItem("f", `"status":"closed","closeOutcome":"duplicate"`),
		importItem("g", `"status":"closed","closeOutcome":"done","closeTarget":"d"`),
	}, []string{
		`{"from":"b","to":"zz","type":"blocks"}`, `{"from":"c","to":"d","type":"blocks"}`, `{"from":"d","to":"c","type":"blocks"}`,
		`{"from":"d","toId":"` + s.prefix + `-999999","type":"blocks"}`, `{"from":"e","to":"e","type":"related"}`,
		`{"from":"e","to":"d","type":"blocks","gate":"all-children"}`,
		`{"from":"e","to":"d","type":"related"}`, `{"from":"e","to":"d","type":"related"}`,
	})
	t.Run("twelve and more codes: ten codes and other", func(t *testing.T) {
		s.t = t
		res := s.tool(s.importArgs(s.upload(multiphase), nil))
		a := decodeAnswer(t, res)
		doc := s.result(a.ResultURL, a.ResultToken)
		all := map[string]int{}
		for _, e := range doc.Errors {
			all[e.Code]++
		}
		if len(all) < 12 {
			t.Fatalf("the file gives %d codes, want at least 12: %v", len(all), all)
		}
		if len(a.ErrorCodes) != 11 || a.ErrorCodes["other"] == 0 {
			t.Fatalf("errorCodes %v: want ten codes and other", a.ErrorCodes)
		}
		sum, rest := 0, 0
		for code, n := range a.ErrorCodes {
			sum += n
			if code != "other" && all[code] != n {
				t.Errorf("errorCodes[%s] = %d, the report has %d", code, n, all[code])
			}
		}
		for code, n := range all {
			if _, named := a.ErrorCodes[code]; !named {
				rest += n
			}
		}
		if sum != a.ErrorCount || a.ErrorCodes["other"] != rest {
			t.Errorf("errorCodes %v: sum %d, other %d; want errorCount %d, other %d", a.ErrorCodes, sum, a.ErrorCodes["other"], a.ErrorCount, rest)
		}
	})

	t.Run("many phases: dry run and import give the same, nothing written", func(t *testing.T) {
		s.t = t
		before := s.rows()
		wet := s.tool(s.importArgs(s.upload(multiphase), map[string]any{"dryRun": false}))
		dry := s.tool(s.importArgs(s.upload(multiphase), map[string]any{"dryRun": true}))
		if after := s.rows(); after != before {
			t.Errorf("issues, edges, events %v → %v: a rejected file wrote", before, after)
		}
		w, d := decodeAnswer(t, wet), decodeAnswer(t, dry)
		if !wet.isError || !dry.isError || w.Error != "import_rejected" || d.Error != "import_rejected" {
			t.Fatalf("answers %s and %s: want both import_rejected", wet.text, dry.text)
		}
		brief := func(es []imports.BriefDiagnostic) string {
			var b strings.Builder
			for _, e := range es {
				fmt.Fprintf(&b, "%s|%s|%s;", e.Code, e.Path, e.Key)
			}
			return b.String()
		}
		if brief(w.Errors) != brief(d.Errors) {
			t.Errorf("the brief errors differ:\n%s\n%s", brief(w.Errors), brief(d.Errors))
		}
		for _, e := range w.Errors {
			if e.Code == "" || e.Path == "" {
				t.Errorf("an error without its address: %+v", e)
			}
		}
		if fmt.Sprint(w.ErrorCodes) != fmt.Sprint(d.ErrorCodes) {
			t.Errorf("errorCodes differ: %v and %v", w.ErrorCodes, d.ErrorCodes)
		}
		report := func(a importAnswer) string {
			var b strings.Builder
			for _, e := range s.result(a.ResultURL, a.ResultToken).Errors {
				fmt.Fprintf(&b, "%s|%s|%s;", e.Code, e.Path, e.Key)
			}
			return b.String()
		}
		wr, dr := report(w), report(d)
		if wr != dr || strings.Count(wr, ";") != w.ErrorCount {
			t.Errorf("the reports differ or are not whole (%d errors):\n%s\n%s", w.ErrorCount, wr, dr)
		}
	})

	t.Run("the fixed file: valid by dry run, then succeeded", func(t *testing.T) {
		s.t = t
		fixed := s.manifest("fixed", []string{importItem("a", ""), importItem("b", `"parent":"a"`)},
			[]string{`{"from":"b","to":"a","type":"related"}`})
		before := s.rows()[0]
		dry := s.tool(s.importArgs(s.upload(fixed), map[string]any{"dryRun": true}))
		if a := decodeAnswer(t, dry); dry.isError || a.State != imports.ResultValid || strings.Contains(dry.text, s.prefix+"-") {
			t.Fatalf("dry run of the fixed file: %s; want valid without ids", dry.text)
		}
		if n := s.rows()[0]; n != before {
			t.Errorf("the dry run created %d issues", n-before)
		}
		if n := s.count(`SELECT count(*) FROM imports WHERE project_id = $1 AND import_id = 'fixed'`, s.project); n != 0 {
			t.Errorf("the dry run took the importId: %d records", n)
		}
		res := s.tool(s.importArgs(s.upload(fixed), nil))
		if a := decodeAnswer(t, res); res.isError || a.State != imports.ResultSucceeded {
			t.Fatalf("import of the fixed file: %s", res.text)
		}
		if n := s.rows()[0]; n != before+2 {
			t.Errorf("the import created %d issues, want 2", n-before)
		}
	})

	t.Run("SC-018: a warning with the existing id in the file, a count in the answer", func(t *testing.T) {
		s.t = t
		existing := testsupport.SeedIssue(t, s.pool, s.project, s.user, s.prefix+"-500", "Has the ref", "open", 2)
		if _, err := s.pool.Exec(context.Background(), `UPDATE issues SET external_ref = 'ref:sc018' WHERE id = $1`, existing); err != nil {
			t.Fatal(err)
		}
		res := s.tool(s.importArgs(s.upload(s.manifest("sc018", []string{importItem("a", `"externalRef":"ref:sc018"`)}, nil)), nil))
		a := decodeAnswer(t, res)
		if res.isError || a.State != imports.ResultSucceeded || a.Warnings == nil || *a.Warnings != 1 {
			t.Fatalf("answer %s: want succeeded with one warning", res.text)
		}
		if strings.Contains(res.text, existing) {
			t.Errorf("the answer names the existing issue: %s", res.text)
		}
		doc := s.result(a.ResultURL, a.ResultToken)
		if len(doc.Warnings) != 1 || len(doc.Warnings[0].Existing) != 1 || doc.Warnings[0].Existing[0] != existing {
			t.Errorf("warnings of the result %+v: want one naming %s", doc.Warnings, existing)
		}
	})
}

// ---------------------------------------------------------------- row 103

// TestImportMCP_WindowAndSlots — matrix row 103 (INV-19, INV-25, SC-007):
// the wait of the MCP call, the report slot of a caller who goes away, and
// the session in the events of the import.
func TestImportMCP_WindowAndSlots(t *testing.T) {
	s := newImportStack(t)
	s.useWindowClock()

	t.Run("held import: in progress at W", func(t *testing.T) {
		s.t = t
		_, release := s.lockParent()
		defer release()
		up := s.upload(s.manifest("window", []string{importItem("a", "")}, nil))
		done := make(chan toolResult, 1)
		go func() { done <- s.tool(s.importArgs(up, nil)) }()
		s.waitBlocked("window")
		s.clock.fire()
		res := <-done
		a := decodeAnswer(t, res)
		if res.isError || a.State != imports.RecordRunning || a.RetryAfter == nil {
			t.Fatalf("answer %s: want running with retryAfter", res.text)
		}
		if keys := answerKeys(t, res.text); strings.Join(keys, ",") != "state,importId,retryAfter" {
			t.Errorf("members %v, want state, importId, retryAfter", keys)
		}
	})

	t.Run("cancelled before the acceptance: the slot is freed", func(t *testing.T) {
		s.t = t
		// Only admitted slots: a slot of an earlier record may be freed meanwhile.
		before := s.admittedSlots()
		data := s.manifest("cancel-before", []string{importItem("a", "")}, nil)
		up := s.upload(data)
		// The pin waits for the upload row the test holds: the call is
		// admitted and not accepted.
		tx, err := s.pool.Begin(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(context.Background()) }()
		if _, err := tx.Exec(context.Background(), `SELECT 1 FROM import_uploads WHERE id = $1 FOR UPDATE`, up); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan bool, 1)
		go func() { _, ok := s.toolCtx(ctx, s.importArgs(up, nil)); done <- ok }()
		s.waitFor(15*time.Second, "the admission of the call", func() bool { return s.admittedSlots() == before+1 })
		cancel()
		<-done
		_ = tx.Rollback(context.Background())
		s.waitFor(15*time.Second, "the release of the slot", func() bool { return s.admittedSlots() == before })
		if n := s.count(`SELECT count(*) FROM imports WHERE project_id = $1 AND import_id = 'cancel-before'`, s.project); n != 0 {
			t.Errorf("a cancelled call left %d records", n)
		}
	})

	t.Run("cancelled after the acceptance: the record keeps the slot and ends", func(t *testing.T) {
		s.t = t
		_, release := s.lockParent()
		defer release()
		up := s.upload(s.manifest("cancel-after", []string{importItem("a", "")}, nil))
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan bool, 1)
		go func() { _, ok := s.toolCtx(ctx, s.importArgs(up, nil)); done <- ok }()
		record := s.waitBlocked("cancel-after")
		cancel()
		<-done
		held := `SELECT count(*) FROM import_report_slots WHERE user_id = $1 AND import_record_id = $2 AND state = $3`
		if n := s.count(held, s.user, record, "record"); n != 1 {
			t.Fatalf("%d slots held by the record after the caller went away, want 1", n)
		}
		release()
		s.waitFor(30*time.Second, "the end of the import", func() bool {
			return s.count(`SELECT count(*) FROM imports WHERE id = $1 AND state <> 'running'`, record) == 1
		})
		var state string
		if err := s.pool.QueryRow(context.Background(), `SELECT state FROM imports WHERE id = $1`, record).Scan(&state); err != nil {
			t.Fatal(err)
		}
		if state != imports.RecordSucceeded {
			t.Errorf("the import ended %s, want succeeded: the cancellation stopped it", state)
		}
		// A success holds no report (INV-25): its slot is freed at the end,
		// not passed on.
		if n := s.count(`SELECT count(*) FROM import_report_slots WHERE import_record_id = $1`, record); n != 0 {
			t.Errorf("%d slots of the succeeded record after its end, want 0", n)
		}
	})

	t.Run("SC-007: the events carry the MCP session", func(t *testing.T) {
		s.t = t
		res := s.tool(s.importArgs(s.upload(s.manifest("session", []string{importItem("a", "")}, nil)), nil))
		a := decodeAnswer(t, res)
		if res.isError || a.State != imports.ResultSucceeded {
			t.Fatalf("import: %s", res.text)
		}
		doc := s.result(a.ResultURL, a.ResultToken)
		if len(doc.Items) != 1 {
			t.Fatalf("result items %+v", doc.Items)
		}
		total := s.count(`SELECT count(*) FROM events WHERE entity_id = $1`, doc.Items[0].ID)
		mine := s.count(`SELECT count(*) FROM events WHERE entity_id = $1 AND actor_session_id = $2`, doc.Items[0].ID, s.session)
		if total == 0 || mine != total {
			t.Errorf("%d of %d events of %s carry the session %s", mine, total, doc.Items[0].ID, s.session)
		}
	})
}

// seedImportChildCounter creates the child counter of parent: the reservation of
// child ids then updates it without checking the parent, so a test holding
// the parent FOR UPDATE stops the import only in its write transaction.
func seedImportChildCounter(t *testing.T, pool *pgxpool.Pool, parent string) {
	t.Helper()
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO child_counters (parent_id, last_child) VALUES ($1, 0) ON CONFLICT (parent_id) DO NOTHING`, parent); err != nil {
		t.Fatalf("child counter of %s: %v", parent, err)
	}
}

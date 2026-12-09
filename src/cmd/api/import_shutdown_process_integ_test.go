package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"

	"skein-api/internal/auth"
	"skein-api/internal/imports"
	"skein-api/internal/testsupport"
)

// TestImportShutdownProcess_SignalEndsTheMCPImport — matrix row 75b
// (INV-20): the built binary on a database of its own, storage on the stub.
// An import accepted through the live /mcp waits in its write transaction
// for a parent issue the test holds FOR UPDATE, with a renewed lease and far
// from E. SIGTERM: the process ends the record itself while the test still
// holds the lock — the record is failed, not import_timeout, its transaction
// is gone, the lease has not expired and E has not passed — and only then
// the lock is released. The process exits 0, nothing is under the parent and
// the importId is free.
func TestImportShutdownProcess_SignalEndsTheMCPImport(t *testing.T) {
	testsupport.NewTestPool(t) // skips without TEST_DATABASE_URL
	bin := buildAPIBinary(t)
	lns, ports := reservedPorts(t, 2)
	for _, ln := range lns {
		_ = ln.Close()
	}
	port, mcpPort := ports[0], ports[1]
	stub := newS3Stub(t)
	dbURL, pool := isolatedDatabase(t)
	env := append(s3StubEnv(stub), "SKEIN_AGENT_PUBLIC_URL=http://127.0.0.1:"+mcpPort)
	p := startAPIProcess(t, bin, dbURL, port, mcpPort, env...)

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	for request(http.MethodGet, port, "/ready", nil, nil) != http.StatusOK {
		select {
		case <-p.exited:
			t.Fatalf("the process exited (%v) before it was ready; output:\n%s", p.err, p.out.take())
		case <-ctx.Done():
			t.Fatalf("/ready did not succeed; output:\n%s", p.out.take())
		case <-time.After(100 * time.Millisecond):
		}
	}

	var admin uuid.UUID
	if err := pool.QueryRow(ctx, `SELECT id FROM users WHERE email = $1`, processAdminEmail).Scan(&admin); err != nil {
		t.Fatalf("the bootstrap admin: %v", err)
	}
	key, prefix, hash, err := auth.GenerateAPIKey(auth.MinBcryptCost)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := testsupport.CreateOwnerKey(ctx, pool, admin, "import shutdown", prefix, hash); err != nil {
		t.Fatalf("create a key: %v", err)
	}
	project, projectPrefix := testsupport.SeedProject(t, pool, admin, "impstop")
	parent := testsupport.SeedIssue(t, pool, project, admin, projectPrefix+"-1", "Parent of the import", "open", 2)
	seedImportChildCounter(t, pool, parent)

	mcpURL := "http://127.0.0.1:" + mcpPort + "/mcp"
	// rpc posts one JSON-RPC message; it also runs on a goroutine of its
	// own, so it reports a failure by an empty answer, not through t.
	rpc := func(session, method string, params any, timeout time.Duration) (map[string]any, string) {
		raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
		req, err := http.NewRequest(http.MethodPost, mcpURL, bytes.NewReader(raw))
		if err != nil {
			return nil, ""
		}
		mcpHeaders(key, session)(req.Header)
		resp, err := (&http.Client{Timeout: timeout}).Do(req)
		if err != nil {
			return nil, ""
		}
		defer func() { _ = resp.Body.Close() }()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return out, resp.Header.Get("Mcp-Session-Id")
	}
	_, sid := rpc("", "initialize", map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{},
		"clientInfo": map[string]any{"name": "import-shutdown", "version": "1"}}, 10*time.Second)
	if sid == "" {
		t.Fatalf("initialize gave no session; output:\n%s", p.out.take())
	}
	toolText := func(out map[string]any) string {
		result, _ := out["result"].(map[string]any)
		content, _ := result["content"].([]any)
		if len(content) == 0 {
			return ""
		}
		c, _ := content[0].(map[string]any)
		text, _ := c["text"].(string)
		return text
	}

	data := []byte(`{"schema":"skein-import/v1","importId":"stop-75b","project":"` + project.String() +
		`","root":{"parentId":"` + parent + `"},"items":[{"key":"a","type":"task","title":"Held"}]}`)
	permitOut, _ := rpc(sid, "tools/call", map[string]any{"name": "skein_import", "arguments": map[string]any{
		"action": "permit", "project": project.String(), "filename": "plan.json", "sizeBytes": float64(len(data))}}, 10*time.Second)
	var permit struct {
		UploadID      string `json:"uploadId"`
		DescriptorURL string `json:"descriptorUrl"`
		Token         string `json:"token"`
	}
	if err := json.Unmarshal([]byte(toolText(permitOut)), &permit); err != nil || permit.UploadID == "" {
		t.Fatalf("permit: %v %v", permitOut, err)
	}
	descReq, _ := http.NewRequest(http.MethodGet, permit.DescriptorURL, nil)
	descReq.Header.Set(imports.TokenHeader, permit.Token)
	descResp, err := http.DefaultClient.Do(descReq)
	if err != nil || descResp.StatusCode != http.StatusOK {
		t.Fatalf("GET the descriptor: %v", err)
	}
	var form imports.Descriptor
	err = json.NewDecoder(descResp.Body).Decode(&form)
	_ = descResp.Body.Close()
	if err != nil {
		t.Fatalf("decode the descriptor: %v", err)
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
	if err != nil || post.StatusCode/100 != 2 {
		t.Fatalf("POST the form: %v", err)
	}
	_, _ = io.Copy(io.Discard, post.Body)
	_ = post.Body.Close()

	// The test holds the parent: the write of the import waits for it.
	hold, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = hold.Rollback(context.Background()) }()
	var holder int
	if err := hold.QueryRow(ctx, `SELECT pg_backend_pid() FROM issues WHERE id = $1 FOR UPDATE`, parent).Scan(&holder); err != nil {
		t.Fatal(err)
	}
	go rpc(sid, "tools/call", map[string]any{"name": "skein_import", "arguments": map[string]any{
		"action": "import", "uploadId": permit.UploadID, "kind": "directed"}}, 2*time.Minute)

	var (
		record     uuid.UUID
		acceptedAt time.Time
		importPID  int
	)
	waitUntil := func(d time.Duration, what string, cond func() bool) {
		t.Helper()
		deadline := time.Now().Add(d)
		for !cond() {
			if time.Now().After(deadline) {
				t.Fatalf("%s within %v; output:\n%s", what, d, p.out.take())
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	waitUntil(30*time.Second, "the import waits for the held parent", func() bool {
		err := pool.QueryRow(ctx, `
SELECT i.id, i.accepted_at, a.pid
  FROM imports i, pg_stat_activity a
 WHERE i.project_id = $1 AND i.import_id = 'stop-75b' AND i.state = 'running'
   AND a.datname = current_database() AND $2 = ANY(pg_blocking_pids(a.pid))
 LIMIT 1`, project, holder).Scan(&record, &acceptedAt, &importPID)
		return err == nil
	})
	var firstExpiry time.Time
	if err := pool.QueryRow(ctx, `SELECT expires_at FROM import_leases WHERE import_record_id = $1`, record).Scan(&firstExpiry); err != nil {
		t.Fatalf("the lease of the record: %v", err)
	}
	var lastExpiry time.Time
	waitUntil(imports.LeaseTerm, "a pulse renews the lease", func() bool {
		err := pool.QueryRow(ctx, `SELECT expires_at FROM import_leases WHERE import_record_id = $1`, record).Scan(&lastExpiry)
		return err == nil && lastExpiry.After(firstExpiry)
	})
	var leaseValid, farFromE bool
	if err := pool.QueryRow(ctx, `SELECT $1::timestamptz > now(), now() < $2::timestamptz + make_interval(secs => $3)`,
		lastExpiry, acceptedAt, imports.ExecutionLimit.Seconds()).Scan(&leaseValid, &farFromE); err != nil {
		t.Fatal(err)
	}
	if !leaseValid || !farFromE {
		t.Fatalf("before the signal: lease valid %v, before E %v; want both", leaseValid, farFromE)
	}

	if err := p.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("SIGTERM: %v", err)
	}
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		for {
			var running bool
			if err := pool.QueryRow(context.Background(), `SELECT state = 'running' FROM imports WHERE id = $1`, record).Scan(&running); err == nil && !running {
				return
			}
			select {
			case <-p.exited:
				return
			case <-time.After(20 * time.Millisecond):
			}
		}
	}()
	select {
	case <-ended:
	case <-time.After(shutdownTimeout + 15*time.Second):
		t.Fatalf("neither the record ended nor the process exited after SIGTERM; output:\n%s", p.out.take())
	}
	var (
		state                  string
		backendGone, beforeExp bool
		beforeE                bool
	)
	if err := pool.QueryRow(context.Background(), `
SELECT i.state,
       NOT EXISTS (SELECT 1 FROM pg_locks WHERE pid = $2),
       now() < $3::timestamptz,
       now() < i.accepted_at + make_interval(secs => $4)
  FROM imports i WHERE i.id = $1`, record, importPID, lastExpiry, imports.ExecutionLimit.Seconds()).
		Scan(&state, &backendGone, &beforeExp, &beforeE); err != nil {
		t.Fatalf("reading the record: %v", err)
	}
	if state == imports.RecordRunning {
		t.Fatalf("the process exited and the record is still running: the executor of /mcp was not stopped; output:\n%s", p.out.take())
	}
	if state != imports.RecordFailed || !backendGone || !beforeExp || !beforeE {
		t.Errorf("at the end: state %s, transaction gone %v, before the lease expiry %v, before E %v; want failed and all true",
			state, backendGone, beforeExp, beforeE)
	}
	var codes []string
	if err := pool.QueryRow(context.Background(), `
SELECT COALESCE(jsonb_agg(e->>'code'), '[]'::jsonb)
  FROM import_result_snapshots s, jsonb_array_elements(s.document->'errors') e
 WHERE s.import_record_id = $1`, record).Scan(&codes); err != nil {
		t.Fatalf("codes of the record: %v", err)
	}
	for _, c := range codes {
		if c == "import_timeout" {
			t.Errorf("the record ended with import_timeout, want the end by the signal: %v", codes)
		}
	}
	_ = hold.Rollback(context.Background())

	p.waitExit(t, shutdownTimeout+15*time.Second, "after SIGTERM")
	if p.err != nil || p.cmd.ProcessState.ExitCode() != 0 {
		t.Errorf("exit after SIGTERM = %v (code %d), want 0; output:\n%s", p.err, p.cmd.ProcessState.ExitCode(), p.out.take())
	}
	// Children are held by parent-child edges (issues.parent_id is
	// frozen); the project holds the parent alone, so any other issue of
	// it is a write of the import too, edge or not.
	var children, others, holding int
	if err := pool.QueryRow(context.Background(), `
SELECT (SELECT count(*) FROM dependencies WHERE to_id = $1 AND type = 'parent-child'),
       (SELECT count(*) FROM issues WHERE project_id = $2 AND id <> $1),
       (SELECT count(*) FROM imports WHERE project_id = $2 AND import_id = 'stop-75b' AND state IN ('running', 'succeeded', 'partial'))`,
		parent, project).Scan(&children, &others, &holding); err != nil {
		t.Fatal(err)
	}
	if children != 0 || others != 0 || holding != 0 {
		t.Errorf("%d issues under the parent, %d other issues in the project and %d records holding the importId, want none",
			children, others, holding)
	}
}

package handler_test

// agent_import_test.go — the upload form and the result file of the
// issue-tree import on the MCP listener (INV-21, INV-33): matrix rows 88, 89
// and 90. Every request goes through the router the listener assembles
// (mcpentry.NewRouter) with the production handlers, the real API key check
// on /mcp and the real monitor token check, over a migrated database.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"skein-api/internal/attachments"
	"skein-api/internal/auth"
	"skein-api/internal/authz"
	"skein-api/internal/dependencies"
	"skein-api/internal/errcode"
	"skein-api/internal/handler"
	"skein-api/internal/imports"
	"skein-api/internal/mcpentry"
	"skein-api/internal/monitorcreds"
	"skein-api/internal/testsupport"
)

// importFormS3 signs a recognisable form: the storage address is fixed and
// the fields name the object key, so a form tells which upload it is for.
type importFormS3 struct{}

const importFormURL = "https://storage.test/import-bucket"

func (importFormS3) PresignedPostPolicy(_ context.Context, key, contentType string, size int64, _ time.Duration) (attachments.PostPolicy, error) {
	return attachments.PostPolicy{URL: importFormURL, Fields: map[string]string{
		"key": key, "Content-Type": contentType, "policy": "signed-" + key,
	}}, nil
}
func (importFormS3) PresignedGetURL(context.Context, string, string, time.Duration) (string, error) {
	return "", nil
}
func (importFormS3) RemoveObject(context.Context, string) error { return nil }
func (importFormS3) StatObject(context.Context, string) error   { return nil }
func (importFormS3) ListKeys(context.Context, string, func(string) error) error {
	return nil
}

// switchableResults reads through live, or through broken while down is set:
// a result service whose database cannot be read.
type switchableResults struct {
	live, broken handler.ImportResultReader
	down         atomic.Bool
}

func (s *switchableResults) Read(ctx context.Context, token string) ([]byte, error) {
	if s.down.Load() {
		return s.broken.Read(ctx, token)
	}
	return s.live.Read(ctx, token)
}

// importEnv is a project with uploads and import records, the listener's
// router over them, an API key and a monitor token of the owner.
type importEnv struct {
	t        *testing.T
	pool     *pgxpool.Pool
	router   http.Handler
	uploads  *imports.Uploads
	results  *imports.Results
	switched *switchableResults
	alice    uuid.UUID
	p, q     uuid.UUID
	qPrefix  string
	apiKey   string
}

func newImportEnv(t *testing.T) *importEnv {
	t.Helper()
	pool := testsupport.NewTestPool(t)
	ctx := context.Background()
	e := &importEnv{t: t, pool: pool}
	e.alice, _ = testsupport.SeedUser(t, pool, "user")
	e.p, _ = testsupport.SeedProject(t, pool, e.alice, "imh")
	e.q, e.qPrefix = testsupport.SeedProject(t, pool, e.alice, "imhq")
	// Registered after the projects, so it runs before their removal.
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = pool.Exec(bg, `DELETE FROM imports WHERE project_id = ANY($1)`, []uuid.UUID{e.p, e.q})
		_, _ = pool.Exec(bg, `DELETE FROM import_uploads WHERE project_id = ANY($1)`, []uuid.UUID{e.p, e.q})
	})

	plain, keyPrefix, hash, err := auth.GenerateAPIKey(auth.MinBcryptCost)
	if err != nil {
		t.Fatalf("GenerateAPIKey: %v", err)
	}
	keyID, _, err := testsupport.CreateOwnerKey(ctx, pool, e.alice, "import listener test", keyPrefix, hash)
	if err != nil {
		t.Fatalf("create api key: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM api_keys WHERE id = $1`, keyID)
	})
	e.apiKey = plain

	store := monitorcreds.New(pool, time.Hour)

	broken, err := pgxpool.New(ctx, os.Getenv(testsupport.TestDatabaseURL))
	if err != nil {
		t.Fatalf("pgxpool.New: %v", err)
	}
	broken.Close()

	e.uploads = &imports.Uploads{Pool: pool, S3: importFormS3{}, Bucket: "import-bucket",
		FormTTL: 10 * time.Minute, AgentPublicURL: "https://agents.test"}
	e.results = &imports.Results{Pool: pool, LinkTTL: 10 * time.Minute}
	e.switched = &switchableResults{live: e.results, broken: &imports.Results{Pool: broken, LinkTTL: 10 * time.Minute}}

	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	e.router = mcpentry.NewRouter(mcpentry.Deps{
		Pool:          pool,
		BcryptCost:    auth.MinBcryptCost,
		MCP:           ok,
		MonitorToken:  auth.RequireMonitorToken(store, "notifications:poll"),
		MonitorLoader: ok,
		MonitorScript: ok,
		MonitorPoll:   ok,
		ImportUpload:  handler.AgentImportUpload{Uploads: e.uploads},
		ImportResult:  handler.AgentImportResult{Results: e.switched},
		Inflight:      mcpentry.NewInflight(),
	})
	return e
}

// permit creates an upload of path (b) in project p.
func (e *importEnv) permit() imports.Permit {
	e.t.Helper()
	pr, err := e.uploads.Permit(context.Background(), imports.PermitInput{
		UserID: e.alice, ProjectID: &e.p, Filename: "tree.json", SizeBytes: 512})
	if err != nil {
		e.t.Fatalf("Permit: %v", err)
	}
	return pr
}

// uploadRow is the stored row of upload id as one JSON text.
func (e *importEnv) uploadRow(id uuid.UUID) string {
	e.t.Helper()
	var row string
	if err := e.pool.QueryRow(context.Background(),
		`SELECT to_jsonb(u)::text FROM import_uploads u WHERE id = $1`, id).Scan(&row); err != nil {
		e.t.Fatalf("read upload %s: %v", id, err)
	}
	return row
}

// failedRecord stores a failed import record of project p whose one pass
// recorded a snapshot with a finding about the issue target of project q,
// and returns the record and the snapshot.
func (e *importEnv) failedRecord(importID, target string) (uuid.UUID, uuid.UUID) {
	e.t.Helper()
	ctx := context.Background()
	var record, snapshot uuid.UUID
	if err := e.pool.QueryRow(ctx, `
INSERT INTO imports (project_id, import_id, sha256, atomic, dup_check, call_kind, state, created_by,
                     actor_session_id, defaults, executor_token, finished_at)
VALUES ($1, $2, decode(repeat('ab', 32), 'hex'), 'all', 'off', 'human', 'failed', $3,
        'mcp-session-import-listener', '{}'::jsonb, gen_random_uuid(), now())
RETURNING id`, e.p, importID, e.alice).Scan(&record); err != nil {
		e.t.Fatalf("insert an import record: %v", err)
	}
	m := &imports.Manifest{ImportID: importID,
		Items: []imports.Item{{Key: "a"}},
		Edges: []imports.Edge{{From: "a", ToID: target, Type: dependencies.DepBlocks}}}
	finding := imports.Diagnostic{Code: errcode.BlockerTargetStanding.String(), Path: "edges[0].toId", Key: "a",
		Reason: "a blocks edge cannot point at a closed issue"}
	err := pgx.BeginFunc(ctx, e.pool, func(tx pgx.Tx) error {
		s, err := imports.BuildSnapshot(ctx, tx, imports.SnapshotInput{ImportID: importID, Project: e.p,
			State: imports.ResultFailed, PassNo: 1, Manifest: m, IssueIDs: []string{""},
			EdgeStates: []string{imports.EdgeRefused}, Errors: []imports.Diagnostic{finding}})
		if err != nil {
			return err
		}
		snapshot, _, err = imports.RecordSnapshot(ctx, tx, record, e.p, 1, s, true)
		return err
	})
	if err != nil {
		e.t.Fatalf("record the snapshot: %v", err)
	}
	return record, snapshot
}

// issue issues a result token of snapshot for user.
func (e *importEnv) issue(snapshot, user uuid.UUID) imports.ResultToken {
	e.t.Helper()
	tok, err := e.results.Issue(context.Background(), imports.ResultSource{SnapshotID: snapshot},
		imports.Reader{UserID: user, Scope: authz.ForUser(user)})
	if err != nil {
		e.t.Fatalf("Issue: %v", err)
	}
	return tok
}

// get sends GET path through the router with the given headers set.
func (e *importEnv) get(path string, headers map[string]string) *httptest.ResponseRecorder {
	e.t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	for name, v := range headers {
		req.Header.Set(name, v)
	}
	rec := httptest.NewRecorder()
	e.router.ServeHTTP(rec, req)
	return rec
}

// getAll is get with every value of a header sent as a line of its own.
func (e *importEnv) getAll(path string, headers map[string][]string) *httptest.ResponseRecorder {
	e.t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	for name, values := range headers {
		for _, v := range values {
			req.Header.Add(name, v)
		}
	}
	rec := httptest.NewRecorder()
	e.router.ServeHTTP(rec, req)
	return rec
}

// refusalCases are the requests that carry no valid token where the route
// reads one: a well-formed token of nobody, an expired token, no token, the
// valid token in the query, in Authorization: Bearer, an API key in the
// token header, and the token header sent more than once (the valid token
// twice, the valid token and another).
func refusalCases(path, unknown, expired, valid, apiKey string) []struct {
	name    string
	path    string
	headers map[string][]string
} {
	return []struct {
		name    string
		path    string
		headers map[string][]string
	}{
		{"unknown token", path, map[string][]string{imports.TokenHeader: {unknown}}},
		{"expired token", path, map[string][]string{imports.TokenHeader: {expired}}},
		{"no token", path, nil},
		{"token in the query", path + "?token=" + valid, nil},
		{"token in Authorization Bearer", path, map[string][]string{"Authorization": {"Bearer " + valid}}},
		{"API key instead of the token", path, map[string][]string{imports.TokenHeader: {apiKey}}},
		{"token in X-Skein-Api-Key", path, map[string][]string{auth.HeaderAPIKey: {valid}}},
		{"the valid token twice", path, map[string][]string{imports.TokenHeader: {valid, valid}}},
		{"the valid token and another one", path, map[string][]string{imports.TokenHeader: {valid, unknown}}},
	}
}

// TestAgentImportUpload_TokenReadsItsOwnFormOnly — matrix row 88 (INV-21):
// the descriptor token in the header returns the form of its own upload;
// every request without a valid token in the header gets the same status
// and the same body, upload_not_found; every answer is not cached; reading
// changes nothing in the upload.
func TestAgentImportUpload_TokenReadsItsOwnFormOnly(t *testing.T) {
	e := newImportEnv(t)
	x, y, old := e.permit(), e.permit(), e.permit()
	if _, err := e.pool.Exec(context.Background(),
		`UPDATE import_uploads SET form_expires_at = now() - interval '1 second' WHERE id = $1`, old.UploadID); err != nil {
		t.Fatalf("expire the form: %v", err)
	}
	beforeX := e.uploadRow(x.UploadID)

	for _, pr := range []imports.Permit{x, y} {
		rec := e.get(mcpentry.PathImportUpload, map[string]string{imports.TokenHeader: pr.Token})
		if rec.Code != http.StatusOK {
			t.Fatalf("GET with the token of %s = %d, want 200; body %s", pr.UploadID, rec.Code, rec.Body.String())
		}
		if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
			t.Errorf("Cache-Control = %q, want no-store", cc)
		}
		var d struct {
			URL       string            `json:"url"`
			Fields    map[string]string `json:"fields"`
			ExpiresAt time.Time         `json:"expiresAt"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &d); err != nil {
			t.Fatalf("descriptor does not parse: %v; body %s", err, rec.Body.String())
		}
		wantKey := imports.UploadKeyPrefix + pr.UploadID.String()
		if d.URL != importFormURL || d.Fields["key"] != wantKey || d.Fields["policy"] != "signed-"+wantKey ||
			d.Fields["Content-Type"] != imports.UploadContentType {
			t.Errorf("token of %s returned the form %+v, want the form signed for key %s", pr.UploadID, d, wantKey)
		}
		if !d.ExpiresAt.Equal(pr.ExpiresAt) {
			t.Errorf("expiresAt = %v, want the term of the permission %v", d.ExpiresAt, pr.ExpiresAt)
		}
	}
	if after := e.uploadRow(x.UploadID); after != beforeX {
		t.Errorf("reading the form changed the upload:\nbefore %s\nafter  %s", beforeX, after)
	}

	unknown := imports.DescriptorTokenTag + strings.Repeat("A", imports.DescriptorTokenLength-len(imports.DescriptorTokenTag))
	cases := refusalCases(mcpentry.PathImportUpload, unknown, old.Token, x.Token, e.apiKey)
	var first []byte
	for i, tc := range cases {
		rec := e.getAll(tc.path, tc.headers)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("%s: status %d, want 422; body %s", tc.name, rec.Code, rec.Body.String())
		}
		if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
			t.Errorf("%s: Cache-Control = %q, want no-store", tc.name, cc)
		}
		var body struct {
			Error string `json:"error"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.Error != errcode.UploadNotFound.String() {
			t.Errorf("%s: body %s, want code %s", tc.name, rec.Body.String(), errcode.UploadNotFound)
		}
		if i == 0 {
			first = rec.Body.Bytes()
		} else if !bytes.Equal(rec.Body.Bytes(), first) {
			t.Errorf("%s: body %s differs from the body of %s %s", tc.name, rec.Body.String(), cases[0].name, first)
		}
	}
}

// TestAgentImportResult_TokenReadsItsOwnRendering — matrix row 89 (INV-21,
// INV-33): a result token returns the rendering it was issued for, and not
// another one; every request without a valid token in the header gets the
// same status and body, result_not_found; answers are not cached; a failed
// read of the database is result_unavailable (retryable) and the same token
// returns the same bytes afterwards, the import unchanged; a change of
// visibility after the token was issued does not change what it returns.
func TestAgentImportResult_TokenReadsItsOwnRendering(t *testing.T) {
	e := newImportEnv(t)
	target := testsupport.SeedIssue(t, e.pool, e.q, e.alice, e.qPrefix+"-1", "closed target", "closed", 2)
	recordA, snapA := e.failedRecord("listener-a", target)
	_, snapB := e.failedRecord("listener-b", target)
	tokA, tokB := e.issue(snapA, e.alice), e.issue(snapB, e.alice)
	expired := e.issue(snapA, e.alice)
	expiredDigest := sha256.Sum256([]byte(expired.Token))
	if _, err := e.pool.Exec(context.Background(),
		`UPDATE import_result_tokens SET expires_at = now() - interval '1 second' WHERE token_digest = $1`,
		expiredDigest[:]); err != nil {
		t.Fatalf("expire the token: %v", err)
	}

	read := func(tok string) *httptest.ResponseRecorder {
		t.Helper()
		return e.get(mcpentry.PathImportResult, map[string]string{imports.TokenHeader: tok})
	}
	stored := func(rendering uuid.UUID) []byte {
		t.Helper()
		var doc []byte
		if err := e.pool.QueryRow(context.Background(),
			`SELECT document FROM import_renderings WHERE id = $1`, rendering).Scan(&doc); err != nil {
			t.Fatalf("read rendering %s: %v", rendering, err)
		}
		return doc
	}
	bodies := map[string][]byte{}
	for name, tok := range map[string]imports.ResultToken{"listener-a": tokA, "listener-b": tokB} {
		rec := read(tok.Token)
		if rec.Code != http.StatusOK {
			t.Fatalf("token of %s = %d, want 200; body %s", name, rec.Code, rec.Body.String())
		}
		if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
			t.Errorf("Cache-Control = %q, want no-store", cc)
		}
		if !bytes.Equal(rec.Body.Bytes(), stored(tok.RenderingID)) {
			t.Errorf("token of %s returned %s, not the rendering it was issued for", name, rec.Body.String())
		}
		var doc struct {
			ImportID string `json:"importId"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil || doc.ImportID != name {
			t.Errorf("token of %s returned the result of import %q", name, doc.ImportID)
		}
		bodies[name] = rec.Body.Bytes()
	}

	unknown := imports.ResultTokenTag + strings.Repeat("A", imports.ResultTokenLength-len(imports.ResultTokenTag))
	cases := refusalCases(mcpentry.PathImportResult, unknown, expired.Token, tokA.Token, e.apiKey)
	var first []byte
	for i, tc := range cases {
		rec := e.getAll(tc.path, tc.headers)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("%s: status %d, want 422; body %s", tc.name, rec.Code, rec.Body.String())
		}
		if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
			t.Errorf("%s: Cache-Control = %q, want no-store", tc.name, cc)
		}
		var body struct {
			Error string `json:"error"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.Error != errcode.ResultNotFound.String() {
			t.Errorf("%s: body %s, want code %s", tc.name, rec.Body.String(), errcode.ResultNotFound)
		}
		if i == 0 {
			first = rec.Body.Bytes()
		} else if !bytes.Equal(rec.Body.Bytes(), first) {
			t.Errorf("%s: body %s differs from the body of %s %s", tc.name, rec.Body.String(), cases[0].name, first)
		}
	}

	t.Run("database read fails", func(t *testing.T) {
		record := func() string {
			var row string
			if err := e.pool.QueryRow(context.Background(),
				`SELECT to_jsonb(i)::text FROM imports i WHERE id = $1`, recordA).Scan(&row); err != nil {
				t.Fatalf("read the record: %v", err)
			}
			return row
		}
		before := record()
		e.switched.down.Store(true)
		rec := read(tokA.Token)
		e.switched.down.Store(false)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("read with the database down = %d, want 503; body %s", rec.Code, rec.Body.String())
		}
		var body struct {
			Error     string `json:"error"`
			Retryable bool   `json:"retryable"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil ||
			body.Error != errcode.ResultUnavailable.String() || !body.Retryable {
			t.Errorf("body %s, want code %s with retryable true", rec.Body.String(), errcode.ResultUnavailable)
		}
		if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
			t.Errorf("Cache-Control = %q, want no-store", cc)
		}
		again := read(tokA.Token)
		if again.Code != http.StatusOK || !bytes.Equal(again.Body.Bytes(), bodies["listener-a"]) {
			t.Errorf("after recovery: %d %s, want 200 with the bytes returned before", again.Code, again.Body.String())
		}
		if after := record(); after != before {
			t.Errorf("the failed read changed the import:\nbefore %s\nafter  %s", before, after)
		}
	})

	t.Run("visibility changes after the token is issued", func(t *testing.T) {
		bob, _ := testsupport.SeedUser(t, e.pool, "user")
		narrow := e.issue(snapA, bob)
		rec := read(narrow.Token)
		if rec.Code != http.StatusOK {
			t.Fatalf("token of bob = %d; body %s", rec.Code, rec.Body.String())
		}
		issued := rec.Body.Bytes()
		testsupport.AddProjectMember(t, e.pool, e.q, bob, "member")
		wider := read(e.issue(snapA, bob).Token)
		if bytes.Equal(wider.Body.Bytes(), issued) {
			t.Fatalf("a token issued after bob joined the project of the target returns what the earlier one does; "+
				"the change of visibility is not observable: %s", issued)
		}
		if again := read(narrow.Token); again.Code != http.StatusOK || !bytes.Equal(again.Body.Bytes(), issued) {
			t.Errorf("the earlier token now returns %d %s, want the document it was issued for %s",
				again.Code, again.Body.String(), issued)
		}
	})
}

// TestAgentImport_TokensAreNotCredentialsAndNotLogged — matrix row 90
// (INV-21, logs without secrets): an import token in X-Skein-Api-Key is
// refused 401 on /mcp and on the monitor routes; the JSON log of the
// requests of the upload form and of the result file does not hold a token.
func TestAgentImport_TokensAreNotCredentialsAndNotLogged(t *testing.T) {
	e := newImportEnv(t)
	upload := e.permit()
	target := testsupport.SeedIssue(t, e.pool, e.q, e.alice, e.qPrefix+"-1", "closed target", "closed", 2)
	_, snap := e.failedRecord("listener-log", target)
	result := e.issue(snap, e.alice)

	for _, tok := range []string{upload.Token, result.Token} {
		for _, rt := range []struct{ method, path string }{
			{http.MethodPost, mcpentry.PathMCP},
			{http.MethodGet, mcpentry.PathMonitorScript},
			{http.MethodGet, mcpentry.PathNotificationsPoll},
		} {
			req := httptest.NewRequest(rt.method, rt.path, nil)
			req.Header.Set(auth.HeaderAPIKey, tok)
			rec := httptest.NewRecorder()
			e.router.ServeHTTP(rec, req)
			if rec.Code != http.StatusUnauthorized {
				t.Errorf("%s %s with an import token (%s…) in %s = %d, want 401",
					rt.method, rt.path, tok[:4], auth.HeaderAPIKey, rec.Code)
			}
		}
	}

	var logged bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logged, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })

	e.get(mcpentry.PathImportUpload, map[string]string{imports.TokenHeader: upload.Token})
	e.get(mcpentry.PathImportUpload+"?token="+upload.Token, nil)
	e.get(mcpentry.PathImportResult, map[string]string{imports.TokenHeader: result.Token})
	e.switched.down.Store(true)
	failed := e.get(mcpentry.PathImportResult, map[string]string{imports.TokenHeader: result.Token})
	e.switched.down.Store(false)
	slog.SetDefault(previous)

	if failed.Code != http.StatusServiceUnavailable {
		t.Fatalf("the read with the database down = %d, want 503", failed.Code)
	}
	// The failed read logs an error: an empty capture would pass vacuously.
	if !strings.Contains(logged.String(), "import result: read failed") {
		t.Fatalf("the log of the failed read was not captured: %q", logged.String())
	}
	for _, tok := range []string{upload.Token, result.Token} {
		if strings.Contains(logged.String(), tok) {
			t.Errorf("the log holds an import token (%s…): %s", tok[:4], logged.String())
		}
	}
}

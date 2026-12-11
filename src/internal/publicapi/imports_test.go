package publicapi_test

// imports_test.go — the import operations of the public API over the
// product route table and the product import service (rows 106–108 of the
// import's test matrix): the kinds and limits of the bodies of the three
// routes, the answers 200, 202 and 422 against the result file the link
// serves, and the two published entries (multipart, and an import of an
// upload permitted by POST /api/v1/imports/uploads) with their findings,
// their dry runs and the rights of the key.
//
// Object storage is impStorage, in memory: a permission's form names it,
// and "posting" the form stores the file under the form's key field. The
// result link is served by the handler of the agent listener on a server
// of its own.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"skein-api/internal/apikeys"
	"skein-api/internal/attachments"
	"skein-api/internal/auth"
	"skein-api/internal/dependencies"
	"skein-api/internal/handler"
	"skein-api/internal/idempotency"
	"skein-api/internal/imports"
	"skein-api/internal/issueops"
	"skein-api/internal/issues"
	"skein-api/internal/notifications"
	"skein-api/internal/projects"
	"skein-api/internal/publicapi"
	"skein-api/internal/reminders"
	"skein-api/internal/search"
	"skein-api/internal/spaces"
	"skein-api/internal/testsupport"
	"skein-api/internal/users"
)

// ---------------------------------------------------------------- storage

// impStorageURL is the address the forms of impStorage name; nothing
// listens there: the test stores the file itself (impStorage.post).
const impStorageURL = "http://storage.imports.invalid/upload"

// impStorage is an object storage in memory for the upload forms and the
// pinned copies of the import.
type impStorage struct {
	mu   sync.Mutex
	objs map[string][]byte
}

func newImpStorage() *impStorage { return &impStorage{objs: map[string][]byte{}} }

func (s *impStorage) PresignedPostPolicy(_ context.Context, key, contentType string, size int64, _ time.Duration) (attachments.PostPolicy, error) {
	return attachments.PostPolicy{URL: impStorageURL, Fields: map[string]string{
		"key": key, "Content-Type": contentType, "policy": "size-" + strconv.FormatInt(size, 10)}}, nil
}

func (s *impStorage) PresignedGetURL(_ context.Context, key, _ string, _ time.Duration) (string, error) {
	return impStorageURL + "/" + key, nil
}

func (s *impStorage) RemoveObject(_ context.Context, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.objs, key)
	return nil
}

func (s *impStorage) StatObject(_ context.Context, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.objs[key]; !ok {
		return attachments.ErrObjectNotFound
	}
	return nil
}

func (s *impStorage) ListKeys(_ context.Context, prefix string, fn func(string) error) error {
	s.mu.Lock()
	keys := make([]string, 0, len(s.objs))
	for k := range s.objs {
		if strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
	}
	s.mu.Unlock()
	for _, k := range keys {
		if err := fn(k); err != nil {
			return err
		}
	}
	return nil
}

func (s *impStorage) GetObjectExact(_ context.Context, key string, size int64) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	data, ok := s.objs[key]
	if !ok {
		return nil, attachments.ErrObjectNotFound
	}
	if int64(len(data)) != size {
		return nil, attachments.ErrObjectSizeMismatch
	}
	return bytes.Clone(data), nil
}

func (s *impStorage) PutObject(_ context.Context, key string, data []byte, _ string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.objs[key] = bytes.Clone(data)
	return nil
}

// post stores data as the POST of a form with fields would.
func (s *impStorage) post(fields map[string]string, data []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.objs[fields["key"]] = bytes.Clone(data)
}

// ---------------------------------------------------------------- clock

// impWindowClock is the system clock whose response window W the test ends
// on demand (fire); every other timer is the system's.
type impWindowClock struct {
	imports.SystemClock
	mu    sync.Mutex
	fired chan time.Time
}

type impManualTimer struct{ c <-chan time.Time }

func (m impManualTimer) C() <-chan time.Time { return m.c }
func (impManualTimer) Stop() bool            { return true }

type impSystemTimer struct{ t *time.Timer }

func (s impSystemTimer) C() <-chan time.Time { return s.t.C }
func (s impSystemTimer) Stop() bool          { return s.t.Stop() }

func (c *impWindowClock) NewTimer(d time.Duration) imports.Timer {
	if d != imports.ResponseWindow {
		return impSystemTimer{time.NewTimer(d)}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return impManualTimer{c.fired}
}

// fire ends every response window open now.
func (c *impWindowClock) fire() {
	c.mu.Lock()
	defer c.mu.Unlock()
	close(c.fired)
	c.fired = make(chan time.Time)
}

// ---------------------------------------------------------------- rig

// importRig is the product route table with the product import service
// over impStorage, a user with a write key, a project and its parent issue
// the manifests hang under.
type importRig struct {
	t        *testing.T
	pool     *pgxpool.Pool
	h        http.Handler
	store    *impStorage
	intake   *imports.Intake
	executor *imports.Executor
	user     uuid.UUID
	key      string
	project  uuid.UUID
	prefix   string
	parent   string
	// imp are the import services the router of the rig is built with.
	imp publicapi.ImportDeps
}

func newImportRig(t *testing.T) *importRig {
	t.Helper()
	pool := testsupport.NewTestPool(t)
	store := newImpStorage()

	user, _ := testsupport.SeedUser(t, pool, "user")
	project, prefix := testsupport.SeedProject(t, pool, user, "imprest")
	parent := testsupport.SeedIssue(t, pool, project, user, prefix+"-1", "Parent of the imports", "open", 2)
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO child_counters (parent_id, last_child) VALUES ($1, 0) ON CONFLICT (parent_id) DO NOTHING`, parent); err != nil {
		t.Fatalf("child counter of %s: %v", parent, err)
	}
	t.Cleanup(func() {
		// Registered after the seeds, so it runs before they are removed.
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

	projectsStore := projects.NewStore(pool)
	issuesStore := issues.NewStore(pool)
	depsStore := dependencies.NewStore(pool)
	const linkTTL = 10 * time.Minute
	executor := imports.NewExecutor(pool, issuesStore, apikeys.New(pool), imports.SystemClock{})
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := executor.Stop(ctx); err != nil {
			t.Errorf("stopping the import executor: %v", err)
		}
	})
	results := &imports.Results{Pool: pool, LinkTTL: linkTTL}
	intake := &imports.Intake{
		Pool:     pool,
		Pinner:   &imports.Pinner{Pool: pool, IO: store, Store: attachments.NewStore(pool)},
		Checker:  imports.DBChecker{Pool: pool, Projects: projectsStore, Deps: depsStore},
		Clock:    imports.SystemClock{},
		Executor: executor,
		Results:  results,
	}
	uploads := &imports.Uploads{Pool: pool, S3: store, Bucket: "imports", FormTTL: linkTTL,
		AgentPublicURL: "http://agent.imports.invalid"}
	resultSrv := httptest.NewServer(handler.AgentImportResult{Results: results})
	t.Cleanup(resultSrv.Close)

	imp := publicapi.ImportDeps{Uploads: uploads, Intake: intake, ResultURL: resultSrv.URL + imports.ResultPath}
	h := importRouter(t, pool, store, publicapi.RouterOptions{OperationTimeout: 30 * time.Second,
		ImportReadLimit: imports.MultipartReadLimit, ReadTimeout: publicapi.ReadTimeout}, imp)
	return &importRig{t: t, pool: pool, h: h, store: store, intake: intake, executor: executor, imp: imp,
		user: user, key: rigKey(t, pool, user, impGrant(apikeys.LevelWrite)), project: project, prefix: prefix,
		parent: parent}
}

// importRouter is the router of the product route table over pool and
// store, with the import services imp and the timeouts of opts; the request
// chain, the version provider and the Idempotency middleware are the ones of
// the product.
func importRouter(t *testing.T, pool *pgxpool.Pool, store *impStorage, opts publicapi.RouterOptions,
	imp publicapi.ImportDeps) http.Handler {
	t.Helper()
	projectsStore := projects.NewStore(pool)
	issuesStore := issues.NewStore(pool)
	depsStore := dependencies.NewStore(pool)
	searchSvc, err := search.NewService(search.NewStore(pool), nil, 0)
	if err != nil {
		t.Fatalf("search.NewService: %v", err)
	}
	opts.Chain = publicapi.NewChain(publicapi.ChainOptions{
		Authenticator: auth.NewAPIKeyAuthenticator(pool, auth.MinBcryptCost),
		Executors:     publicapi.PoolExecutors{Pool: pool},
		ClientIP:      publicapi.NewClientIP(nil),
		WarmKeys:      publicapi.NewWarmKeys(15*time.Minute, 100, time.Now),
		AuthFailures:  publicapi.NewWindowLimiter(100000, time.Minute, 100, time.Now),
		Requests:      publicapi.NewWindowLimiter(100000, time.Minute, 100, time.Now),
	})
	opts.Versions = publicapi.IssueVersions{Pool: pool, Issues: issuesStore}
	opts.Idempotency = idempotency.NewMiddleware(pool, 30*time.Second)
	doc, err := publicapi.NewOpenAPIDocument("")
	if err != nil {
		t.Fatalf("NewOpenAPIDocument: %v", err)
	}
	return publicapi.NewRouter(opts, publicapi.ProductRoutes(publicapi.Deps{
		Doc: doc, Pool: pool, Projects: projectsStore,
		Users:             users.NewStore(pool, auth.MinBcryptCost, apikeys.New(pool), "local", "", nil),
		DefaultVisibility: spaces.VisibilityMembers,
		Issues:            issuesStore, Dependencies: depsStore, Search: searchSvc,
		Outcomes:      idempotency.Hooks{},
		Notifications: notifications.NewStore(pool),
		Reminders:     reminders.NewStore(pool),
		Spaces:        spaces.NewService(pool, spaces.Options{Creation: spaces.CreationAll}),
		Attachments:   issueopsAttachments(pool, store),
		Imports:       imp,
	}))
}

func impGrant(l apikeys.Level) apikeys.Grant {
	return apikeys.Grant{Level: l, Scope: apikeys.Scope{Mode: apikeys.ScopeAll}}
}

// send makes a request with key, the body as is under contentType ("" — no
// Content-Type).
func (rg *importRig) send(key, method, path, contentType string, body []byte, header map[string]string) restCall {
	rg.t.Helper()
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if key != "" {
		req.Header.Set(auth.HeaderAPIKey, key)
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	rg.h.ServeHTTP(rec, req)
	return restCall{status: rec.Code, header: rec.Header(), body: rec.Body.Bytes()}
}

// sendJSON sends v as a JSON body.
func (rg *importRig) sendJSON(key, path string, v any) restCall {
	rg.t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		rg.t.Fatalf("marshal: %v", err)
	}
	return rg.send(key, http.MethodPost, path, "application/json", raw, nil)
}

// impForm is a multipart body of an import: the part params, then the part
// file. boundary "" — the writer's own.
func impForm(t *testing.T, params map[string]any, file []byte, boundary string) (string, []byte) {
	t.Helper()
	if params == nil {
		params = map[string]any{}
	}
	raw, err := json.Marshal(params)
	if err != nil {
		t.Fatal(err)
	}
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	if boundary != "" {
		if err := mw.SetBoundary(boundary); err != nil {
			t.Fatal(err)
		}
	}
	if err := mw.WriteField(publicapi.ImportParamsPart, string(raw)); err != nil {
		t.Fatal(err)
	}
	fw, err := mw.CreateFormFile(publicapi.ImportFilePart, "plan.json")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fw.Write(file); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	return mw.FormDataContentType(), body.Bytes()
}

// multipartImport imports file in the request.
func (rg *importRig) multipartImport(key string, params map[string]any, file []byte) restCall {
	rg.t.Helper()
	ct, body := impForm(rg.t, params, file, "")
	return rg.send(key, http.MethodPost, "/api/v1/imports", ct, body, nil)
}

// permit permits an upload of size bytes in the rig's project with key.
func (rg *importRig) permit(key string, size int) restCall {
	rg.t.Helper()
	return rg.sendJSON(key, "/api/v1/imports/uploads", map[string]any{"project": rg.project.String(),
		"filename": "plan.json", "sizeBytes": size})
}

// upload permits an upload of file with the rig's key, stores the file as
// the form's POST would and returns the upload id.
func (rg *importRig) upload(file []byte) string {
	rg.t.Helper()
	a := rg.permit(rg.key, len(file))
	if a.status != http.StatusOK {
		rg.t.Fatalf("createImportUpload: %d %s", a.status, a.body)
	}
	var form publicapi.ImportUpload
	if err := json.Unmarshal(a.body, &form); err != nil || form.UploadID == uuid.Nil {
		rg.t.Fatalf("the permission %s: %v", a.body, err)
	}
	rg.store.post(form.Fields, file)
	return form.UploadID.String()
}

// uploadImport imports file through a permitted upload, with key.
func (rg *importRig) uploadImport(key string, params map[string]any, file []byte) restCall {
	rg.t.Helper()
	body := map[string]any{"uploadId": rg.upload(file)}
	for k, v := range params {
		body[k] = v
	}
	return rg.sendJSON(key, "/api/v1/imports", body)
}

// retry repeats the import importID of the rig's project.
func (rg *importRig) retry(key, importID string) restCall {
	rg.t.Helper()
	return rg.sendJSON(key, "/api/v1/imports/retry", map[string]any{"project": rg.project.String(), "importId": importID})
}

// manifest is a manifest of the rig's project under its parent issue.
func (rg *importRig) manifest(importID string, items, edges []string) []byte {
	var b strings.Builder
	fmt.Fprintf(&b, `{"schema":%q,"importId":%q,"project":%q,"root":{"parentId":%q},"items":[%s]`,
		imports.SchemaV1, importID, rg.project.String(), rg.parent, strings.Join(items, ","))
	if edges != nil {
		b.WriteString(`,"edges":[` + strings.Join(edges, ",") + "]")
	}
	b.WriteString("}")
	return []byte(b.String())
}

func impItem(key, members string) string {
	s := fmt.Sprintf(`{"key":%q,"type":"task","title":"Task %s"`, key, key)
	if members != "" {
		s += "," + members
	}
	return s + "}"
}

// defects is a manifest of one good item and n items under missing
// parents: n findings.
func (rg *importRig) defects(importID string, n int) []byte {
	items := []string{impItem("a", "")}
	for i := range n {
		items = append(items, impItem(fmt.Sprintf("bad%d", i), fmt.Sprintf(`"parent":"missing%d"`, i)))
	}
	return rg.manifest(importID, items, nil)
}

// multiphase is a manifest with defects of every phase: parse, graph and
// database.
func (rg *importRig) multiphase(importID string) []byte {
	hidden := uuid.NewString()
	return rg.manifest(importID, []string{
		impItem("a", ""), impItem("a", ""), impItem("b", `"status":"closed"`),
		impItem("c", `"componentIds":["`+hidden+`"]`), impItem("d", ""), impItem("e", `"x":1`),
		impItem("f", `"status":"closed","closeOutcome":"duplicate"`),
		impItem("g", `"status":"closed","closeOutcome":"done","closeTarget":"d"`),
	}, []string{
		`{"from":"b","to":"zz","type":"blocks"}`, `{"from":"c","to":"d","type":"blocks"}`, `{"from":"d","to":"c","type":"blocks"}`,
		`{"from":"d","toId":"` + rg.prefix + `-999999","type":"blocks"}`, `{"from":"e","to":"e","type":"related"}`,
		`{"from":"e","to":"d","type":"blocks","gate":"all-children"}`,
		`{"from":"e","to":"d","type":"related"}`, `{"from":"e","to":"d","type":"related"}`,
	})
}

// count runs a count query.
func (rg *importRig) count(sql string, args ...any) int {
	rg.t.Helper()
	var n int
	if err := rg.pool.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		rg.t.Fatalf("count: %v", err)
	}
	return n
}

// rows counts the issues, the edges and the events of the rig's project.
func (rg *importRig) rows() [3]int {
	return [3]int{
		rg.count(`SELECT count(*) FROM issues WHERE project_id = $1`, rg.project),
		rg.count(`SELECT count(*) FROM dependencies d JOIN issues i ON i.id = d.from_id WHERE i.project_id = $1`, rg.project),
		rg.count(`SELECT count(*) FROM events WHERE project_id = $1`, rg.project),
	}
}

// lockParent holds the parent issue: an accepted import waits for it.
func (rg *importRig) lockParent() func() {
	rg.t.Helper()
	tx, err := rg.pool.Begin(context.Background())
	if err != nil {
		rg.t.Fatal(err)
	}
	if _, err := tx.Exec(context.Background(), `SELECT 1 FROM issues WHERE id = $1 FOR UPDATE`, rg.parent); err != nil {
		rg.t.Fatal(err)
	}
	var once sync.Once
	release := func() { once.Do(func() { _ = tx.Rollback(context.Background()) }) }
	rg.t.Cleanup(release)
	return release
}

// waitBlocked waits until the import importID runs and some session waits
// for a lock.
func (rg *importRig) waitBlocked(importID string) {
	rg.t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		running := rg.count(`SELECT count(*) FROM imports WHERE project_id = $1 AND import_id = $2 AND state = 'running'`,
			rg.project, importID)
		if running == 1 && rg.count(`SELECT count(*) FROM pg_locks WHERE NOT granted`) > 0 {
			return
		}
		if time.Now().After(deadline) {
			rg.t.Fatalf("the import %s did not wait for the locked parent within 15s", importID)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// impAnswer is the members of an import answer the tests read.
type impAnswer struct {
	State           string                     `json:"state"`
	ImportID        string                     `json:"importId"`
	Options         imports.ResultOptions      `json:"options"`
	Code            string                     `json:"code"`
	Retryable       *bool                      `json:"retryable"`
	RetryAfter      int                        `json:"retryAfter"`
	ErrorCount      int                        `json:"errorCount"`
	ErrorCodes      map[string]int             `json:"errorCodes"`
	Errors          []imports.ReportDiagnostic `json:"errors"`
	Items           []imports.ResultItem       `json:"items"`
	ResultURL       string                     `json:"resultUrl"`
	ResultToken     string                     `json:"resultToken"`
	ResultExpiresAt *time.Time                 `json:"resultExpiresAt"`
}

func decodeImp(t *testing.T, c restCall) impAnswer {
	t.Helper()
	var a impAnswer
	if err := json.Unmarshal(c.body, &a); err != nil {
		t.Fatalf("answer %d %s: %v", c.status, c.body, err)
	}
	return a
}

// download reads the file a link names: the raw document.
func download(t *testing.T, url, token string) []byte {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set(imports.TokenHeader, token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET the result: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET the result = %d %s %v", resp.StatusCode, body, err)
	}
	return body
}

// downloaded is the result file of an answer, decoded.
func downloaded(t *testing.T, a impAnswer) imports.ResultDocument {
	t.Helper()
	var doc imports.ResultDocument
	if err := json.Unmarshal(download(t, a.ResultURL, a.ResultToken), &doc); err != nil {
		t.Fatalf("decode the result: %v", err)
	}
	return doc
}

// addresses is the addresses (code, path, key) of findings, in order.
func addresses(es []imports.ReportDiagnostic) string {
	var b strings.Builder
	for _, e := range es {
		fmt.Fprintf(&b, "%s|%s|%s;", e.Code, e.Path, e.Key)
	}
	return b.String()
}

// paddedJSON is prefix, spaces, then suffix: exactly n bytes.
func paddedJSON(prefix, suffix string, n int) []byte {
	return []byte(prefix + strings.Repeat(" ", n-len(prefix)-len(suffix)) + suffix)
}

// ---------------------------------------------------------------- row 106

// TestImportREST_BodyKinds — row 106 (INV-27): the kinds of body of the
// import routes. The JSON bodies of a repeat and of an import of an upload
// keep the limit of every route — exactly 1 MiB is read, one byte more is
// 413, another type 415, an unknown field 400; multipart is taken by the
// import route only (another route answers 415); the file has its own limit
// apart from the body's — a file exactly at it, with the parameters within
// their budget, is imported, one byte more with the same parameters is
// import_too_large, a body past «file plus envelope» is 413; a broken
// multipart is 400; Idempotency-Key is refused as on every route that does
// not take it. Red when the file limit is off while the body limit holds.
func TestImportREST_BodyKinds(t *testing.T) {
	rg := newImportRig(t)

	t.Run("JSON of a repeat and of an import of an upload: 1 MiB", func(t *testing.T) {
		for _, c := range []struct {
			name, path, prefix, code string
		}{
			{"retryImport", "/api/v1/imports/retry", `{"project":"` + rg.project.String() + `","importId":"no-such-import"`, "import_not_found"},
			{"importIssues", "/api/v1/imports", `{"uploadId":"` + uuid.NewString() + `"`, "upload_not_found"},
		} {
			at := rg.send(rg.key, http.MethodPost, c.path, "application/json", paddedJSON(c.prefix, "}", publicapi.MaxBodyBytes), nil)
			if at.status != http.StatusUnprocessableEntity || at.code() != c.code {
				t.Errorf("%s with exactly 1 MiB: %d %s, want it read: 422 %s", c.name, at.status, at.body, c.code)
			}
			over := rg.send(rg.key, http.MethodPost, c.path, "application/json", paddedJSON(c.prefix, "}", publicapi.MaxBodyBytes+1), nil)
			if over.status != http.StatusRequestEntityTooLarge || over.code() != "payload_too_large" {
				t.Errorf("%s with 1 MiB + 1: %d %s, want 413 payload_too_large", c.name, over.status, over.body)
			}
			if a := rg.send(rg.key, http.MethodPost, c.path, "text/plain", []byte(c.prefix+"}"), nil); a.status != http.StatusUnsupportedMediaType || a.code() != "unsupported_media_type" {
				t.Errorf("%s as text/plain: %d %s, want 415 unsupported_media_type", c.name, a.status, a.body)
			}
			a := rg.send(rg.key, http.MethodPost, c.path, "application/json", []byte(c.prefix+`,"nosuchfield":1}`), nil)
			if a.status != http.StatusBadRequest || a.code() != "validation_error" {
				t.Errorf("%s with an unknown field: %d %s, want 400 validation_error", c.name, a.status, a.body)
			}
			if got := a.header.Get("Connection"); got != "" {
				t.Errorf("%s read the JSON body before refusal: Connection = %q, want no header", c.name, got)
			}
		}
	})

	t.Run("the all-zero uploadId names no upload", func(t *testing.T) {
		calls := `SELECT count(*) FROM import_file_calls WHERE user_id = $1`
		before := rg.count(calls, rg.user)
		a := rg.sendJSON(rg.key, "/api/v1/imports", map[string]any{"uploadId": uuid.Nil.String()})
		if a.status != http.StatusUnprocessableEntity || a.code() != "upload_not_found" {
			t.Errorf("the all-zero uploadId: %d %s, want 422 upload_not_found", a.status, a.body)
		}
		if values := a.header.Values("Retry-After"); len(values) != 0 {
			t.Errorf("upload_not_found answered with Retry-After %v", values)
		}
		if n := rg.count(calls, rg.user); n != before {
			t.Errorf("the call naming no upload was admitted (%d calls logged)", n-before)
		}
	})

	t.Run("multipart only on the import route", func(t *testing.T) {
		ct, body := impForm(t, nil, rg.manifest("mp-elsewhere", []string{impItem("a", "")}, nil), "")
		for _, path := range []string{"/api/v1/imports/retry", "/api/v1/imports/uploads"} {
			if a := rg.send(rg.key, http.MethodPost, path, ct, body, nil); a.status != http.StatusUnsupportedMediaType || a.code() != "unsupported_media_type" {
				t.Errorf("multipart on %s: %d %s, want 415 unsupported_media_type", path, a.status, a.body)
			}
		}
	})

	// A manifest padded with spaces to exactly n bytes.
	sized := func(importID string, n int) []byte {
		m := rg.manifest(importID, []string{impItem("a", "")}, nil)
		return append(append(m[:len(m)-1:len(m)-1], bytes.Repeat([]byte(" "), n-len(m))...), '}')
	}
	t.Run("the file limit apart from the body limit", func(t *testing.T) {
		ct, body := impForm(t, nil, sized("at-limit", imports.MaxManifestBytes), "")
		if len(body) > publicapi.MaxImportBodyBytes {
			t.Fatalf("the body at the file limit is %d bytes, past the body limit %d", len(body), publicapi.MaxImportBodyBytes)
		}
		at := rg.send(rg.key, http.MethodPost, "/api/v1/imports", ct, body, nil)
		if at.status != http.StatusOK || decodeImp(t, at).State != imports.ResultSucceeded {
			t.Errorf("a file exactly at the limit: %d %.300s, want 200 succeeded", at.status, at.body)
		}
		ct, body = impForm(t, nil, sized("past-limit", imports.MaxManifestBytes+1), "")
		if len(body) > publicapi.MaxImportBodyBytes {
			t.Fatalf("the body of a file one byte past the limit is %d bytes, past the body limit %d", len(body), publicapi.MaxImportBodyBytes)
		}
		const admittedSlots = `SELECT count(*) FROM import_report_slots WHERE user_id = $1 AND state = 'admitted'`
		before := rg.count(admittedSlots, rg.user)
		past := rg.send(rg.key, http.MethodPost, "/api/v1/imports", ct, body, nil)
		if past.status != http.StatusUnprocessableEntity || past.code() != "import_too_large" {
			t.Errorf("a file one byte past the limit: %d %.300s, want 422 import_too_large", past.status, past.body)
		}
		if after := rg.count(admittedSlots, rg.user); after != before {
			t.Errorf("the oversized file left %d admitted slots, want %d", after, before)
		}
		const documentedImportBodyLimit = (10 << 20) + (64 << 10)
		ct, body = impForm(t, nil, bytes.Repeat([]byte("x"), documentedImportBodyLimit), "")
		over := rg.send(rg.key, http.MethodPost, "/api/v1/imports", ct, body, nil)
		if over.status != http.StatusRequestEntityTooLarge || over.code() != "payload_too_large" {
			t.Errorf("a body past file plus envelope: %d %.300s, want 413 payload_too_large", over.status, over.body)
		}
	})

	t.Run("a broken multipart", func(t *testing.T) {
		for name, c := range map[string]struct {
			ct   string
			body []byte
		}{
			"no boundary":            {"multipart/form-data", []byte("whatever")},
			"no part":                {"multipart/form-data; boundary=zzzz", []byte("not a multipart body")},
			"the file before params": {"", nil},
			// The type is multipart/form-data; its parameter is malformed.
			"a parameter without a value":   {"multipart/form-data; boundary", []byte("whatever")},
			"an unterminated quoted string": {`Multipart/Form-Data; boundary="zzzz`, []byte("whatever")},
		} {
			if name == "the file before params" {
				var b bytes.Buffer
				mw := multipart.NewWriter(&b)
				fw, _ := mw.CreateFormFile(publicapi.ImportFilePart, "plan.json")
				_, _ = fw.Write(rg.manifest("file-first", []string{impItem("a", "")}, nil))
				_ = mw.WriteField(publicapi.ImportParamsPart, "{}")
				_ = mw.Close()
				c.ct, c.body = mw.FormDataContentType(), b.Bytes()
			}
			a := rg.send(rg.key, http.MethodPost, "/api/v1/imports", c.ct, c.body, nil)
			if a.status != http.StatusBadRequest || a.code() != "validation_error" {
				t.Errorf("%s: %d %s, want 400 validation_error", name, a.status, a.body)
			}
			if name == "no part" && a.header.Get("Connection") != "close" {
				t.Errorf("a malformed multipart containing no parts has Connection %q, want close", a.header.Get("Connection"))
			}
		}
	})

	t.Run("Idempotency-Key", func(t *testing.T) {
		idem := map[string]string{publicapi.IdempotencyKeyHeader: "key-" + uuid.NewString()}
		ct, body := impForm(t, nil, rg.manifest("idem", []string{impItem("a", "")}, nil), "")
		before := rg.rows()
		imp := rg.send(rg.key, http.MethodPost, "/api/v1/imports", ct, body, idem)
		other := rg.send(rg.key, http.MethodPost, "/api/v1/issues/claim", "application/json", []byte(`{"ids":[]}`), idem)
		if other.status != http.StatusBadRequest || other.code() != "idempotency_not_supported" {
			t.Fatalf("the route without support: %d %s, want 400 idempotency_not_supported", other.status, other.body)
		}
		if imp.status != other.status || imp.code() != other.code() {
			t.Errorf("the import route: %d %s, want the same as a route without support: %d %s", imp.status, imp.body, other.status, other.body)
		}
		if got := imp.header.Get("Connection"); got != "close" {
			t.Errorf("the refused import has an unread body: Connection = %q, want close", got)
		}
		if got := other.header.Get("Connection"); got != "" {
			t.Errorf("the ordinary route answered with Connection = %q, want no header", got)
		}
		if after := rg.rows(); after != before {
			t.Errorf("issues, edges, events %v → %v: the refused import wrote", before, after)
		}
	})
}

// ---------------------------------------------------------------- row 107

// TestImportREST_Answers — row 107 (FR-014, US-4, SC-011): the answers of
// the REST import. 200 is the result file whole — succeeded, and valid for
// a dry run — equal to the file its link serves, the items with their ids
// included; 202 carries the header Retry-After and the member retryAfter;
// 422 is problem+json with the code and the members of the outcome (errors
// at most 200, errorCount, errorCodes as a map of code to count), and
// import_failed carries retryable; the same bytes under a new multipart
// boundary are the same file; a permission by REST answers the form whole,
// and the import of that upload succeeds. A partial outcome is not reached:
// the surface accepts atomic all only (imports.AtomicModes). Red when
// errorCodes is a list, not a map.
func TestImportREST_Answers(t *testing.T) {
	rg := newImportRig(t)

	// sameAsFile asserts that the 200 answer, without its link, is the file
	// the link serves.
	sameAsFile := func(t *testing.T, c restCall) impAnswer {
		t.Helper()
		if c.status != http.StatusOK {
			t.Fatalf("%d %s, want 200", c.status, c.body)
		}
		a := decodeImp(t, c)
		var answered, file map[string]any
		if err := json.Unmarshal(c.body, &answered); err != nil {
			t.Fatal(err)
		}
		for _, k := range []string{"resultUrl", "resultToken", "resultExpiresAt"} {
			if _, ok := answered[k]; !ok {
				t.Errorf("the answer has no %s: %s", k, c.body)
			}
			delete(answered, k)
		}
		if err := json.Unmarshal(download(t, a.ResultURL, a.ResultToken), &file); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(answered, file) {
			t.Errorf("the answer is not the result file:\nanswer %v\nfile   %v", answered, file)
		}
		return a
	}

	t.Run("200 succeeded and valid equal the result file", func(t *testing.T) {
		file := rg.manifest("answers-ok", []string{impItem("a", ""), impItem("b", `"parent":"a"`)},
			[]string{`{"from":"b","to":"a","type":"related"}`})
		dry := sameAsFile(t, rg.multipartImport(rg.key, map[string]any{"dryRun": true}, file))
		if dry.State != imports.ResultValid {
			t.Errorf("dry run: state %s, want valid", dry.State)
		}
		for _, it := range dry.Items {
			if it.ID != "" {
				t.Errorf("a dry run answered an id: %+v", it)
			}
		}
		done := sameAsFile(t, rg.multipartImport(rg.key, nil, file))
		if done.State != imports.ResultSucceeded || len(done.Items) != 2 || done.Items[0].ID == "" {
			t.Errorf("import: state %s, items %+v; want succeeded with two ids", done.State, done.Items)
		}
		if done.Options.Atomic != "all" {
			t.Errorf("atomic = %q in the result without an explicit mode, want all", done.Options.Atomic)
		}
		if done.Options.DupCheck != "off" {
			t.Errorf("dupCheck = %q in the result without an explicit mode, want off", done.Options.DupCheck)
		}
	})

	t.Run("the same bytes under a new boundary are the same file", func(t *testing.T) {
		file := rg.manifest("answers-boundary", []string{impItem("a", "")}, nil)
		ct, body := impForm(t, nil, file, "first-boundary-0123456789")
		first := sameAsFile(t, rg.send(rg.key, http.MethodPost, "/api/v1/imports", ct, body, nil))
		before := rg.rows()[0]
		ct, body = impForm(t, nil, file, "second-boundary-9876543210")
		again := sameAsFile(t, rg.send(rg.key, http.MethodPost, "/api/v1/imports", ct, body, nil))
		if again.State != imports.ResultSucceeded || !reflect.DeepEqual(again.Items, first.Items) {
			t.Errorf("the repeat under a new boundary: %s %+v, want the first import's %+v", again.State, again.Items, first.Items)
		}
		if n := rg.rows()[0]; n != before {
			t.Errorf("the repeat created %d issues", n-before)
		}
	})

	t.Run("a permission by REST answers the form whole, then the import of the upload", func(t *testing.T) {
		file := rg.manifest("answers-upload", []string{impItem("a", "")}, nil)
		a := rg.permit(rg.key, len(file))
		if a.status != http.StatusOK {
			t.Fatalf("createImportUpload: %d %s", a.status, a.body)
		}
		var form publicapi.ImportUpload
		if err := json.Unmarshal(a.body, &form); err != nil {
			t.Fatal(err)
		}
		key := imports.UploadKeyPrefix + form.UploadID.String()
		want := map[string]string{"key": key, "Content-Type": imports.UploadContentType, "policy": "size-" + strconv.Itoa(len(file))}
		if form.URL != impStorageURL || !reflect.DeepEqual(form.Fields, want) || !form.ExpiresAt.After(time.Now()) {
			t.Fatalf("the form %+v, want url %s, fields %v and a future expiry", form, impStorageURL, want)
		}
		rg.store.post(form.Fields, file)
		done := sameAsFile(t, rg.sendJSON(rg.key, "/api/v1/imports", map[string]any{"uploadId": form.UploadID.String()}))
		if done.State != imports.ResultSucceeded {
			t.Errorf("the import of the upload: %s, want succeeded", done.State)
		}
	})

	t.Run("422 problem+json with the outcome and errorCodes as a map", func(t *testing.T) {
		c := rg.multipartImport(rg.key, nil, rg.multiphase("answers-rejected"))
		if c.status != http.StatusUnprocessableEntity || c.code() != "import_rejected" {
			t.Fatalf("%d %s, want 422 import_rejected", c.status, c.body)
		}
		if ct := c.header.Get("Content-Type"); ct != publicapi.ProblemContentType {
			t.Errorf("Content-Type %q, want %s", ct, publicapi.ProblemContentType)
		}
		var raw map[string]json.RawMessage
		if err := json.Unmarshal(c.body, &raw); err != nil {
			t.Fatal(err)
		}
		if codes := bytes.TrimSpace(raw["errorCodes"]); len(codes) == 0 || codes[0] != '{' {
			t.Fatalf("errorCodes %s, want a map of code to count", raw["errorCodes"])
		}
		a := decodeImp(t, c)
		sum := 0
		for _, n := range a.ErrorCodes {
			sum += n
		}
		if a.ErrorCount == 0 || sum != a.ErrorCount || len(a.Errors) != min(a.ErrorCount, imports.MaxReportDiagnostics) {
			t.Errorf("errorCount %d, errorCodes %v (sum %d), %d errors", a.ErrorCount, a.ErrorCodes, sum, len(a.Errors))
		}
		if a.ImportID != "answers-rejected" || a.ResultURL == "" || a.ResultToken == "" || a.ResultExpiresAt == nil {
			t.Errorf("the refusal without its importId or link: %s", c.body)
		}
		if doc := downloaded(t, a); addresses(doc.Errors) != addresses(a.Errors) {
			t.Errorf("the report differs from the answer:\n%s\n%s", addresses(doc.Errors), addresses(a.Errors))
		}
	})

	t.Run("202 with Retry-After and retryAfter", func(t *testing.T) {
		clock := &impWindowClock{fired: make(chan time.Time)}
		rg.intake.Clock = clock
		defer func() { rg.intake.Clock = imports.SystemClock{} }()
		release := rg.lockParent()
		answers := make(chan restCall, 1)
		go func() {
			answers <- rg.multipartImport(rg.key, nil, rg.manifest("answers-running", []string{impItem("a", "")}, nil))
		}()
		rg.waitBlocked("answers-running")
		clock.fire()
		var c restCall
		select {
		case c = <-answers:
		case <-time.After(15 * time.Second):
			t.Fatal("no answer after the window ended")
		}
		a := decodeImp(t, c)
		if c.status != http.StatusAccepted || a.State != imports.RecordRunning || a.ImportID != "answers-running" {
			t.Fatalf("%d %s, want 202 running answers-running", c.status, c.body)
		}
		// The running import was just accepted, so the remaining lease
		// and execution budget exceed the retry interval cap of 30 seconds.
		if a.RetryAfter != 30 || c.header.Get("Retry-After") != "30" {
			t.Errorf("Retry-After %q, retryAfter %d: want 30 for a freshly accepted import", c.header.Get("Retry-After"), a.RetryAfter)
		}
		release()
		done := sameAsFile(t, rg.retry(rg.key, "answers-running"))
		if done.State != imports.ResultSucceeded {
			t.Errorf("the repeat after the hold: %s, want succeeded", done.State)
		}
	})

	t.Run("import_failed carries retryable", func(t *testing.T) {
		// A rig of its own: its executor is stopped under a running import,
		// which ends the import as failed (a repeat may succeed).
		fr := newImportRig(t)
		release := fr.lockParent()
		answers := make(chan restCall, 1)
		go func() {
			answers <- fr.multipartImport(fr.key, nil, fr.manifest("answers-failed", []string{impItem("a", "")}, nil))
		}()
		fr.waitBlocked("answers-failed")
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := fr.executor.Stop(ctx); err != nil {
			t.Fatalf("stopping the executor: %v", err)
		}
		release()
		var c restCall
		select {
		case c = <-answers:
		case <-time.After(30 * time.Second):
			t.Fatal("no answer after the executor stopped")
		}
		for name, c := range map[string]restCall{"the call": c, "the repeat": fr.retry(fr.key, "answers-failed")} {
			a := decodeImp(t, c)
			if c.status != http.StatusUnprocessableEntity || a.Code != "import_failed" {
				t.Errorf("%s: %d %s, want 422 import_failed", name, c.status, c.body)
				continue
			}
			if a.Retryable == nil || !*a.Retryable {
				t.Errorf("%s: retryable %v, want true: %s", name, a.Retryable, c.body)
			}
			if a.ErrorCount == 0 || len(a.Errors) == 0 || a.ResultToken == "" {
				t.Errorf("%s: the failure without its findings or link: %s", name, c.body)
			}
			if a.ErrorCodes["import_failed"] == 0 {
				t.Errorf("%s: the shutdown failure is missing from errorCodes %v", name, a.ErrorCodes)
			}
		}
	})
}

// ---------------------------------------------------------------- row 108

// TestImportREST_PublishedEntries — row 108 (SC-002, FR-009, INV-7,
// SC-007) on both published entries: multipart, and the import of an upload
// permitted by POST /api/v1/imports/uploads. 250 defects answer 200 of them
// in the body and errorCount 250; a file with defects of every phase
// (parse, graph, database) is refused 422 with dryRun false and true, the
// database unchanged, the addresses (code, path, key) of the findings the
// same in both modes, the downloaded reports the same and whole; the fixed
// file is valid by a dry run with no ids and no issue added, then succeeds
// under the same importId and creates the tree; a key of the right read and
// a key whose scope does not hold the project are refused; the events carry
// the key's holder. Red when the adapter loses dryRun.
func TestImportREST_PublishedEntries(t *testing.T) {
	rg := newImportRig(t)
	entries := []struct {
		name string
		do   func(key string, params map[string]any, file []byte) restCall
	}{
		{"multipart", rg.multipartImport},
		{"upload", rg.uploadImport},
	}

	for _, e := range entries {
		t.Run(e.name, func(t *testing.T) {
			t.Run("250 defects: 200 in the body, errorCount 250", func(t *testing.T) {
				c := e.do(rg.key, nil, rg.defects("defects-"+e.name, 250))
				a := decodeImp(t, c)
				if c.status != http.StatusUnprocessableEntity || a.Code != "import_rejected" {
					t.Fatalf("%d %.300s, want 422 import_rejected", c.status, c.body)
				}
				if a.ErrorCount != 250 || len(a.Errors) != imports.MaxReportDiagnostics {
					t.Errorf("errorCount %d, %d errors; want 250 and %d", a.ErrorCount, len(a.Errors), imports.MaxReportDiagnostics)
				}
			})

			t.Run("many phases: dry run and import give the same, nothing written", func(t *testing.T) {
				before := rg.rows()
				importID := "multiphase-" + e.name
				wet := e.do(rg.key, map[string]any{"dryRun": false}, rg.multiphase(importID))
				dry := e.do(rg.key, map[string]any{"dryRun": true}, rg.multiphase(importID))
				if after := rg.rows(); after != before {
					t.Errorf("issues, edges, events %v → %v: a rejected file wrote", before, after)
				}
				w, d := decodeImp(t, wet), decodeImp(t, dry)
				if wet.status != http.StatusUnprocessableEntity || dry.status != http.StatusUnprocessableEntity ||
					w.Code != "import_rejected" || d.Code != "import_rejected" {
					t.Fatalf("answers %d %s and %d %s: want both 422 import_rejected", wet.status, wet.body, dry.status, dry.body)
				}
				if addresses(w.Errors) != addresses(d.Errors) {
					t.Errorf("the findings differ:\n%s\n%s", addresses(w.Errors), addresses(d.Errors))
				}
				for _, f := range w.Errors {
					if f.Code == "" || f.Path == "" {
						t.Errorf("a finding without its address: %+v", f)
					}
				}
				wr, dr := addresses(downloaded(t, w).Errors), addresses(downloaded(t, d).Errors)
				if wr != dr || strings.Count(wr, ";") != w.ErrorCount {
					t.Errorf("the reports differ or are not whole (%d findings):\n%s\n%s", w.ErrorCount, wr, dr)
				}
			})

			t.Run("the fixed file: valid by dry run, then succeeded", func(t *testing.T) {
				importID := "fixed-" + e.name
				fixed := rg.manifest(importID, []string{impItem("a", ""), impItem("b", `"parent":"a"`)},
					[]string{`{"from":"b","to":"a","type":"related"}`})
				before := rg.rows()[0]
				since := lastEventID(t, rg.pool)
				dry := e.do(rg.key, map[string]any{"dryRun": true}, fixed)
				a := decodeImp(t, dry)
				if dry.status != http.StatusOK || a.State != imports.ResultValid || strings.Contains(string(dry.body), rg.prefix+"-") {
					t.Fatalf("dry run of the fixed file: %d %s; want 200 valid without ids", dry.status, dry.body)
				}
				if n := rg.rows()[0]; n != before {
					t.Errorf("the dry run created %d issues", n-before)
				}
				done := e.do(rg.key, nil, fixed)
				if a := decodeImp(t, done); done.status != http.StatusOK || a.State != imports.ResultSucceeded || len(a.Items) != 2 {
					t.Fatalf("import of the fixed file: %d %s; want 200 succeeded with two items", done.status, done.body)
				}
				if n := rg.rows()[0]; n != before+2 {
					t.Errorf("the import created %d issues, want 2", n-before)
				}
				// The events carry the key's holder, as an agent.
				rows, err := rg.pool.Query(context.Background(),
					`SELECT type, actor_user_id, actor_type FROM events WHERE project_id = $1 AND id > $2`, rg.project, since)
				if err != nil {
					t.Fatal(err)
				}
				defer rows.Close()
				created := 0
				for rows.Next() {
					var typ, actorType string
					var actor *uuid.UUID
					if err := rows.Scan(&typ, &actor, &actorType); err != nil {
						t.Fatal(err)
					}
					if typ == "issue.created" {
						created++
					}
					if actor == nil || *actor != rg.user || actorType != "agent" {
						t.Errorf("event %s by %v (%s), want the key's holder %s as agent", typ, actor, actorType, rg.user)
					}
				}
				if err := rows.Err(); err != nil {
					t.Fatal(err)
				}
				if created != 2 {
					t.Errorf("%d issue.created events, want 2", created)
				}
			})
		})
	}

	t.Run("a key of the right read is refused", func(t *testing.T) {
		read := rigKey(t, rg.pool, rg.user, impGrant(apikeys.LevelRead))
		before := rg.rows()
		file := rg.manifest("read-key", []string{impItem("a", "")}, nil)
		for name, c := range map[string]restCall{
			"multipart":          rg.multipartImport(read, nil, file),
			"the permission":     rg.permit(read, len(file)),
			"upload by uploadId": rg.sendJSON(read, "/api/v1/imports", map[string]any{"uploadId": rg.upload(file)}),
		} {
			if c.status != http.StatusForbidden || c.code() != "insufficient_scope" {
				t.Errorf("%s: %d %s, want 403 insufficient_scope", name, c.status, c.body)
			}
		}
		if after := rg.rows(); after != before {
			t.Errorf("issues, edges, events %v → %v: a refused key wrote", before, after)
		}
	})

	t.Run("a key whose scope does not hold the project is refused", func(t *testing.T) {
		other, _ := testsupport.SeedProject(t, rg.pool, rg.user, "imprestq")
		scoped := rigKey(t, rg.pool, rg.user, apikeys.Grant{Level: apikeys.LevelWrite,
			Scope: apikeys.Scope{Mode: apikeys.ScopeProjects, Projects: []uuid.UUID{other}}})
		before := rg.rows()
		uploadsBefore := rg.count(`SELECT count(*) FROM import_uploads WHERE project_id = $1`, rg.project)
		file := rg.manifest("scoped-key", []string{impItem("a", "")}, nil)
		for name, c := range map[string]restCall{
			"multipart":      rg.multipartImport(scoped, nil, file),
			"the permission": rg.permit(scoped, len(file)),
		} {
			if c.status != http.StatusUnprocessableEntity || c.code() != "project_not_found" {
				t.Errorf("%s: %d %s, want 422 project_not_found", name, c.status, c.body)
			}
		}
		if after := rg.rows(); after != before {
			t.Errorf("issues, edges, events %v → %v: a refused key wrote", before, after)
		}
		if n := rg.count(`SELECT count(*) FROM import_uploads WHERE project_id = $1`, rg.project); n != uploadsBefore {
			t.Errorf("the refused permission left %d uploads", n-uploadsBefore)
		}
		if n := rg.count(`SELECT count(*) FROM imports WHERE project_id = $1 AND import_id = 'scoped-key'`, rg.project); n != 0 {
			t.Errorf("the refused import took the importId: %d records", n)
		}
	})
}

// issueopsAttachments are the attachment dependencies of the route table
// over store.
func issueopsAttachments(pool *pgxpool.Pool, store *impStorage) issueops.AttachmentDeps {
	return issueops.AttachmentDeps{Store: attachments.NewStore(pool), S3: store, Bucket: "imports",
		MaxSize: 10 << 20, URLTTL: 10 * time.Minute}
}

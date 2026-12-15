package main

// public_compat_test.go — the operations of the public API as a client of
// an earlier version calls them keep answering as they did (INV-1 of the
// contract): the status, the members of the body, the problem document of
// every refusal class, the headers and their form, the length of the body,
// the continuation of the cursors, and the OpenAPI document.
//
// The reference is compatOps and compatSchemas below: a literal written out
// once from the public OpenAPI document and docs/public-api.md of the base
// version, and never regenerated. A member, a header or a status the base did
// not have may be added only where this file allows it (requestId of a
// problem, limit of a 429, X-Request-Id and the RateLimit-* headers); a
// member, a header or an operation the base had may not go away.
//
// The server is the product one (newClassWorld). Expected values come from
// the objects the test seeds or reads back, not from recorded answers.

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"skein-api/internal/apikeys"
	"skein-api/internal/auth"
	"skein-api/internal/config"
	"skein-api/internal/idempotency"
	"skein-api/internal/publicapi"
	"skein-api/internal/testsupport"
)

// compatParam is a parameter of a base operation.
type compatParam struct {
	name, in string
	required bool
}

// compatBody is the schema of a success body and of the items of its list
// ("" when the body is not a list of objects of one schema).
type compatBody struct{ schema, items string }

// compatOp is an operation of the base document.
type compatOp struct {
	id, method, path, right string
	params                  []compatParam
	codes                   []int
	ok                      map[int]compatBody
}

func (op compatOp) has(code int) bool { return slices.Contains(op.codes, code) }

// okStatus is the success a call of the class world gets: the lowest 2xx of
// the operation (an import that finishes at once answers 200, not 202).
func (op compatOp) okStatus() (int, compatBody) {
	best := 0
	for code := range op.ok {
		if best == 0 || code < best {
			best = code
		}
	}
	return best, op.ok[best]
}

// compatPriorHeaders are the headers the base answered; compatNewHeaders the
// only headers a later version may add.
var (
	compatPriorHeaders = []string{"Content-Type", "Cache-Control", "X-Content-Type-Options", "ETag", "Location",
		"Preference-Applied", "Retry-After", "Allow", "Connection", "Content-Length"}
	compatNewHeaders = []string{"X-Request-Id", "RateLimit-Limit", "RateLimit-Remaining", "RateLimit-Reset"}
)

// compatETagSchemas are the bodies answered with ETag = their version
// (getIssue, getComment and every write that answers one issue or comment).
var compatETagSchemas = []string{"issues.IssueDetail", "issues.CommentDTO", "publicapi.EpicCreated"}

// compatLocation is the Location of a creation, from the created object and
// the values of the path.
var compatLocation = map[string]func(body map[string]any, path map[string]string) string{
	"createProject": func(b map[string]any, _ map[string]string) string { return "/api/v1/projects/" + str(b["id"]) },
	"createUser":    func(b map[string]any, _ map[string]string) string { return "/api/v1/users/" + str(b["id"]) },
	"createIssue":   func(b map[string]any, _ map[string]string) string { return "/api/v1/issues/" + str(b["id"]) },
	"createEpic":    func(b map[string]any, _ map[string]string) string { return "/api/v1/issues/" + str(b["id"]) },
	"createComment": func(b map[string]any, _ map[string]string) string { return "/api/v1/comments/" + str(b["id"]) },
	"createComponent": func(b map[string]any, p map[string]string) string {
		return "/api/v1/projects/" + p["project"] + "/components/" + str(b["id"])
	},
	"createAttachmentUpload": func(b map[string]any, _ map[string]string) string {
		return "/api/v1/attachments/" + str(b["attachmentId"])
	},
}

// compatRows are the rows of the fixture a list must give out on its one
// page, by operation: the member that names a row and the expected values.
// The issue lists of p are not here: the other operations of the test add
// issues to p, more than one page of them, so their rows and hasMore are
// checked over a fixture of their own (TestPublicCompat_Cursors).
var compatRows = map[string]func(w *classWorld) (string, []string){
	"listProjects":       func(w *classWorld) (string, []string) { return "id", []string{w.p.String(), w.q.String()} },
	"listAttachments":    func(w *classWorld) (string, []string) { return "id", []string{w.attachment} },
	"listProjectMembers": func(w *classWorld) (string, []string) { return "userId", []string{w.owner.String()} },
}

// compatStatus is the status of the issue a write leaves.
var compatStatus = map[string]string{"claimIssue": "in_progress", "unclaimIssue": "open", "closeIssue": "closed"}

// compatNotFound is the code of a missing object of the path, by the name of
// its parameter.
var compatNotFound = map[string]string{
	"issue": "issue_not_found", "project": "project_not_found", "comment": "comment_not_found",
	"attachment": "attachment_not_found", "notification": "notification_not_found",
	"filter": "watch_filter_not_found", "reminder": "reminder_not_found", "user": "user_not_found",
	"space": "space_not_found", "component": "component_not_found",
}

// compatNotFoundMember is the member a base operation named its missing
// issue by where it was not issueId: the dependency operations answered
// fromId, a member the base schema of the problem does not list.
var compatNotFoundMember = map[string]string{"addDependency": "fromId", "removeDependency": "fromId"}

var (
	compatETag       = regexp.MustCompile(`^"[0-9]+"$`)
	compatRetryAfter = regexp.MustCompile(`^[1-9][0-9]*$`)
)

func str(v any) string { s, _ := v.(string); return s }

// newCompatWorld is the class world with requestsPerMinute per key and a
// limit of failed authentications no test reaches.
func newCompatWorld(t *testing.T, requestsPerMinute string) *classWorld {
	t.Helper()
	t.Setenv("SKEIN_PUBLIC_API_RATE_LIMIT_PER_MINUTE", requestsPerMinute)
	t.Setenv("SKEIN_PUBLIC_API_AUTH_FAILURES_PER_MINUTE", "1000000")
	return newClassWorld(t)
}

// compatPublicOp is the request builder of the class world for id.
func compatPublicOp(t *testing.T, id string) publicOp {
	t.Helper()
	for _, op := range publicOps {
		if op.id == id {
			return op
		}
	}
	t.Fatalf("%s: no request of the class world", id)
	return publicOp{}
}

// templateParams are the names of the parameters of a path template, in
// order.
func templateParams(template string) []string {
	var out []string
	for _, s := range strings.Split(template, "/") {
		if strings.HasPrefix(s, "{") {
			out = append(out, strings.Trim(s, "{}"))
		}
	}
	return out
}

// pathValues are the values of the parameters of template in the request
// path concrete.
func pathValues(template, concrete string) map[string]string {
	concrete, _, _ = strings.Cut(strings.TrimPrefix(concrete, "/api/v1/"), "?")
	ts, cs := strings.Split(template, "/"), strings.Split(concrete, "/")
	out := map[string]string{}
	if len(ts) != len(cs) {
		return out
	}
	for i, s := range ts {
		if strings.HasPrefix(s, "{") {
			out[strings.Trim(s, "{}")] = cs[i]
		}
	}
	return out
}

// fillTemplate is the path of template with the values of values.
func fillTemplate(template string, values map[string]string) string {
	segs := strings.Split(template, "/")
	for i, s := range segs {
		if strings.HasPrefix(s, "{") {
			segs[i] = values[strings.Trim(s, "{}")]
		}
	}
	return "/api/v1/" + strings.Join(segs, "/")
}

// membersWithin reports every member of obj that is neither in the base
// schema nor among extra.
func membersWithin(t *testing.T, what string, obj map[string]any, schema string, extra ...string) {
	t.Helper()
	allowed, ok := compatSchemas[schema]
	if !ok {
		t.Fatalf("%s: no base schema %s", what, schema)
	}
	for k := range obj {
		if !slices.Contains(allowed, k) && !slices.Contains(extra, k) {
			t.Errorf("%s: member %q is not in the base schema %s", what, k, schema)
		}
	}
}

// membersPresent reports every member the base schema requires that obj
// lacks, and every one of extra it lacks.
func membersPresent(t *testing.T, what string, obj map[string]any, schema string, extra ...string) {
	t.Helper()
	required, ok := compatRequired[schema]
	if !ok {
		t.Fatalf("%s: no required members of the base schema %s", what, schema)
	}
	for _, k := range append(slices.Clone(required), extra...) {
		if _, ok := obj[k]; !ok {
			t.Errorf("%s: member %q of the base schema %s is missing", what, k, schema)
		}
	}
}

// headersWithin checks the headers every answer shares: only base or allowed
// new names, the cache and sniffing headers, and a Content-Length, when
// present, equal to the body.
func headersWithin(t *testing.T, what string, a answer) {
	t.Helper()
	known := func(list []string, name string) bool {
		return slices.ContainsFunc(list, func(h string) bool { return http.CanonicalHeaderKey(h) == name })
	}
	for name := range a.header {
		c := http.CanonicalHeaderKey(name)
		if !known(compatPriorHeaders, c) && !known(compatNewHeaders, c) {
			t.Errorf("%s: header %s is neither a base header nor an allowed new one", what, c)
		}
	}
	if v := a.header.Get("Cache-Control"); v != "no-store" {
		t.Errorf("%s: Cache-Control %q, want no-store", what, v)
	}
	if v := a.header.Get("X-Content-Type-Options"); v != "nosniff" {
		t.Errorf("%s: X-Content-Type-Options %q, want nosniff", what, v)
	}
	if v := a.header.Get("Content-Length"); v != "" && v != strconv.Itoa(len(a.body)) {
		t.Errorf("%s: Content-Length %s, body %d bytes", what, v, len(a.body))
	}
}

// wantProblem checks a refusal: the status, the problem document with its
// type, code, status and title, members of the base problem only (plus
// requestId and extra), and no header of a success.
func wantProblem(t *testing.T, what string, a answer, status int, code string, extra ...string) map[string]any {
	t.Helper()
	if a.status != status || a.code() != code {
		t.Fatalf("%s: %d %s, want %d %s", what, a.status, a.body, status, code)
	}
	if ct := a.header.Get("Content-Type"); ct != "application/problem+json" {
		t.Errorf("%s: Content-Type %q, want application/problem+json", what, ct)
	}
	body := a.object(t)
	if body["type"] != "about:blank" {
		t.Errorf("%s: type %v, want about:blank", what, body["type"])
	}
	if s, _ := body["status"].(float64); int(s) != status {
		t.Errorf("%s: status member %v, want %d", what, body["status"], status)
	}
	if title, _ := body["title"].(string); title == "" {
		t.Errorf("%s: no title in %s", what, a.body)
	}
	membersWithin(t, what, body, "publicapi.ProblemDocument", append([]string{"requestId"}, extra...)...)
	membersPresent(t, what, body, "publicapi.ProblemDocument", "requestId")
	if body["code"] != code {
		t.Errorf("%s: code member %v, want %s", what, body["code"], code)
	}
	if id := a.header.Get("X-Request-Id"); id == "" || body["requestId"] != id {
		t.Errorf("%s: requestId %v, X-Request-Id %q", what, body["requestId"], id)
	}
	headersWithin(t, what, a)
	for _, h := range []string{"ETag", "Location", "Preference-Applied"} {
		if v := a.header.Get(h); v != "" {
			t.Errorf("%s: a refusal carries %s %q", what, h, v)
		}
	}
	if status != http.StatusTooManyRequests && a.header.Get("Retry-After") != "" {
		t.Errorf("%s: Retry-After on a %d", what, status)
	}
	if status != http.StatusMethodNotAllowed && a.header.Get("Allow") != "" {
		t.Errorf("%s: Allow on a %d", what, status)
	}
	return body
}

// wantSuccess checks the success of op: its status, the members of its body
// and of the items of its list, the values the request decides (the object
// of the path, the version, the status an action leaves), ETag, Location and
// Preference-Applied in their base form. minimal: the request asked
// Prefer: return=minimal.
func (w *classWorld) wantSuccess(t *testing.T, op compatOp, c opCall, a answer, minimal bool) {
	t.Helper()
	status, body := op.okStatus()
	if a.status != status {
		t.Fatalf("success: %d %s, want %d", a.status, a.body, status)
	}
	headersWithin(t, "success", a)
	values := pathValues(op.path, c.path)
	etag := a.header.Get("ETag")
	if status == http.StatusNoContent {
		if len(a.body) != 0 {
			t.Errorf("204 with a body: %s", a.body)
		}
		if etag != "" && (op.id != "detachCommit" || !compatETag.MatchString(etag)) {
			t.Errorf("204: ETag %q", etag)
		}
		for _, h := range []string{"Location", "Preference-Applied"} {
			if v := a.header.Get(h); v != "" {
				t.Errorf("204: %s %q", h, v)
			}
		}
		return
	}
	if ct := a.header.Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type %q, want application/json", ct)
	}
	obj := a.object(t)
	if minimal {
		for k := range obj {
			if k != "id" && k != "version" {
				t.Errorf("return=minimal: member %q", k)
			}
		}
		if v := a.header.Get("Preference-Applied"); v != "return=minimal" {
			t.Errorf("Preference-Applied %q, want return=minimal", v)
		}
	} else {
		membersWithin(t, "success", obj, body.schema)
		membersPresent(t, "success", obj, body.schema)
		if body.items != "" {
			items, ok := obj["items"].([]any)
			if !ok {
				t.Fatalf("no items in %s", a.body)
			}
			for i, it := range items {
				m, ok := it.(map[string]any)
				if !ok {
					t.Fatalf("item %d is not an object: %v", i, it)
				}
				membersWithin(t, "item "+strconv.Itoa(i), m, body.items)
				membersPresent(t, "item "+strconv.Itoa(i), m, body.items)
			}
		}
		if rows, ok := compatRows[op.id]; ok {
			field, want := rows(w)
			items, _ := obj["items"].([]any)
			var got []string
			for _, it := range items {
				if m, ok := it.(map[string]any); ok {
					got = append(got, str(m[field]))
				}
			}
			for _, id := range want {
				if !slices.Contains(got, id) {
					t.Errorf("the list has no row %s = %s of the fixture: %v", field, id, got)
				}
			}
			if obj["hasMore"] != false {
				t.Errorf("hasMore %v, want false for the rows of the fixture", obj["hasMore"])
			}
		}
		if v := a.header.Get("Preference-Applied"); v != "" {
			t.Errorf("Preference-Applied %q without Prefer", v)
		}
	}
	if slices.Contains(compatETagSchemas, body.schema) {
		version, _ := obj["version"].(float64)
		if want := `"` + strconv.Itoa(int(version)) + `"`; version < 1 || etag != want {
			t.Errorf("ETag %q, want %s (the version of the body)", etag, want)
		}
	} else if etag != "" {
		t.Errorf("ETag %q on %s", etag, body.schema)
	}
	if loc, ok := compatLocation[op.id]; ok {
		if got, want := a.header.Get("Location"), loc(obj, values); got != want || str(obj["id"]) == "" && op.id != "createAttachmentUpload" {
			t.Errorf("Location %q, want %q", got, want)
		}
	} else if v := a.header.Get("Location"); v != "" {
		t.Errorf("Location %q", v)
	}
	if issue := values["issue"]; issue != "" && (body.schema == "issues.IssueDetail") {
		if obj["id"] != issue {
			t.Errorf("id %v, want the issue of the path %s", obj["id"], issue)
		}
		if v, _ := obj["version"].(float64); int(v) != w.issueVersion(issue) {
			t.Errorf("version %v, the issue is at %d", obj["version"], w.issueVersion(issue))
		}
	}
	segs := templateParams(op.path)
	if last := strings.Split(op.path, "/"); len(segs) > 0 && (op.method == http.MethodGet || op.method == http.MethodPatch) &&
		last[len(last)-1] == "{"+segs[len(segs)-1]+"}" {
		if id := str(obj["id"]); id != values[segs[len(segs)-1]] {
			t.Errorf("id %q, want the object of the path %s", id, values[segs[len(segs)-1]])
		}
	}
	if want, ok := compatStatus[op.id]; ok && !minimal && obj["status"] != want {
		t.Errorf("status %v, want %s", obj["status"], want)
	}
	if op.id == "createComment" && !minimal && obj["issueId"] != values["issue"] {
		t.Errorf("issueId %v, want %s", obj["issueId"], values["issue"])
	}
	if op.id == "createComponent" && obj["projectId"] != values["project"] {
		t.Errorf("projectId %v, want %s", obj["projectId"], values["project"])
	}
}

// missingCall is c with the first object of its path replaced by one that
// does not exist; it returns the parameter and the missing value.
func (w *classWorld) missingCall(op compatOp, c opCall) (opCall, string, string, bool) {
	params := templateParams(op.path)
	if len(params) == 0 {
		return opCall{}, "", "", false
	}
	values := pathValues(op.path, c.path)
	first := params[0]
	missing := uuid.NewString()
	switch first {
	case "issue":
		missing = w.pPrefix + "-999999"
	case "project":
		missing = "nope" + w.sfx
	case "notification":
		missing = "999999999999"
	case "space":
		missing = "nope" + w.sfx
	}
	values[first] = missing
	path := fillTemplate(op.path, values)
	if _, query, ok := strings.Cut(c.path, "?"); ok {
		path += "?" + query
	}
	return opCall{c.method, path, c.body, c.headers}, first, missing, true
}

// compatBroken is the product public server over a database that fails in
// a controlled way, and the refusal it answers.
type compatBroken struct {
	status int
	code   string
	h      http.Handler
}

// newCompatBroken builds the product public server twice more: over a
// closed pool (the database cannot be reached: 503 database_unavailable)
// and over a pool whose search_path names no schema (every statement
// fails: 500 internal_error). The 500 and the 503 of an operation are
// written by one writer whichever step failed (publicapi.writeInternal and
// the key lookup of the chain); these servers drive them at the key
// lookup, the first step that reads the database in every operation with
// a key, so each such operation answers them for real.
func newCompatBroken(t *testing.T) []compatBroken {
	t.Helper()
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	dsn := os.Getenv(testsupport.TestDatabaseURL)
	closed, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatalf("open a pool: %v", err)
	}
	closed.Close()
	pc, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse the database URL: %v", err)
	}
	pc.ConnConfig.RuntimeParams["search_path"] = "skein_compat_absent_" + strings.ReplaceAll(uuid.NewString()[:8], "-", "")
	absent, err := pgxpool.NewWithConfig(context.Background(), pc)
	if err != nil {
		t.Fatalf("open a pool without a schema: %v", err)
	}
	t.Cleanup(absent.Close)
	build := func(pool *pgxpool.Pool) http.Handler {
		deps := classDeps(pool)
		deps.Imports = publicImportDeps(cfg, classImports(t, pool, cfg))
		srv, err := publicAPIServer(cfg, pool, deps, slog.New(&recordingHandler{}))
		if err != nil || srv == nil {
			t.Fatalf("publicAPIServer: %v %v", srv, err)
		}
		return srv.Handler
	}
	return []compatBroken{
		{http.StatusServiceUnavailable, "database_unavailable", build(closed)},
		{http.StatusInternalServerError, "internal_error", build(absent)},
	}
}

// withHeaders is c with its headers changed: a value sets a header, an
// empty value removes it.
func withHeaders(c opCall, set map[string]string) opCall {
	h := maps.Clone(c.headers)
	if h == nil {
		h = map[string]string{}
	}
	for k, v := range set {
		if v == "" {
			delete(h, k)
		} else {
			h[k] = v
		}
	}
	return opCall{c.method, c.path, c.body, h}
}

// on sends c with key to the handler h instead of the world's server.
func (w *classWorld) on(h http.Handler, key string, c opCall) answer {
	w.t.Helper()
	saved := w.h
	w.h = h
	defer func() { w.h = saved }()
	return w.do(key, c, "", nil)
}

// inProgress opens the marker of an Idempotency-Key request of op with
// key, as the first request of that key would, and returns the
// Idempotency-Key: a request under it while the marker lives is 409.
func (w *classWorld) inProgress(t *testing.T, op compatOp, key string, c opCall) string {
	t.Helper()
	keyID, err := uuid.Parse(w.keyIDOf(t, key))
	if err != nil {
		t.Fatalf("key id: %v", err)
	}
	raw, err := json.Marshal(c.body)
	if err != nil {
		t.Fatal(err)
	}
	if c.body == nil {
		raw = nil
	}
	sum := sha256.Sum256(raw)
	idem := "compat-" + uuid.NewString()
	path, _, _ := strings.Cut(c.path, "?")
	d, err := idempotency.NewStore(w.pool).Begin(context.Background(), idempotency.Identity{
		KeyID: keyID, Key: idem, OperationID: op.id, Target: path, Fingerprint: sum[:],
	}, time.Minute)
	if err != nil || d.Verdict != idempotency.Execute {
		t.Fatalf("open the marker of %s: verdict %v, err %v", op.id, d.Verdict, err)
	}
	return idem
}

// currentVersion is the version of the object an If-Match of c names.
func (w *classWorld) currentVersion(t *testing.T, op compatOp, c opCall) int {
	t.Helper()
	values := pathValues(op.path, c.path)
	if issue := values["issue"]; issue != "" {
		return w.issueVersion(issue)
	}
	var v int
	if err := w.pool.QueryRow(context.Background(), `SELECT version FROM comments WHERE id = $1`, values["comment"]).Scan(&v); err != nil {
		t.Fatalf("version of the comment of %s: %v", c.path, err)
	}
	return v
}

// TestPublicCompat_Operations — row 1 of INV-1. Every base operation still
// exists and answers its success and one refusal of each class it had,
// driven by a real request: 401 without a key, 403 insufficient_scope to a
// key below its right, 404 for a missing object of its path, 400 for an
// unknown query parameter, 409 idempotency_in_progress under the
// Idempotency-Key of a first request still running, 412 version_conflict
// for a stale If-Match, 413 payload_too_large for a body over the limit,
// 415 unsupported_media_type for a body that is not JSON, 422 for a value
// the domain refuses (U+0000 in the query), 428 precondition_required
// without If-Match, 500 internal_error and 503 database_unavailable from a
// database that fails (newCompatBroken); 405 and 429 have their own tests
// below. Each answers with the base status, code and members and the base
// headers; a write that honours Prefer still answers return=minimal.
//
// Every class a base operation declares is driven here: no declared status
// is left out as unreachable.
func TestPublicCompat_Operations(t *testing.T) {
	w := newCompatWorld(t, "1000000")
	broken := newCompatBroken(t)
	ownerKey := w.key(w.owner, levelKey(apikeys.LevelManage))
	tooLarge := []byte(`{"pad":"` + strings.Repeat("x", publicapi.MaxBodyBytes) + `"}`)
	for _, op := range compatOps {
		t.Run(op.id, func(t *testing.T) {
			pop := compatPublicOp(t, op.id)
			if pop.method != op.method || pop.path != op.path {
				t.Fatalf("the request of the class world is %s %s, the base operation %s %s", pop.method, pop.path, op.method, op.path)
			}
			key := w.keyFor(pop, ownerKey)
			c := w.call(pop, w.p, key)
			if op.has(http.StatusUnauthorized) {
				wantProblem(t, "401", w.do("", c, "", nil), http.StatusUnauthorized, "unauthenticated")
			}
			if op.has(http.StatusForbidden) && op.right != "none" {
				owner, g := w.below(op.right)
				body := wantProblem(t, "403", w.do(w.key(owner, g), c, "", nil), http.StatusForbidden, "insufficient_scope")
				if body["requiredRight"] != op.right || body["operationId"] != op.id {
					t.Errorf("403: requiredRight %v operationId %v, want %s %s", body["requiredRight"], body["operationId"], op.right, op.id)
				}
			}
			if op.has(http.StatusUnprocessableEntity) {
				body := wantProblem(t, "422", w.do(key, c, "compatnul=a%00b", nil), http.StatusUnprocessableEntity, "validation_error")
				if body["validation"] != "nul_character" || body["field"] != "compatnul" {
					t.Errorf("422: validation %v field %v, want nul_character compatnul", body["validation"], body["field"])
				}
			}
			if op.has(http.StatusBadRequest) {
				wantProblem(t, "400", w.do(key, c, "compatunknown=1", nil), http.StatusBadRequest, "validation_error")
			}
			if op.has(http.StatusNotFound) {
				if mc, param, missing, ok := w.missingCall(op, c); ok {
					code, known := compatNotFound[param]
					if !known {
						t.Fatalf("404: no code for the parameter %s", param)
					}
					member := map[string]string{"issue": "issueId", "project": "project"}[param]
					var extra []string
					if m, ok := compatNotFoundMember[op.id]; ok {
						member, extra = m, []string{m}
					}
					body := wantProblem(t, "404", w.do(key, mc, "", nil), http.StatusNotFound, code, extra...)
					if member != "" && body[member] != missing {
						t.Errorf("404: %s %v, want %s", member, body[member], missing)
					}
				}
			}
			if op.has(http.StatusConflict) {
				idem := w.inProgress(t, op, key, c)
				body := wantProblem(t, "409", w.do(key, withHeaders(c, map[string]string{"Idempotency-Key": idem}), "", nil),
					http.StatusConflict, "idempotency_in_progress")
				if body["retryable"] != true {
					t.Errorf("409: retryable %v, want true", body["retryable"])
				}
			}
			if op.has(http.StatusPreconditionFailed) {
				body := wantProblem(t, "412", w.do(key, withHeaders(c, map[string]string{"If-Match": `"999"`}), "", nil),
					http.StatusPreconditionFailed, "version_conflict")
				if v, _ := body["currentVersion"].(float64); int(v) != w.currentVersion(t, op, c) {
					t.Errorf("412: currentVersion %v, the object is at %d", body["currentVersion"], w.currentVersion(t, op, c))
				}
			}
			if op.has(http.StatusPreconditionRequired) {
				wantProblem(t, "428", w.do(key, withHeaders(c, map[string]string{"If-Match": ""}), "", nil),
					http.StatusPreconditionRequired, "precondition_required")
			}
			if op.has(http.StatusRequestEntityTooLarge) {
				wantProblem(t, "413", w.doRaw(key, op.method, c.path, "application/json", tooLarge),
					http.StatusRequestEntityTooLarge, "payload_too_large")
			}
			if op.has(http.StatusUnsupportedMediaType) {
				wantProblem(t, "415", w.doRaw(key, op.method, c.path, "text/plain", []byte(`{}`)),
					http.StatusUnsupportedMediaType, "unsupported_media_type")
			}
			for _, b := range broken {
				if !op.has(b.status) {
					continue
				}
				body := wantProblem(t, b.code, w.on(b.h, key, c), b.status, b.code)
				if want := b.status == http.StatusServiceUnavailable; (body["retryable"] == true) != want {
					t.Errorf("%d: retryable %v, want %v", b.status, body["retryable"], want)
				}
			}
			a := w.do(key, c, "", nil)
			w.wantSuccess(t, op, c, a, false)
			if op.id == "getMe" {
				obj := a.object(t)
				user, _ := obj["user"].(map[string]any)
				me, _ := obj["key"].(map[string]any)
				if user["id"] != w.owner.String() || me["id"] != w.keyIDOf(t, key) {
					t.Errorf("getMe: user %v key %v, want the owner %s and the key %s", user["id"], me["id"], w.owner, w.keyIDOf(t, key))
				}
			}
			if pop.prefer {
				c := w.call(pop, w.p, key)
				w.wantSuccess(t, op, c, w.do(key, c, "", map[string]string{"Prefer": "return=minimal"}), true)
			}
		})
	}
}

// TestPublicCompat_RateLimited — row 1 of INV-1, class 429. A key over its
// limit gets 429 rate_limited on every base operation, with Retry-After in
// whole seconds and retryable.
func TestPublicCompat_RateLimited(t *testing.T) {
	const limit = 3
	w := newCompatWorld(t, strconv.Itoa(limit))
	for _, op := range compatOps {
		if !op.has(http.StatusTooManyRequests) {
			continue
		}
		t.Run(op.id, func(t *testing.T) {
			pop := compatPublicOp(t, op.id)
			// The state the call needs is prepared under other keys, each used
			// within the limit.
			w.importKey = w.key(w.owner, levelKey(apikeys.LevelWrite))
			c := w.call(pop, w.p, w.key(w.owner, levelKey(apikeys.LevelManage)))
			key := w.keyFor(pop, w.key(w.owner, levelKey(apikeys.LevelManage)))
			for i := 0; i < limit; i++ {
				if a := w.do(key, opCall{http.MethodGet, "/api/v1/me", nil, nil}, "", nil); a.status != http.StatusOK {
					t.Fatalf("getMe %d within the limit: %d %s", i, a.status, a.body)
				}
			}
			a := w.do(key, c, "", nil)
			body := wantProblem(t, "429", a, http.StatusTooManyRequests, "rate_limited", "limit")
			if v := a.header.Get("Retry-After"); !compatRetryAfter.MatchString(v) {
				t.Errorf("Retry-After %q, want whole seconds ≥ 1", v)
			}
			if body["retryable"] != true {
				t.Errorf("retryable %v, want true", body["retryable"])
			}
		})
	}
}

// TestPublicCompat_MethodNotAllowed — row 1 of INV-1, header Allow. A method
// a base path does not have is 405 method_not_allowed, and Allow still
// lists every base method of the path.
func TestPublicCompat_MethodNotAllowed(t *testing.T) {
	w := newCompatWorld(t, "1000000")
	key := w.key(w.owner, levelKey(apikeys.LevelManage))
	methods := map[string][]string{}
	for _, op := range compatOps {
		methods[op.path] = append(methods[op.path], op.method)
	}
	values := map[string]string{"project": w.p.String(), "issue": w.issue, "component": uuid.NewString(), "comment": uuid.NewString(),
		"attachment": w.attachment, "notification": "1", "filter": uuid.NewString(), "reminder": uuid.NewString(),
		"user": w.member.String(), "space": w.spaceShort, "toIssue": w.ready, "type": "blocks", "hash": "abc123"}
	checked := 0
	for template, ms := range methods {
		concrete := strings.TrimPrefix(fillTemplate(template, values), "/api/v1/")
		// A path another template also matches (issues/claim and
		// issues/{issue}) has the methods of both; it is left out.
		ambiguous := false
		for other := range methods {
			if other != template && matches(other, concrete) {
				ambiguous = true
			}
		}
		if ambiguous {
			continue
		}
		var method string
		for _, m := range []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
			if !slices.Contains(ms, m) {
				method = m
				break
			}
		}
		if method == "" {
			continue
		}
		t.Run(method+" "+template, func(t *testing.T) {
			a := w.do(key, opCall{method, "/api/v1/" + concrete, nil, nil}, "", nil)
			wantProblem(t, "405", a, http.StatusMethodNotAllowed, "method_not_allowed")
			allow := strings.Split(a.header.Get("Allow"), ", ")
			for _, m := range ms {
				if !slices.Contains(allow, m) {
					t.Errorf("Allow %q does not list %s", a.header.Get("Allow"), m)
				}
			}
		})
		checked++
	}
	if checked == 0 {
		t.Fatal("no path was asked")
	}
}

// matches reports whether the path concrete matches template.
func matches(template, concrete string) bool {
	ts, cs := strings.Split(template, "/"), strings.Split(concrete, "/")
	if len(ts) != len(cs) {
		return false
	}
	for i, s := range ts {
		if !strings.HasPrefix(s, "{") && s != cs[i] {
			return false
		}
	}
	return true
}

// compatServe sends c with key to the real server at base over a client that
// asks no compression, and returns the response with the body as read.
func compatServe(t *testing.T, client *http.Client, base, key string, c opCall) (*http.Response, []byte) {
	t.Helper()
	var rd io.Reader = http.NoBody
	if c.body != nil {
		raw, err := json.Marshal(c.body)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		rd = strings.NewReader(string(raw))
	}
	req, err := http.NewRequest(c.method, base+c.path, rd)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	if c.body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set(auth.HeaderAPIKey, key)
	for k, v := range c.headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", c.method, c.path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read the body: %v", err)
	}
	return resp, body
}

// TestPublicCompat_ContentLength — row 3 of INV-1, over a real HTTP server
// and a client without compression. Every successful read with a body
// states its length, equal to the body it sends; a 204 of a base operation
// has no body. At least one read is compared.
func TestPublicCompat_ContentLength(t *testing.T) {
	w := newCompatWorld(t, "1000000")
	srv := httptest.NewServer(w.h)
	defer srv.Close()
	client := &http.Client{Transport: &http.Transport{DisableCompression: true}}
	ownerKey := w.key(w.owner, levelKey(apikeys.LevelManage))
	compared, noContent := 0, 0
	for _, op := range compatOps {
		status, _ := op.okStatus()
		if op.method != http.MethodGet && status != http.StatusNoContent {
			continue
		}
		pop := compatPublicOp(t, op.id)
		key := w.keyFor(pop, ownerKey)
		resp, body := compatServe(t, client, srv.URL, key, w.call(pop, w.p, key))
		if resp.StatusCode != status {
			t.Errorf("%s: %d %s, want %d", op.id, resp.StatusCode, body, status)
			continue
		}
		if status == http.StatusNoContent {
			if len(body) != 0 || resp.ContentLength > 0 {
				t.Errorf("%s: 204 with %d bytes, Content-Length %d", op.id, len(body), resp.ContentLength)
			}
			noContent++
			continue
		}
		if len(body) == 0 {
			t.Errorf("%s: an empty read", op.id)
			continue
		}
		if resp.ContentLength < 0 {
			t.Errorf("%s: a read of %d bytes without Content-Length", op.id, len(body))
			continue
		}
		if resp.ContentLength != int64(len(body)) {
			t.Errorf("%s: Content-Length %d, body %d bytes", op.id, resp.ContentLength, len(body))
		}
		compared++
	}
	if compared == 0 || noContent == 0 {
		t.Fatalf("compared %d reads and %d answers 204, want at least one of each", compared, noContent)
	}
}

// compatFeedPage is one page of a list: the values of the member that
// names its rows, hasMore, and nextCursor ("" when absent or null).
type compatFeedPage struct {
	ids     []string
	hasMore bool
	next    string
}

// withQuery is path with query added to its query string.
func withQuery(path, query string) string {
	if strings.Contains(path, "?") {
		return path + "&" + query
	}
	return path + "?" + query
}

// feedPage asks path under key and reads the page, naming each row by
// its member field.
func (w *classWorld) feedPage(t *testing.T, key, path, field string) compatFeedPage {
	t.Helper()
	a := w.do(key, opCall{http.MethodGet, path, nil, nil}, "", nil)
	if a.status != http.StatusOK {
		t.Fatalf("GET %s: %d %s", path, a.status, a.body)
	}
	dec := json.NewDecoder(strings.NewReader(string(a.body)))
	dec.UseNumber()
	var page struct {
		Items      []map[string]any `json:"items"`
		HasMore    *bool            `json:"hasMore"`
		NextCursor *string          `json:"nextCursor"`
	}
	if err := dec.Decode(&page); err != nil {
		t.Fatalf("GET %s: %v (%s)", path, err, a.body)
	}
	if page.HasMore == nil || page.Items == nil {
		t.Fatalf("GET %s: no hasMore or items in %s", path, a.body)
	}
	out := compatFeedPage{hasMore: *page.HasMore}
	if page.NextCursor != nil {
		out.next = *page.NextCursor
	}
	for _, it := range page.Items {
		out.ids = append(out.ids, fmt.Sprint(it[field]))
	}
	return out
}

// wantWalk walks the feed at path by nextCursor in pages of size and
// requires the pages to be want cut into pages of size, in order: every
// page the rows strictly after the previous page, hasMore and a nextCursor
// on every page but the last, neither on the last.
func (w *classWorld) wantWalk(t *testing.T, key, path, field string, size int, want []string) {
	t.Helper()
	cursor := ""
	for lo := 0; ; lo += size {
		hi := min(lo+size, len(want))
		query := "limit=" + strconv.Itoa(size)
		if cursor != "" {
			query += "&cursor=" + url.QueryEscape(cursor)
		}
		page := w.feedPage(t, key, withQuery(path, query), field)
		if !slices.Equal(page.ids, want[lo:hi]) {
			t.Fatalf("page at row %d: %v, want %v (the feed is %v)", lo, page.ids, want[lo:hi], want)
		}
		last := hi == len(want)
		if page.hasMore == last || (page.next == "") != last {
			t.Fatalf("page at row %d: hasMore %v nextCursor %q, want the last page %v", lo, page.hasMore, page.next, last)
		}
		if last {
			return
		}
		cursor = page.next
	}
}

// baseCursorPage asks path with a cursor of the base form whose payload the
// test writes out, in a page of limit rows.
func (w *classWorld) baseCursorPage(t *testing.T, key, path, field, payload string, limit int) compatFeedPage {
	t.Helper()
	token := base64.RawURLEncoding.EncodeToString([]byte(payload))
	return w.feedPage(t, key, withQuery(path, "limit="+strconv.Itoa(limit)+"&cursor="+url.QueryEscape(token)), field)
}

// wantBaseCursor requires the cursor of the base form with payload to give
// exactly the rows want after its position, on one last page.
func (w *classWorld) wantBaseCursor(t *testing.T, key, path, field, payload string, want []string) {
	t.Helper()
	page := w.baseCursorPage(t, key, path, field, payload, len(want)+1)
	if !slices.Equal(page.ids, want) || page.hasMore {
		t.Errorf("the base-form cursor %s: %v hasMore %v, want %v", payload, page.ids, page.hasMore, want)
	}
}

// at is the time of the base form of a cursor.
func at(ts time.Time) string { return ts.UTC().Format(time.RFC3339Nano) }

// TestPublicCompat_Cursors — row 4 of INV-1. Every base list that pages by
// cursor, over rows the test seeds for a fresh user with known ordering
// keys, so the expected feed is computed from the seeded keys, not read
// from the server: walking nextCursor gives exactly the next rows of the
// feed, without overlap; a cursor of the base form, its payload written out
// here at a seeded row, continues the same feed after that row; createdBy=me
// and createdBy=not-me keep their rows.
//
// listProjects and search page by cursor too, but their order is computed
// by the server (the rank of recent activity, a relevance score), so no
// fixture fixes a position of the base form: for them the walk must give
// every seeded row exactly once.
func TestPublicCompat_Cursors(t *testing.T) {
	w := newCompatWorld(t, "1000000")
	u, _ := testsupport.SeedUser(t, w.pool, "")
	other, _ := testsupport.SeedUser(t, w.pool, "")
	space := testsupport.SeedSpace(t, w.pool, u)
	testsupport.AddSpaceMember(t, w.pool, space, other)
	proj, prefix := testsupport.SeedProjectInSpace(t, w.pool, u, space, "cmpc")
	key := w.key(u, levelKey(apikeys.LevelRead))
	word := "cmpw" + w.sfx
	base := time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)

	// Six issues: priorities and update times known, the fourth created by
	// another user.
	type seeded struct {
		id       string
		priority int
		updated  time.Time
		mine     bool
	}
	priorities := []int{2, 1, 2, 3, 1, 2}
	issues := make([]seeded, len(priorities))
	for i, p := range priorities {
		creator := u
		if i == 3 {
			creator = other
		}
		id := testsupport.SeedIssue(t, w.pool, proj, creator, prefix+"-"+strconv.Itoa(i+1), word+" "+strconv.Itoa(i), "open", p)
		issues[i] = seeded{id: id, priority: p, updated: base.Add(time.Duration(i) * time.Minute), mine: i != 3}
		w.exec(`UPDATE issues SET updated_at = $2 WHERE id = $1`, id, issues[i].updated)
	}
	ids := func(list []seeded) []string {
		out := make([]string, len(list))
		for i, s := range list {
			out[i] = s.id
		}
		return out
	}

	t.Run("listIssues", func(t *testing.T) {
		w.t = t
		byUpdate := slices.Clone(issues)
		sort.SliceStable(byUpdate, func(i, j int) bool { return byUpdate[i].updated.After(byUpdate[j].updated) })
		path := "/api/v1/issues?project=" + prefix
		w.wantWalk(t, key, path, "id", 2, ids(byUpdate))
		w.wantBaseCursor(t, key, path, "id", fmt.Sprintf(`{"t":%q,"i":%q}`, at(byUpdate[1].updated), byUpdate[1].id), ids(byUpdate[2:]))
		mine := slices.DeleteFunc(slices.Clone(byUpdate), func(s seeded) bool { return !s.mine })
		notMine := slices.DeleteFunc(slices.Clone(byUpdate), func(s seeded) bool { return s.mine })
		if got := w.feedPage(t, key, withQuery(path, "limit=100&createdBy=me"), "id"); !slices.Equal(got.ids, ids(mine)) {
			t.Errorf("createdBy=me: %v, want %v", got.ids, ids(mine))
		}
		if got := w.feedPage(t, key, withQuery(path, "limit=100&createdBy=not-me"), "id"); !slices.Equal(got.ids, ids(notMine)) {
			t.Errorf("createdBy=not-me: %v, want %v", got.ids, ids(notMine))
		}
	})

	t.Run("listReadyIssues", func(t *testing.T) {
		w.t = t
		ready := slices.Clone(issues)
		sort.SliceStable(ready, func(i, j int) bool {
			a, b := ready[i], ready[j]
			if a.priority != b.priority {
				return a.priority < b.priority
			}
			if !a.updated.Equal(b.updated) {
				return a.updated.After(b.updated)
			}
			return a.id < b.id
		})
		path := "/api/v1/issues/ready?project=" + prefix
		w.wantWalk(t, key, path, "id", 2, ids(ready))
		w.wantBaseCursor(t, key, path, "id",
			fmt.Sprintf(`{"p":%d,"u":%q,"i":%q}`, ready[1].priority, at(ready[1].updated), ready[1].id), ids(ready[2:]))
	})

	t.Run("listComments", func(t *testing.T) {
		w.t = t
		var comments []string
		for i := range 5 {
			id := uuid.New()
			w.exec(`INSERT INTO comments (id, issue_id, author, author_user_id, author_type, author_kind, body, created_at, updated_at)
VALUES ($1, $2, 'seed', $3, 'human', 'human', 'a seeded note', $4, $4)`, id, issues[0].id, u, base.Add(time.Duration(i)*time.Second))
			comments = append(comments, id.String())
		}
		path := "/api/v1/issues/" + issues[0].id + "/comments"
		w.wantWalk(t, key, path, "id", 2, comments)
		w.wantBaseCursor(t, key, path, "id", fmt.Sprintf(`{"t":%q,"i":%q}`, at(base.Add(time.Second)), comments[1]), comments[2:])
	})

	t.Run("listIssueEvents", func(t *testing.T) {
		w.t = t
		var events []string
		for range 5 {
			var id int64
			if err := w.pool.QueryRow(context.Background(), `
INSERT INTO events (occurred_at, type, entity_type, entity_id, project_id, actor, actor_user_id, actor_type, payload)
VALUES (now(), 'issue.updated', 'issue', $1, $2, 'seed', $3, 'human', '{}'::jsonb) RETURNING id`, issues[2].id, proj, u).Scan(&id); err != nil {
				t.Fatalf("seed an event: %v", err)
			}
			events = append([]string{strconv.FormatInt(id, 10)}, events...) // newest first
		}
		path := "/api/v1/issues/" + issues[2].id + "/events"
		w.wantWalk(t, key, path, "id", 2, events)
		w.wantBaseCursor(t, key, path, "id", `{"b":`+events[1]+`}`, events[2:])
	})

	t.Run("listNotifications", func(t *testing.T) {
		w.t = t
		var notes []string
		for range 5 {
			var event, id int64
			if err := w.pool.QueryRow(context.Background(), `
INSERT INTO events (occurred_at, type, entity_type, entity_id, project_id, actor, actor_user_id, actor_type, payload)
VALUES (now(), 'issue.updated', 'issue', $1, $2, 'seed', $3, 'human', '{}'::jsonb) RETURNING id`, issues[1].id, proj, other).Scan(&event); err != nil {
				t.Fatalf("seed an event: %v", err)
			}
			if err := w.pool.QueryRow(context.Background(), `
INSERT INTO notifications (user_id, event_id, type, project_id, created_at, feed_channel)
VALUES ($1, $2, 'issue.updated', $3, now(), true) RETURNING id`, u, event, proj).Scan(&id); err != nil {
				t.Fatalf("seed a notification: %v", err)
			}
			notes = append([]string{strconv.FormatInt(id, 10)}, notes...) // newest first
		}
		path := "/api/v1/notifications"
		w.wantWalk(t, key, path, "id", 2, notes)
		w.wantBaseCursor(t, key, path, "id", notes[1], notes[2:])
	})

	t.Run("listReminders", func(t *testing.T) {
		w.t = t
		var reminders []string
		for i := range 5 {
			id := testsupport.SeedReminder(t, w.pool, issues[i].id, u)
			w.exec(`UPDATE reminders SET remind_at = $2 WHERE id = $1`, id, time.Date(2099, 1, 2, 3, 0, 0, 0, time.UTC).Add(time.Duration(i)*time.Hour))
			reminders = append(reminders, id.String())
		}
		path := "/api/v1/reminders"
		w.wantWalk(t, key, path, "reminderId", 2, reminders)
		w.wantBaseCursor(t, key, path, "reminderId",
			fmt.Sprintf(`{"t":%q,"i":%q}`, at(time.Date(2099, 1, 2, 4, 0, 0, 0, time.UTC)), reminders[1]), reminders[2:])
	})

	t.Run("listUsers", func(t *testing.T) {
		w.t = t
		admin := w.keyFor(compatPublicOp(t, "listUsers"), key)
		// The newest three users of the instance: the feed is ordered by
		// created_at DESC, id DESC, and no other user is made meanwhile.
		type row struct {
			id      string
			created time.Time
		}
		var users []row
		for range 3 {
			id, _ := testsupport.SeedUser(t, w.pool, "")
			var created time.Time
			if err := w.pool.QueryRow(context.Background(), `SELECT created_at FROM users WHERE id = $1`, id).Scan(&created); err != nil {
				t.Fatalf("read created_at: %v", err)
			}
			users = append(users, row{id.String(), created})
		}
		sort.SliceStable(users, func(i, j int) bool {
			if !users[i].created.Equal(users[j].created) {
				return users[i].created.After(users[j].created)
			}
			return users[i].id > users[j].id
		})
		first := w.feedPage(t, admin, "/api/v1/users?limit=2", "id")
		if !slices.Equal(first.ids, []string{users[0].id, users[1].id}) || !first.hasMore || first.next == "" {
			t.Fatalf("the first page: %v hasMore %v, want %v %v and more", first.ids, first.hasMore, users[0].id, users[1].id)
		}
		next := w.feedPage(t, admin, "/api/v1/users?limit=1&cursor="+url.QueryEscape(first.next), "id")
		if len(next.ids) != 1 || next.ids[0] != users[2].id {
			t.Errorf("the next page: %v, want %s", next.ids, users[2].id)
		}
		page := w.baseCursorPage(t, admin, "/api/v1/users", "id",
			fmt.Sprintf(`{"c":%q,"i":%q}`, at(users[1].created), users[1].id), 1)
		if len(page.ids) != 1 || page.ids[0] != users[2].id {
			t.Errorf("the base-form cursor after %s: %v, want %s", users[1].id, page.ids, users[2].id)
		}
	})

	// The two lists whose order the server computes: every seeded row once.
	walkSet := func(t *testing.T, path, field string, want []string) {
		t.Helper()
		var got []string
		cursor := ""
		for range len(want) + 1 {
			query := "limit=2"
			if cursor != "" {
				query += "&cursor=" + url.QueryEscape(cursor)
			}
			page := w.feedPage(t, key, withQuery(path, query), field)
			got = append(got, page.ids...)
			if !page.hasMore {
				break
			}
			if page.next == "" {
				t.Fatalf("hasMore without nextCursor after %v", got)
			}
			cursor = page.next
		}
		sorted := slices.Sorted(slices.Values(got))
		if !slices.Equal(sorted, slices.Sorted(slices.Values(want))) {
			t.Errorf("walking %s gives %v, want each of %v once", path, got, want)
		}
	}
	t.Run("listProjects", func(t *testing.T) {
		w.t = t
		want := []string{proj.String()}
		for range 3 {
			p, _ := testsupport.SeedProjectInSpace(t, w.pool, u, space, "cmpd")
			want = append(want, p.String())
		}
		walkSet(t, "/api/v1/projects", "id", want)
	})
	t.Run("search", func(t *testing.T) {
		w.t = t
		walkSet(t, "/api/v1/search?kinds=issue&query="+word, "id", ids(issues))
	})
	w.t = t
}

// TestPublicCompat_OpenAPI — row 5 of INV-1. The document getOpenApi serves
// over HTTP, without a key, still has every base operation with its method,
// path and operationId, each base parameter with its place and whether it is
// required, and each base response code.
func TestPublicCompat_OpenAPI(t *testing.T) {
	w := newCompatWorld(t, "1000000")
	srv := httptest.NewServer(w.h)
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/api/v1/openapi.json")
	if err != nil {
		t.Fatalf("GET openapi.json: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("getOpenApi: %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type %q, want application/json", ct)
	}
	var doc struct {
		Paths map[string]map[string]json.RawMessage `json:"paths"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&doc); err != nil {
		t.Fatalf("decode the document: %v", err)
	}
	type operation struct {
		OperationID string `json:"operationId"`
		Parameters  []struct {
			Name     string `json:"name"`
			In       string `json:"in"`
			Required bool   `json:"required"`
		} `json:"parameters"`
		Responses map[string]json.RawMessage `json:"responses"`
	}
	read := func(path, method string) (operation, bool) {
		raw, ok := doc.Paths[path][strings.ToLower(method)]
		if !ok {
			return operation{}, false
		}
		var op operation
		if err := json.Unmarshal(raw, &op); err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		return op, true
	}
	if op, ok := read("/api/v1/openapi.json", http.MethodGet); !ok || op.OperationID != "getOpenApi" {
		t.Errorf("GET /api/v1/openapi.json: %v %q, want getOpenApi", ok, op.OperationID)
	}
	for _, base := range compatOps {
		op, ok := read("/api/v1/"+base.path, base.method)
		if !ok {
			t.Errorf("%s: %s /api/v1/%s is not in the document", base.id, base.method, base.path)
			continue
		}
		if op.OperationID != base.id {
			t.Errorf("%s: operationId %q", base.id, op.OperationID)
		}
		for _, p := range base.params {
			found := false
			for _, q := range op.Parameters {
				if q.Name == p.name && q.In == p.in {
					found = true
					if q.Required != p.required {
						t.Errorf("%s: parameter %s in %s required %v, base %v", base.id, p.name, p.in, q.Required, p.required)
					}
				}
			}
			if !found {
				t.Errorf("%s: parameter %s in %s is gone", base.id, p.name, p.in)
			}
		}
		for _, code := range base.codes {
			if _, ok := op.Responses[strconv.Itoa(code)]; !ok {
				t.Errorf("%s: response %d is gone", base.id, code)
			}
		}
	}
}

// compatSchemas are the members of the response schemas of the base
// document, by schema name.
var compatSchemas = map[string][]string{
	"attachments.Attachment":                        {"commentId", "contentType", "filename", "id", "issueId", "sizeBytes", "status", "uploadedAt", "uploadedBy", "uploadedByUsername"},
	"attachments.DownloadURLResponse":               {"expiresAt", "url"},
	"attachments.UploadURLResponse":                 {"attachmentId", "expiresAt", "fields", "maxSizeBytes", "sizeBytes", "url"},
	"dependencies.IssueSummary":                     {"assignee", "componentIds", "createdAt", "id", "labels", "parentIdCurrent", "pinned", "priority", "projectId", "status", "title", "type", "updatedAt", "version"},
	"imports.ResultItem":                            {"externalRef", "id", "key", "status", "version"},
	"issueops.BatchResponse":                        {"results", "summary"},
	"issueops.CloseManyResponse":                    {"results", "summary"},
	"issueops.DepAddManyResponse":                   {"results", "summary"},
	"issueops.DepDTO":                               {"createdAt", "from", "gate", "metadata", "to", "type", "version"},
	"issueops.ReminderListItem":                     {"issueId", "issueTitle", "notifiedAt", "projectId", "remindAt", "reminderId", "snoozeCount", "state"},
	"issues.CommentDTO":                             {"author", "authorKind", "authorStatus", "authorType", "authorUserId", "body", "createdAt", "deletedAt", "editedAt", "id", "issueId", "mentions", "updatedAt", "version"},
	"issues.EventDTO":                               {"actor", "actorSessionId", "actorType", "field", "id", "occurredAt", "reason", "type"},
	"issues.IssueDetail":                            {"acceptanceCriteria", "acceptedAt", "acceptedBy", "acceptedByUsername", "assignee", "assigneeStatus", "assigneeUserId", "blockers", "canForceUnlock", "closeOutcome", "closedAt", "closedReason", "commentsCount", "commitRefs", "componentIds", "createdAt", "createdBy", "createdByStatus", "createdByUsername", "deferUntil", "description", "design", "dismissedBy", "dismissedByUsernames", "dueAt", "epic", "estimatedMinutes", "externalRef", "id", "inheritedComponentIds", "isBlocked", "labels", "lockedAt", "lockedBy", "lockedByUsername", "mentions", "metadata", "notes", "parentIdCurrent", "pinned", "previousAssigneeUsernames", "previousAssignees", "priority", "projectId", "reviewRequired", "reviewedAt", "reviewedBy", "rowSeq", "source", "sourceContext", "spaceId", "startedAt", "status", "title", "type", "unavailableBlockingLinks", "updatedAt", "version"},
	"issues.IssueSummary":                           {"acceptedAt", "assignee", "assigneeStatus", "assigneeUserId", "closeOutcome", "componentIds", "createdAt", "createdBy", "createdByStatus", "createdByUsername", "epicProgress", "iAssigned", "id", "isBlocked", "labels", "parentIdCurrent", "pinned", "priority", "projectId", "rowSeq", "spaceId", "status", "title", "type", "updatedAt", "version"},
	"notifications.CustomWatcherDTO":                {"createdAt", "filter", "id", "name"},
	"notifications.MarkCardReadResult":              {"marked"},
	"notifications.NotificationDTO":                 {"actor", "actorSessionId", "archivedAt", "bodyPreview", "closeOutcome", "commentId", "createdAt", "entity", "field", "id", "mentionContext", "newValue", "oldValue", "readAt", "spaceId", "summary", "truncated", "type"},
	"projects.ComponentDTO":                         {"archivedAt", "blockedCount", "createdAt", "createdBy", "description", "id", "inProgressCount", "myOutboxBlockedCount", "myOutboxInProgressCount", "myOutboxOpenCount", "myOutboxStandingCount", "name", "onMeBlockedCount", "onMeInProgressCount", "onMeOpenCount", "openCount", "paths", "projectId", "standingCount", "updatedAt"},
	"projects.MemberDTO":                            {"addedAt", "addedBy", "deleted", "departed", "name", "pseudonym", "role", "userId", "username"},
	"projects.ProjectDTO":                           {"archivedAt", "componentsCount", "createdAt", "createdBy", "defaultIdMode", "description", "gitRepos", "gitlabGroup", "id", "idPrefix", "membersCount", "name", "reposCount", "spaceId", "stats", "updatedAt", "visibility"},
	"projects.ProjectListItem":                      {"archivedAt", "blockedCount", "componentsCount", "createdAt", "defaultIdMode", "description", "epicsEligibleCount", "id", "idPrefix", "inProgressCount", "myOutboxBlockedCount", "myOutboxInProgressCount", "myOutboxOpenCount", "myOutboxStandingCount", "name", "onMeBlockedCount", "onMeInProgressCount", "onMeOpenCount", "openCount", "spaceId", "standingCount", "updatedAt", "visibility"},
	"publicapi.ClaimedIssues":                       {"items"},
	"publicapi.DependencyItem":                      {"createdAt", "direction", "fromId", "issue", "metadata", "redacted", "toId", "type", "version"},
	"publicapi.EpicCreated":                         {"acceptanceCriteria", "acceptedAt", "acceptedBy", "acceptedByUsername", "assignee", "assigneeStatus", "assigneeUserId", "blockers", "canForceUnlock", "children", "closeOutcome", "closedAt", "closedReason", "commentsCount", "commitRefs", "componentIds", "createdAt", "createdBy", "createdByStatus", "createdByUsername", "deferUntil", "description", "design", "dismissedBy", "dismissedByUsernames", "dueAt", "epic", "estimatedMinutes", "externalRef", "id", "inheritedComponentIds", "isBlocked", "labels", "lockedAt", "lockedBy", "lockedByUsername", "mentions", "metadata", "notes", "parentIdCurrent", "pinned", "previousAssigneeUsernames", "previousAssignees", "priority", "projectId", "reviewRequired", "reviewedAt", "reviewedBy", "rowSeq", "source", "sourceContext", "spaceId", "startedAt", "status", "title", "type", "unavailableBlockingLinks", "updatedAt", "version"},
	"publicapi.ImportResult":                        {"errorCodes", "errorCount", "errors", "importId", "items", "nodes", "options", "partial", "project", "resultExpiresAt", "resultToken", "resultUrl", "schema", "sha256", "state", "summary", "warnings"},
	"publicapi.ImportRunning":                       {"importId", "retryAfter", "state"},
	"publicapi.ImportUpload":                        {"expiresAt", "fields", "uploadId", "url"},
	"publicapi.IssueWatch":                          {"issueId", "watching"},
	"publicapi.List-attachments_Attachment":         {"hasMore", "items", "nextCursor"},
	"publicapi.List-dependencies_IssueSummary":      {"hasMore", "items", "nextCursor"},
	"publicapi.List-issues_CommentDTO":              {"hasMore", "items", "nextCursor"},
	"publicapi.List-issues_EventDTO":                {"hasMore", "items", "nextCursor"},
	"publicapi.List-issues_IssueSummary":            {"hasMore", "items", "nextCursor"},
	"publicapi.List-notifications_CustomWatcherDTO": {"hasMore", "items", "nextCursor"},
	"publicapi.List-projects_ComponentDTO":          {"hasMore", "items", "nextCursor"},
	"publicapi.List-projects_MemberDTO":             {"hasMore", "items", "nextCursor"},
	"publicapi.List-projects_ProjectListItem":       {"hasMore", "items", "nextCursor"},
	"publicapi.List-publicapi_DependencyItem":       {"hasMore", "items", "nextCursor"},
	"publicapi.List-users_UserDTO":                  {"hasMore", "items", "nextCursor"},
	"publicapi.MeResponse":                          {"agent", "isAdmin", "key", "projects", "projectsHint", "projectsTotal", "projectsTruncated", "spaces", "spacesTotal", "spacesTruncated", "user"},
	"publicapi.MovePlan":                            {"nextSteps", "reason", "source", "supported", "targetComponents", "targetProject"},
	"publicapi.NotificationArchived":                {"archived", "id"},
	"publicapi.NotificationPage":                    {"hasMore", "invitations", "items", "nextCursor"},
	"publicapi.NotificationsMarked":                 {"updated"},
	"publicapi.ProblemDocument":                     {"attachmentId", "candidates", "code", "commentId", "componentId", "currentVersion", "degraded", "detail", "duplicates", "field", "filterId", "issueId", "lockedBy", "notificationId", "operationId", "parentId", "project", "reminderId", "requiredRight", "requiredScope", "retryable", "space", "status", "title", "type", "user", "validation"},
	"publicapi.ProjectWatch":                        {"eventTypes", "projectId", "watching"},
	"publicapi.ReminderPage":                        {"hasMore", "items", "nextCursor", "ringingTaskCount"},
	"publicapi.ResolveResult":                       {"candidates", "match"},
	"publicapi.SearchPage":                          {"degraded", "hasMore", "items", "nextCursor"},
	"publicapi.SpaceMemberAdded":                    {"member", "spaceId"},
	"publicapi.WatchingLists":                       {"filters", "issues", "projects"},
	"reminders.Reminder":                            {"createdAt", "id", "issueId", "issuePriority", "issueStatus", "issueTitle", "issueType", "lastReason", "notifiedAt", "projectId", "remindAt", "snoozeCount", "spaceId", "state", "updatedAt", "userId"},
	"search.Item":                                   {"archived", "assignee", "authorUsername", "componentArchived", "exactMatch", "id", "kind", "parentIssueId", "pinned", "priority", "projectId", "projectName", "score", "snippet", "spaceId", "status", "title", "type", "updatedAt"},
	"users.UserDTO":                                 {"authMethod", "createdAt", "deactivatedAt", "deleted", "departed", "email", "id", "isExternal", "lastLoginAt", "name", "pseudonym", "role", "username"},
}

// compatOps are the operations of the base document: method, path, key
// right, parameters, response codes and the bodies of the successes.
var compatOps = []compatOp{
	{id: "acceptIssue", method: http.MethodPost, path: "issues/{issue}/accept", right: "write",
		params: []compatParam{{"issue", "path", true}, {"If-Match", "header", false}, {"Prefer", "header", false}},
		codes:  []int{200, 400, 401, 403, 404, 412, 422, 429, 500, 503}, ok: map[int]compatBody{200: {"issues.IssueDetail", ""}}},
	{id: "addDependency", method: http.MethodPost, path: "issues/{issue}/dependencies", right: "write",
		params: []compatParam{{"issue", "path", true}},
		codes:  []int{201, 400, 401, 403, 404, 413, 415, 422, 429, 500, 503}, ok: map[int]compatBody{201: {"issueops.DepDTO", ""}}},
	{id: "addSpaceMember", method: http.MethodPost, path: "spaces/{space}/members", right: "admin",
		params: []compatParam{{"space", "path", true}},
		codes:  []int{201, 400, 401, 403, 404, 422, 429, 500, 503}, ok: map[int]compatBody{201: {"publicapi.SpaceMemberAdded", ""}}},
	{id: "archiveComponent", method: http.MethodPost, path: "projects/{project}/components/{component}/archive", right: "manage",
		params: []compatParam{{"project", "path", true}, {"component", "path", true}},
		codes:  []int{200, 400, 401, 403, 404, 429, 500, 503}, ok: map[int]compatBody{200: {"projects.ComponentDTO", ""}}},
	{id: "archiveNotification", method: http.MethodPost, path: "notifications/{notification}/archive", right: "write",
		params: []compatParam{{"notification", "path", true}},
		codes:  []int{200, 400, 401, 403, 404, 429, 500, 503}, ok: map[int]compatBody{200: {"publicapi.NotificationArchived", ""}}},
	{id: "attachCommits", method: http.MethodPost, path: "issues/{issue}/commits", right: "write",
		params: []compatParam{{"issue", "path", true}, {"force", "query", false}, {"X-Skein-Worker-Id", "header", false}},
		codes:  []int{200, 400, 401, 403, 404, 422, 429, 500, 503}, ok: map[int]compatBody{200: {"issues.IssueDetail", ""}}},
	{id: "bulkAddDependencies", method: http.MethodPost, path: "issues/dependencies/bulk-add", right: "write",
		params: []compatParam{},
		codes:  []int{207, 400, 401, 403, 413, 415, 429, 500, 503}, ok: map[int]compatBody{207: {"issueops.DepAddManyResponse", ""}}},
	{id: "bulkCloseIssues", method: http.MethodPost, path: "issues/bulk-close", right: "write",
		params: []compatParam{{"force", "query", false}, {"X-Skein-Worker-Id", "header", false}},
		codes:  []int{207, 400, 401, 403, 413, 415, 429, 500, 503}, ok: map[int]compatBody{207: {"issueops.CloseManyResponse", ""}}},
	{id: "bulkUpdateIssues", method: http.MethodPost, path: "issues/bulk-update", right: "write",
		params: []compatParam{{"force", "query", false}, {"X-Skein-Worker-Id", "header", false}},
		codes:  []int{207, 400, 401, 403, 413, 415, 429, 500, 503}, ok: map[int]compatBody{207: {"issueops.BatchResponse", ""}}},
	{id: "claimIssue", method: http.MethodPost, path: "issues/{issue}/claim", right: "write",
		params: []compatParam{{"issue", "path", true}, {"X-Skein-Worker-Id", "header", false}, {"Prefer", "header", false}},
		codes:  []int{200, 400, 401, 403, 404, 422, 429, 500, 503}, ok: map[int]compatBody{200: {"issues.IssueDetail", ""}}},
	{id: "claimIssues", method: http.MethodPost, path: "issues/claim", right: "write",
		params: []compatParam{{"X-Skein-Worker-Id", "header", false}},
		codes:  []int{200, 400, 401, 403, 422, 429, 500, 503}, ok: map[int]compatBody{200: {"publicapi.ClaimedIssues", "issues.IssueDetail"}}},
	{id: "closeIssue", method: http.MethodPost, path: "issues/{issue}/close", right: "write",
		params: []compatParam{{"issue", "path", true}, {"If-Match", "header", true}, {"force", "query", false}, {"Idempotency-Key", "header", false}, {"Prefer", "header", false}, {"X-Skein-Worker-Id", "header", false}},
		codes:  []int{200, 400, 401, 403, 404, 409, 412, 422, 428, 429, 500, 503}, ok: map[int]compatBody{200: {"issues.IssueDetail", ""}}},
	{id: "confirmAttachment", method: http.MethodPost, path: "attachments/{attachment}/confirm", right: "write",
		params: []compatParam{{"attachment", "path", true}},
		codes:  []int{200, 400, 401, 403, 404, 413, 415, 422, 429, 500, 503}, ok: map[int]compatBody{200: {"attachments.Attachment", ""}}},
	{id: "createAttachmentUpload", method: http.MethodPost, path: "issues/{issue}/attachments", right: "write",
		params: []compatParam{{"issue", "path", true}},
		codes:  []int{201, 400, 401, 403, 404, 413, 415, 422, 429, 500, 503}, ok: map[int]compatBody{201: {"attachments.UploadURLResponse", ""}}},
	{id: "createComment", method: http.MethodPost, path: "issues/{issue}/comments", right: "write",
		params: []compatParam{{"issue", "path", true}, {"Idempotency-Key", "header", false}, {"Prefer", "header", false}},
		codes:  []int{201, 400, 401, 403, 404, 409, 413, 415, 422, 429, 500, 503}, ok: map[int]compatBody{201: {"issues.CommentDTO", ""}}},
	{id: "createComponent", method: http.MethodPost, path: "projects/{project}/components", right: "manage",
		params: []compatParam{{"project", "path", true}},
		codes:  []int{201, 400, 401, 403, 404, 413, 415, 422, 429, 500, 503}, ok: map[int]compatBody{201: {"projects.ComponentDTO", ""}}},
	{id: "createEpic", method: http.MethodPost, path: "projects/{project}/epics", right: "write",
		params: []compatParam{{"project", "path", true}, {"Idempotency-Key", "header", false}, {"Prefer", "header", false}},
		codes:  []int{201, 400, 401, 403, 404, 409, 413, 415, 422, 429, 500, 503}, ok: map[int]compatBody{201: {"publicapi.EpicCreated", ""}}},
	{id: "createImportUpload", method: http.MethodPost, path: "imports/uploads", right: "write",
		params: []compatParam{},
		codes:  []int{200, 400, 401, 403, 413, 415, 422, 429, 500, 503}, ok: map[int]compatBody{200: {"publicapi.ImportUpload", ""}}},
	{id: "createIssue", method: http.MethodPost, path: "projects/{project}/issues", right: "write",
		params: []compatParam{{"project", "path", true}, {"Idempotency-Key", "header", false}, {"Prefer", "header", false}},
		codes:  []int{201, 400, 401, 403, 404, 409, 413, 415, 422, 429, 500, 503}, ok: map[int]compatBody{201: {"issues.IssueDetail", ""}}},
	{id: "createProject", method: http.MethodPost, path: "projects", right: "manage",
		params: []compatParam{},
		codes:  []int{201, 400, 401, 403, 413, 415, 422, 429, 500, 503}, ok: map[int]compatBody{201: {"projects.ProjectDTO", ""}}},
	{id: "createReminder", method: http.MethodPost, path: "issues/{issue}/reminders", right: "write",
		params: []compatParam{{"issue", "path", true}},
		codes:  []int{201, 400, 401, 403, 404, 422, 429, 500, 503}, ok: map[int]compatBody{201: {"reminders.Reminder", ""}}},
	{id: "createUser", method: http.MethodPost, path: "users", right: "admin",
		params: []compatParam{},
		codes:  []int{201, 400, 401, 403, 422, 429, 500, 503}, ok: map[int]compatBody{201: {"users.UserDTO", ""}}},
	{id: "createWatchFilter", method: http.MethodPost, path: "me/watch-filters", right: "write",
		params: []compatParam{},
		codes:  []int{201, 400, 401, 403, 422, 429, 500, 503}, ok: map[int]compatBody{201: {"notifications.CustomWatcherDTO", ""}}},
	{id: "deleteAttachment", method: http.MethodDelete, path: "attachments/{attachment}", right: "write",
		params: []compatParam{{"attachment", "path", true}},
		codes:  []int{204, 400, 401, 403, 404, 413, 415, 429, 500, 503}, ok: map[int]compatBody{204: {"", ""}}},
	{id: "deleteComment", method: http.MethodDelete, path: "comments/{comment}", right: "write",
		params: []compatParam{{"comment", "path", true}},
		codes:  []int{204, 400, 401, 403, 404, 413, 415, 422, 429, 500, 503}, ok: map[int]compatBody{204: {"", ""}}},
	{id: "deleteProjectMember", method: http.MethodDelete, path: "projects/{project}/members/{user}", right: "manage",
		params: []compatParam{{"project", "path", true}, {"user", "path", true}},
		codes:  []int{204, 400, 401, 403, 404, 422, 429, 500, 503}, ok: map[int]compatBody{204: {"", ""}}},
	{id: "deleteWatchFilter", method: http.MethodDelete, path: "me/watch-filters/{filter}", right: "write",
		params: []compatParam{{"filter", "path", true}},
		codes:  []int{204, 400, 401, 403, 404, 429, 500, 503}, ok: map[int]compatBody{204: {"", ""}}},
	{id: "detachCommit", method: http.MethodDelete, path: "issues/{issue}/commits/{hash}", right: "write",
		params: []compatParam{{"issue", "path", true}, {"hash", "path", true}, {"force", "query", false}, {"X-Skein-Worker-Id", "header", false}},
		codes:  []int{204, 400, 401, 403, 404, 422, 429, 500, 503}, ok: map[int]compatBody{204: {"", ""}}},
	{id: "dismissReminder", method: http.MethodDelete, path: "reminders/{reminder}", right: "write",
		params: []compatParam{{"reminder", "path", true}},
		codes:  []int{204, 400, 401, 403, 404, 422, 429, 500, 503}, ok: map[int]compatBody{204: {"", ""}}},
	{id: "dropDelegated", method: http.MethodPost, path: "issues/{issue}/drop-delegated", right: "write",
		params: []compatParam{{"issue", "path", true}},
		codes:  []int{200, 400, 401, 403, 404, 422, 429, 500, 503}, ok: map[int]compatBody{200: {"issues.IssueDetail", ""}}},
	{id: "getAttachment", method: http.MethodGet, path: "attachments/{attachment}", right: "read",
		params: []compatParam{{"attachment", "path", true}, {"fields", "query", false}},
		codes:  []int{200, 400, 401, 403, 404, 429, 500, 503}, ok: map[int]compatBody{200: {"attachments.Attachment", ""}}},
	{id: "getAttachmentDownloadUrl", method: http.MethodGet, path: "attachments/{attachment}/download-url", right: "read",
		params: []compatParam{{"attachment", "path", true}, {"fields", "query", false}},
		codes:  []int{200, 400, 401, 403, 404, 422, 429, 500, 503}, ok: map[int]compatBody{200: {"attachments.DownloadURLResponse", ""}}},
	{id: "getComment", method: http.MethodGet, path: "comments/{comment}", right: "read",
		params: []compatParam{{"comment", "path", true}, {"fields", "query", false}},
		codes:  []int{200, 400, 401, 403, 404, 429, 500, 503}, ok: map[int]compatBody{200: {"issues.CommentDTO", ""}}},
	{id: "getIssue", method: http.MethodGet, path: "issues/{issue}", right: "read",
		params: []compatParam{{"issue", "path", true}, {"fields", "query", false}},
		codes:  []int{200, 400, 401, 403, 404, 429, 500, 503}, ok: map[int]compatBody{200: {"issues.IssueDetail", ""}}},
	{id: "getIssueMovePlan", method: http.MethodGet, path: "issues/{issue}/move-plan", right: "read",
		params: []compatParam{{"issue", "path", true}, {"targetProject", "query", true}, {"fields", "query", false}},
		codes:  []int{200, 400, 401, 403, 404, 422, 429, 500, 503}, ok: map[int]compatBody{200: {"publicapi.MovePlan", ""}}},
	{id: "getMe", method: http.MethodGet, path: "me", right: "none",
		params: []compatParam{},
		codes:  []int{200, 401, 404, 429, 500, 503}, ok: map[int]compatBody{200: {"publicapi.MeResponse", ""}}},
	{id: "getProject", method: http.MethodGet, path: "projects/{project}", right: "read",
		params: []compatParam{{"project", "path", true}, {"fields", "query", false}},
		codes:  []int{200, 400, 401, 403, 404, 429, 500, 503}, ok: map[int]compatBody{200: {"projects.ProjectDTO", ""}}},
	{id: "importIssues", method: http.MethodPost, path: "imports", right: "write",
		params: []compatParam{},
		codes:  []int{200, 202, 400, 401, 403, 413, 415, 422, 429, 500, 503}, ok: map[int]compatBody{200: {"publicapi.ImportResult", "imports.ResultItem"}, 202: {"publicapi.ImportRunning", ""}}},
	{id: "listAttachments", method: http.MethodGet, path: "issues/{issue}/attachments", right: "read",
		params: []compatParam{{"issue", "path", true}, {"fields", "query", false}},
		codes:  []int{200, 400, 401, 403, 404, 429, 500, 503}, ok: map[int]compatBody{200: {"publicapi.List-attachments_Attachment", "attachments.Attachment"}}},
	{id: "listComments", method: http.MethodGet, path: "issues/{issue}/comments", right: "read",
		params: []compatParam{{"issue", "path", true}, {"limit", "query", false}, {"cursor", "query", false}, {"fields", "query", false}},
		codes:  []int{200, 400, 401, 403, 404, 429, 500, 503}, ok: map[int]compatBody{200: {"publicapi.List-issues_CommentDTO", "issues.CommentDTO"}}},
	{id: "listComponents", method: http.MethodGet, path: "projects/{project}/components", right: "read",
		params: []compatParam{{"project", "path", true}, {"archived", "query", false}, {"fields", "query", false}},
		codes:  []int{200, 400, 401, 403, 404, 429, 500, 503}, ok: map[int]compatBody{200: {"publicapi.List-projects_ComponentDTO", "projects.ComponentDTO"}}},
	{id: "listDependencies", method: http.MethodGet, path: "issues/{issue}/dependencies", right: "read",
		params: []compatParam{{"issue", "path", true}, {"type", "query", false}, {"direction", "query", false}, {"fields", "query", false}},
		codes:  []int{200, 400, 401, 403, 404, 429, 500, 503}, ok: map[int]compatBody{200: {"publicapi.List-publicapi_DependencyItem", "publicapi.DependencyItem"}}},
	{id: "listIssueEvents", method: http.MethodGet, path: "issues/{issue}/events", right: "read",
		params: []compatParam{{"issue", "path", true}, {"limit", "query", false}, {"cursor", "query", false}, {"fields", "query", false}},
		codes:  []int{200, 400, 401, 403, 404, 429, 500, 503}, ok: map[int]compatBody{200: {"publicapi.List-issues_EventDTO", "issues.EventDTO"}}},
	{id: "listIssues", method: http.MethodGet, path: "issues", right: "read",
		params: []compatParam{{"project", "query", false}, {"q", "query", false}, {"space", "query", false}, {"type", "query", false}, {"statuses", "query", false}, {"priority", "query", false}, {"assignee", "query", false}, {"createdBy", "query", false}, {"acceptedAt", "query", false}, {"origin", "query", false}, {"parentId", "query", false}, {"pinned", "query", false}, {"source", "query", false}, {"text", "query", false}, {"labels", "query", false}, {"isBlocked", "query", false}, {"sortBy", "query", false}, {"limit", "query", false}, {"cursor", "query", false}, {"fields", "query", false}},
		codes:  []int{200, 400, 401, 403, 422, 429, 500, 503}, ok: map[int]compatBody{200: {"publicapi.List-issues_IssueSummary", "issues.IssueSummary"}}},
	{id: "listNotifications", method: http.MethodGet, path: "notifications", right: "read",
		params: []compatParam{{"scope", "query", false}, {"projectId", "query", false}, {"limit", "query", false}, {"cursor", "query", false}, {"fields", "query", false}},
		codes:  []int{200, 400, 401, 403, 422, 429, 500, 503}, ok: map[int]compatBody{200: {"publicapi.NotificationPage", "notifications.NotificationDTO"}}},
	{id: "listProjectMembers", method: http.MethodGet, path: "projects/{project}/members", right: "read",
		params: []compatParam{{"project", "path", true}, {"fields", "query", false}},
		codes:  []int{200, 400, 401, 403, 404, 429, 500, 503}, ok: map[int]compatBody{200: {"publicapi.List-projects_MemberDTO", "projects.MemberDTO"}}},
	{id: "listProjects", method: http.MethodGet, path: "projects", right: "read",
		params: []compatParam{{"archived", "query", false}, {"q", "query", false}, {"limit", "query", false}, {"cursor", "query", false}, {"fields", "query", false}},
		codes:  []int{200, 400, 401, 403, 429, 500, 503}, ok: map[int]compatBody{200: {"publicapi.List-projects_ProjectListItem", "projects.ProjectListItem"}}},
	{id: "listReadyIssues", method: http.MethodGet, path: "issues/ready", right: "read",
		params: []compatParam{{"project", "query", true}, {"assignee", "query", false}, {"priorityMax", "query", false}, {"type", "query", false}, {"limit", "query", false}, {"cursor", "query", false}, {"fields", "query", false}},
		codes:  []int{200, 400, 401, 403, 422, 429, 500, 503}, ok: map[int]compatBody{200: {"publicapi.List-dependencies_IssueSummary", "dependencies.IssueSummary"}}},
	{id: "listReminders", method: http.MethodGet, path: "reminders", right: "read",
		params: []compatParam{{"state", "query", false}, {"project", "query", false}, {"limit", "query", false}, {"cursor", "query", false}, {"fields", "query", false}},
		codes:  []int{200, 400, 401, 403, 422, 429, 500, 503}, ok: map[int]compatBody{200: {"publicapi.ReminderPage", "issueops.ReminderListItem"}}},
	{id: "listUsers", method: http.MethodGet, path: "users", right: "admin",
		params: []compatParam{{"archived", "query", false}, {"search", "query", false}, {"limit", "query", false}, {"cursor", "query", false}, {"fields", "query", false}},
		codes:  []int{200, 400, 401, 403, 429, 500, 503}, ok: map[int]compatBody{200: {"publicapi.List-users_UserDTO", "users.UserDTO"}}},
	{id: "listWatchFilters", method: http.MethodGet, path: "me/watch-filters", right: "read",
		params: []compatParam{{"fields", "query", false}},
		codes:  []int{200, 400, 401, 403, 429, 500, 503}, ok: map[int]compatBody{200: {"publicapi.List-notifications_CustomWatcherDTO", "notifications.CustomWatcherDTO"}}},
	{id: "listWatching", method: http.MethodGet, path: "me/watching", right: "read",
		params: []compatParam{{"limit", "query", false}, {"issuesCursor", "query", false}, {"projectsCursor", "query", false}, {"fields", "query", false}},
		codes:  []int{200, 400, 401, 403, 429, 500, 503}, ok: map[int]compatBody{200: {"publicapi.WatchingLists", ""}}},
	{id: "markAllNotificationsRead", method: http.MethodPost, path: "notifications/read-all", right: "write",
		params: []compatParam{},
		codes:  []int{200, 400, 401, 403, 422, 429, 500, 503}, ok: map[int]compatBody{200: {"publicapi.NotificationsMarked", ""}}},
	{id: "markIssueNotificationsRead", method: http.MethodPost, path: "issues/{issue}/notifications/read", right: "write",
		params: []compatParam{{"issue", "path", true}},
		codes:  []int{200, 400, 401, 403, 404, 429, 500, 503}, ok: map[int]compatBody{200: {"publicapi.NotificationsMarked", ""}}},
	{id: "markNotificationRead", method: http.MethodPost, path: "notifications/{notification}/read", right: "write",
		params: []compatParam{{"notification", "path", true}},
		codes:  []int{200, 400, 401, 403, 404, 429, 500, 503}, ok: map[int]compatBody{200: {"publicapi.NotificationsMarked", ""}}},
	{id: "markWatchingCardRead", method: http.MethodPost, path: "me/watching/issues/{issue}/read", right: "write",
		params: []compatParam{{"issue", "path", true}},
		codes:  []int{200, 400, 401, 403, 404, 429, 500, 503}, ok: map[int]compatBody{200: {"notifications.MarkCardReadResult", ""}}},
	{id: "putProjectMember", method: http.MethodPut, path: "projects/{project}/members/{user}", right: "manage",
		params: []compatParam{{"project", "path", true}, {"user", "path", true}},
		codes:  []int{200, 400, 401, 403, 404, 413, 415, 422, 429, 500, 503}, ok: map[int]compatBody{200: {"projects.MemberDTO", ""}}},
	{id: "releaseIssueLock", method: http.MethodPost, path: "issues/{issue}/release-lock", right: "write",
		params: []compatParam{{"issue", "path", true}, {"Prefer", "header", false}},
		codes:  []int{200, 400, 401, 403, 404, 422, 429, 500, 503}, ok: map[int]compatBody{200: {"issues.IssueDetail", ""}}},
	{id: "removeDependency", method: http.MethodDelete, path: "issues/{issue}/dependencies/{toIssue}/{type}", right: "write",
		params: []compatParam{{"issue", "path", true}, {"toIssue", "path", true}, {"type", "path", true}},
		codes:  []int{204, 400, 401, 403, 404, 413, 415, 422, 429, 500, 503}, ok: map[int]compatBody{204: {"", ""}}},
	{id: "reparentIssue", method: http.MethodPost, path: "issues/{issue}/reparent", right: "write",
		params: []compatParam{{"issue", "path", true}, {"If-Match", "header", true}, {"Prefer", "header", false}},
		codes:  []int{200, 400, 401, 403, 404, 412, 422, 428, 429, 500, 503}, ok: map[int]compatBody{200: {"issues.IssueDetail", ""}}},
	{id: "resolveProject", method: http.MethodGet, path: "projects/resolve", right: "read",
		params: []compatParam{{"q", "query", true}, {"fields", "query", false}},
		codes:  []int{200, 400, 401, 403, 422, 429, 500, 503}, ok: map[int]compatBody{200: {"publicapi.ResolveResult", ""}}},
	{id: "resumeDelegated", method: http.MethodPost, path: "issues/{issue}/resume-delegated", right: "write",
		params: []compatParam{{"issue", "path", true}},
		codes:  []int{200, 400, 401, 403, 404, 422, 429, 500, 503}, ok: map[int]compatBody{200: {"issues.IssueDetail", ""}}},
	{id: "retryImport", method: http.MethodPost, path: "imports/retry", right: "write",
		params: []compatParam{},
		codes:  []int{200, 202, 400, 401, 403, 413, 415, 422, 429, 500, 503}, ok: map[int]compatBody{200: {"publicapi.ImportResult", "imports.ResultItem"}, 202: {"publicapi.ImportRunning", ""}}},
	{id: "search", method: http.MethodGet, path: "search", right: "read",
		params: []compatParam{{"query", "query", true}, {"project", "query", false}, {"space", "query", false}, {"kinds", "query", false}, {"statuses", "query", false}, {"priorities", "query", false}, {"types", "query", false}, {"labels", "query", false}, {"source", "query", false}, {"commentAuthorKinds", "query", false}, {"limit", "query", false}, {"cursor", "query", false}, {"fields", "query", false}},
		codes:  []int{200, 400, 401, 403, 422, 429, 500, 503}, ok: map[int]compatBody{200: {"publicapi.SearchPage", "search.Item"}}},
	{id: "snoozeReminder", method: http.MethodPost, path: "reminders/{reminder}/snooze", right: "write",
		params: []compatParam{{"reminder", "path", true}},
		codes:  []int{200, 400, 401, 403, 404, 422, 429, 500, 503}, ok: map[int]compatBody{200: {"reminders.Reminder", ""}}},
	{id: "unclaimIssue", method: http.MethodPost, path: "issues/{issue}/unclaim", right: "write",
		params: []compatParam{{"issue", "path", true}, {"force", "query", false}, {"Prefer", "header", false}, {"X-Skein-Worker-Id", "header", false}},
		codes:  []int{200, 400, 401, 403, 404, 422, 429, 500, 503}, ok: map[int]compatBody{200: {"issues.IssueDetail", ""}}},
	{id: "unwatchIssue", method: http.MethodDelete, path: "issues/{issue}/watch", right: "write",
		params: []compatParam{{"issue", "path", true}},
		codes:  []int{204, 400, 401, 403, 404, 429, 500, 503}, ok: map[int]compatBody{204: {"", ""}}},
	{id: "unwatchProject", method: http.MethodDelete, path: "projects/{project}/watch", right: "write",
		params: []compatParam{{"project", "path", true}},
		codes:  []int{204, 400, 401, 403, 404, 429, 500, 503}, ok: map[int]compatBody{204: {"", ""}}},
	{id: "updateComment", method: http.MethodPatch, path: "comments/{comment}", right: "write",
		params: []compatParam{{"comment", "path", true}, {"If-Match", "header", true}, {"Prefer", "header", false}},
		codes:  []int{200, 400, 401, 403, 404, 412, 413, 415, 422, 428, 429, 500, 503}, ok: map[int]compatBody{200: {"issues.CommentDTO", ""}}},
	{id: "updateComponent", method: http.MethodPatch, path: "projects/{project}/components/{component}", right: "manage",
		params: []compatParam{{"project", "path", true}, {"component", "path", true}},
		codes:  []int{200, 400, 401, 403, 404, 413, 415, 422, 429, 500, 503}, ok: map[int]compatBody{200: {"projects.ComponentDTO", ""}}},
	{id: "updateIssue", method: http.MethodPatch, path: "issues/{issue}", right: "write",
		params: []compatParam{{"issue", "path", true}, {"If-Match", "header", true}, {"force", "query", false}, {"Prefer", "header", false}, {"X-Skein-Worker-Id", "header", false}},
		codes:  []int{200, 400, 401, 403, 404, 412, 422, 428, 429, 500, 503}, ok: map[int]compatBody{200: {"issues.IssueDetail", ""}}},
	{id: "updateProject", method: http.MethodPatch, path: "projects/{project}", right: "manage",
		params: []compatParam{{"project", "path", true}},
		codes:  []int{200, 400, 401, 403, 404, 413, 415, 422, 429, 500, 503}, ok: map[int]compatBody{200: {"projects.ProjectDTO", ""}}},
	{id: "updateUser", method: http.MethodPatch, path: "users/{user}", right: "admin",
		params: []compatParam{{"user", "path", true}},
		codes:  []int{200, 400, 401, 403, 404, 422, 429, 500, 503}, ok: map[int]compatBody{200: {"users.UserDTO", ""}}},
	{id: "watchIssue", method: http.MethodPut, path: "issues/{issue}/watch", right: "write",
		params: []compatParam{{"issue", "path", true}},
		codes:  []int{200, 400, 401, 403, 404, 429, 500, 503}, ok: map[int]compatBody{200: {"publicapi.IssueWatch", ""}}},
	{id: "watchProject", method: http.MethodPut, path: "projects/{project}/watch", right: "write",
		params: []compatParam{{"project", "path", true}},
		codes:  []int{200, 400, 401, 403, 404, 422, 429, 500, 503}, ok: map[int]compatBody{200: {"publicapi.ProjectWatch", ""}}},
}

// compatRequired are the members the response schemas of the base
// document require, by schema name: a success, an item of a list or a
// problem without one of them breaks a client of the base.
var compatRequired = map[string][]string{
	"attachments.Attachment":                        {"contentType", "filename", "id", "issueId", "sizeBytes", "status", "uploadedAt", "uploadedBy"},
	"attachments.DownloadURLResponse":               {"expiresAt", "url"},
	"attachments.UploadURLResponse":                 {"attachmentId", "expiresAt", "fields", "maxSizeBytes", "sizeBytes", "url"},
	"dependencies.IssueSummary":                     {"componentIds", "createdAt", "id", "labels", "pinned", "priority", "projectId", "status", "title", "type", "updatedAt", "version"},
	"imports.ResultItem":                            {"key"},
	"issueops.BatchResponse":                        {"results", "summary"},
	"issueops.CloseManyResponse":                    {"results", "summary"},
	"issueops.DepAddManyResponse":                   {"results", "summary"},
	"issueops.DepDTO":                               {"createdAt", "from", "gate", "metadata", "to", "type", "version"},
	"issueops.ReminderListItem":                     {"issueId", "issueTitle", "projectId", "remindAt", "reminderId", "snoozeCount", "state"},
	"issues.CommentDTO":                             {"author", "authorKind", "authorType", "body", "createdAt", "id", "issueId", "mentions", "updatedAt", "version"},
	"issues.EventDTO":                               {"actor", "actorSessionId", "actorType", "id", "occurredAt", "type"},
	"issues.IssueDetail":                            {"acceptanceCriteria", "blockers", "commentsCount", "commitRefs", "componentIds", "createdAt", "createdBy", "description", "design", "id", "isBlocked", "labels", "mentions", "metadata", "notes", "pinned", "priority", "projectId", "source", "status", "title", "type", "unavailableBlockingLinks", "updatedAt", "version"},
	"issues.IssueSummary":                           {"componentIds", "createdAt", "createdBy", "id", "isBlocked", "labels", "pinned", "priority", "projectId", "status", "title", "type", "updatedAt", "version"},
	"notifications.CustomWatcherDTO":                {"createdAt", "filter", "id", "name"},
	"notifications.MarkCardReadResult":              {"marked"},
	"notifications.NotificationDTO":                 {"actor", "createdAt", "entity", "id", "summary", "type"},
	"projects.ComponentDTO":                         {"blockedCount", "createdAt", "createdBy", "description", "id", "inProgressCount", "myOutboxBlockedCount", "myOutboxInProgressCount", "myOutboxOpenCount", "myOutboxStandingCount", "name", "onMeBlockedCount", "onMeInProgressCount", "onMeOpenCount", "openCount", "paths", "projectId", "standingCount", "updatedAt"},
	"projects.MemberDTO":                            {"addedAt", "addedBy", "name", "role", "userId", "username"},
	"projects.ProjectDTO":                           {"componentsCount", "createdAt", "createdBy", "defaultIdMode", "description", "gitRepos", "id", "idPrefix", "membersCount", "name", "reposCount", "spaceId", "stats", "updatedAt", "visibility"},
	"projects.ProjectListItem":                      {"blockedCount", "componentsCount", "createdAt", "defaultIdMode", "description", "epicsEligibleCount", "id", "idPrefix", "inProgressCount", "myOutboxBlockedCount", "myOutboxInProgressCount", "myOutboxOpenCount", "myOutboxStandingCount", "name", "onMeBlockedCount", "onMeInProgressCount", "onMeOpenCount", "openCount", "spaceId", "standingCount", "updatedAt", "visibility"},
	"publicapi.ClaimedIssues":                       {"items"},
	"publicapi.DependencyItem":                      {"createdAt", "direction", "fromId", "metadata", "toId", "type", "version"},
	"publicapi.EpicCreated":                         {"acceptanceCriteria", "blockers", "children", "commentsCount", "commitRefs", "componentIds", "createdAt", "createdBy", "description", "design", "id", "isBlocked", "labels", "mentions", "metadata", "notes", "pinned", "priority", "projectId", "source", "status", "title", "type", "unavailableBlockingLinks", "updatedAt", "version"},
	"publicapi.ImportResult":                        {"importId", "options", "project", "resultExpiresAt", "resultToken", "resultUrl", "schema", "sha256", "state", "summary", "warnings"},
	"publicapi.ImportRunning":                       {"importId", "retryAfter", "state"},
	"publicapi.ImportUpload":                        {"expiresAt", "fields", "uploadId", "url"},
	"publicapi.IssueWatch":                          {"issueId", "watching"},
	"publicapi.List-attachments_Attachment":         {"hasMore", "items", "nextCursor"},
	"publicapi.List-dependencies_IssueSummary":      {"hasMore", "items", "nextCursor"},
	"publicapi.List-issues_CommentDTO":              {"hasMore", "items", "nextCursor"},
	"publicapi.List-issues_EventDTO":                {"hasMore", "items", "nextCursor"},
	"publicapi.List-issues_IssueSummary":            {"hasMore", "items", "nextCursor"},
	"publicapi.List-notifications_CustomWatcherDTO": {"hasMore", "items", "nextCursor"},
	"publicapi.List-projects_ComponentDTO":          {"hasMore", "items", "nextCursor"},
	"publicapi.List-projects_MemberDTO":             {"hasMore", "items", "nextCursor"},
	"publicapi.List-projects_ProjectListItem":       {"hasMore", "items", "nextCursor"},
	"publicapi.List-publicapi_DependencyItem":       {"hasMore", "items", "nextCursor"},
	"publicapi.List-users_UserDTO":                  {"hasMore", "items", "nextCursor"},
	"publicapi.MeResponse":                          {"isAdmin", "key", "projects", "projectsTotal", "spaces", "spacesTotal", "user"},
	"publicapi.MovePlan":                            {"nextSteps", "reason", "source", "supported", "targetComponents", "targetProject"},
	"publicapi.NotificationArchived":                {"archived", "id"},
	"publicapi.NotificationPage":                    {"hasMore", "items", "nextCursor"},
	"publicapi.NotificationsMarked":                 {"updated"},
	"publicapi.ProblemDocument":                     {"code", "status", "title", "type"},
	"publicapi.ProjectWatch":                        {"projectId", "watching"},
	"publicapi.ReminderPage":                        {"hasMore", "items", "nextCursor", "ringingTaskCount"},
	"publicapi.ResolveResult":                       {"candidates", "match"},
	"publicapi.SearchPage":                          {"degraded", "hasMore", "items", "nextCursor"},
	"publicapi.SpaceMemberAdded":                    {"member", "spaceId"},
	"publicapi.WatchingLists":                       {"filters", "issues", "projects"},
	"reminders.Reminder":                            {"createdAt", "id", "issueId", "issuePriority", "issueStatus", "issueTitle", "issueType", "projectId", "remindAt", "snoozeCount", "spaceId", "state", "updatedAt", "userId"},
	"search.Item":                                   {"exactMatch", "id", "kind", "score", "snippet", "title", "updatedAt"},
	"users.UserDTO":                                 {"authMethod", "createdAt", "email", "id", "isExternal", "name", "role", "username"},
}

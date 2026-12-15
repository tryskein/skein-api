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
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"skein-api/internal/apikeys"
	"skein-api/internal/auth"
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

// TestPublicCompat_Operations — row 1 of INV-1. Every base operation still
// exists and answers its success and each refusal class it had: 401 without
// a key, 403 insufficient_scope to a key below its right, 404 for a missing
// object of its path, 400 for an unknown query parameter, 422 for a value
// the domain refuses (U+0000 in the query), each with the base status, code
// and members, and the base headers; a write that honours Prefer still
// answers return=minimal.
func TestPublicCompat_Operations(t *testing.T) {
	w := newCompatWorld(t, "1000000")
	ownerKey := w.key(w.owner, levelKey(apikeys.LevelManage))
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
			w.wantSuccess(t, op, c, w.do(key, c, "", nil), false)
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
// and a client without compression. A read that states its length states the
// length of the body it sends; a 204 of a base operation has no body. At
// least one read is compared.
func TestPublicCompat_ContentLength(t *testing.T) {
	w := newCompatWorld(t, "1000000")
	srv := httptest.NewServer(w.h)
	defer srv.Close()
	client := &http.Client{Transport: &http.Transport{DisableCompression: true}}
	ownerKey := w.key(w.owner, levelKey(apikeys.LevelManage))
	compared, noContent := 0, 0
	var unstated []string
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
			unstated = append(unstated, op.id)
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
	t.Logf("reads sent without Content-Length: %v", unstated)
}

// TestPublicCompat_Cursors — row 4 of INV-1, listIssues of a project. Walking
// nextCursor gives the rows of the whole feed in order, each once; a cursor of
// the base form, built here, continues the same feed after its row;
// createdBy=me and createdBy=not-me keep their status and their rows.
func TestPublicCompat_Cursors(t *testing.T) {
	w := newCompatWorld(t, "1000000")
	key := w.key(w.owner, levelKey(apikeys.LevelRead))
	for i := 0; i < 5; i++ {
		w.freshIssue(w.p)
	}
	w.n++
	byMember := testsupport.SeedIssue(t, w.pool, w.p, w.member, w.pPrefix+"-"+strconv.Itoa(100+w.n), "member "+w.word, "open", 2)
	list := func(query string) (ids []string, next string, hasMore bool) {
		t.Helper()
		a := w.do(key, opCall{http.MethodGet, "/api/v1/issues?project=" + w.pPrefix + "&" + query, nil, nil}, "", nil)
		if a.status != http.StatusOK {
			t.Fatalf("listIssues %s: %d %s", query, a.status, a.body)
		}
		var page struct {
			Items []struct {
				ID string `json:"id"`
			} `json:"items"`
			NextCursor string `json:"nextCursor"`
			HasMore    bool   `json:"hasMore"`
		}
		if err := json.Unmarshal(a.body, &page); err != nil {
			t.Fatalf("listIssues %s: %v", query, err)
		}
		for _, it := range page.Items {
			ids = append(ids, it.ID)
		}
		return ids, page.NextCursor, page.HasMore
	}
	all, _, more := list("limit=500")
	if more || len(all) < 8 {
		t.Fatalf("the feed: %d rows, hasMore %v; want the 8 seeded rows on one page", len(all), more)
	}

	var walked []string
	cursor := ""
	for pages := 0; ; pages++ {
		if pages > len(all) {
			t.Fatalf("the walk does not end: %v", walked)
		}
		query := "limit=2"
		if cursor != "" {
			query += "&cursor=" + url.QueryEscape(cursor)
		}
		ids, next, more := list(query)
		walked = append(walked, ids...)
		if !more {
			break
		}
		if next == "" {
			t.Fatalf("hasMore without nextCursor after %v", walked)
		}
		cursor = next
	}
	if !slices.Equal(walked, all) {
		t.Errorf("walking by nextCursor gives %v, the feed is %v", walked, all)
	}

	var at time.Time
	if err := w.pool.QueryRow(t.Context(), `SELECT updated_at FROM issues WHERE id = $1`, all[1]).Scan(&at); err != nil {
		t.Fatalf("read updated_at: %v", err)
	}
	raw, err := json.Marshal(struct {
		T time.Time `json:"t"`
		I string    `json:"i"`
	}{at.UTC(), all[1]})
	if err != nil {
		t.Fatal(err)
	}
	rest, _, _ := list("limit=500&cursor=" + base64.RawURLEncoding.EncodeToString(raw))
	if !slices.Equal(rest, all[2:]) {
		t.Errorf("the base-form cursor after %s gives %v, want %v", all[1], rest, all[2:])
	}

	mine, _, _ := list("limit=500&createdBy=me")
	if want := slices.DeleteFunc(slices.Clone(all), func(id string) bool { return id == byMember }); !slices.Equal(mine, want) {
		t.Errorf("createdBy=me gives %v, want %v", mine, want)
	}
	others, _, _ := list("limit=500&createdBy=not-me")
	if !slices.Equal(others, []string{byMember}) {
		t.Errorf("createdBy=not-me gives %v, want [%s]", others, byMember)
	}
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

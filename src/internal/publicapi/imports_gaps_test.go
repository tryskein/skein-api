package publicapi_test

// imports_gaps_test.go — the edges of the adapter of the import operations
// (imports.go): every refusal of a call is answered once and before the work
// it guards (the admission of a call with a file, the permission of an
// upload, the import), the parts of a multipart body and their limits, the
// members of the answers that are absent or present by the outcome
// (retryAfter, candidates, errors, errorCodes), and the connection of a
// refusal. A refusal that let the operation go on would write a second
// problem after the first: restCall.code is then empty.

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"skein-api/internal/apikeys"
	"skein-api/internal/auth"
	"skein-api/internal/imports"
	"skein-api/internal/publicapi"
	"skein-api/internal/testsupport"
)

// gapBoundary is the boundary of the multipart bodies these tests write by
// hand, part by part.
const gapBoundary = "gaps-0123456789abcdef"

// gapContentType is the media type of a body of gapBoundary.
const gapContentType = "multipart/form-data; boundary=" + gapBoundary

// gapEnd closes a body of gapBoundary.
const gapEnd = "--" + gapBoundary + "--\r\n"

// gapHead is the delimiter line and the headers of a part name.
func gapHead(name string) string {
	return "--" + gapBoundary + "\r\nContent-Disposition: form-data; name=\"" + name + "\"\r\n\r\n"
}

// gapPart is a whole part name with content.
func gapPart(name, content string) string {
	return gapHead(name) + content + "\r\n"
}

// documentedImportBodyLimit is the largest multipart body of an import the
// reference publishes: the file limit plus 64 KiB.
const documentedImportBodyLimit = (10 << 20) + (64 << 10)

// documentedParamsLimit is the largest part params the reference publishes.
const documentedParamsLimit = 64 << 10

// wholeRead is a body that its first read returns whole, together with
// io.EOF: the request is read to its end by then.
type wholeRead struct{ data []byte }

func (r *wholeRead) Read(p []byte) (int, error) {
	n := copy(p, r.data)
	r.data = r.data[n:]
	if len(r.data) == 0 {
		return n, io.EOF
	}
	return n, nil
}

// unsized hides the length of its reader: a request over it has no
// Content-Length, as a streamed (chunked) one.
type unsized struct{ io.Reader }

// serve makes a request with key to h, the body as is under contentType; a
// body that is not a *bytes.Reader or *strings.Reader has no declared
// length.
func (rg *importRig) serve(h http.Handler, key, path, contentType string, body io.Reader) restCall {
	rg.t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, body)
	req.Header.Set("Content-Type", contentType)
	req.Header.Set(auth.HeaderAPIKey, key)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return restCall{status: rec.Code, header: rec.Header(), body: rec.Body.Bytes()}
}

// routerWith is the product router over the rig's database and storage
// with the import services imp and the timeouts of opts.
func (rg *importRig) routerWith(opts publicapi.RouterOptions, imp publicapi.ImportDeps) http.Handler {
	rg.t.Helper()
	return importRouter(rg.t, rg.pool, rg.store, opts, imp)
}

// rigOptions are the timeouts of the rig's own router.
func rigOptions() publicapi.RouterOptions {
	return publicapi.RouterOptions{OperationTimeout: 30 * time.Second,
		ImportReadLimit: imports.MultipartReadLimit, ReadTimeout: publicapi.ReadTimeout}
}

// fileCalls counts the admitted calls with a file of user.
func (rg *importRig) fileCalls(user uuid.UUID) int {
	rg.t.Helper()
	return rg.count(`SELECT count(*) FROM import_file_calls WHERE user_id = $1`, user)
}

// admitted counts the report slots of the rig's user held by a call still
// being answered.
func (rg *importRig) admitted() int {
	rg.t.Helper()
	return rg.count(`SELECT count(*) FROM import_report_slots WHERE user_id = $1 AND state = 'admitted'`, rg.user)
}

// waitingUploads counts the uploads of the rig's project.
func (rg *importRig) waitingUploads() int {
	rg.t.Helper()
	return rg.count(`SELECT count(*) FROM import_uploads WHERE project_id = $1`, rg.project)
}

// wantProblem asserts that c is one problem document of status and code.
func wantProblem(t *testing.T, name string, c restCall, status int, code string) {
	t.Helper()
	if c.status != status || c.code() != code {
		t.Errorf("%s: %d %.400s, want one problem %d %s", name, c.status, c.body, status, code)
	}
}

// member is the member name of the JSON object c answered, and whether it is
// there.
func member(t *testing.T, c restCall, name string) (json.RawMessage, bool) {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal(c.body, &m); err != nil {
		t.Fatalf("answer %d is not one JSON object: %v (%.400s)", c.status, err, c.body)
	}
	v, ok := m[name]
	return v, ok
}

// wantField asserts that the refusal c names field.
func wantField(t *testing.T, name string, c restCall, field string) {
	t.Helper()
	if v, _ := member(t, c, "field"); string(v) != strconv.Quote(field) {
		t.Errorf("%s: field %s, want %q (%.400s)", name, v, field, c.body)
	}
}

// TestImportGaps_UnknownQueryParameter: each of the three import operations
// refuses a query parameter it does not take with 400 validation_error,
// before its work — no upload is permitted, no call with a file admitted.
// Red when an operation goes on after the refusal.
func TestImportGaps_UnknownQueryParameter(t *testing.T) {
	rg := newImportRig(t)
	file := rg.manifest("query-param", []string{impItem("a", "")}, nil)
	ct, form := impForm(t, nil, file, "")
	permit, err := json.Marshal(map[string]any{"project": rg.project.String(), "filename": "plan.json", "sizeBytes": len(file)})
	if err != nil {
		t.Fatal(err)
	}
	retry, err := json.Marshal(map[string]any{"project": rg.project.String(), "importId": "query-param"})
	if err != nil {
		t.Fatal(err)
	}
	uploads, calls, rows := rg.waitingUploads(), rg.fileCalls(rg.user), rg.rows()
	for name, c := range map[string]restCall{
		"createImportUpload": rg.send(rg.key, http.MethodPost, "/api/v1/imports/uploads?unknown=1", "application/json", permit, nil),
		"importIssues":       rg.send(rg.key, http.MethodPost, "/api/v1/imports?unknown=1", ct, form, nil),
		"retryImport":        rg.send(rg.key, http.MethodPost, "/api/v1/imports/retry?unknown=1", "application/json", retry, nil),
	} {
		wantProblem(t, name, c, http.StatusBadRequest, "validation_error")
	}
	if n := rg.waitingUploads(); n != uploads {
		t.Errorf("a refused permission left %d uploads", n-uploads)
	}
	if n := rg.fileCalls(rg.user); n != calls {
		t.Errorf("a refused import admitted %d calls with a file", n-calls)
	}
	if after := rg.rows(); after != rows {
		t.Errorf("issues, edges, events %v → %v: a refused import wrote", rows, after)
	}
}

// TestImportGaps_PermitRefusals: createImportUpload refuses a kind outside
// directed|autonomous and a malformed body (400), an invalid filename (422
// validation_error, no candidates member) and an ambiguous project (422
// ambiguous_project with the candidates), each once and without an upload.
func TestImportGaps_PermitRefusals(t *testing.T) {
	rg := newImportRig(t)
	body := func(extra map[string]any) []byte {
		b := map[string]any{"project": rg.project.String(), "filename": "plan.json", "sizeBytes": 10}
		for k, v := range extra {
			b[k] = v
		}
		raw, err := json.Marshal(b)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	uploads := rg.waitingUploads()
	permit := func(raw []byte) restCall {
		return rg.send(rg.key, http.MethodPost, "/api/v1/imports/uploads", "application/json", raw, nil)
	}

	wantProblem(t, "a kind outside directed|autonomous", permit(body(map[string]any{"kind": "bogus"})),
		http.StatusBadRequest, "validation_error")
	wantProblem(t, "a malformed body", permit([]byte(`{"project":`)), http.StatusBadRequest, "validation_error")
	invalid := permit(body(map[string]any{"filename": "../plan.json"}))
	wantProblem(t, "an invalid filename", invalid, http.StatusUnprocessableEntity, "validation_error")
	if v, ok := member(t, invalid, "candidates"); ok {
		t.Errorf("a refusal of a filename carries candidates %s", v)
	}

	// The name of the rig's project, given to a project of another space of
	// the same owner, names two projects.
	var name string
	if err := rg.pool.QueryRow(context.Background(), `SELECT name FROM projects WHERE id = $1`, rg.project).Scan(&name); err != nil {
		t.Fatal(err)
	}
	twin, _ := testsupport.SeedProjectInSpace(t, rg.pool, rg.user, testsupport.SeedSpace(t, rg.pool, rg.user), "imptwin")
	if _, err := rg.pool.Exec(context.Background(), `UPDATE projects SET name = $2 WHERE id = $1`, twin, name); err != nil {
		t.Fatal(err)
	}
	ambiguous := permit(body(map[string]any{"project": name}))
	wantProblem(t, "an ambiguous project", ambiguous, http.StatusUnprocessableEntity, "ambiguous_project")
	var candidates []map[string]any
	if v, ok := member(t, ambiguous, "candidates"); !ok || json.Unmarshal(v, &candidates) != nil || len(candidates) != 2 {
		t.Errorf("an ambiguous project: candidates %s, want the two projects", v)
	}

	if n := rg.waitingUploads(); n != uploads {
		t.Errorf("refused permissions left %d uploads", n-uploads)
	}
}

// TestImportGaps_PermitForIssue: a permission naming issueId alone is an
// upload of an attachment of that issue: the upload is of kind attachment
// and its pending attachment hangs on the issue.
func TestImportGaps_PermitForIssue(t *testing.T) {
	rg := newImportRig(t)
	a := rg.sendJSON(rg.key, "/api/v1/imports/uploads", map[string]any{"issueId": rg.parent, "filename": "plan.json", "sizeBytes": 10})
	if a.status != http.StatusOK {
		t.Fatalf("a permission for an issue: %d %s, want 200", a.status, a.body)
	}
	var form publicapi.ImportUpload
	if err := json.Unmarshal(a.body, &form); err != nil {
		t.Fatal(err)
	}
	var kind, issue string
	if err := rg.pool.QueryRow(context.Background(), `
SELECT u.kind, a.issue_id FROM import_uploads u JOIN attachments a ON a.id = u.attachment_id WHERE u.id = $1`,
		form.UploadID).Scan(&kind, &issue); err != nil {
		t.Fatalf("the upload %s with its attachment: %v", form.UploadID, err)
	}
	if kind != "attachment" || issue != rg.parent {
		t.Errorf("the upload is %s on %s, want an attachment of %s", kind, issue, rg.parent)
	}
}

// TestImportGaps_FormGoneBeforeAnswer: when the form just permitted can no
// longer be read (its term is over by the time it is read), the permission
// answers the refusal alone, not a form.
func TestImportGaps_FormGoneBeforeAnswer(t *testing.T) {
	rg := newImportRig(t)
	imp := rg.imp
	imp.Uploads = &imports.Uploads{Pool: rg.pool, S3: rg.store, Bucket: "imports", FormTTL: -time.Minute,
		AgentPublicURL: "http://agent.imports.invalid"}
	h := rg.routerWith(rigOptions(), imp)
	raw, err := json.Marshal(map[string]any{"project": rg.project.String(), "filename": "plan.json", "sizeBytes": 10})
	if err != nil {
		t.Fatal(err)
	}
	c := rg.serve(h, rg.key, "/api/v1/imports/uploads", "application/json", strings.NewReader(string(raw)))
	wantProblem(t, "a form gone before the answer", c, http.StatusUnprocessableEntity, "upload_not_found")
}

// TestImportGaps_ServicesNotWired: a process built without the results of
// the import answers both import operations 500 internal_error before the
// work: nothing is admitted or written.
func TestImportGaps_ServicesNotWired(t *testing.T) {
	rg := newImportRig(t)
	in := *rg.intake
	in.Results = nil
	imp := rg.imp
	imp.Intake = &in
	h := rg.routerWith(rigOptions(), imp)
	calls, rows := rg.fileCalls(rg.user), rg.rows()

	ct, form := impForm(t, nil, rg.manifest("not-wired", []string{impItem("a", "")}, nil), "")
	wantProblem(t, "importIssues", rg.serve(h, rg.key, "/api/v1/imports", ct, strings.NewReader(string(form))),
		http.StatusInternalServerError, "internal_error")
	retry := `{"project":"` + rg.project.String() + `","importId":"not-wired"}`
	wantProblem(t, "retryImport", rg.serve(h, rg.key, "/api/v1/imports/retry", "application/json", strings.NewReader(retry)),
		http.StatusInternalServerError, "internal_error")
	if n := rg.fileCalls(rg.user); n != calls {
		t.Errorf("the unwired import admitted %d calls", n-calls)
	}
	if after := rg.rows(); after != rows {
		t.Errorf("issues, edges, events %v → %v: the unwired import wrote", rows, after)
	}
}

// TestImportGaps_CallParameters: on both entries, a kind outside
// directed|autonomous is 400, an unknown atomic or dupCheck mode and an
// expectedSha256 that is not 64 hex characters are 422 validation_error
// naming the parameter — each before the admission of the call.
func TestImportGaps_CallParameters(t *testing.T) {
	rg := newImportRig(t)
	file := rg.manifest("call-params", []string{impItem("a", "")}, nil)
	entries := []struct {
		name string
		do   func(key string, params map[string]any, file []byte) restCall
	}{
		{"multipart", rg.multipartImport},
		{"upload", rg.uploadImport},
	}
	cases := []struct {
		name   string
		params map[string]any
		status int
		field  string
	}{
		{"kind", map[string]any{"kind": "bogus"}, http.StatusBadRequest, ""},
		{"atomic", map[string]any{"atomic": "sometimes"}, http.StatusUnprocessableEntity, "atomic"},
		{"dupCheck", map[string]any{"dupCheck": "loud"}, http.StatusUnprocessableEntity, "dupCheck"},
		{"expectedSha256 not hex", map[string]any{"expectedSha256": strings.Repeat("zz", 32)}, http.StatusUnprocessableEntity, "expectedSha256"},
		{"expectedSha256 of 31 bytes", map[string]any{"expectedSha256": strings.Repeat("ab", 31)}, http.StatusUnprocessableEntity, "expectedSha256"},
	}
	calls, rows := rg.fileCalls(rg.user), rg.rows()
	for _, e := range entries {
		for _, c := range cases {
			name := e.name + ": " + c.name
			a := e.do(rg.key, c.params, file)
			wantProblem(t, name, a, c.status, "validation_error")
			if c.field != "" && a.code() == "validation_error" {
				wantField(t, name, a, c.field)
			}
		}
	}
	if n := rg.fileCalls(rg.user); n != calls {
		t.Errorf("refused parameters admitted %d calls", n-calls)
	}
	if after := rg.rows(); after != rows {
		t.Errorf("issues, edges, events %v → %v: refused parameters wrote", rows, after)
	}
}

// TestImportGaps_UploadID: an import of an upload without uploadId, or with
// a blank one, is 422 validation_error naming uploadId; a value that is no
// id of an upload — not a UUID, a malformed 32-character form, the all-zero
// UUID in a dry run — is upload_not_found. None is admitted.
func TestImportGaps_UploadID(t *testing.T) {
	rg := newImportRig(t)
	calls := rg.fileCalls(rg.user)
	for _, c := range []struct {
		name  string
		body  map[string]any
		code  string
		field string
	}{
		{"no uploadId", map[string]any{}, "validation_error", "uploadId"},
		{"a blank uploadId", map[string]any{"uploadId": "   "}, "validation_error", "uploadId"},
		{"not a UUID", map[string]any{"uploadId": "not-a-uuid"}, "upload_not_found", ""},
		// Its first byte parses: the parse fails at the second.
		{"a malformed 32-character UUID", map[string]any{"uploadId": "aa" + strings.Repeat("z", 30)}, "upload_not_found", ""},
		{"the all-zero UUID in a dry run", map[string]any{"uploadId": uuid.Nil.String(), "dryRun": true}, "upload_not_found", ""},
	} {
		a := rg.sendJSON(rg.key, "/api/v1/imports", c.body)
		wantProblem(t, c.name, a, http.StatusUnprocessableEntity, c.code)
		if c.field != "" && a.code() == c.code {
			wantField(t, c.name, a, c.field)
		}
	}
	if n := rg.fileCalls(rg.user); n != calls {
		t.Errorf("calls naming no upload were admitted: %d", n-calls)
	}
}

// TestImportGaps_ParamsPart: the part params of exactly 64 KiB is read and
// the call imported; one byte more is 413 payload_too_large; a part that is
// not JSON, and a body cut inside the part, are 400 validation_error — each
// refusal before the admission.
func TestImportGaps_ParamsPart(t *testing.T) {
	rg := newImportRig(t)
	file := string(rg.manifest("params-part", []string{impItem("a", "")}, nil))
	post := func(body string) restCall {
		return rg.send(rg.key, http.MethodPost, "/api/v1/imports", gapContentType, []byte(body), nil)
	}
	exact := string(paddedJSON(`{"dryRun":true`, "}", documentedParamsLimit))
	at := post(gapPart(publicapi.ImportParamsPart, exact) + gapPart(publicapi.ImportFilePart, file) + gapEnd)
	if at.status != http.StatusOK || decodeImp(t, at).State != imports.ResultValid {
		t.Errorf("params of exactly 64 KiB: %d %.400s, want 200 valid", at.status, at.body)
	}

	calls := rg.fileCalls(rg.user)
	over := string(paddedJSON(`{"dryRun":true`, "}", documentedParamsLimit+1))
	wantProblem(t, "params of 64 KiB + 1", post(gapPart(publicapi.ImportParamsPart, over)+gapPart(publicapi.ImportFilePart, file)+gapEnd),
		http.StatusRequestEntityTooLarge, "payload_too_large")
	wantProblem(t, "params that are not JSON", post(gapPart(publicapi.ImportParamsPart, `{"dryRun":`)+gapPart(publicapi.ImportFilePart, file)+gapEnd),
		http.StatusBadRequest, "validation_error")
	wantProblem(t, "a body cut inside params", post(gapHead(publicapi.ImportParamsPart)+`{}`),
		http.StatusBadRequest, "validation_error")
	if n := rg.fileCalls(rg.user); n != calls {
		t.Errorf("refused params admitted %d calls", n-calls)
	}
}

// TestImportGaps_FilePart: after the admission, a second part that is not
// file, a part after file, a second part whose headers are malformed and a
// body cut inside the file are each 400 validation_error: the admission is
// freed and nothing is imported, the file read whole included.
func TestImportGaps_FilePart(t *testing.T) {
	rg := newImportRig(t)
	params := gapPart(publicapi.ImportParamsPart, `{}`)
	admitted, rows := rg.admitted(), rg.rows()
	for _, c := range []struct{ name, body string }{
		{"a second part that is not file", params +
			gapPart("attachment", string(rg.manifest("file-named", []string{impItem("a", "")}, nil))) + gapEnd},
		{"a part after file", params +
			gapPart(publicapi.ImportFilePart, string(rg.manifest("file-third", []string{impItem("a", "")}, nil))) +
			gapPart("extra", "x") + gapEnd},
		{"malformed headers of the second part", params + "--" + gapBoundary + "\r\nnot a header line\r\n\r\n" +
			string(rg.manifest("file-headers", []string{impItem("a", "")}, nil)) + "\r\n" + gapEnd},
		// The whole manifest arrives; the part and the body never end.
		{"a body cut inside the file", params + gapHead(publicapi.ImportFilePart) +
			string(rg.manifest("file-cut", []string{impItem("a", "")}, nil))},
	} {
		a := rg.send(rg.key, http.MethodPost, "/api/v1/imports", gapContentType, []byte(c.body), nil)
		wantProblem(t, c.name, a, http.StatusBadRequest, "validation_error")
	}
	if n := rg.admitted(); n != admitted {
		t.Errorf("refused files left %d admitted slots", n-admitted)
	}
	if after := rg.rows(); after != rows {
		t.Errorf("issues, edges, events %v → %v: a refused file was imported", rows, after)
	}
}

// TestImportGaps_PartLimitWithoutWaiting: on a live connection, a part that
// has passed its limit is refused as soon as the first byte past the limit
// has arrived — params 413 payload_too_large, file 422 import_too_large —
// while the client sends nothing more: the server does not wait for another
// byte (which would end in request_body_timeout at the read limit).
func TestImportGaps_PartLimitWithoutWaiting(t *testing.T) {
	rg := newImportRig(t)
	opts := rigOptions()
	opts.ImportReadLimit = 10 * time.Second
	srv := httptest.NewServer(rg.routerWith(opts, rg.imp))
	t.Cleanup(srv.Close)
	file := string(rg.manifest("part-limit", []string{impItem("a", "")}, nil))

	for _, c := range []struct {
		name          string
		head, content string
		rest          string
		status        int
		code          string
	}{
		{"params", gapHead(publicapi.ImportParamsPart), strings.Repeat("x", documentedParamsLimit+1),
			"\r\n" + gapPart(publicapi.ImportFilePart, file) + gapEnd, http.StatusRequestEntityTooLarge, "payload_too_large"},
		{"file", gapPart(publicapi.ImportParamsPart, `{}`) + gapHead(publicapi.ImportFilePart),
			strings.Repeat("x", imports.MaxManifestBytes+1), "\r\n" + gapEnd, http.StatusUnprocessableEntity, "import_too_large"},
	} {
		t.Run(c.name, func(t *testing.T) {
			conn, err := net.Dial("tcp", srv.Listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = conn.Close() })
			length := len(c.head) + len(c.content) + len(c.rest)
			head := fmt.Sprintf("POST /api/v1/imports HTTP/1.1\r\nHost: %s\r\n%s: %s\r\nContent-Type: %s\r\nContent-Length: %d\r\n\r\n",
				srv.Listener.Addr(), auth.HeaderAPIKey, rg.key, gapContentType, length)
			// Everything up to the first byte past the limit; the rest is
			// held.
			if _, err := io.WriteString(conn, head+c.head+c.content); err != nil {
				t.Fatal(err)
			}
			if err := conn.SetReadDeadline(time.Now().Add(30 * time.Second)); err != nil {
				t.Fatal(err)
			}
			resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
			if err != nil {
				t.Fatalf("reading the answer: %v", err)
			}
			defer func() { _ = resp.Body.Close() }()
			body, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatalf("reading the answer body: %v", err)
			}
			wantProblem(t, c.name, restCall{status: resp.StatusCode, header: resp.Header, body: body}, c.status, c.code)
		})
	}
}

// TestImportGaps_WholeBodyBudget: a multipart body of exactly the published
// limit — the file at its limit and the parameters filling the rest of the
// 64 KiB — is read and imported.
func TestImportGaps_WholeBodyBudget(t *testing.T) {
	rg := newImportRig(t)
	m := rg.manifest("whole-budget", []string{impItem("a", "")}, nil)
	file := string(m[:len(m)-1]) + strings.Repeat(" ", imports.MaxManifestBytes-len(m)) + "}"
	fixed := len(gapHead(publicapi.ImportParamsPart)) + len("\r\n") + len(gapPart(publicapi.ImportFilePart, file)) + len(gapEnd)
	params := string(paddedJSON(`{"dryRun":true`, "}", documentedImportBodyLimit-fixed))
	if len(params) > documentedParamsLimit {
		t.Fatalf("the parameters filling the body are %d bytes, past their limit", len(params))
	}
	body := gapPart(publicapi.ImportParamsPart, params) + gapPart(publicapi.ImportFilePart, file) + gapEnd
	if len(body) != documentedImportBodyLimit {
		t.Fatalf("the body is %d bytes, want %d", len(body), documentedImportBodyLimit)
	}
	a := rg.send(rg.key, http.MethodPost, "/api/v1/imports", gapContentType, []byte(body), nil)
	if a.status != http.StatusOK || decodeImp(t, a).State != imports.ResultValid {
		t.Errorf("a body of exactly the limit: %d %.400s, want 200 valid", a.status, a.body)
	}
}

// TestImportGaps_StreamedBodyBudget: a multipart body without
// Content-Length is held to the same limit while it is read: parameters of
// 64 KiB and a file past its own limit pass the body limit first, which is
// 413 payload_too_large; the admission is freed.
func TestImportGaps_StreamedBodyBudget(t *testing.T) {
	rg := newImportRig(t)
	params := string(paddedJSON(`{"dryRun":true`, "}", documentedParamsLimit))
	body := gapPart(publicapi.ImportParamsPart, params) +
		gapPart(publicapi.ImportFilePart, strings.Repeat("x", imports.MaxManifestBytes+1)) + gapEnd
	admitted := rg.admitted()
	a := rg.serve(rg.h, rg.key, "/api/v1/imports", gapContentType, unsized{strings.NewReader(body)})
	wantProblem(t, "a streamed body past the limit", a, http.StatusRequestEntityTooLarge, "payload_too_large")
	if n := rg.admitted(); n != admitted {
		t.Errorf("the refused body left %d admitted slots", n-admitted)
	}
}

// TestImportGaps_URLOfMultipart: a multipart import whose query carries
// U+0000 is 422 validation_error (nul_character), and one with fields= is
// 400 validation_error — before the admission.
func TestImportGaps_URLOfMultipart(t *testing.T) {
	rg := newImportRig(t)
	ct, form := impForm(t, nil, rg.manifest("url-multipart", []string{impItem("a", "")}, nil), "")
	calls := rg.fileCalls(rg.user)
	nul := rg.send(rg.key, http.MethodPost, "/api/v1/imports?note=%00", ct, form, nil)
	wantProblem(t, "U+0000 in the query", nul, http.StatusUnprocessableEntity, "validation_error")
	if v, _ := member(t, nul, "validation"); string(v) != `"nul_character"` {
		t.Errorf("U+0000 in the query: validation %s, want nul_character", v)
	}
	wantProblem(t, "fields=", rg.send(rg.key, http.MethodPost, "/api/v1/imports?fields=state", ct, form, nil),
		http.StatusBadRequest, "validation_error")
	if n := rg.fileCalls(rg.user); n != calls {
		t.Errorf("refused URLs admitted %d calls", n-calls)
	}
}

// TestImportGaps_RetryRequiredFields: a repeat without project or importId,
// or with either blank, is 422 validation_error naming that field. Each
// request is sent several times: the fields are checked in no fixed order,
// and each must be checked whichever comes first.
func TestImportGaps_RetryRequiredFields(t *testing.T) {
	rg := newImportRig(t)
	project := rg.project.String()
	for _, c := range []struct {
		name  string
		body  map[string]any
		field string
	}{
		{"no project", map[string]any{"importId": "required"}, "project"},
		{"a blank project", map[string]any{"project": "  ", "importId": "required"}, "project"},
		{"no importId", map[string]any{"project": project}, "importId"},
		{"a blank importId", map[string]any{"project": project, "importId": " "}, "importId"},
	} {
		for range 8 {
			a := rg.sendJSON(rg.key, "/api/v1/imports/retry", c.body)
			wantProblem(t, c.name, a, http.StatusUnprocessableEntity, "validation_error")
			if a.code() != "validation_error" {
				break
			}
			wantField(t, c.name, a, c.field)
		}
	}
}

// impLateClock is impWindowClock read an hour late: an import accepted now
// has its execution and lease long over by this clock, so an answer about
// it says to come back in the least time, one second.
type impLateClock struct{ *impWindowClock }

func (c impLateClock) Now() time.Time { return c.impWindowClock.Now().Add(time.Hour) }

// TestImportGaps_RetryAfterOneSecond: an answer that says to come back in
// one second says it in the header Retry-After and the member retryAfter,
// both 1: the refusal import_in_progress of another file of a running
// importId, and the answer 202 of a repeat that meets it running.
func TestImportGaps_RetryAfterOneSecond(t *testing.T) {
	rg := newImportRig(t)
	window := &impWindowClock{fired: make(chan time.Time)}
	rg.intake.Clock = impLateClock{window}
	defer func() { rg.intake.Clock = imports.SystemClock{} }()
	release := rg.lockParent()
	first := make(chan restCall, 1)
	go func() {
		first <- rg.multipartImport(rg.key, nil, rg.manifest("late", []string{impItem("a", "")}, nil))
	}()
	rg.waitBlocked("late")

	other := rg.multipartImport(rg.key, nil, rg.manifest("late", []string{impItem("b", "")}, nil))
	wantProblem(t, "another file of the running importId", other, http.StatusUnprocessableEntity, "import_in_progress")
	if a := decodeImp(t, other); a.RetryAfter != 1 || other.header.Get("Retry-After") != "1" {
		t.Errorf("import_in_progress: Retry-After %q, retryAfter %d, want 1 and 1", other.header.Get("Retry-After"), a.RetryAfter)
	}

	repeat := make(chan restCall, 1)
	go func() { repeat <- rg.retry(rg.key, "late") }()
	var c restCall
	deadline := time.After(15 * time.Second)
wait:
	for {
		// The repeat's window opens when it starts: end every open window
		// until it answers.
		window.fire()
		select {
		case c = <-repeat:
			break wait
		case <-deadline:
			t.Fatal("the repeat did not answer")
		case <-time.After(50 * time.Millisecond):
		}
	}
	a := decodeImp(t, c)
	if c.status != http.StatusAccepted || a.State != imports.RecordRunning {
		t.Fatalf("the repeat: %d %s, want 202 running", c.status, c.body)
	}
	if a.RetryAfter != 1 || c.header.Get("Retry-After") != "1" {
		t.Errorf("the repeat: Retry-After %q, retryAfter %d, want 1 and 1", c.header.Get("Retry-After"), a.RetryAfter)
	}
	release()
	select {
	case <-first:
	case <-time.After(15 * time.Second):
		t.Fatal("the first call did not answer")
	}
}

// TestImportGaps_ReportGoneBeforeItsLink: a repeat whose report is found
// but cannot be read when its link is issued is refused result_not_found,
// once. The results read through a schema that shadows import_attempts with
// an empty table of the same shape, so the attempt the repeat found is not
// there for them.
func TestImportGaps_ReportGoneBeforeItsLink(t *testing.T) {
	rg := newImportRig(t)
	if c := rg.multipartImport(rg.key, nil, rg.defects("gone-report", 1)); c.code() != "import_rejected" {
		t.Fatalf("the rejected call: %d %s", c.status, c.body)
	}
	ctx := context.Background()
	schema := "gaps_shadow_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err := rg.pool.Exec(ctx, `CREATE SCHEMA `+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := rg.pool.Exec(context.Background(), `DROP SCHEMA `+schema+` CASCADE`); err != nil {
			t.Errorf("dropping the shadow schema: %v", err)
		}
	})
	if _, err := rg.pool.Exec(ctx, `CREATE TABLE `+schema+`.import_attempts (LIKE public.import_attempts)`); err != nil {
		t.Fatal(err)
	}
	cfg, err := pgxpool.ParseConfig(os.Getenv("TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema + ",public"
	shadowed, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(shadowed.Close)
	in := *rg.intake
	in.Results = &imports.Results{Pool: shadowed, LinkTTL: 10 * time.Minute}
	imp := rg.imp
	imp.Intake = &in
	raw, err := json.Marshal(map[string]any{"project": rg.project.String(), "importId": "gone-report"})
	if err != nil {
		t.Fatal(err)
	}
	c := rg.serve(rg.routerWith(rigOptions(), imp), rg.key, "/api/v1/imports/retry", "application/json", strings.NewReader(string(raw)))
	wantProblem(t, "a report gone before its link", c, http.StatusUnprocessableEntity, "result_not_found")
}

// TestImportGaps_RefusalWithoutFindings: a refusal whose report holds no
// finding answers errors as an empty array and no errorCodes.
func TestImportGaps_RefusalWithoutFindings(t *testing.T) {
	rg := newImportRig(t)
	if c := rg.multipartImport(rg.key, nil, rg.defects("no-findings", 1)); c.code() != "import_rejected" {
		t.Fatalf("the rejected call: %d %s", c.status, c.body)
	}
	if _, err := rg.pool.Exec(context.Background(), `
UPDATE import_attempts SET report = jsonb_set(report, '{errors}', '[]'::jsonb)
 WHERE project_id = $1 AND import_id = $2`, rg.project, "no-findings"); err != nil {
		t.Fatal(err)
	}
	c := rg.retry(rg.key, "no-findings")
	wantProblem(t, "a refusal without findings", c, http.StatusUnprocessableEntity, "import_rejected")
	if v, ok := member(t, c, "errors"); !ok || string(v) != "[]" {
		t.Errorf("errors %s, want []", v)
	}
	if v, ok := member(t, c, "errorCodes"); ok {
		t.Errorf("errorCodes %s, want the member absent", v)
	}
}

// TestImportGaps_UnexpectedFailure: a failure that is no refusal of the
// import (the results cannot be read) answers 500 internal_error.
func TestImportGaps_UnexpectedFailure(t *testing.T) {
	rg := newImportRig(t)
	closed := newTestPool(t)
	closed.Close()
	in := *rg.intake
	in.Results = &imports.Results{Pool: closed, LinkTTL: 10 * time.Minute}
	imp := rg.imp
	imp.Intake = &in
	ct, form := impForm(t, map[string]any{"dryRun": true}, rg.manifest("unexpected", []string{impItem("a", "")}, nil), "")
	c := rg.serve(rg.routerWith(rigOptions(), imp), rg.key, "/api/v1/imports", ct, strings.NewReader(string(form)))
	wantProblem(t, "results that cannot be read", c, http.StatusInternalServerError, "internal_error")
}

// TestImportGaps_AdmissionRefusalAfterWholeBody: a refused admission is
// answered with Connection: close even when the whole body has already been
// read by then.
func TestImportGaps_AdmissionRefusalAfterWholeBody(t *testing.T) {
	rg := newImportRig(t)
	limited, _ := testsupport.SeedUser(t, rg.pool, "user")
	key := rigKey(t, rg.pool, limited, impGrant(apikeys.LevelWrite))
	if _, err := rg.pool.Exec(context.Background(),
		`INSERT INTO import_file_calls (user_id) SELECT $1 FROM generate_series(1, $2)`, limited, imports.HourlyFileCalls); err != nil {
		t.Fatal(err)
	}
	ct, form := impForm(t, nil, rg.manifest("whole-body", []string{impItem("a", "")}, nil), "")
	c := rg.serve(rg.h, key, "/api/v1/imports", ct, &wholeRead{data: form})
	wantProblem(t, "a rate-limited call", c, http.StatusUnprocessableEntity, "import_rate_limited")
	if got := c.header.Get("Connection"); got != "close" {
		t.Errorf("Connection %q, want close", got)
	}
}

// TestImportGaps_SuccessKeepsConnection: an answer 200 does not close the
// connection, even when the body has data after the end of the multipart
// (an epilogue the operation does not read).
func TestImportGaps_SuccessKeepsConnection(t *testing.T) {
	rg := newImportRig(t)
	file := string(rg.manifest("keeps-connection", []string{impItem("a", "")}, nil))
	body := gapPart(publicapi.ImportParamsPart, `{"dryRun":true}`) + gapPart(publicapi.ImportFilePart, file) + gapEnd +
		strings.Repeat("e", 16<<10)
	c := rg.send(rg.key, http.MethodPost, "/api/v1/imports", gapContentType, []byte(body), nil)
	if c.status != http.StatusOK || decodeImp(t, c).State != imports.ResultValid {
		t.Fatalf("%d %.400s, want 200 valid", c.status, c.body)
	}
	if got := c.header.Get("Connection"); got != "" {
		t.Errorf("Connection %q on 200, want no header", got)
	}
}

// failingBody yields data, then err on every later read.
type failingBody struct {
	data []byte
	err  error
}

func (r *failingBody) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, r.err
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	return n, nil
}

// stubNetError is a network error whose Timeout is timeout and that is not
// the deadline error of the os package.
type stubNetError struct{ timeout bool }

func (e stubNetError) Error() string   { return "network read failed" }
func (e stubNetError) Timeout() bool   { return e.timeout }
func (e stubNetError) Temporary() bool { return false }

var _ net.Error = stubNetError{}

// TestImportGaps_BodyReadFailure: a body whose read fails inside the part
// params is answered request_body_timeout when the failure is a timeout of
// the network or the deadline of the connection, and 400 validation_error
// for any other failure of the network; the connection is closed either way
// and no call is admitted.
func TestImportGaps_BodyReadFailure(t *testing.T) {
	rg := newImportRig(t)
	cases := []struct {
		name string
		err  error
		code string
	}{
		{"the deadline of the connection", fmt.Errorf("reading: %w", os.ErrDeadlineExceeded), "request_body_timeout"},
		{"a timeout of the network", stubNetError{timeout: true}, "request_body_timeout"},
		{"a reset of the network", &net.OpError{Op: "read", Net: "tcp", Err: stubNetError{}}, "validation_error"},
	}
	for _, tc := range cases {
		body := &failingBody{data: []byte(gapHead(publicapi.ImportParamsPart) + `{"dryRun":`), err: tc.err}
		c := rg.serve(rg.h, rg.key, "/api/v1/imports", gapContentType, body)
		wantProblem(t, tc.name, c, http.StatusBadRequest, tc.code)
		if got := c.header.Get("Connection"); got != "close" {
			t.Errorf("%s: Connection %q, want close", tc.name, got)
		}
	}
	if n := rg.admitted(); n != 0 {
		t.Errorf("admitted calls %d, want 0", n)
	}
}

// TestImportGaps_ParamsUnderAnotherName: valid parameters in a first part
// not named params are refused 400 validation_error, even when the next part
// is a whole valid file; nothing is admitted.
func TestImportGaps_ParamsUnderAnotherName(t *testing.T) {
	rg := newImportRig(t)
	manifest := string(rg.manifest("misnamed-params", []string{impItem("a", "")}, nil))
	body := gapPart(publicapi.ImportFilePart, `{"dryRun":true}`) + gapPart(publicapi.ImportFilePart, manifest) + gapEnd
	c := rg.serve(rg.h, rg.key, "/api/v1/imports", gapContentType, strings.NewReader(body))
	wantProblem(t, "parameters in the part file", c, http.StatusBadRequest, "validation_error")
	if n := rg.admitted(); n != 0 {
		t.Errorf("admitted calls %d, want 0", n)
	}
}

// TestImportGaps_UploadsNotWired: a permit asked of a process built without
// the upload service is 500 internal_error before its project is resolved:
// an unknown project is not answered project_not_found.
func TestImportGaps_UploadsNotWired(t *testing.T) {
	rg := newImportRig(t)
	imp := rg.imp
	imp.Uploads = nil
	h := rg.routerWith(rigOptions(), imp)
	body := `{"project":"` + uuid.NewString() + `","filename":"plan.json","sizeBytes":10}`
	wantProblem(t, "createImportUpload", rg.serve(h, rg.key, "/api/v1/imports/uploads", "application/json", strings.NewReader(body)),
		http.StatusInternalServerError, "internal_error")
}

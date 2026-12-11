package tools

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"
	mcpgo "github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"skein-api/internal/auth"
	"skein-api/internal/errcode"
	"skein-api/internal/imports"
	"skein-api/internal/spaces"
	"skein-api/internal/testsupport"
)

// importGapCall sends one skein_import call to the tool registered over
// deps and returns what the handler returned. A panic of the handler fails
// the test and comes back as the error.
func importGapCall(t *testing.T, ctx context.Context, deps ImportDeps, args map[string]any) (res *mcpgo.CallToolResult, err error) {
	t.Helper()
	s := server.NewMCPServer("test", "0.1.0", server.WithToolCapabilities(false))
	RegisterImport(s, deps)
	st, ok := s.ListTools()["skein_import"]
	if !ok {
		t.Fatal("skein_import is not registered")
	}
	req := mcpgo.CallToolRequest{}
	req.Params.Name = "skein_import"
	req.Params.Arguments = args
	defer func() {
		if p := recover(); p != nil {
			t.Errorf("skein_import %v panicked: %v", args, p)
			res, err = nil, fmt.Errorf("panic: %v", p)
		}
	}()
	return st.Handler(ctx, req)
}

// importGapCode is the error code of a business refusal; it fails the test
// for a transport error or a success.
func importGapCode(t *testing.T, args map[string]any, res *mcpgo.CallToolResult, err error) (string, map[string]any) {
	t.Helper()
	if err != nil {
		t.Fatalf("skein_import %v: a failure of the server (%v), want a refusal", args, err)
	}
	if res == nil || !res.IsError {
		t.Fatalf("skein_import %v answered %+v, want a refusal", args, res)
	}
	_, body := refusalBody(t, res)
	code, _ := body["error"].(string)
	return code, body
}

// importGapDeps are services that refuse every call which passes the
// checks of the tool, without a database: the upload service has no object
// storage (attachments_unavailable after its own checks) and the executor
// of the intake is stopped (import_admission_closed before the admission).
// A refusal from them proves the call got past every check of the tool.
func importGapDeps(t *testing.T) ImportDeps {
	t.Helper()
	executor := &imports.Executor{}
	if err := executor.Stop(context.Background()); err != nil {
		t.Fatalf("stopping the executor: %v", err)
	}
	return ImportDeps{
		Uploads:        &imports.Uploads{},
		Intake:         &imports.Intake{Executor: executor, Results: &imports.Results{}},
		AgentPublicURL: "https://agents.example.test",
	}
}

// importGapAgent is the context of an agent caller (an API key), and
// importGapHuman of a session caller (no key).
func importGapAgent() context.Context {
	return auth.WithAPIKeyID(importGapHuman(), uuid.New())
}

func importGapHuman() context.Context {
	ctx := auth.WithUserID(context.Background(), uuid.New())
	return auth.WithUsername(ctx, "gap-caller")
}

// TestImportTool_ParameterDefaultsInTheDescription: the descriptions of
// atomic and dupCheck publish the defaults the tool applies, all and off
// (the defaults TestImportTool_ResponseForms reads from a written record).
func TestImportTool_ParameterDefaultsInTheDescription(t *testing.T) {
	s := server.NewMCPServer("test", "0.1.0", server.WithToolCapabilities(false))
	RegisterImport(s, ImportDeps{})
	st, ok := s.ListTools()["skein_import"]
	if !ok {
		t.Fatal("skein_import is not registered")
	}
	for param, want := range map[string]string{"atomic": "default all", "dupCheck": "default off"} {
		prop, ok := st.Tool.InputSchema.Properties[param].(map[string]any)
		if !ok {
			t.Fatalf("skein_import has no parameter %s", param)
		}
		desc, _ := prop["description"].(string)
		if !strings.Contains(desc, want) {
			t.Errorf("the description of %s is %q, want it to say %q", param, desc, want)
		}
	}
}

// TestImportTool_RefusesWithoutAUser: a call whose key resolved to no user
// is refused with unauthenticated by both actions, before any service.
func TestImportTool_RefusesWithoutAUser(t *testing.T) {
	deps := importGapDeps(t)
	for _, args := range []map[string]any{
		{"action": "permit", "issueId": "gap-1", "filename": "plan.json", "sizeBytes": float64(10)},
		{"action": "import", "uploadId": uuid.NewString(), "kind": "directed"},
	} {
		res, err := importGapCall(t, context.Background(), deps, args)
		if code, _ := importGapCode(t, args, res, err); code != errcode.Unauthenticated.String() {
			t.Errorf("skein_import %v without a user = %s, want %s", args, code, errcode.Unauthenticated)
		}
	}
}

// TestImportTool_ServiceNotWired: each missing service fails the call as a
// failure of the server, not a panic and not an answer.
func TestImportTool_ServiceNotWired(t *testing.T) {
	permit := map[string]any{"action": "permit", "issueId": "gap-1", "filename": "plan.json", "sizeBytes": float64(10)}
	imp := map[string]any{"action": "import", "uploadId": uuid.NewString(), "kind": "directed"}
	repeat := map[string]any{"action": "import", "project": "gap", "importId": "gap-1"}
	for _, c := range []struct {
		name string
		deps func(ImportDeps) ImportDeps
		args map[string]any
	}{
		{"no upload service", func(d ImportDeps) ImportDeps { d.Uploads = nil; return d }, permit},
		{"no intake, a call with a file", func(d ImportDeps) ImportDeps { d.Intake = nil; return d }, imp},
		{"no intake, a repeat", func(d ImportDeps) ImportDeps { d.Intake = nil; return d }, repeat},
		{"no results, a call with a file", func(d ImportDeps) ImportDeps {
			d.Intake = &imports.Intake{Executor: d.Intake.Executor}
			return d
		}, imp},
		{"no results, a repeat", func(d ImportDeps) ImportDeps {
			d.Intake = &imports.Intake{Executor: d.Intake.Executor}
			return d
		}, repeat},
	} {
		t.Run(c.name, func(t *testing.T) {
			res, err := importGapCall(t, importGapAgent(), c.deps(importGapDeps(t)), c.args)
			if err == nil {
				t.Errorf("skein_import %v answered %+v, want a failure of the server", c.args, res)
			}
		})
	}
}

// TestImportTool_PermitRefusals: a size that is not a whole number of bytes
// and a refusal of the upload service come back as validation_error; a
// valid request reaches the service.
func TestImportTool_PermitRefusals(t *testing.T) {
	deps := importGapDeps(t)
	for _, c := range []struct {
		name string
		args map[string]any
		want errcode.Code
	}{
		{"a fractional size", map[string]any{"filename": "plan.json", "sizeBytes": 1.5}, errcode.ValidationError},
		{"a filename outside the alphabet", map[string]any{"filename": "plan/x.json", "sizeBytes": float64(10)}, errcode.ValidationError},
		{"a valid request reaches the service", map[string]any{"filename": "plan.json", "sizeBytes": float64(10)},
			errcode.AttachmentsUnavailable},
	} {
		t.Run(c.name, func(t *testing.T) {
			args := map[string]any{"action": "permit", "issueId": "gap-1"}
			for k, v := range c.args {
				args[k] = v
			}
			res, err := importGapCall(t, importGapAgent(), deps, args)
			if code, body := importGapCode(t, args, res, err); code != c.want.String() {
				t.Errorf("permit %v = %s (%v), want %s", args, code, body, c.want)
			}
		})
	}
}

// TestImportTool_ImportArguments: the tool takes either uploadId or, for a
// repeat, project and importId together; every other combination is
// refused with validation_error before the service. Each refusal of a
// parameter of a call with a file names it; a call that passes the checks
// reaches the intake, whose stopped executor answers
// import_admission_closed; a dry run addressed by project and importId
// reaches it too and is refused with dry_run_requires_file.
func TestImportTool_ImportArguments(t *testing.T) {
	deps := importGapDeps(t)
	upload := uuid.NewString()
	for _, c := range []struct {
		name  string
		args  map[string]any
		want  errcode.Code
		field string
	}{
		{"nothing named", map[string]any{"kind": "directed"}, errcode.ValidationError, ""},
		{"project alone", map[string]any{"project": "gap"}, errcode.ValidationError, ""},
		{"importId alone", map[string]any{"importId": "gap-1"}, errcode.ValidationError, ""},
		{"uploadId and project", map[string]any{"uploadId": upload, "project": "gap", "kind": "directed"},
			errcode.ValidationError, ""},
		{"uploadId and importId", map[string]any{"uploadId": upload, "importId": "gap-1", "kind": "directed"},
			errcode.ValidationError, ""},
		{"uploadId, project and importId", map[string]any{"uploadId": upload, "project": "gap",
			"importId": "gap-1", "kind": "directed"}, errcode.ValidationError, ""},
		{"a repeat dry run", map[string]any{"project": "gap", "importId": "gap-1", "dryRun": true},
			errcode.DryRunRequiresFile, ""},
		{"an id that is no UUID", map[string]any{"uploadId": "not-an-id", "kind": "directed"}, errcode.UploadNotFound, ""},
		{"a UUID with a bad last digit", map[string]any{"uploadId": "11111111-1111-1111-1111-11111111111z",
			"kind": "directed"}, errcode.UploadNotFound, ""},
		{"the all-zero id in a dry run", map[string]any{"uploadId": uuid.Nil.String(), "dryRun": true,
			"kind": "directed"}, errcode.UploadNotFound, ""},
		{"an unknown atomic", map[string]any{"uploadId": upload, "kind": "directed", "atomic": "some"},
			errcode.ValidationError, "atomic"},
		{"an unknown dupCheck", map[string]any{"uploadId": upload, "kind": "directed", "dupCheck": "some"},
			errcode.ValidationError, "dupCheck"},
		{"no kind from an agent", map[string]any{"uploadId": upload}, errcode.ValidationError, ""},
		{"an unknown kind", map[string]any{"uploadId": upload, "kind": "other"}, errcode.ValidationError, ""},
		{"a short expectedSha256", map[string]any{"uploadId": upload, "kind": "directed",
			"expectedSha256": strings.Repeat("a", 63)}, errcode.ValidationError, ""},
		{"a non-hex expectedSha256", map[string]any{"uploadId": upload, "kind": "directed",
			"expectedSha256": strings.Repeat("z", 64)}, errcode.ValidationError, ""},
		{"an expectedSha256 of 31 bytes", map[string]any{"uploadId": upload, "kind": "directed",
			"expectedSha256": strings.Repeat("a", 62)}, errcode.ValidationError, ""},
		{"32 bytes of hex and a non-hex tail", map[string]any{"uploadId": upload, "kind": "directed",
			"expectedSha256": strings.Repeat("a", 64) + "zz"}, errcode.ValidationError, ""},
		{"every parameter valid", map[string]any{"uploadId": upload, "kind": "autonomous", "atomic": "per-node",
			"dupCheck": "warn", "expectedSha256": strings.Repeat("A", 64)}, errcode.ImportAdmissionClosed, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			args := map[string]any{"action": "import"}
			for k, v := range c.args {
				args[k] = v
			}
			res, err := importGapCall(t, importGapAgent(), deps, args)
			code, body := importGapCode(t, args, res, err)
			if code != c.want.String() {
				t.Errorf("import %v = %s (%v), want %s", args, code, body, c.want)
			}
			if c.field != "" && body["field"] != c.field {
				t.Errorf("import %v names the field %v, want %s", args, body["field"], c.field)
			}
		})
	}
}

// TestImportTool_SessionCallerNeedsNoKind: a session caller (no API key)
// imports as a human without naming kind: the call passes the checks of
// the tool and reaches the intake.
func TestImportTool_SessionCallerNeedsNoKind(t *testing.T) {
	args := map[string]any{"action": "import", "uploadId": uuid.NewString()}
	res, err := importGapCall(t, importGapHuman(), importGapDeps(t), args)
	if code, body := importGapCode(t, args, res, err); code != errcode.ImportAdmissionClosed.String() {
		t.Errorf("a session call without kind = %s (%v), want %s", code, body, errcode.ImportAdmissionClosed)
	}
}

// TestImportOutcome_PresentationFailure: an outcome that cannot be
// presented (here the intake has no results to issue its link) fails the
// call; it is not answered as a success with an empty result. The intake
// of the tool always has results (the handler refuses to run without
// them), so the answer is called directly.
func TestImportOutcome_PresentationFailure(t *testing.T) {
	res, err := importOutcome(importGapAgent(), ImportDeps{Intake: &imports.Intake{}}, uuid.New(),
		imports.Outcome{Kind: imports.OutcomeResult, SnapshotID: uuid.New()})
	if err == nil {
		t.Errorf("an outcome without a link answered %+v, want a failure of the server", res)
	}
}

// candidateRefusalBytes is the size of the compact JSON of an
// ambiguous_project refusal with message and candidates, measured with the
// candidatesTruncated marker: the budget of FR-016 is applied to a list as
// it would be sent cut.
func candidateRefusalBytes(t *testing.T, message string, candidates []spaces.AmbiguousProjectCandidate) int {
	t.Helper()
	b, err := json.Marshal(map[string]any{"error": errcode.AmbiguousProject.String(), "message": message,
		"candidates": candidates, "candidatesTruncated": true})
	if err != nil {
		t.Fatal(err)
	}
	return len(b)
}

// candidatePrefixes is the idPrefix of each candidate of a refusal body.
func candidatePrefixes(t *testing.T, body map[string]any) []string {
	t.Helper()
	got, _ := body["candidates"].([]any)
	out := make([]string, 0, len(got))
	for _, c := range got {
		m, _ := c.(map[string]any)
		p, _ := m["idPrefix"].(string)
		out = append(out, p)
	}
	return out
}

func prefixesOf(candidates []spaces.AmbiguousProjectCandidate) []string {
	out := make([]string, 0, len(candidates))
	for _, c := range candidates {
		out = append(out, c.IDPrefix)
	}
	return out
}

// TestImportRefusal_CandidateBudgetBoundary: a list of candidates whose
// refusal is exactly 2 000 bytes is sent whole and unmarked; one byte more
// leaves out the last candidate and marks the list.
func TestImportRefusal_CandidateBudgetBoundary(t *testing.T) {
	const budget = 2000
	var candidates []spaces.AmbiguousProjectCandidate
	for budget-candidateRefusalBytes(t, "", candidates) > 159 {
		i := len(candidates)
		candidates = append(candidates, spaces.AmbiguousProjectCandidate{IDPrefix: fmt.Sprintf("p%02d", i),
			Name: strings.Repeat("n", 40), SpaceID: fmt.Sprintf("s%02d", i), SpaceName: strings.Repeat("m", 40)})
	}
	room := budget - candidateRefusalBytes(t, "", candidates)
	if room < 1 || room > 159 || len(candidates) < 2 {
		t.Fatalf("the fixture leaves %d bytes for the message with %d candidates", room, len(candidates))
	}
	exact := strings.Repeat("x", room)
	if n := candidateRefusalBytes(t, exact, candidates); n != budget {
		t.Fatalf("the fixture measures %d bytes, want %d", n, budget)
	}

	t.Run("exactly the budget", func(t *testing.T) {
		text, body := refusalBody(t, importRefusal(imports.Refusal{Code: errcode.AmbiguousProject,
			Candidates: candidates}, exact))
		if got, want := candidatePrefixes(t, body), prefixesOf(candidates); strings.Join(got, ",") != strings.Join(want, ",") {
			t.Errorf("candidates %v, want all of %v", got, want)
		}
		if _, ok := body["candidatesTruncated"]; ok {
			t.Errorf("a list that fits carries candidatesTruncated: %s", text)
		}
	})
	t.Run("one byte over", func(t *testing.T) {
		text, body := refusalBody(t, importRefusal(imports.Refusal{Code: errcode.AmbiguousProject,
			Candidates: candidates}, exact+"x"))
		if len(text) > budget {
			t.Errorf("the refusal is %d bytes, want at most %d", len(text), budget)
		}
		want := prefixesOf(candidates[:len(candidates)-1])
		if got := candidatePrefixes(t, body); strings.Join(got, ",") != strings.Join(want, ",") {
			t.Errorf("candidates %v, want %v", got, want)
		}
		if body["candidatesTruncated"] != true {
			t.Errorf("a cut list is not marked: %s", text)
		}
	})
}

// TestImportRefusal_CandidatesKeepTheLongestPrefix: a candidate that does
// not fit ends the list; a shorter one after it is not sent, and the list
// is marked even though no field was cut.
func TestImportRefusal_CandidatesKeepTheLongestPrefix(t *testing.T) {
	const budget, message = 2000, "ambiguous"
	long := spaces.AmbiguousProjectCandidate{IDPrefix: "long", Name: strings.Repeat("n", 40),
		SpaceID: strings.Repeat("s", 40), SpaceName: strings.Repeat("m", 40)}
	short := func(i int) spaces.AmbiguousProjectCandidate {
		return spaces.AmbiguousProjectCandidate{IDPrefix: fmt.Sprintf("q%d", i), Name: "a", SpaceID: "b", SpaceName: "c"}
	}
	var shorts []spaces.AmbiguousProjectCandidate
	for candidateRefusalBytes(t, message, append(append([]spaces.AmbiguousProjectCandidate{}, shorts...), long)) <= budget {
		shorts = append(shorts, short(len(shorts)))
	}
	last := short(999)
	if n := candidateRefusalBytes(t, message, append(append([]spaces.AmbiguousProjectCandidate{}, shorts...), last)); n > budget {
		t.Fatalf("the fixture: a short candidate after the prefix measures %d bytes, want it to fit %d", n, budget)
	}
	input := append(append(append([]spaces.AmbiguousProjectCandidate{}, shorts...), long), last)
	text, body := refusalBody(t, importRefusal(imports.Refusal{Code: errcode.AmbiguousProject, Candidates: input}, message))
	if got, want := candidatePrefixes(t, body), prefixesOf(shorts); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("candidates %v, want the prefix %v", got, want)
	}
	if body["candidatesTruncated"] != true {
		t.Errorf("a list without its last candidates is not marked: %s", text)
	}
}

// TestImportRefusal_CutFieldOfAnEarlyCandidateMarksTheList: a list that
// fits the budget is marked when a field of any candidate was cut, also an
// early field of an early candidate followed by short fields and short
// candidates; the order stays.
func TestImportRefusal_CutFieldOfAnEarlyCandidateMarksTheList(t *testing.T) {
	candidates := []spaces.AmbiguousProjectCandidate{
		{IDPrefix: strings.Repeat("p", 50), Name: "a", SpaceID: "b", SpaceName: "c"},
		{IDPrefix: "q1", Name: "a", SpaceID: "b", SpaceName: "c"},
		{IDPrefix: "q2", Name: "a", SpaceID: "b", SpaceName: "c"},
	}
	text, body := refusalBody(t, importRefusal(imports.Refusal{Code: errcode.AmbiguousProject,
		Candidates: candidates}, "ambiguous"))
	want := []string{strings.Repeat("p", 40), "q1", "q2"}
	if got := candidatePrefixes(t, body); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("candidates %v, want %v", got, want)
	}
	if body["candidatesTruncated"] != true {
		t.Errorf("a list with a cut field is not marked: %s", text)
	}
}

// TestImportRefusal_RetryAfterOfOneSecond: a wait of one second is
// published as retryAfter 1.
func TestImportRefusal_RetryAfterOfOneSecond(t *testing.T) {
	text, body := refusalBody(t, importRefusal(imports.Refusal{Code: errcode.ImportRateLimited, RetryAfter: 1}, "wait"))
	if body["retryAfter"] != float64(1) {
		t.Errorf("the refusal %s, want retryAfter 1", text)
	}
}

// TestImportTool_PermitUnresolvedProject: a permit for a project handle
// that names no project the caller sees is refused with project_not_found,
// and one that names two of them with ambiguous_project; no permission is
// given.
func TestImportTool_PermitUnresolvedProject(t *testing.T) {
	f := newImportForms(t)
	user, ok := auth.UserIDFrom(f.ctx)
	if !ok {
		t.Fatal("the fixture has no user")
	}
	var name string
	if err := f.pool.QueryRow(context.Background(), `SELECT name FROM projects WHERE id = $1`, f.project).Scan(&name); err != nil {
		t.Fatal(err)
	}
	// A second project of the caller with the same name, in another space.
	twin, _ := testsupport.SeedProjectInSpace(t, f.pool, user, testsupport.SeedSpace(t, f.pool, user), "impgap")
	if _, err := f.pool.Exec(context.Background(), `UPDATE projects SET name = $2 WHERE id = $1`, twin, name); err != nil {
		t.Fatalf("naming the twin project: %v", err)
	}
	for _, c := range []struct {
		handle string
		want   errcode.Code
	}{
		{uuid.NewString(), errcode.ProjectNotFound},
		{name, errcode.AmbiguousProject},
	} {
		text, isErr := f.client.call(t, map[string]any{"action": "permit", "project": c.handle,
			"filename": "plan.json", "sizeBytes": float64(10)})
		if !isErr || !strings.Contains(text, `"error":"`+c.want.String()+`"`) {
			t.Errorf("a permit for %q answered %s (error %v), want %s", c.handle, text, isErr, c.want)
		}
	}
}

// TestImportTool_ExpectedSha256OfAnotherFile: a call whose expectedSha256
// is well formed but not the sum of the uploaded file is refused with
// sha256_mismatch and writes nothing.
func TestImportTool_ExpectedSha256OfAnotherFile(t *testing.T) {
	f := newImportForms(t)
	before := issueCount(t, f.pool, f.project)
	up := f.upload(f.formsManifest("gaps-sha", []string{task("a", "")}, nil))
	text, isErr := f.importOf(up, map[string]any{"expectedSha256": strings.Repeat("0", 64)})
	if !isErr || !strings.Contains(text, `"error":"`+errcode.Sha256Mismatch.String()+`"`) {
		t.Errorf("an import with the sum of another file answered %s (error %v), want sha256_mismatch", text, isErr)
	}
	if after := issueCount(t, f.pool, f.project); after != before {
		t.Errorf("the refused import wrote %d issues", after-before)
	}

	// The sum of the file itself, in upper case: the import goes through.
	data := f.formsManifest("gaps-sha-match", []string{task("a", "")}, nil)
	sum := sha256.Sum256(data)
	text, isErr = f.importOf(f.upload(data), map[string]any{"expectedSha256": strings.ToUpper(hex.EncodeToString(sum[:]))})
	if isErr {
		t.Errorf("an import with the sum of its own file answered %s, want a success", text)
	}
}

// TestImportTool_RepeatByImportID: a repeat by project and importId, with
// no upload, answers the result of the earlier import without reading the
// file (it is gone from the storage) and writes nothing.
func TestImportTool_RepeatByImportID(t *testing.T) {
	f := newImportForms(t)
	up := f.upload(f.formsManifest("gaps-repeat", []string{task("a", ""), task("b", `"parent":"a"`)}, nil))
	if text, isErr := f.importOf(up, nil); isErr {
		t.Fatalf("import: %s", text)
	}
	f.objects.mu.Lock()
	delete(f.objects.objs, imports.UploadKeyPrefix+up)
	f.objects.mu.Unlock()
	before := issueCount(t, f.pool, f.project)

	text, isErr := f.client.call(t, map[string]any{"action": "import", "project": f.project.String(),
		"importId": "gaps-repeat"})
	if isErr {
		t.Fatalf("the repeat: %s", text)
	}
	var out struct {
		State    string `json:"state"`
		ImportID string `json:"importId"`
		Summary  struct {
			Items int `json:"items"`
		} `json:"summary"`
	}
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("the repeat answered %s: %v", text, err)
	}
	if out.State != imports.ResultSucceeded || out.ImportID != "gaps-repeat" || out.Summary.Items != 2 {
		t.Errorf("the repeat answered %s, want the succeeded import gaps-repeat of 2 items", text)
	}
	if after := issueCount(t, f.pool, f.project); after != before {
		t.Errorf("the repeat wrote %d issues", after-before)
	}
}

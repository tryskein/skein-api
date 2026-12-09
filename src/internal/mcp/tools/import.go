package tools

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	mcpgo "github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"skein-api/internal/authz"
	"skein-api/internal/errcode"
	"skein-api/internal/imports"
	"skein-api/internal/issueops"
	"skein-api/internal/issues"
	skmcp "skein-api/internal/mcp"
	"skein-api/internal/projects"
)

// importActions is the action table of skein_import, in the order an agent
// calls them: a permission to upload the manifest, then the import.
var importActions = actionSet{order: []string{"permit", "import"}}

// ImportDeps are the services skein_import adapts. Registration reads none
// of them, so a registration with zero deps (the shared seam of the
// registration tests and of the measurement harness) does not panic.
type ImportDeps struct {
	Projects *projects.Store
	Uploads  *imports.Uploads
	Intake   *imports.Intake
	// AgentPublicURL is the public origin of the agent listener: the
	// addresses of the schema, the example, the catalogue and the result
	// file are built from it (INV-16, R-10).
	AgentPublicURL string
}

// RegisterImport wires skein_import (FR-015, R-10): action "permit" issues a
// permission to upload one manifest file; action "import" imports an
// uploaded file, or repeats an import by project and importId without a
// file. Both write: the key needs the write right.
func RegisterImport(s *server.MCPServer, deps ImportDeps) {
	base := strings.TrimRight(deps.AgentPublicURL, "/")
	tool := mcpgo.NewTool(
		"skein_import",
		mcpgo.WithDescription(
			"Create a tree of issues with edges from one JSON manifest in one operation. "+
				"1) action=\"permit\" with project and the file's filename and sizeBytes: write token to a "+
				"file, run `python3 <helper> <descriptorUrl> <tokenFile> <manifest>` (helperUrl). "+
				"2) action=\"import\" with uploadId. A lost answer: repeat by project+importId, no file. "+
				"Rule: read the schema before writing a manifest; on import_rejected fix every listed error. "+
				"Schema: "+base+imports.ManifestSchemaPath+
				" Example: "+base+imports.ExamplePath+
				" Codes: "+base+imports.CataloguePath,
		),
		mcpgo.WithString(actionParam,
			mcpgo.Required(),
			mcpgo.Enum(importActions.enum()...),
			mcpgo.Description("permit: a permission to upload a manifest. import: import an upload, or repeat by project and importId."),
		),
		mcpgo.WithString("project",
			mcpgo.Description("Project handle. permit: the project of the import. import: with importId, the repeat."),
		),
		mcpgo.WithString("issueId",
			mcpgo.Description("permit instead of project: attach the manifest to this issue."),
		),
		mcpgo.WithString("filename",
			mcpgo.Description("permit: 1-100 characters of A-Z a-z 0-9 . _ -"),
		),
		mcpgo.WithNumber("sizeBytes",
			mcpgo.Description("permit: exact size of the file in bytes."),
			mcpgo.Min(1),
		),
		mcpgo.WithString("uploadId",
			mcpgo.Description("import: the upload of the permission."),
		),
		mcpgo.WithString("importId",
			mcpgo.Description("import: with project, repeat the import of the manifest's importId."),
		),
		mcpgo.WithBoolean("dryRun",
			mcpgo.Description("import: check the file and write nothing (needs uploadId)."),
		),
		mcpgo.WithString("atomic",
			mcpgo.Enum(imports.AtomicModes()...),
			mcpgo.Description("import: write mode, default "+imports.AtomicModes()[0]+"."),
		),
		mcpgo.WithString("dupCheck",
			mcpgo.Enum(imports.DupCheckModes()...),
			mcpgo.Description("import: warn about similar open issues, default "+imports.DupCheckModes()[0]+"."),
		),
		mcpgo.WithString("expectedSha256",
			mcpgo.Description("import: hex sha256 the file must have."),
		),
		mcpgo.WithString("kind",
			mcpgo.Enum("directed", "autonomous"),
			mcpgo.Description("import (required for agents): as skein_create."),
		),
		mcpgo.WithReadOnlyHintAnnotation(false),
		mcpgo.WithDestructiveHintAnnotation(false),
		mcpgo.WithIdempotentHintAnnotation(false),
		mcpgo.WithOpenWorldHintAnnotation(false),
	)
	addActionTool(s, tool, importActions.with(map[string]server.ToolHandlerFunc{
		"permit": handleImportPermit(deps),
		"import": handleImportImport(deps),
	}))
}

// handleImportPermit backs skein_import(action="permit"): exactly one of
// project (path b) and issueId (path a), filename and sizeBytes. The answer
// is the permission: uploadId, descriptorUrl, token, expiresAt, helperUrl.
func handleImportPermit(deps ImportDeps) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
		userID, errResp := skmcp.RequireUser(ctx)
		if errResp != nil {
			return errResp, nil
		}
		if deps.Uploads == nil {
			return nil, fmt.Errorf("skein_import: the upload service is not wired")
		}
		in := imports.PermitInput{
			UserID:    userID,
			IssueID:   strings.TrimSpace(req.GetString("issueId", "")),
			Filename:  req.GetString("filename", ""),
			SizeBytes: int64(req.GetFloat("sizeBytes", 0)),
		}
		if size := req.GetFloat("sizeBytes", 0); size != float64(in.SizeBytes) {
			return importRefusal(imports.Refusal{Code: errcode.ValidationError}, imports.ErrUploadSize.Error()), nil
		}
		if handle := strings.TrimSpace(req.GetString("project", "")); handle != "" {
			project, err := issueops.ResolveProjectHandle(ctx, deps.Uploads.Pool, deps.Projects, handle, userID)
			if err != nil {
				return importError(ctx, "permit", err)
			}
			in.ProjectID = &project
		}
		permit, err := deps.Uploads.Permit(ctx, in)
		if err != nil {
			return importError(ctx, "permit", err)
		}
		return skmcp.ToolJSON(permit)
	}
}

// handleImportImport backs skein_import(action="import"): an import of the
// upload uploadId, or, with project and importId and no upload, a repeat
// (INV-25). The call waits for the outcome within W (INV-19) and answers it
// in the forms of INV-8.
func handleImportImport(deps ImportDeps) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
		userID, errResp := skmcp.RequireUser(ctx)
		if errResp != nil {
			return errResp, nil
		}
		if deps.Intake == nil || deps.Intake.Results == nil {
			return nil, fmt.Errorf("skein_import: the import service is not wired")
		}
		uploadArg := strings.TrimSpace(req.GetString("uploadId", ""))
		project := strings.TrimSpace(req.GetString("project", ""))
		importID := req.GetString("importId", "")
		dryRun := req.GetBool("dryRun", false)
		if (uploadArg == "") == (project == "" || importID == "") || (uploadArg != "" && (project != "" || importID != "")) {
			return importRefusal(imports.Refusal{Code: errcode.ValidationError},
				"name either uploadId, or project and importId for a repeat"), nil
		}

		var (
			out imports.Outcome
			err error
		)
		if uploadArg == "" {
			if dryRun {
				// A dry run needs the file: the entry refuses it before any
				// admission (dry_run_requires_file).
				out, err = deps.Intake.Answer(ctx, imports.Call{UserID: userID, DryRun: true,
					Window: imports.ResponseWindow})
			} else {
				out, err = deps.Intake.Again(ctx, imports.Repeat{UserID: userID, Project: project,
					ImportID: importID, Window: imports.ResponseWindow})
			}
		} else {
			call, refusal := importCall(ctx, deps, req, userID, uploadArg, dryRun)
			if refusal != nil {
				return refusal, nil
			}
			out, err = deps.Intake.Answer(ctx, call)
		}
		if err != nil {
			return importError(ctx, "import", err)
		}
		return importOutcome(ctx, deps, userID, out)
	}
}

// importCall builds the call with a file of upload uploadArg.
func importCall(ctx context.Context, deps ImportDeps, req mcpgo.CallToolRequest, userID uuid.UUID,
	uploadArg string, dryRun bool) (imports.Call, *mcpgo.CallToolResult) {
	invalid := func(msg string, fields map[string]any) (imports.Call, *mcpgo.CallToolResult) {
		return imports.Call{}, skmcp.ToolError(errcode.ValidationError.String(), msg, fields)
	}
	uploadID, err := uuid.Parse(uploadArg)
	if err != nil {
		// Not an id of any upload: the same answer as an unknown one.
		return imports.Call{}, importRefusal(imports.Refusal{Code: errcode.UploadNotFound}, imports.ErrUploadNotFound.Error())
	}
	opts := imports.CallOptions{
		Atomic:   req.GetString("atomic", imports.AtomicModes()[0]),
		DupCheck: req.GetString("dupCheck", imports.DupCheckModes()[0]),
	}
	if !contains(imports.AtomicModes(), opts.Atomic) {
		return invalid("atomic must be one of: "+strings.Join(imports.AtomicModes(), ", "), map[string]any{"atomic": opts.Atomic})
	}
	if !contains(imports.DupCheckModes(), opts.DupCheck) {
		return invalid("dupCheck must be one of: "+strings.Join(imports.DupCheckModes(), ", "), map[string]any{"dupCheck": opts.DupCheck})
	}
	kind, msg := importKind(ctx, req.GetString("kind", ""))
	if msg != "" {
		return invalid(msg, nil)
	}
	opts.Kind = kind
	call := imports.Call{
		UserID:          userID,
		UploadID:        uploadID,
		DryRun:          dryRun,
		Options:         opts,
		AssignByDefault: true,
		Window:          imports.ResponseWindow,
		Actor:           issueops.AttachmentsAgentActor(ctx, deps.Intake.Pool, userID),
	}
	if raw := strings.TrimSpace(req.GetString("expectedSha256", "")); raw != "" {
		sum, err := hex.DecodeString(strings.ToLower(raw))
		if err != nil || len(sum) != 32 {
			return invalid("expectedSha256 must be 64 hex characters", nil)
		}
		var want [32]byte
		copy(want[:], sum)
		call.ExpectedSha256 = &want
	}
	return call, nil
}

// importKind is the kind of the call: human for a session caller, the kind
// an agent names otherwise ("" and a message when it names none or another).
func importKind(ctx context.Context, kind string) (string, string) {
	mode, ok := issueops.CallerOriginMode(ctx)
	if ok && mode == "human" {
		return issues.SourceHuman, ""
	}
	switch strings.TrimSpace(kind) {
	case "directed":
		return issues.SourceAgentDirected, ""
	case "autonomous":
		return issues.SourceAgentAutonomous, ""
	case "":
		return "", `kind is required for agent callers; pass "directed" (user-requested) or "autonomous" (side-quest)`
	}
	return "", "kind must be one of: directed, autonomous"
}

func contains(set []string, v string) bool {
	for _, s := range set {
		if s == v {
			return true
		}
	}
	return false
}

// importSuccess is the answer of a result (succeeded, partial) and of a
// valid dry run, fields in the order of INV-8.
type importSuccess struct {
	State           string                `json:"state"`
	ImportID        string                `json:"importId"`
	Summary         imports.ResultSummary `json:"summary"`
	Sha256          string                `json:"sha256"`
	Warnings        int                   `json:"warnings"`
	ErrorCodes      map[string]int        `json:"errorCodes,omitempty"`
	ResultURL       string                `json:"resultUrl"`
	ResultToken     string                `json:"resultToken"`
	ResultExpiresAt time.Time             `json:"resultExpiresAt"`
}

// importRunning is the answer «in progress».
type importRunning struct {
	State      string `json:"state"`
	ImportID   string `json:"importId"`
	RetryAfter int    `json:"retryAfter"`
}

// importRefused is the business error of a refusal with a report, fields in
// the order of INV-8.
type importRefused struct {
	Error           string                    `json:"error"`
	Message         string                    `json:"message"`
	ImportID        string                    `json:"importId,omitempty"`
	ErrorCount      int                       `json:"errorCount"`
	ErrorCodes      map[string]int            `json:"errorCodes,omitempty"`
	Errors          []imports.BriefDiagnostic `json:"errors"`
	ResultURL       string                    `json:"resultUrl"`
	ResultToken     string                    `json:"resultToken"`
	ResultExpiresAt time.Time                 `json:"resultExpiresAt"`
	Retryable       *bool                     `json:"retryable,omitempty"`
}

// importOutcome answers out: «in progress», or the outcome read from the
// rendering of a fresh link issued to the caller (R-5), so the response
// and the file the link reads say the same.
func importOutcome(ctx context.Context, deps ImportDeps, userID uuid.UUID, out imports.Outcome) (*mcpgo.CallToolResult, error) {
	if out.Kind == imports.OutcomeRunning {
		return skmcp.ToolJSON(importRunning{State: imports.RecordRunning, ImportID: out.ImportID,
			RetryAfter: int(out.RetryAfter / time.Second)})
	}
	link, err := deps.Intake.Link(ctx, out, imports.Reader{UserID: userID, Scope: authz.FromContext(ctx)})
	if err != nil {
		return importError(ctx, "import", err)
	}
	body, err := deps.Intake.Results.Read(ctx, link.Token)
	if err != nil {
		return nil, fmt.Errorf("skein_import: reading the result just issued: %w", err)
	}
	var doc imports.ResultDocument
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, fmt.Errorf("skein_import: decoding the result: %w", err)
	}
	resultURL := strings.TrimRight(deps.AgentPublicURL, "/") + imports.ResultPath

	switch doc.State {
	case imports.ResultSucceeded, imports.ResultPartial, imports.ResultValid:
		return skmcp.ToolJSON(importSuccess{
			State: doc.State, ImportID: doc.ImportID, Summary: doc.Summary, Sha256: doc.Sha256,
			Warnings: len(doc.Warnings), ErrorCodes: doc.ErrorCodes,
			ResultURL: resultURL, ResultToken: link.Token, ResultExpiresAt: link.ExpiresAt.UTC(),
		})
	}
	code := errcode.ImportRejected
	var retryable *bool
	switch {
	case doc.State == imports.ResultFailed:
		code = errcode.ImportFailed
		codes := make([]string, len(doc.Errors))
		for i, e := range doc.Errors {
			codes[i] = e.Code
		}
		r := imports.FailureRetryable(codes)
		retryable = &r
	case out.Code != "":
		c, ok := errcode.Lookup(out.Code)
		if !ok {
			return nil, fmt.Errorf("skein_import: the import answered with code %q outside errcode", out.Code)
		}
		code = c
	}
	brief := make([]imports.BriefDiagnostic, 0, min(len(doc.Errors), imports.MaxResponseDiagnostics))
	for _, e := range doc.Errors[:min(len(doc.Errors), imports.MaxResponseDiagnostics)] {
		brief = append(brief, e.Brief())
	}
	b, err := json.Marshal(importRefused{
		Error: code.String(), Message: refusedMessage(code, doc.ErrorCount),
		ImportID: doc.ImportID, ErrorCount: doc.ErrorCount, ErrorCodes: doc.ErrorCodes, Errors: brief,
		ResultURL: resultURL, ResultToken: link.Token, ResultExpiresAt: link.ExpiresAt.UTC(),
		Retryable: retryable,
	})
	if err != nil {
		return nil, fmt.Errorf("skein_import: encoding the refusal: %w", err)
	}
	return mcpgo.NewToolResultError(string(b)), nil
}

// refusedMessage is the message of a refusal with a report.
func refusedMessage(code errcode.Code, n int) string {
	switch code {
	case errcode.ImportFailed:
		return fmt.Sprintf("the import failed with %d errors; nothing of it is left", n)
	case errcode.ImportRejected:
		return fmt.Sprintf("the manifest has %d errors; nothing was written", n)
	}
	return "the call was refused; nothing was written"
}

// importError answers an error of the service: its refusal, or a failure of
// the server.
func importError(ctx context.Context, action string, err error) (*mcpgo.CallToolResult, error) {
	r, ok := imports.RefusalOf(err)
	if !ok {
		// The caller went away: nothing to answer and nothing to report.
		if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
			return nil, err
		}
		slog.ErrorContext(ctx, "skein_import failed", "action", action, "error", err.Error())
		return nil, fmt.Errorf("skein_import %s: %w", action, err)
	}
	return importRefusal(r, err.Error()), nil
}

// importRefusal is the business error of a refusal without a report.
func importRefusal(r imports.Refusal, message string) *mcpgo.CallToolResult {
	var fields map[string]any
	if r.RetryAfter > 0 {
		fields = map[string]any{"retryAfter": r.RetryAfter, "retryable": true}
	}
	if r.Candidates != nil {
		fields = map[string]any{"candidates": r.Candidates}
	}
	return skmcp.ToolError(r.Code.String(), message, fields)
}

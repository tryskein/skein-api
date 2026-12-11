package publicapi

// imports.go — the import of an issue tree over the public API (spec
// sk-720, "API surface"; INV-19, INV-27, FR-014): createImportUpload,
// importIssues and retryImport, thin adapters over internal/imports, which
// the MCP tool skein_import also calls. The answer of an outcome is decided
// by imports.Intake.Present for both; this file only shapes it as HTTP.

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"skein-api/internal/authz"
	"skein-api/internal/errcode"
	"skein-api/internal/imports"
	"skein-api/internal/issueops"
	"skein-api/internal/projects"
	"skein-api/internal/textvalidate"
)

// The operationIds of the import operations.
const (
	OperationCreateImportUpload = "createImportUpload"
	OperationImportIssues       = "importIssues"
	OperationRetryImport        = "retryImport"
)

// The parts of a multipart import, in this order.
const (
	// ImportParamsPart is the JSON part of the parameters of the call.
	ImportParamsPart = "params"
	// ImportFilePart is the part of the file.
	ImportFilePart = "file"
)

// ImportDeps are the services of the import operations, the ones
// skein_import is wired with.
type ImportDeps struct {
	Uploads *imports.Uploads
	Intake  *imports.Intake
	// ResultURL is the address the result file of a link is read at: the
	// import-result path of the agent listener.
	ResultURL string
}

// importsAPI serves the import operations.
type importsAPI struct {
	pool     *pgxpool.Pool
	projects *projects.Store
	deps     ImportDeps
}

// importUploadBody is the body of createImportUpload.
type importUploadBody struct {
	// Project is the project of an import of the file, as a UUID, prefix,
	// alias or name. Exactly one of project and issueId.
	Project *string `json:"project,omitempty"`
	// IssueID is the issue the file is attached to before it is imported.
	// Exactly one of project and issueId.
	IssueID *string `json:"issueId,omitempty"`
	// Filename of the manifest: 1–100 characters of [A-Za-z0-9._-].
	// Required.
	Filename *string `json:"filename,omitempty"`
	// SizeBytes is the exact size of the file: the form binds it. Required,
	// 1..the file limit.
	SizeBytes *int64 `json:"sizeBytes,omitempty"`
	// Kind of the write: directed or autonomous (checked).
	Kind *string `json:"kind,omitempty"`
}

// ImportUpload is the answer of createImportUpload: the upload and the
// signed form its file is posted to.
type ImportUpload struct {
	// UploadID names the upload in importIssues.
	UploadID uuid.UUID `json:"uploadId"`
	// URL is the storage address the form is posted to.
	URL string `json:"url"`
	// Fields are the fields of the signed form, sent before the file.
	Fields map[string]string `json:"fields"`
	// ExpiresAt is when the form expires.
	ExpiresAt time.Time `json:"expiresAt"`
}

// importParams are the parameters of an import call: the JSON part of a
// multipart import, and, with uploadId, the JSON body of an import of an
// upload (importBody).
type importParams struct {
	// DryRun checks the file and writes nothing: the answer is state valid
	// with counts and no ids, or the refusal with every finding.
	DryRun *bool `json:"dryRun,omitempty"`
	// Atomic is the write mode: all, the default, writes the tree in one
	// transaction; per-node commits it unit by unit and may end partial.
	Atomic *string `json:"atomic,omitempty" enums:"all,per-node"`
	// DupCheck compares each item with the issues of the project; default
	// off.
	DupCheck *string `json:"dupCheck,omitempty" enums:"off,warn"`
	// ExpectedSha256 is the sha256 of the file as 64 hex characters; a
	// different file is refused with sha256_mismatch.
	ExpectedSha256 *string `json:"expectedSha256,omitempty"`
	// Kind of the write: directed or autonomous (checked); absent — api.
	Kind *string `json:"kind,omitempty"`
}

// importBody is the JSON body of importIssues: the import of an upload of
// createImportUpload.
type importBody struct {
	// UploadID is the upload of createImportUpload. Required.
	UploadID *string `json:"uploadId,omitempty"`
	// DryRun checks the file and writes nothing.
	DryRun *bool `json:"dryRun,omitempty"`
	// Atomic is the write mode: all, the default, writes the tree in one
	// transaction; per-node commits it unit by unit and may end partial.
	Atomic *string `json:"atomic,omitempty" enums:"all,per-node"`
	// DupCheck compares each item with the issues of the project; default
	// off.
	DupCheck *string `json:"dupCheck,omitempty" enums:"off,warn"`
	// ExpectedSha256 is the sha256 of the file as 64 hex characters.
	ExpectedSha256 *string `json:"expectedSha256,omitempty"`
	// Kind of the write: directed or autonomous (checked); absent — api.
	Kind *string `json:"kind,omitempty"`
}

// retryImportBody is the body of retryImport.
type retryImportBody struct {
	// Project of the import, as a UUID, prefix, alias or name. Required.
	Project *string `json:"project,omitempty"`
	// ImportID is the importId of the manifest. Required.
	ImportID *string `json:"importId,omitempty"`
}

// ImportResult is the answer 200 of an import: the result file whole —
// the same document the link reads — plus the link.
type ImportResult struct {
	imports.ResultDocument
	// Project is the project of the import. An answer 200 always names it:
	// only the report of a refusal (a 422, read by its link) may lack it.
	Project uuid.UUID `json:"project"`
	// ResultURL is where the result file is read, with ResultToken in the
	// header X-Skein-Import-Token.
	ResultURL string `json:"resultUrl"`
	// ResultToken reads the result file until ResultExpiresAt.
	ResultToken string `json:"resultToken"`
	// ResultExpiresAt is when ResultToken expires.
	ResultExpiresAt time.Time `json:"resultExpiresAt"`
}

// ImportRunning is the answer 202 of an import still running when the
// window ends.
type ImportRunning struct {
	// State is running.
	State string `json:"state"`
	// ImportID is the importId of the running import.
	ImportID string `json:"importId"`
	// RetryAfter is when to repeat, in seconds (also the Retry-After
	// header): retryImport, or the same call.
	RetryAfter int `json:"retryAfter"`
}

// ImportRefusal is the problem of a refusal with a report (422): the
// members of ProblemDocument, plus the findings and the link to the report.
type ImportRefusal struct {
	ProblemDocument
	// ImportID is the importId of the manifest, when it was read.
	ImportID string `json:"importId,omitempty"`
	// ErrorCount counts every finding.
	ErrorCount int `json:"errorCount"`
	// ErrorCodes counts the findings by code.
	ErrorCodes map[string]int `json:"errorCodes,omitempty"`
	// Errors are the first findings, at most 200, whole.
	Errors []imports.ReportDiagnostic `json:"errors"`
	// ResultURL is where the report is read, with ResultToken.
	ResultURL string `json:"resultUrl"`
	// ResultToken reads the report until ResultExpiresAt.
	ResultToken string `json:"resultToken"`
	// ResultExpiresAt is when ResultToken expires.
	ResultExpiresAt time.Time `json:"resultExpiresAt"`
}

// ImportProblem is a 422 of importIssues or retryImport without a report:
// the problem document of the refusal. A refusal that says when to come
// back (import_rate_limited, import_in_progress) carries retryAfter, the
// same whole seconds as the header Retry-After; an ambiguous project, its
// candidates. It never carries the members of a report (errorCount,
// errors, resultUrl): those make an ImportRefusal.
type ImportProblem struct {
	ProblemDocument
	// RetryAfter is the whole seconds to wait before calling again, at
	// least 1, on import_rate_limited and import_in_progress only.
	RetryAfter int `json:"retryAfter,omitempty"`
}

// createImportUpload permits an upload of a manifest.
//
// @Summary Start an import upload
// @Description Permits the upload of one manifest file and answers the signed storage form for it — the same permission as the MCP tool skein_import, action permit, with the form itself instead of a descriptor. Post the file to url as a multipart POST with every field of fields, then the file, before expiresAt; then name uploadId in importIssues. The form binds the exact size. Name exactly one target: project (the import of the file) or issueId (the file is first an attachment of that issue, confirmed by its import).
// @Description
// @Description The owner of the key must be able to write in the project. Limits: the file at most the file limit (import_too_large); a bounded number of uploads of the owner waiting in one project (upload_limit_exceeded, retryable). Side effects: a waiting upload; with issueId, a pending attachment of the issue. No event.
// @Tags Imports
// @Accept json
// @Security SkeinApiKey[write]
// @Param body body importUploadBody true "The file to upload"
// @Produce application/problem+json
// @Failure 400 {object} ProblemDocument "Malformed body, unknown field or parameter, a kind outside directed|autonomous (code validation_error); the body did not arrive within the read timeout of the server (code request_body_timeout, retryable)"
// @Failure 401 {object} ProblemDocument "No key, or the key is invalid, expired or revoked (code unauthenticated)"
// @Failure 403 {object} ProblemDocument "The key lacks write (code insufficient_scope); the owner may not write in the project (code forbidden)"
// @Failure 413 {object} ProblemDocument "Body over 1 MiB (code payload_too_large)"
// @Failure 415 {object} ProblemDocument "Body is not application/json (code unsupported_media_type)"
// @Failure 422 {object} ProblemDocument "A value is missing or invalid, or both or neither of project and issueId (code validation_error); the project or the issue is not within reach (project_not_found, issue_not_found); an ambiguous project (ambiguous_project); over the file limit (import_too_large); too many waiting uploads (upload_limit_exceeded, retryable)"
// @Failure 429 {object} ProblemDocument "Rate limited (code rate_limited, Retry-After)"
// @Failure 500 {object} ProblemDocument "Internal error (code internal_error)"
// @Failure 503 {object} ProblemDocument "Storage is not configured or unavailable (code attachments_unavailable, retryable); the database is unavailable (code database_unavailable)"
// @Produce json
// @Success 200 {object} ImportUpload "The upload and its form"
// @Router /api/v1/imports/uploads [post]
// @ID createImportUpload
func (a *importsAPI) createImportUpload(w http.ResponseWriter, r *http.Request) {
	if !CheckQuery(w, r) {
		return
	}
	var body importUploadBody
	if !DecodeBody(w, r, &body) || !kindOf(w, body.Kind) {
		return
	}
	if a.deps.Uploads == nil {
		a.notWired(w, r)
		return
	}
	user := callerOf(r)
	ctx := r.Context()
	in := imports.PermitInput{UserID: user}
	if body.Filename != nil {
		in.Filename = *body.Filename
	}
	if body.SizeBytes != nil {
		in.SizeBytes = *body.SizeBytes
	}
	if body.IssueID != nil {
		in.IssueID = strings.TrimSpace(*body.IssueID)
	}
	if body.Project != nil {
		project, err := issueops.ResolveProjectHandle(ctx, a.pool, a.projects, strings.TrimSpace(*body.Project), user)
		if err != nil {
			a.writeError(w, r, err, false)
			return
		}
		in.ProjectID = &project
	}
	permit, err := a.deps.Uploads.Permit(ctx, in)
	if err != nil {
		a.writeError(w, r, err, false)
		return
	}
	form, err := a.deps.Uploads.Descriptor(ctx, permit.Token)
	if err != nil {
		a.writeError(w, r, fmt.Errorf("reading the form just permitted: %w", err), false)
		return
	}
	WriteJSON(w, r, http.StatusOK, ImportUpload{UploadID: permit.UploadID, URL: form.URL, Fields: form.Fields,
		ExpiresAt: form.ExpiresAt})
}

// importIssues imports an issue tree.
//
// @Summary Import an issue tree
// @Description Imports one manifest — the same import as the MCP tool skein_import, action import. Send the file in the request as multipart/form-data — first the part params (a JSON object of the parameters), then the part file — or send application/json naming the uploadId of createImportUpload and the parameters. The call waits for the outcome within the operation window ω = min(20 s, the operation timeout of the server), counted from the end of the request body.
// @Description
// @Description Answers: 200 with the result file whole plus a fresh link to it (state succeeded; partial for atomic per-node when at least one unit committed over all its passes and the graph is not whole — an item, edge or close link not written, or a link it wrote changed since — the same call again continues it; a first per-node pass in which no unit commits answers 422 import_failed and leaves the importId free; or valid for dryRun: counts and no ids); 202 when the import still runs as the window ends, with retryAfter and Retry-After — then call retryImport (or the same call again); 422 with the findings of a refusal (import_rejected: errors, at most 200, errorCount, errorCodes as a map of code to count; import_failed with retryable; sha256_mismatch, import_id_conflict, import_options_conflict) and a link to the report. The same bytes under a new multipart boundary are the same file.
// @Description
// @Description Limits: the file at most 10 MiB (import_too_large); a multipart body at most the file limit plus 64 KiB, read within 60 s once the headers are read (payload_too_large, request_body_timeout); a JSON body at most 1 MiB, read within the read timeout of the server (request_body_timeout); a bounded number of calls with a file per hour (import_rate_limited, retryable, refused before the file part is read, with Connection: close). The owner of the key must be able to create issues in the project of the manifest. Side effects: the issues, edges and events of the manifest (issue.created and the rest, by the key's owner); with dupCheck warn, warnings in the result.
// @Tags Imports
// @Accept json,mpfd
// @Security SkeinApiKey[write]
// @Param body body importBody false "The import of an upload (application/json)"
// @Param params formData string true "multipart/form-data, first part: the parameters as a JSON object (dryRun, atomic, dupCheck, expectedSha256, kind), at most 64 KiB"
// @Param file formData file true "multipart/form-data, second and last part: the manifest file, at most 10 MiB"
// @x-skein-part-schemas {"file": "ImportManifestV1"}
// @Produce application/problem+json
// @Failure 400 {object} ProblemDocument "Malformed body or multipart, the parts out of order, unknown field or parameter, a kind outside directed|autonomous (code validation_error); the body did not arrive within the read limit (code request_body_timeout, retryable)"
// @Failure 401 {object} ProblemDocument "No key, or the key is invalid, expired or revoked (code unauthenticated)"
// @Failure 403 {object} ProblemDocument "The key lacks write (code insufficient_scope); the owner may not write in the project (code forbidden)"
// @Failure 413 {object} ProblemDocument "Body over its limit (code payload_too_large)"
// @Failure 415 {object} ProblemDocument "Body is neither application/json nor multipart/form-data (code unsupported_media_type)"
// @Failure 422 {object} ImportRefusal "A refusal with a report (ImportRefusal: import_rejected, import_failed with retryable, sha256_mismatch, import_id_conflict, import_options_conflict, and project_not_found, ambiguous_project or validation_error for the project the file names) carries the findings and the link; a refusal without one (ImportProblem) a value missing or invalid (validation_error), the upload (upload_not_found, upload_missing, upload_snapshot_gone, upload_size_mismatch), the project of the manifest other than the project of the upload (project_mismatch) or of the issue the file is attached to (upload_project_mismatch), the file (import_too_large), the calls with a file in the hour (import_rate_limited, retryAfter and Retry-After), another file of the importId running (import_in_progress, retryAfter and Retry-After), the check before any write cut by the window (import_precheck_timeout), dryRun without a file (dry_run_requires_file), the space quota (storage_quota_exceeded). The form is told by the members: only a refusal with a report carries errorCount and resultUrl."
// @Failure 422 {object} ImportProblem "A refusal with a report (ImportRefusal: import_rejected, import_failed with retryable, sha256_mismatch, import_id_conflict, import_options_conflict, and project_not_found, ambiguous_project or validation_error for the project the file names) carries the findings and the link; a refusal without one (ImportProblem) a value missing or invalid (validation_error), the upload (upload_not_found, upload_missing, upload_snapshot_gone, upload_size_mismatch), the project of the manifest other than the project of the upload (project_mismatch) or of the issue the file is attached to (upload_project_mismatch), the file (import_too_large), the calls with a file in the hour (import_rate_limited, retryAfter and Retry-After), another file of the importId running (import_in_progress, retryAfter and Retry-After), the check before any write cut by the window (import_precheck_timeout), dryRun without a file (dry_run_requires_file), the space quota (storage_quota_exceeded). The form is told by the members: only a refusal with a report carries errorCount and resultUrl."
// @Failure 429 {object} ProblemDocument "Rate limited (code rate_limited, Retry-After)"
// @Failure 500 {object} ProblemDocument "Internal error (code internal_error)"
// @Failure 503 {object} ProblemDocument "The process stops and admits no import (code import_admission_closed, retryable); storage unavailable (attachments_unavailable); the database is unavailable (code database_unavailable)"
// @Produce json
// @Success 200 {object} ImportResult "The outcome: the result file and its link"
// @Success 202 {object} ImportRunning "Still running when the window ended"
// @Header 202 {integer} Retry-After "Seconds to wait before repeating"
// @Header 422 {integer} Retry-After "Seconds to wait before calling again: import_rate_limited and import_in_progress only, the same as retryAfter"
// @Router /api/v1/imports [post]
// @ID importIssues
func (a *importsAPI) importIssues(w http.ResponseWriter, r *http.Request) {
	if !CheckQuery(w, r) {
		return
	}
	if a.deps.Intake == nil || a.deps.Intake.Results == nil {
		a.notWired(w, r)
		return
	}
	if isMultipart(r.Header.Get("Content-Type")) {
		a.importMultipart(w, r)
		return
	}
	var body importBody
	if !DecodeBody(w, r, &body) {
		return
	}
	opts, ok := callOptions(w, importParams{DryRun: body.DryRun, Atomic: body.Atomic, DupCheck: body.DupCheck,
		ExpectedSha256: body.ExpectedSha256, Kind: body.Kind})
	if !ok {
		return
	}
	if body.UploadID == nil || strings.TrimSpace(*body.UploadID) == "" {
		WriteProblem(w, Problem{Code: errcode.ValidationError, Origin: OriginDomain,
			Detail: "uploadId is required, or send the file as multipart/form-data", Extensions: map[string]any{"field": "uploadId"}})
		return
	}
	upload, err := uuid.Parse(strings.TrimSpace(*body.UploadID))
	if err != nil || upload == uuid.Nil {
		// Not an id of any upload: the same answer as an unknown one.
		a.writeError(w, r, imports.ErrUploadNotFound, false)
		return
	}
	ctx, cancel, window := OperationContext(r)
	defer cancel()
	call := a.call(r, opts, window)
	call.UploadID = upload
	out, err := a.deps.Intake.Answer(ctx, call)
	a.answer(w, r.WithContext(ctx), out, err)
}

// importMultipart is importIssues with the file in the request: the part of
// parameters, the admission, then the file (INV-27). A refused admission is
// answered before the file part is read, with Connection: close.
func (a *importsAPI) importMultipart(w http.ResponseWriter, r *http.Request) {
	mr, err := r.MultipartReader()
	if err != nil {
		writeMultipartError(w, err, "the multipart body is malformed")
		return
	}
	part, err := mr.NextPart()
	if err != nil {
		writeMultipartError(w, err, "the multipart body is malformed")
		return
	}
	if part.FormName() != ImportParamsPart {
		WriteParseError(w, fmt.Errorf("the first part must be %q, then %q", ImportParamsPart, ImportFilePart))
		return
	}
	raw, err := io.ReadAll(io.LimitReader(part, MultipartEnvelopeBytes+1))
	if err != nil {
		writeMultipartError(w, err, "the part "+ImportParamsPart+" could not be read")
		return
	}
	if len(raw) > MultipartEnvelopeBytes {
		WriteProblem(w, Problem{Code: errcode.PayloadTooLarge, Origin: OriginParse,
			Detail: fmt.Sprintf("the part %s is larger than %d bytes", ImportParamsPart, MultipartEnvelopeBytes)})
		return
	}
	var nulErr *textvalidate.NULError
	if err := textvalidate.ScanJSONForNUL(raw); errors.As(err, &nulErr) {
		writeNULProblem(w, nulErr)
		return
	}
	var params importParams
	if err := decodeStrict(raw, &params); err != nil {
		WriteParseError(w, err)
		return
	}
	opts, ok := callOptions(w, params)
	if !ok {
		return
	}

	user := callerOf(r)
	adm, err := a.deps.Intake.AdmitCall(r.Context(), user)
	if err != nil {
		// The file part is never read: the connection is not reused.
		a.writeError(w, r, err, true)
		return
	}
	data, err := readFilePart(mr)
	if err != nil {
		releaseAdmission(r.Context(), a.pool, adm)
		var tooLarge *fileTooLargeError
		if errors.As(err, &tooLarge) {
			a.writeError(w, r, imports.ErrUploadTooLarge, true)
			return
		}
		writeMultipartError(w, err, err.Error())
		return
	}

	ctx, cancel, window := OperationContext(r)
	defer cancel()
	call := a.call(r, opts, window)
	call.Bytes = data
	out, err := a.deps.Intake.AnswerAdmitted(ctx, adm, call)
	a.answer(w, r.WithContext(ctx), out, err)
}

// fileTooLargeError — the file part is past the file limit.
type fileTooLargeError struct{}

func (fileTooLargeError) Error() string {
	return fmt.Sprintf("the file is larger than the limit of %d bytes", imports.MaxManifestBytes)
}

// readFilePart reads the part after the parameters: it must be the file,
// and the last part.
func readFilePart(mr *multipart.Reader) ([]byte, error) {
	part, err := mr.NextPart()
	if errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("the part %q is missing", ImportFilePart)
	}
	if err != nil {
		return nil, err
	}
	if part.FormName() != ImportFilePart {
		return nil, fmt.Errorf("the second part must be %q", ImportFilePart)
	}
	data, err := io.ReadAll(io.LimitReader(part, imports.MaxManifestBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > imports.MaxManifestBytes {
		return nil, &fileTooLargeError{}
	}
	if _, err := mr.NextPart(); !errors.Is(err, io.EOF) {
		if err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("the part %q must be the last", ImportFilePart)
	}
	return data, nil
}

// writeMultipartError answers a failure to read a multipart body: past the
// body limit 413, past the read limit request_body_timeout, otherwise 400
// with msg. The connection is not reused: the rest of the body is unread.
func writeMultipartError(w http.ResponseWriter, err error, msg string) {
	w.Header().Set("Connection", "close")
	switch {
	case IsBodyTooLarge(err):
		WriteProblem(w, Problem{Code: errcode.PayloadTooLarge, Origin: OriginParse})
	case isReadTimeout(err):
		writeBodyTimeout(w)
	default:
		WriteParseError(w, errors.New(msg))
	}
}

// writeBodyTimeout answers a body of an import route still unread when its
// read deadline passed: 400 request_body_timeout, the connection closed.
func writeBodyTimeout(w http.ResponseWriter) {
	w.Header().Set("Connection", "close")
	WriteProblem(w, Problem{Code: errcode.RequestBodyTimeout, Origin: OriginParse,
		Detail: "the request body did not arrive within the read limit of the route"})
}

// isReadTimeout reports whether err is the read deadline of the connection.
func isReadTimeout(err error) bool {
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// releaseAdmission frees the slot of an admitted call whose file was not
// read, within a budget of its own.
func releaseAdmission(ctx context.Context, pool *pgxpool.Pool, adm imports.Admission) {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := adm.Release(rctx, pool); err != nil {
		slog.WarnContext(ctx, "import call left its report slot to the sweep", "error", err.Error())
	}
}

// callOptions checks the parameters of a call: the kind, the modes and the
// sha256. A refusal is written and false returned.
func callOptions(w http.ResponseWriter, p importParams) (importCallOptions, bool) {
	origin, err := ParseKind(p.Kind)
	if err != nil {
		WriteParseError(w, err)
		return importCallOptions{}, false
	}
	o := importCallOptions{options: imports.CallOptions{Atomic: imports.AtomicModes()[0],
		DupCheck: imports.DupCheckModes()[0], Kind: origin.Source}}
	if p.DryRun != nil {
		o.dryRun = *p.DryRun
	}
	invalid := func(field, msg string) (importCallOptions, bool) {
		WriteProblem(w, Problem{Code: errcode.ValidationError, Origin: OriginDomain, Detail: msg,
			Extensions: map[string]any{"field": field}})
		return importCallOptions{}, false
	}
	if p.Atomic != nil {
		if !slices.Contains(imports.AtomicModes(), *p.Atomic) {
			return invalid("atomic", "atomic must be one of: "+strings.Join(imports.AtomicModes(), ", "))
		}
		o.options.Atomic = *p.Atomic
	}
	if p.DupCheck != nil {
		if !slices.Contains(imports.DupCheckModes(), *p.DupCheck) {
			return invalid("dupCheck", "dupCheck must be one of: "+strings.Join(imports.DupCheckModes(), ", "))
		}
		o.options.DupCheck = *p.DupCheck
	}
	if p.ExpectedSha256 != nil {
		sum, err := hex.DecodeString(strings.ToLower(strings.TrimSpace(*p.ExpectedSha256)))
		if err != nil || len(sum) != 32 {
			return invalid("expectedSha256", "expectedSha256 must be 64 hex characters")
		}
		var want [32]byte
		copy(want[:], sum)
		o.sha256 = &want
	}
	return o, true
}

// importCallOptions are the checked parameters of a call.
type importCallOptions struct {
	dryRun  bool
	sha256  *[32]byte
	options imports.CallOptions
}

// call is the call of the request with the parameters o and the window.
func (a *importsAPI) call(r *http.Request, o importCallOptions, window time.Duration) imports.Call {
	user := callerOf(r)
	return imports.Call{
		UserID:          user,
		DryRun:          o.dryRun,
		ExpectedSha256:  o.sha256,
		Options:         o.options,
		AssignByDefault: true,
		Window:          window,
		Actor:           issueops.AttachmentsAgentActor(r.Context(), a.pool, user),
	}
}

// retryImport repeats an import by project and importId.
//
// @Summary Repeat an import
// @Description Answers the import of the manifest importId in the project — the same repeat as the MCP tool skein_import, action import with project and importId and no upload: the outcome of the import that holds the importId, waited for within the operation window ω while it runs; for a free importId, the newer of the report of its last failed import and the caller's own last call of the importId that left no import (a refusal with a report, or a dryRun), each within its term. A repeat sends no file and checks nothing of the manifest again: the outcome is stored. It neither starts nor continues the writing of issues: a partial import is continued by importIssues. Answers: 200 with the result file whole plus a fresh link (succeeded, partial, or valid for a dryRun); 202 with Retry-After when the import still runs as the window ends; 422 with the report — import_failed with retryable for a failed import, import_rejected for an attempt, whose own refusal (import_id_conflict, import_options_conflict, the findings of the manifest) is among its findings. The outcome of an import goes only to an owner who may create issues in the project; any other caller, and an importId without anything to give, gets import_not_found. Writes: an answer with a link stores the rendering of the outcome for the caller, unless the same one is stored, and a fresh token; an import whose executor lost its lease is ended by the repeat itself, as the janitor ends it — its record leaves running, and the snapshot of the pass and the effects of the issues the pass created are written.
// @Tags Imports
// @Accept json
// @Security SkeinApiKey[write]
// @Param body body retryImportBody true "The import to repeat"
// @Produce application/problem+json
// @Failure 400 {object} ProblemDocument "Malformed body, unknown field or parameter (code validation_error); the body did not arrive within the read timeout of the server (code request_body_timeout, retryable)"
// @Failure 401 {object} ProblemDocument "No key, or the key is invalid, expired or revoked (code unauthenticated)"
// @Failure 403 {object} ProblemDocument "The key lacks write (code insufficient_scope)"
// @Failure 413 {object} ProblemDocument "Body over 1 MiB (code payload_too_large)"
// @Failure 415 {object} ProblemDocument "Body is not application/json (code unsupported_media_type)"
// @Failure 422 {object} ImportRefusal "A refusal with a report (ImportRefusal) carries the findings and the link: import_failed with retryable, the report of a failed import; import_rejected, the report of an attempt, whose own refusal (import_id_conflict, import_options_conflict, the findings of the manifest) is among its findings. A refusal without one (ImportProblem): nothing to give for this importId (import_not_found); the outcome chosen can no longer be given as its link is issued — its report removed meanwhile, or less than a minute of its term left (result_not_found); the window ended before the repeat had the outcome to give, in any read before it waits for a running import (import_precheck_timeout, retryable; once it waits, the end of the window answers 202); project or importId missing or blank (validation_error); an ambiguous project (ambiguous_project). The form is told by the members: only a refusal with a report carries errorCount and resultUrl."
// @Failure 422 {object} ImportProblem "A refusal with a report (ImportRefusal) carries the findings and the link: import_failed with retryable, the report of a failed import; import_rejected, the report of an attempt, whose own refusal (import_id_conflict, import_options_conflict, the findings of the manifest) is among its findings. A refusal without one (ImportProblem): nothing to give for this importId (import_not_found); the outcome chosen can no longer be given as its link is issued — its report removed meanwhile, or less than a minute of its term left (result_not_found); the window ended before the repeat had the outcome to give, in any read before it waits for a running import (import_precheck_timeout, retryable; once it waits, the end of the window answers 202); project or importId missing or blank (validation_error); an ambiguous project (ambiguous_project). The form is told by the members: only a refusal with a report carries errorCount and resultUrl."
// @Failure 429 {object} ProblemDocument "Rate limited (code rate_limited, Retry-After)"
// @Failure 500 {object} ProblemDocument "Internal error (code internal_error)"
// @Failure 503 {object} ProblemDocument "The database is unavailable (code database_unavailable)"
// @Produce json
// @Success 200 {object} ImportResult "The outcome: the result file and its link"
// @Success 202 {object} ImportRunning "Still running when the window ended"
// @Header 202 {integer} Retry-After "Seconds to wait before repeating"
// @Router /api/v1/imports/retry [post]
// @ID retryImport
func (a *importsAPI) retryImport(w http.ResponseWriter, r *http.Request) {
	if !CheckQuery(w, r) {
		return
	}
	var body retryImportBody
	if !DecodeBody(w, r, &body) {
		return
	}
	if a.deps.Intake == nil || a.deps.Intake.Results == nil {
		a.notWired(w, r)
		return
	}
	for field, v := range map[string]*string{"project": body.Project, "importId": body.ImportID} {
		if v == nil || strings.TrimSpace(*v) == "" {
			WriteProblem(w, Problem{Code: errcode.ValidationError, Origin: OriginDomain,
				Detail: field + " is required", Extensions: map[string]any{"field": field}})
			return
		}
	}
	ctx, cancel, window := OperationContext(r)
	defer cancel()
	out, err := a.deps.Intake.Again(ctx, imports.Repeat{UserID: callerOf(r), Project: strings.TrimSpace(*body.Project),
		ImportID: *body.ImportID, Window: window})
	a.answer(w, r.WithContext(ctx), out, err)
}

// answer writes the answer of an outcome as Present decides it.
func (a *importsAPI) answer(w http.ResponseWriter, r *http.Request, out imports.Outcome, err error) {
	if err != nil {
		a.writeError(w, r, err, false)
		return
	}
	ctx := r.Context()
	p, err := a.deps.Intake.Present(ctx, out, imports.Reader{UserID: callerOf(r), Scope: authz.FromContext(ctx)})
	if err != nil {
		a.writeError(w, r, err, false)
		return
	}
	if p.Running {
		seconds := max(1, int(p.RetryAfter/time.Second))
		w.Header().Set("Retry-After", strconv.Itoa(seconds))
		WriteJSON(w, r, http.StatusAccepted, ImportRunning{State: imports.RecordRunning, ImportID: p.ImportID,
			RetryAfter: seconds})
		return
	}
	link := map[string]any{"resultUrl": a.deps.ResultURL, "resultToken": p.Link.Token,
		"resultExpiresAt": p.Link.ExpiresAt.UTC()}
	if !p.Refused {
		body, err := withMembers(p.Document, link)
		if err != nil {
			a.writeError(w, r, err, false)
			return
		}
		WriteJSON(w, r, http.StatusOK, body)
		return
	}
	doc := p.Doc
	errs := doc.Errors
	if errs == nil {
		errs = []imports.ReportDiagnostic{}
	}
	ext := map[string]any{"errorCount": doc.ErrorCount, "errors": errs[:min(len(errs), imports.MaxReportDiagnostics)]}
	for k, v := range link {
		ext[k] = v
	}
	if doc.ImportID != "" {
		ext["importId"] = doc.ImportID
	}
	if len(doc.ErrorCodes) > 0 {
		ext["errorCodes"] = doc.ErrorCodes
	}
	WriteProblem(w, Problem{Code: p.Code, Origin: OriginDomain, Detail: p.Message(),
		Extensions: ext, Retryable: p.Retryable})
}

// withMembers is the JSON object doc with the members extra added.
func withMembers(doc []byte, extra map[string]any) (json.RawMessage, error) {
	var members map[string]json.RawMessage
	if err := json.Unmarshal(doc, &members); err != nil {
		return nil, fmt.Errorf("decoding the import result: %w", err)
	}
	for k, v := range extra {
		raw, err := json.Marshal(v)
		if err != nil {
			return nil, fmt.Errorf("encoding the link of the import result: %w", err)
		}
		members[k] = raw
	}
	out, err := json.Marshal(members)
	if err != nil {
		return nil, fmt.Errorf("encoding the import result: %w", err)
	}
	return out, nil
}

// writeError answers an error of the import service: its refusal, or a
// failure of the server. closeConn — the rest of the body is left unread,
// so the connection is not reused.
func (a *importsAPI) writeError(w http.ResponseWriter, r *http.Request, err error, closeConn bool) {
	ref, ok := imports.RefusalOf(err)
	if !ok {
		ctx := r.Context()
		// A caller gone away is answered request_cancelled by
		// AnswerCancelled and is not a failure to report.
		if ctx.Err() == nil || !errors.Is(err, ctx.Err()) {
			slog.ErrorContext(ctx, "public API: import operation failed",
				"method", r.Method, "path", r.URL.Path, "error", err.Error())
		}
		WriteProblem(w, Problem{Code: errcode.InternalError, Origin: OriginDomain})
		return
	}
	if closeConn {
		w.Header().Set("Connection", "close")
	}
	ext := map[string]any{}
	if ref.RetryAfter > 0 {
		ext["retryAfter"] = ref.RetryAfter
		w.Header().Set("Retry-After", strconv.Itoa(ref.RetryAfter))
	}
	if ref.Candidates != nil {
		ext["candidates"] = ref.Candidates
	}
	WriteProblem(w, Problem{Code: ref.Code, Origin: OriginDomain, Detail: err.Error(), Extensions: ext})
}

// notWired answers an operation whose service the process was not built
// with: a defect of the wiring.
func (a *importsAPI) notWired(w http.ResponseWriter, r *http.Request) {
	slog.ErrorContext(r.Context(), "public API: the import service is not wired", "path", r.URL.Path)
	WriteProblem(w, Problem{Code: errcode.InternalError, Origin: OriginDomain})
}

package imports

import (
	"errors"
	"math"
	"time"

	"skein-api/internal/attachments"
	"skein-api/internal/errcode"
	"skein-api/internal/issueops"
	"skein-api/internal/projects"
	"skein-api/internal/spaces"
)

// Refusal is a refusal of an import call as both surfaces answer it (MCP
// skein_import, REST /api/v1/imports): its code and, for a transient
// refusal that says when to come back, the whole seconds to wait.
type Refusal struct {
	Code errcode.Code
	// RetryAfter is 0, or the whole seconds of import_in_progress and
	// import_rate_limited (at least 1).
	RetryAfter int
	// Candidates are the projects an ambiguous handle matched.
	Candidates []spaces.AmbiguousProjectCandidate
}

// RefusalOf maps an error of the permission (Uploads.Permit), of a call
// with a file (Intake.Answer), of a repeat (Intake.Again) or of a link
// (Intake.Link) to the refusal the surfaces answer with. ok is false for an
// error that is not a refusal of the import: a failure of the server.
func RefusalOf(err error) (Refusal, bool) {
	var (
		inProgress *ErrInProgress
		limited    *ErrRateLimited
		capped     *attachments.ErrLimitExceeded
		quota      *attachments.ErrStorageQuota
		hidden     *issueops.ProjectNotFoundError
		ambiguous  *issueops.AmbiguousProjectError
		invalid    *issueops.ValidationProjectError
		failure    *issueops.Failure
	)
	switch {
	case errors.As(err, &inProgress):
		return Refusal{Code: errcode.ImportInProgress, RetryAfter: wholeSeconds(inProgress.RetryAfter)}, true
	case errors.As(err, &limited):
		return Refusal{Code: errcode.ImportRateLimited, RetryAfter: wholeSeconds(limited.RetryAfter)}, true
	case errors.As(err, &capped):
		return Refusal{Code: errcode.AttachmentLimitExceeded}, true
	case errors.Is(err, ErrStorageQuotaExceeded), errors.As(err, &quota):
		return Refusal{Code: errcode.StorageQuotaExceeded}, true
	case errors.As(err, &hidden), errors.Is(err, projects.ErrProjectNotVisible):
		return Refusal{Code: errcode.ProjectNotFound}, true
	case errors.As(err, &ambiguous):
		return Refusal{Code: errcode.AmbiguousProject, Candidates: ambiguous.Candidates}, true
	case errors.As(err, &invalid):
		// A project handle that is no handle at all (empty).
		return Refusal{Code: errcode.ValidationError}, true
	case errors.As(err, &failure):
		// A refusal of the precheck carries its own code; its
		// internal_error stays a failure of the server.
		if code, ok := errcode.Lookup(failure.Code); ok && code != errcode.InternalError {
			candidates, _ := failure.Fields["candidates"].([]spaces.AmbiguousProjectCandidate)
			return Refusal{Code: code, Candidates: candidates}, true
		}
		return Refusal{}, false
	}
	for _, m := range refusalCodes {
		if errors.Is(err, m.err) {
			return Refusal{Code: m.code}, true
		}
	}
	return Refusal{}, false
}

// refusalCodes are the sentinel refusals, in the order they are tested.
var refusalCodes = []struct {
	err  error
	code errcode.Code
}{
	{ErrUploadNotFound, errcode.UploadNotFound},
	{ErrNoFile, errcode.UploadNotFound},
	{ErrUploadMissing, errcode.UploadMissing},
	{ErrUploadSnapshotGone, errcode.UploadSnapshotGone},
	{attachments.ErrObjectSizeMismatch, errcode.UploadSizeMismatch},
	{ErrUploadProjectMismatch, errcode.UploadProjectMismatch},
	{ErrProjectMismatch, errcode.ProjectMismatch},
	{ErrSha256Mismatch, errcode.Sha256Mismatch},
	{ErrDryRunRequiresFile, errcode.DryRunRequiresFile},
	{ErrImportNotFound, errcode.ImportNotFound},
	{ErrPrecheckTimeout, errcode.ImportPrecheckTimeout},
	{ErrPinTimeout, errcode.ImportPrecheckTimeout},
	{ErrGrantRevoked, errcode.ImportGrantRevoked},
	{ErrAdmissionClosed, errcode.ImportAdmissionClosed},
	{ErrPinStorage, errcode.AttachmentsUnavailable},
	{attachments.ErrStorageDisabled, errcode.AttachmentsUnavailable},
	{ErrUploadTooLarge, errcode.ImportTooLarge},
	{ErrUploadLimit, errcode.UploadLimitExceeded},
	{ErrUploadFilename, errcode.ValidationError},
	{ErrUploadSize, errcode.ValidationError},
	{ErrUploadTarget, errcode.ValidationError},
	{attachments.ErrIssueNotFound, errcode.IssueNotFound},
	{projects.ErrProjectActionForbidden, errcode.Forbidden},
	{ErrReportExpired, errcode.ResultNotFound},
	{ErrResultSourceNotFound, errcode.ResultNotFound},
}

// wholeSeconds is d rounded up to whole seconds, at least 1.
func wholeSeconds(d time.Duration) int {
	return max(1, int(math.Ceil(d.Seconds())))
}

// FailureRetryable tells whether a failed import (import_failed) may succeed
// when it is sent again unchanged: every code of its findings is retryable
// in the catalogue. A failure without findings is retryable.
func FailureRetryable(codes []string) bool {
	retryable := make(map[string]bool, len(codes))
	for _, e := range Catalogue() {
		retryable[e.Code] = e.Retryable
	}
	for _, c := range codes {
		if !retryable[c] {
			return false
		}
	}
	return true
}

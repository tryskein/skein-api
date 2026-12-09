package issues

import (
	"github.com/google/uuid"
)

// import_create.go — the rules createIssueInTx applies to an issue of the
// issue-tree import (CreateIssueInput.Import, R-8, INV-24).

// ImportEventReason is the reason of the issue.created event of an issue an
// import created; the payload carries the importId itself.
func ImportEventReason(importID string) string {
	return "import " + importID
}

// checkImportCreate refuses a target status the import cannot write: the
// stored statuses only, an outcome exactly with closed.
func checkImportCreate(imp *ImportCreate) error {
	if _, ok := validStatuses[imp.Status]; !ok {
		return newValidationError("invalid_status",
			"status must be one of open, in_progress, deferred, closed, standing")
	}
	if imp.Status != StatusClosed {
		if imp.CloseOutcome != "" {
			return newValidationError("invalid_close_outcome", "closeOutcome is allowed only with status closed")
		}
		return nil
	}
	if _, err := ValidateCloseOutcome(imp.CloseOutcome); err != nil {
		return err
	}
	return nil
}

// importPresetID is the id issued in advance, empty when none.
func importPresetID(input *CreateIssueInput) string {
	if input.Import == nil {
		return ""
	}
	return input.Import.PresetID
}

// importClosedParent tells that parentID is the parent this import created
// closed, under which its children may still be created.
func importClosedParent(input *CreateIssueInput, parentID string) bool {
	return input.Import != nil && input.Import.ClosedParentFromImport != "" &&
		input.Import.ClosedParentFromImport == parentID
}

// importTerminalish tells the statuses that keep an imported issue out of
// the reminder sets: closed, deferred, standing.
func importTerminalish(input *CreateIssueInput) bool {
	if input.Import == nil {
		return false
	}
	switch input.Import.Status {
	case StatusClosed, StatusDeferred, StatusStanding:
		return true
	}
	return false
}

// importAccepts tells that an imported issue is created accepted by its
// assignee: one who resolves to a user, on an issue imported closed,
// deferred or standing.
func importAccepts(input *CreateIssueInput, assignee uuid.UUID) bool {
	return assignee != uuid.Nil && importTerminalish(input)
}

// importWithoutReview tells that an imported issue does not require the
// author's review: closed, deferred or standing, without an explicit flag.
func importWithoutReview(input *CreateIssueInput) bool {
	return importTerminalish(input) && input.ReviewRequired == nil
}

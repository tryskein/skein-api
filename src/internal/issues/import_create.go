package issues

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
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

// CreateImportedInTx creates one issue of an import in the caller's
// transaction, as CreateIssue creates it: the same validation, the same
// defaults, inheritance, events and notifications. input.Import is
// required and carries the preset id, so no counter is consulted inside
// the transaction: the importer reserves its ids before it opens one
// (R-8, L). The caller owns the transaction, its retries and the
// read-back.
func (s *Store) CreateImportedInTx(
	ctx context.Context,
	tx pgx.Tx,
	projectID uuid.UUID,
	idPrefix string,
	defaultIDMode string,
	input CreateIssueInput,
	creatorID uuid.UUID,
	actor Actor,
) (string, error) {
	if input.Import == nil || input.Import.PresetID == "" {
		return "", newValidationError("import_preset_id_required", "an imported issue is created under an id issued in advance")
	}
	if err := validateCreateInputProse(input); err != nil {
		return "", err
	}
	source, err := sourceForWrite(ctx, input.Source)
	if err != nil {
		return "", err
	}
	att := newCreateAttempt(creatorID, &input)
	id, _, _, err := s.createIssueInTx(ctx, tx, att, projectID, idPrefix, defaultIDMode, input, source, creatorID, actor, nil, false)
	return id, err
}

// ImportTxAttempts is how many times an import transaction is tried on a
// serialization abort before it gives up with ErrSerializationRetry.
const ImportTxAttempts = createMaxAttempts

// RunImportTx runs fn in one SERIALIZABLE transaction of an import, opened
// like every other write of issues (the personal signals fn adds are
// published after the commit), and replays it on a class-40 abort. When
// the attempts run out the answer is ErrSerializationRetry: nothing was
// written and the same work may be tried again.
func RunImportTx(ctx context.Context, pool *pgxpool.Pool, op string, fn func(tx pgx.Tx) error) error {
	err := retrySerializable(ctx, pool, op, ImportTxAttempts, fn)
	if err != nil && isRetryableTxError(err) {
		return fmt.Errorf("%w: %s: %w", ErrSerializationRetry, op, err)
	}
	return err
}

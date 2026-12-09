package imports

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// The states of an import record (imports.state).
const (
	RecordRunning   = "running"
	RecordSucceeded = "succeeded"
	RecordPartial   = "partial"
	RecordFailed    = "failed"
)

// The values of the write options of a call (FR-009); the first of each is
// the default.
const (
	AtomicAll     = "all"
	AtomicPerNode = "per-node"
	DupCheckOff   = "off"
	DupCheckWarn  = "warn"
)

// AtomicModes returns the values of atomic the import accepts, the default
// first: all writes the whole manifest in one transaction, per-node unit by
// unit (INV-28). It needs no instance of the service: the surfaces build
// their schemas from it at registration.
func AtomicModes() []string { return []string{AtomicAll, AtomicPerNode} }

// DupCheckModes returns the values of dupCheck the import accepts, the
// default first.
func DupCheckModes() []string { return []string{DupCheckOff, DupCheckWarn} }

// CallOptions are the write options of a call: atomic, dupCheck and the
// kind of the items. A new transmission of the file compares them with the
// record's (import_options_conflict); a repeat by an used upload does not.
type CallOptions struct {
	Atomic   string
	DupCheck string
	Kind     string
}

// Record is the import record of a project and importId as the entry
// classifies a call against it.
type Record struct {
	ID         uuid.UUID
	ImportID   string
	State      string
	Sha256     [32]byte
	Options    CallOptions
	AcceptedAt time.Time
	// Project is the project of the record.
	Project uuid.UUID
	// PassNo is the number of the last pass of the record.
	PassNo int
}

// Branch is where a call goes after the record of its pair (R-6, INV-17,
// INV-18).
type Branch int

const (
	// BranchNewRecord — no record, or a failed one: the call is checked
	// and, if it passes, accepted as a new record.
	BranchNewRecord Branch = iota + 1
	// BranchDryRun — the dry run checks the whole file (or what is left of a
	// partial import) and answers valid or its findings; nothing is
	// written.
	BranchDryRun
	// BranchInProgress — another file of the importId is running:
	// import_in_progress with retryAfter.
	BranchInProgress
	// BranchRunning — the same file with the same options is running:
	// «in progress» or its outcome within the window (T023).
	BranchRunning
	// BranchIDConflict — the importId is taken by another file:
	// import_id_conflict.
	BranchIDConflict
	// BranchOptionsConflict — the same file with other options:
	// import_options_conflict.
	BranchOptionsConflict
	// BranchResult — the stored outcome of the record.
	BranchResult
	// BranchContinue — the continuation of a partial import with its stored
	// options.
	BranchContinue
	// BranchReport — the report of the failed record of a used upload.
	BranchReport
)

// ClassifyRecord decides a call with a file of sha256 sum, options opts and
// mode dryRun against rec, the record of its pair (nil: none). The sha256 is
// compared before the options; a dry run never writes, whatever the record.
func ClassifyRecord(rec *Record, sum [32]byte, opts CallOptions, dryRun bool) Branch {
	if rec == nil || rec.State == RecordFailed {
		if dryRun {
			return BranchDryRun
		}
		return BranchNewRecord
	}
	if rec.Sha256 != sum {
		if rec.State == RecordRunning {
			return BranchInProgress
		}
		return BranchIDConflict
	}
	if dryRun {
		return BranchDryRun
	}
	if rec.Options != opts {
		return BranchOptionsConflict
	}
	switch rec.State {
	case RecordRunning:
		return BranchRunning
	case RecordPartial:
		return BranchContinue
	}
	return BranchResult
}

// ClassifyUsed decides an ordinary call by a used upload against the record
// that used it, without comparing options (INV-32).
func ClassifyUsed(rec Record) Branch {
	switch rec.State {
	case RecordRunning:
		return BranchRunning
	case RecordPartial:
		return BranchContinue
	case RecordFailed:
		return BranchReport
	}
	return BranchResult
}

const recordColumns = `id, import_id, state, sha256, atomic, dup_check, call_kind, accepted_at, project_id, pass_no`

func scanRecord(row pgx.Row) (*Record, error) {
	var (
		r   Record
		sum []byte
	)
	err := row.Scan(&r.ID, &r.ImportID, &r.State, &sum, &r.Options.Atomic, &r.Options.DupCheck, &r.Options.Kind, &r.AcceptedAt, &r.Project, &r.PassNo)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading the import record: %w", err)
	}
	copy(r.Sha256[:], sum)
	return &r, nil
}

// LoadRecord reads the record of project and importId: the one holding the
// pair (running, succeeded, partial) when there is one, else the newest
// failed one; nil when the pair has none.
func LoadRecord(ctx context.Context, q interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}, project uuid.UUID, importID string) (*Record, error) {
	return scanRecord(q.QueryRow(ctx, `
SELECT `+recordColumns+` FROM imports
 WHERE project_id = $1 AND import_id = $2
 ORDER BY (state <> 'failed') DESC, accepted_at DESC
 LIMIT 1`, project, importID))
}

// LoadRecordByID reads the record id.
func LoadRecordByID(ctx context.Context, q interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}, id uuid.UUID) (*Record, error) {
	return scanRecord(q.QueryRow(ctx, `SELECT `+recordColumns+` FROM imports WHERE id = $1`, id))
}

// MaxRetryAfter and MinRetryAfter bound the retryAfter of an answer «in
// progress» (INV-19).
const (
	MinRetryAfter = time.Second
	MaxRetryAfter = 30 * time.Second
)

// RunningRetryAfter is the retryAfter of a call that meets a running record
// accepted at acceptedAt: the rest of its execution and lease, bounded to
// MinRetryAfter…MaxRetryAfter.
func RunningRetryAfter(acceptedAt, now time.Time) time.Duration {
	rest := acceptedAt.Add(ExecutionLimit + LeaseTerm).Sub(now)
	return min(max(retryAfter(rest), MinRetryAfter), MaxRetryAfter)
}

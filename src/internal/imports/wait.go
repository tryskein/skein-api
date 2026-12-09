package imports

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"skein-api/internal/issueops"
)

// ErrImportNotFound — a repeat by project and importId finds nothing the
// caller may be given: no record holding the importId, no report of a
// failed record within its term, no own attempt within its term
// (import_not_found, INV-25).
var ErrImportNotFound = errors.New("no import of this importId that the caller may see")

// errNoExecutor — Answer met an accepted record without an executor to run
// it: a defect of the wiring.
var errNoExecutor = errors.New("the import intake has no executor to run an accepted record")

// waitPoll is how often a waiting call reads a record executed elsewhere
// (another call, another replica).
var waitPoll = 250 * time.Millisecond

// awaitSeam, when set by a test, runs at the start of every round of a
// wait, before the record is read.
var awaitSeam func(record uuid.UUID)

// Answer runs a call with a file to its answer within the window of the
// call (INV-19): it admits and enters the call, executes an accepted record
// and waits for it, waits for a running one it met, and answers the
// outcome or «in progress» with retryAfter once the window ends.
//
// The slot of the call is given to the new record or report, or freed
// before the wait. The execution is not bound to ctx: a caller gone during
// the wait (ctx done) gets ctx's error, and the import runs on to its
// outcome, which a repeat finds.
func (e *Intake) Answer(ctx context.Context, call Call) (Outcome, error) {
	adm, err := e.admit(ctx, call)
	if err != nil {
		return Outcome{}, err
	}
	return e.AnswerAdmitted(ctx, adm, call)
}

// AdmitCall admits a call of user whose file is still to be read (a
// multipart REST call, INV-27): the admission comes before the file, so a
// refused admission (*ErrRateLimited, ErrAdmissionClosed after the stop)
// reads no byte of it. The entry then calls AnswerAdmitted with the file
// it read, or, when the file cannot be read, frees the admission with
// Admission.Release.
func (e *Intake) AdmitCall(ctx context.Context, user uuid.UUID) (Admission, error) {
	if !e.Executor.Admitting() {
		return Admission{}, ErrAdmissionClosed
	}
	return Admit(ctx, e.Pool, user)
}

// AnswerAdmitted is Answer of a call admitted by AdmitCall. The window of
// the call starts here, so an entry calls it once the request is read.
func (e *Intake) AnswerAdmitted(ctx context.Context, adm Admission, call Call) (Outcome, error) {
	window, cancel := windowContext(ctx, e.Clock, call.Window)
	defer cancel()
	out, err := e.enterIn(ctx, window, adm, call)
	if err != nil {
		return Outcome{}, err
	}
	switch out.Kind {
	case OutcomeAccepted:
		if e.Executor == nil {
			return Outcome{}, errNoExecutor
		}
		ex := e.Executor.Start(ctx, out)
		return e.await(ctx, window, out, nil, ex.Done())
	case OutcomeRunning:
		return e.await(ctx, window, out, nil, nil)
	}
	return out, nil
}

// Repeat is a repeat without a file, by project and importId.
type Repeat struct {
	UserID uuid.UUID
	// Project is the project handle of the call (alias, name or id).
	Project  string
	ImportID string
	// Window is the window of the call: W for MCP, ω for REST.
	Window time.Duration
}

// Again answers a repeat by project and importId (INV-25): the outcome of
// the record holding the importId — waited for within the window while it
// runs — to a caller who may create issues in the project; for a free
// importId the newer of the report of the last failed record (to such a
// caller) and the caller's own last attempt of the pair, each within its
// term; otherwise ErrImportNotFound. Attempts of others are never given. A
// repeat does not recheck anything of the graph: the outcome is stored.
// The project of the handle is resolved as every call resolves it; a
// project the caller does not see holds nothing the caller may be given
// either (ErrImportNotFound), and any other refusal of the handle is
// returned as it is.
//
// Every read of the repeat falls within its window (INV-19): a window that
// ends before a running record is met answers import_precheck_timeout; one
// that ends while a running record is awaited answers «in progress».
func (e *Intake) Again(ctx context.Context, r Repeat) (Outcome, error) {
	window, cancel := windowContext(ctx, e.Clock, r.Window)
	defer cancel()
	out, err := e.again(ctx, window, r)
	return out, e.inWindow(ctx, window, err)
}

// again is Again within window.
func (e *Intake) again(ctx, window context.Context, r Repeat) (Outcome, error) {
	windowRead(window, "again project")
	project, err := issueops.ResolveProjectHandle(window, e.Pool, e.Checker.Projects, r.Project, r.UserID)
	var hidden *issueops.ProjectNotFoundError
	if errors.As(err, &hidden) {
		return Outcome{}, ErrImportNotFound
	}
	if err != nil {
		return Outcome{}, err
	}
	windowRead(window, "again may create")
	creates, err := e.mayCreate(window, project)
	if err != nil {
		return Outcome{}, err
	}
	windowRead(window, "again record")
	rec, err := LoadRecord(window, e.Pool, project, r.ImportID)
	if err != nil {
		return Outcome{}, err
	}
	if rec != nil && rec.State != RecordFailed {
		// The importId is taken by a record: its outcome goes only to a
		// caller who may create issues in the project, and the caller's
		// own attempt with that importId is not the answer either — it
		// would tell a caller without the right that the importId is taken
		// (INV-30).
		if !creates {
			return Outcome{}, ErrImportNotFound
		}
		if rec.State == RecordRunning {
			return e.await(ctx, window, Outcome{RecordID: rec.ID, ImportID: rec.ImportID, Sha256: rec.Sha256}, rec, nil)
		}
		windowRead(window, "again stored")
		out, _, err := e.stored(window, *rec, OutcomeResult)
		return out, err
	}

	var (
		best   Outcome
		bestAt time.Time
	)
	if creates && rec != nil {
		// The pair is free: rec is its newest failed record.
		windowRead(window, "again failed report")
		id, at, found, err := liveFailedReport(window, e.Pool, rec.ID)
		if err != nil {
			return Outcome{}, err
		}
		if found {
			best, bestAt = Outcome{Kind: OutcomeReport, RecordID: rec.ID, SnapshotID: id, Sha256: rec.Sha256,
				ImportID: rec.ImportID}, at
		}
	}
	windowRead(window, "again own attempt")
	id, at, found, err := liveOwnAttempt(window, e.Pool, project, r.ImportID, r.UserID)
	if err != nil {
		return Outcome{}, err
	}
	if found && (best.Kind == 0 || at.After(bestAt)) {
		best = Outcome{Kind: OutcomeReport, AttemptID: id, ImportID: r.ImportID}
	}
	if best.Kind == 0 {
		return Outcome{}, ErrImportNotFound
	}
	return best, nil
}

// Link issues a fresh link to the outcome out (a result or a report) for
// reader (R-5): every answer carries a new one.
func (e *Intake) Link(ctx context.Context, out Outcome, reader Reader) (ResultToken, error) {
	if e.Results == nil {
		return ResultToken{}, errNoResults
	}
	return e.Results.Issue(ctx, ResultSource{SnapshotID: out.SnapshotID, AttemptID: out.AttemptID}, reader)
}

// await waits within window for the record of known to end and answers
// its outcome: the result, or the report of a failed record; «in progress»
// with retryAfter when the window ends first. A record whose lease has
// expired (or is gone) is ended by the wait itself, before the janitor
// (INV-20). done, when not nil, tells that the local execution ended.
//
// Every read of the wait falls within the window (INV-19): a read the end
// of the window cuts answers «in progress» by the last record read — rec,
// when the caller read it, else known, the outcome that met (AcceptedAt)
// or accepted the record. A caller gone (ctx done) gets ctx's error.
func (e *Intake) await(ctx, window context.Context, known Outcome, rec *Record, done <-chan struct{}) (Outcome, error) {
	running := func() Outcome {
		out := Outcome{Kind: OutcomeRunning, RecordID: known.RecordID, Sha256: known.Sha256, ImportID: known.ImportID,
			RetryAfter: known.RetryAfter}
		switch {
		case rec != nil:
			out.Sha256, out.ImportID = rec.Sha256, rec.ImportID
			out.RetryAfter = RunningRetryAfter(rec.AcceptedAt, e.Clock.Now())
		case !known.AcceptedAt.IsZero():
			// A record met running, not read again: its age stands.
			out.RetryAfter = RunningRetryAfter(known.AcceptedAt, e.Clock.Now())
		case out.RetryAfter <= 0:
			// Accepted by this call: the record is as young as it gets.
			now := e.Clock.Now()
			out.RetryAfter = RunningRetryAfter(now, now)
		}
		return out
	}
	// cut answers an error of a read: the caller's own end, «in progress»
	// when the window ended, or the error.
	cut := func(err error) (Outcome, error) {
		if ctx.Err() != nil {
			return Outcome{}, ctx.Err()
		}
		if window.Err() != nil {
			return running(), nil
		}
		return Outcome{}, err
	}
	for {
		if awaitSeam != nil {
			awaitSeam(known.RecordID)
		}
		windowRead(window, "await record")
		read, err := LoadRecordByID(window, e.Pool, known.RecordID)
		if err != nil {
			return cut(err)
		}
		if read == nil {
			return Outcome{}, fmt.Errorf("import record %s is gone while it is awaited", known.RecordID)
		}
		rec = read
		if rec.State != RecordRunning {
			kind := OutcomeResult
			if rec.State == RecordFailed {
				kind = OutcomeReport
			}
			windowRead(window, "await stored")
			out, _, err := e.stored(window, *rec, kind)
			if err != nil {
				return cut(err)
			}
			return out, nil
		}
		windowRead(window, "await lease")
		lost, err := leaseLost(window, e.Pool, rec.ID)
		if err != nil {
			return cut(err)
		}
		if lost {
			windowRead(window, "await terminalize")
			if _, err := Terminalize(window, e.Pool, rec.ID,
				TerminalizeBy{Errors: []Diagnostic{DiagExecutorLost()}}); err != nil {
				return cut(err)
			}
			continue
		}
		poll := time.NewTimer(waitPoll)
		select {
		case <-window.Done():
			poll.Stop()
			if err := ctx.Err(); err != nil {
				return Outcome{}, err
			}
			return running(), nil
		case <-done:
			poll.Stop()
			// Read the record at once; a closed channel is not waited on
			// again.
			done = nil
		case <-poll.C:
		}
	}
}

// leaseLost tells, by the database clock, that the lease of a running
// record has expired or is gone.
func leaseLost(ctx context.Context, q interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}, record uuid.UUID) (bool, error) {
	var lost bool
	if err := q.QueryRow(ctx, `
SELECT NOT EXISTS (SELECT 1 FROM import_leases WHERE import_record_id = $1 AND expires_at > clock_timestamp())`,
		record).Scan(&lost); err != nil {
		return false, fmt.Errorf("reading the lease of the import: %w", err)
	}
	return lost, nil
}

// reportLife is how old a report may be and still be given: its term less
// the least remainder (INV-25).
func reportLife() float64 { return (ReportAvailable - MinReportRemainder).Seconds() }

// liveFailedReport is the newest snapshot of the failed record, when it is
// still within its term.
func liveFailedReport(ctx context.Context, q interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}, record uuid.UUID) (uuid.UUID, time.Time, bool, error) {
	var (
		id uuid.UUID
		at time.Time
	)
	err := q.QueryRow(ctx, `
SELECT id, created_at FROM import_result_snapshots
 WHERE import_record_id = $1 AND created_at > now() - make_interval(secs => $2)
 ORDER BY pass_no DESC, created_at DESC LIMIT 1`, record, reportLife()).Scan(&id, &at)
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, time.Time{}, false, nil
	}
	if err != nil {
		return uuid.Nil, time.Time{}, false, fmt.Errorf("reading the report of the failed import: %w", err)
	}
	return id, at, true, nil
}

// liveOwnAttempt is the caller's newest attempt of the pair, when it is
// still within its term.
func liveOwnAttempt(ctx context.Context, q interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}, project uuid.UUID, importID string, user uuid.UUID) (uuid.UUID, time.Time, bool, error) {
	var (
		id uuid.UUID
		at time.Time
	)
	err := q.QueryRow(ctx, `
SELECT id, created_at FROM import_attempts
 WHERE project_id = $1 AND import_id = $2 AND created_by = $3 AND created_at > now() - make_interval(secs => $4)
 ORDER BY created_at DESC LIMIT 1`, project, importID, user, reportLife()).Scan(&id, &at)
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, time.Time{}, false, nil
	}
	if err != nil {
		return uuid.Nil, time.Time{}, false, fmt.Errorf("reading the attempts of the import: %w", err)
	}
	return id, at, true, nil
}

package imports

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"skein-api/internal/attachments"
	"skein-api/internal/auth"
	"skein-api/internal/authz"
	"skein-api/internal/errcode"
	"skein-api/internal/issueops"
)

// Refusals of the entry that store no report. The refusals of the upload
// and of its pin are those of Pin (ErrUploadNotFound, ErrUploadMissing,
// ErrUploadSnapshotGone, ErrPinTimeout, …).
var (
	// ErrDryRunRequiresFile — a dry run addressed by project and importId
	// without a file (dry_run_requires_file).
	ErrDryRunRequiresFile = errors.New("a dry run needs the file: pass the upload or the file itself")
	// ErrNoFile — Enter was called without a file; a repeat without a file
	// is not an entry call.
	ErrNoFile = errors.New("an import call with a file names exactly one of an upload and the bytes")
	// ErrUploadProjectMismatch — path (a): the project of the manifest is
	// not the project of the issue of the attachment
	// (upload_project_mismatch).
	ErrUploadProjectMismatch = errors.New("the project of the manifest is not the project of the issue the file is attached to")
	// ErrProjectMismatch — path (b): the project of the manifest is not the
	// project of the upload (project_mismatch).
	ErrProjectMismatch = errors.New("the project of the manifest is not the project of the upload")
	// ErrPrecheckTimeout — the precheck did not finish within the window
	// (import_precheck_timeout); nothing was accepted.
	ErrPrecheckTimeout = errors.New("the precheck of the import did not finish within the response window")
)

// ErrInProgress — another file of the importId is running
// (import_in_progress); RetryAfter is 1…30 s.
type ErrInProgress struct {
	RecordID   uuid.UUID
	RetryAfter time.Duration
}

func (e *ErrInProgress) Error() string {
	return fmt.Sprintf("another file of this importId is being imported; retry after %s", e.RetryAfter)
}

// AttemptReportTerm is how long the row of an attempt and its report are
// held: available ReportAvailable from creation, removed by the sweep
// within one hour more (INV-25).
const AttemptReportTerm = ReportAvailable + time.Hour

// entryTries bounds the reclassifications of a call that lost the
// acceptance of its pair, or of its upload, to a concurrent call.
const entryTries = 3

// precheckSeam, when set by a test, runs before the precheck with the
// window of the call.
var precheckSeam func(window context.Context)

// errReclassify — the call lost its pair or its upload to a concurrent
// acceptance and is classified again.
var errReclassify = errors.New("reclassify the import call")

// Intake is the entry of an import call with a file (R-6, INV-17, INV-18,
// INV-19, INV-25, INV-32, FR-009). Build one at startup.
type Intake struct {
	Pool    *pgxpool.Pool
	Pinner  *Pinner
	Checker DBChecker
	Quota   Quota
	Clock   Clock
	// Executor runs the records the intake accepts; once it stops, the
	// intake admits no call (ErrAdmissionClosed). nil: always admitting,
	// and Answer cannot run an accepted record.
	Executor *Executor
	// Results issues the links of the outcomes (Link).
	Results *Results
}

// Call is one import call with a file: exactly one of UploadID (the upload
// of either path) and Bytes (a file sent with the call).
type Call struct {
	UserID         uuid.UUID
	UploadID       uuid.UUID
	Bytes          []byte
	DryRun         bool
	ExpectedSha256 *[32]byte
	Options        CallOptions
	// AssignByDefault is the caller's «assign my issues to me» default
	// (CaptureAuthority).
	AssignByDefault bool
	// Window is the window of the call: W for MCP, ω for REST.
	Window time.Duration
	// Actor confirms the pending attachment of path (a).
	Actor attachments.Actor

	// seen holds, for the classifications of one call, the pass of each
	// partial record the call met first: the call continues only that
	// pass (INV-17, INV-32).
	seen *seenPasses
	// sized tells that the size of the call's file was observed: once per
	// call over its classifications.
	sized *bool
	// pinTimed tells that the pin phase of the call was observed: once per
	// call, though a classification lost to a concurrent call reads or
	// pins its upload again.
	pinTimed *bool
}

// observeSize observes the size of the call's file before it is parsed,
// once per call over its classifications and its paths.
func (c Call) observeSize(data []byte) {
	if c.sized != nil && !*c.sized {
		*c.sized = true
		importManifestBytes.Observe(float64(len(data)))
	}
}

// observePin observes the pin phase of the call from start, once per call
// over its classifications: the first one.
func (c Call) observePin(start time.Time) {
	if c.pinTimed == nil || !*c.pinTimed {
		if c.pinTimed != nil {
			*c.pinTimed = true
		}
		observePhase(phasePin, start)
	}
}

// seenPasses is the pass of each partial record a call met first, kept
// over the classifications of the call.
type seenPasses map[uuid.UUID]int

// OutcomeKind is the answer of an entry call.
type OutcomeKind int

const (
	// OutcomeAccepted — a new record runs: the call executes it.
	OutcomeAccepted OutcomeKind = iota + 1
	// OutcomeValid — a dry run found nothing; its report is AttemptID.
	OutcomeValid
	// OutcomeRejected — the call was refused with a report: AttemptID and
	// Code (import_rejected, sha256_mismatch, import_id_conflict,
	// import_options_conflict, or the refusal of the project).
	OutcomeRejected
	// OutcomeRunning — the record RecordID runs: «in progress» or its
	// outcome within the window (T023).
	OutcomeRunning
	// OutcomeResult — the stored outcome of RecordID: SnapshotID.
	OutcomeResult
	// OutcomeReport — an existing report: the last snapshot of a failed
	// record (SnapshotID) or an attempt of the upload (AttemptID).
	OutcomeReport
)

// Outcome is the answer of Enter.
type Outcome struct {
	Kind       OutcomeKind
	Code       string
	RecordID   uuid.UUID
	AttemptID  uuid.UUID
	SnapshotID uuid.UUID
	// Accepted: what the executor needs.
	ExecutorToken uuid.UUID
	// LeaseUntil is the expiry of the executor's lease the acceptance wrote.
	LeaseUntil time.Time
	// Atomic is the write mode of the accepted record, and PassNo the pass
	// the acceptance opened: 1, or the next pass of a continuation.
	Atomic string
	PassNo int
	// sinceAccepted is the time since the acceptance by the monotonic clock
	// of the intake, from a reading taken before the record was written —
	// not later than accepted_at — so E of the execution is never counted
	// from a later moment than the cap of its lease and the janitor count
	// it. nil outside an acceptance.
	sinceAccepted func() time.Duration
	// Running: the importId of the record and when to repeat (1…30 s).
	ImportID   string
	RetryAfter time.Duration
	// AcceptedAt is when a running record met by the call was accepted:
	// the wait answers «in progress» by it when the window ends before it
	// reads the record again. Zero for a record accepted by the call.
	AcceptedAt time.Time
	Manifest   *Manifest
	Precheck   Precheck
	Authority  Authority
	Sha256     [32]byte
	// Rejected and valid: the findings of the report.
	ErrorCount int
	ErrorCodes map[string]int
}

// Run admits a call with a file of call.UserID and enters it: an admission
// refused (*ErrRateLimited) reads no byte of the file. A dry run without a
// file is refused first, before the admission: it carries no file to count.
// Once the executor stops, every call is refused with ErrAdmissionClosed
// before the admission, so it takes no slot and no count. Run neither
// executes an accepted record nor waits for a running one: Answer does.
func (e *Intake) Run(ctx context.Context, call Call) (Outcome, error) {
	adm, err := e.admit(ctx, call)
	if err != nil {
		return Outcome{}, err
	}
	return e.Enter(ctx, adm, call)
}

// admit refuses a dry run without a file, a call that names no upload (the
// all-zero id names none) and a call after the stop, then admits the call:
// a call that cannot be served takes no admission.
func (e *Intake) admit(ctx context.Context, call Call) (Admission, error) {
	if call.UploadID == uuid.Nil && call.Bytes == nil {
		if call.DryRun {
			return Admission{}, ErrDryRunRequiresFile
		}
		return Admission{}, ErrUploadNotFound
	}
	if !e.Executor.Admitting() {
		return Admission{}, ErrAdmissionClosed
	}
	return Admit(ctx, e.Pool, call.UserID)
}

// Enter runs an admitted call: the state of its upload, its file, the
// record of its pair, the precheck within the window, the quota of the
// snapshot and the acceptance. The admission's slot goes to the new record
// or to the new report of the call, and is freed by every other answer
// before Enter returns.
func (e *Intake) Enter(ctx context.Context, adm Admission, call Call) (Outcome, error) {
	window, cancel := windowContext(ctx, e.Clock, call.Window)
	defer cancel()
	return e.enterIn(ctx, window, adm, call)
}

// enterIn is Enter within the window of the call.
func (e *Intake) enterIn(ctx, window context.Context, adm Admission, call Call) (out Outcome, err error) {
	given := false
	defer func() {
		if given {
			return
		}
		// The slot is freed within a budget of its own; the answer waits
		// for it only while the window lasts (INV-19).
		released := make(chan struct{})
		go func() {
			defer close(released)
			rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			if rerr := adm.Release(rctx, e.Pool); rerr != nil {
				slog.WarnContext(ctx, "import call left its report slot to the sweep", "error", rerr.Error())
			}
		}()
		select {
		case <-released:
		case <-window.Done():
		}
	}()
	if (call.UploadID == uuid.Nil) == (call.Bytes == nil) {
		if call.DryRun && call.UploadID == uuid.Nil {
			return Outcome{}, ErrDryRunRequiresFile
		}
		return Outcome{}, ErrNoFile
	}
	call.seen = &seenPasses{}
	call.sized = new(bool)
	call.pinTimed = new(bool)
	for range entryTries {
		out, given, err = e.enter(ctx, window, adm, call)
		if !errors.Is(err, errReclassify) {
			return out, err
		}
	}
	return Outcome{}, fmt.Errorf("the import call lost its pair %d times to concurrent calls", entryTries)
}

// enter is one classification of the call; given tells that the slot went
// to a record or a report.
func (e *Intake) enter(ctx, window context.Context, adm Admission, call Call) (Outcome, bool, error) {
	var (
		data []byte
		sum  [32]byte
		up   *Upload
	)
	if call.Bytes != nil {
		data, sum = call.Bytes, sha256.Sum256(call.Bytes)
		if call.ExpectedSha256 != nil && *call.ExpectedSha256 != sum {
			return e.reject(ctx, window, adm, attemptOf(nil, nil, nil, sum, call), errcode.Sha256Mismatch.String(),
				[]Diagnostic{{Code: errcode.Sha256Mismatch.String(), Path: "expectedSha256",
					Reason: "the sha256 of the file is not expectedSha256"}})
		}
	} else {
		found, err := FindUpload(ctx, e.Pool, call.UploadID, call.UserID)
		if err != nil {
			return Outcome{}, false, err
		}
		// INV-7: the caller's key must reach the project of the upload
		// before its file is read or pinned; one outside its scope is as
		// unknown as an upload of another user.
		if err := e.uploadInScope(window, found); err != nil {
			return Outcome{}, false, e.inWindow(ctx, window, err)
		}
		up = &found
		read := time.Now()
		if call.DryRun {
			data, sum, err = e.dryRunBytes(window, found, call.ExpectedSha256)
			call.observePin(read)
		} else {
			var (
				out    Outcome
				done   bool
				record *uuid.UUID
			)
			data, sum, record, out, done, err = e.pinned(ctx, window, found, call)
			if record != nil {
				// The upload is used: the pin phase goes on to the read
				// of its copy, when the record continues.
				return e.used(ctx, window, adm, call, found, *record, nil, read)
			}
			call.observePin(read)
			if done {
				return out, false, err
			}
		}
		if pinnedSeam != nil && err == nil {
			pinnedSeam(found.ID)
		}
		if err == nil && !call.DryRun {
			// The upload was read while it was still pinned, and another
			// call by it may have been accepted since: a call by a used
			// upload is a repeat of the record the upload became, whatever
			// the record of the pair named in the file is now, and its
			// parameters are not compared (INV-32). A dry run only checks
			// the file (it reads no outcome).
			windowRead(window, "used by")
			by, uerr := usedBy(window, e.Pool, found.ID)
			if uerr != nil {
				return Outcome{}, false, e.inWindow(ctx, window, uerr)
			}
			if by != nil {
				return e.used(ctx, window, adm, call, found, *by, data, time.Time{})
			}
		}
		switch {
		case errors.Is(err, ErrSha256Mismatch):
			owner := found.ProjectID
			return e.reject(ctx, window, adm, attemptOf(nil, &owner, &found.ID, sum, call), errcode.Sha256Mismatch.String(),
				[]Diagnostic{{Code: errcode.Sha256Mismatch.String(), Path: "expectedSha256",
					Reason: "the sha256 of the file is not expectedSha256"}})
		case err != nil:
			return Outcome{}, false, err
		}
	}

	call.observeSize(data)
	var uploadID, owner *uuid.UUID
	if up != nil {
		uploadID, owner = &up.ID, &up.ProjectID
	}
	// The findings of the parse do not stop the check: the graph and the
	// database checks read what the parse left valid, and one report
	// carries every defect (SC-002). A file that is not a manifest at all,
	// or names no importId or project, has only the findings of the parse
	// and no key (INV-25); so has a file refused for the count of its items
	// or edges, whose report names its importId.
	m, parsed := Parse(data)
	if m == nil || m.Unchecked || m.ImportID == "" || m.Project == "" {
		row := attemptOf(nil, owner, uploadID, sum, call)
		row.manifest = m
		return e.reject(ctx, window, adm, row, errcode.ImportRejected.String(), parsed)
	}
	windowRead(window, "project")
	project, err := issueops.ResolveProjectHandle(window, e.Pool, e.Checker.Projects, m.Project, call.UserID)
	if err != nil {
		// The file names no project the caller reaches: the attempt has
		// no key (INV-25). A failure to read the projects is a failure of
		// the server, not a finding of the file: no attempt is stored.
		// The read is within the window of the call (INV-19).
		f := issueops.ProjectFailure(err)
		if f.Code == issueops.ErrCodeInternalError || window.Err() != nil {
			return Outcome{}, false, e.inWindow(ctx, window, fmt.Errorf("resolving the project of the manifest: %w", err))
		}
		row := attemptOf(nil, owner, uploadID, sum, call)
		row.manifest = m
		// The finding goes at the place of the member "project" in the
		// file, among the findings of the parse (INV-22); those are
		// placed already and are not placed again.
		found := []Diagnostic{{Code: f.Code, Path: "project", Reason: f.Message}}
		m.place(found)
		findings := append(parsed, found...)
		SortDiagnostics(findings)
		return e.reject(ctx, window, adm, row, f.Code, findings)
	}
	if up != nil && project != up.ProjectID {
		if up.Kind == UploadKindAttachment {
			return Outcome{}, false, ErrUploadProjectMismatch
		}
		return Outcome{}, false, ErrProjectMismatch
	}
	if owner == nil {
		owner = &project
	}

	// The binding of the upload and the record of the pair are read in one
	// snapshot, within the window: an upload another call by it has used
	// since the check above answers as a repeat of its own record, before
	// the record of the pair is classified (INV-32).
	var (
		rec     *Record
		boundTo *uuid.UUID
	)
	if pairSeam != nil && up != nil {
		pairSeam(up.ID)
	}
	windowRead(window, "pair")
	if err := pgx.BeginTxFunc(window, e.Pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly},
		func(tx pgx.Tx) error {
			if up != nil && !call.DryRun {
				by, err := usedBy(window, tx, up.ID)
				if err != nil || by != nil {
					boundTo = by
					return err
				}
			}
			var err error
			rec, err = LoadRecord(window, tx, project, m.ImportID)
			return err
		}); err != nil {
		return Outcome{}, false, e.inWindow(ctx, window, err)
	}
	if boundTo != nil {
		return e.used(ctx, window, adm, call, *up, *boundTo, data, time.Time{})
	}
	keyed := func() attemptRow {
		row := attemptOf(&project, owner, uploadID, sum, call)
		row.manifest = m
		return row
	}
	branch := ClassifyRecord(rec, sum, call.Options, call.DryRun)
	if branch != BranchNewRecord && branch != BranchDryRun {
		// Every answer about the record of the pair is given only to a
		// caller who may create issues in the project, as a repeat without
		// a file gives it (INV-30); a new record and a dry run are checked
		// by the precheck.
		ok, err := e.mayCreate(window, project)
		if err != nil {
			return Outcome{}, false, e.inWindow(ctx, window, err)
		}
		if !ok {
			return Outcome{}, false, ErrImportNotFound
		}
	}
	switch branch {
	case BranchInProgress:
		return Outcome{}, false, &ErrInProgress{RecordID: rec.ID, RetryAfter: RunningRetryAfter(rec.AcceptedAt, e.Clock.Now())}
	case BranchIDConflict:
		return e.reject(ctx, window, adm, keyed(), errcode.ImportIDConflict.String(), []Diagnostic{{
			Code: errcode.ImportIDConflict.String(), Path: "importId",
			Reason: "the importId is taken by an import of another file"}})
	case BranchOptionsConflict:
		return e.reject(ctx, window, adm, keyed(), errcode.ImportOptionsConflict.String(), []Diagnostic{{
			Code: errcode.ImportOptionsConflict.String(), Path: "importId",
			Reason: "the same file was imported with other atomic, dupCheck or kind"}})
	case BranchRunning:
		return Outcome{Kind: OutcomeRunning, RecordID: rec.ID, Sha256: sum, ImportID: rec.ImportID,
			AcceptedAt: rec.AcceptedAt}, false, nil
	case BranchResult:
		return e.storedIn(ctx, window, *rec, OutcomeResult)
	case BranchContinue:
		return e.continueFile(ctx, window, adm, call, up, *rec, data)
	}

	// A dry run of the file of a partial record checks what is left to
	// write (FR-009, INV-32).
	opts := CheckOptions{UserID: call.UserID, ProjectID: project,
		PerNode: call.Options.Atomic == AtomicPerNode, DupCheck: call.Options.DupCheck == DupCheckWarn}
	if branch == BranchDryRun && rec != nil && rec.State == RecordPartial && rec.Sha256 == sum {
		windowRead(window, "progress")
		pg, err := LoadProgress(window, e.Pool, rec.ID)
		if err != nil {
			return Outcome{}, false, e.inWindow(ctx, window, err)
		}
		opts.Progress, opts.PerNode = pg, true
	}
	if precheckSeam != nil {
		precheckSeam(window)
	}
	checked := time.Now()
	pre, f := e.Checker.Check(window, m, opts)
	observePhase(phasePrecheck, checked)
	if f != nil {
		if f.Code == errcode.ImportPrecheckTimeout.String() {
			return Outcome{}, false, fmt.Errorf("%w: %w", ErrPrecheckTimeout, f)
		}
		return Outcome{}, false, f
	}
	if len(parsed) > 0 {
		pre.Diagnostics = append(append([]Diagnostic{}, parsed...), pre.Diagnostics...)
		SortDiagnostics(pre.Diagnostics)
	}
	if call.DryRun && opts.Progress != nil && len(pre.Diagnostics) == 0 {
		// The units left meet the live state their write would meet.
		windowRead(window, "remaining units")
		more, err := e.remainingUnitFindings(window, m, pre, opts.Progress, project)
		if err != nil {
			return Outcome{}, false, e.inWindow(ctx, window, err)
		}
		pre.Diagnostics = more
	}
	if call.DryRun {
		row := keyed()
		if opts.Progress != nil {
			row.manifest = Remaining(m, opts.Progress)
		}
		row.state = "dry_run"
		row.warnings = pre.Warnings
		if len(pre.Diagnostics) > 0 {
			return e.reject(ctx, window, adm, row, errcode.ImportRejected.String(), pre.Diagnostics)
		}
		id, err := e.storeAttempt(ctx, window, adm, row, nil)
		if err != nil {
			return Outcome{}, false, err
		}
		return Outcome{Kind: OutcomeValid, AttemptID: id, Sha256: sum, Manifest: m, Precheck: pre}, true, nil
	}
	if len(pre.Diagnostics) > 0 {
		row := keyed()
		row.warnings = pre.Warnings
		return e.reject(ctx, window, adm, row, errcode.ImportRejected.String(), pre.Diagnostics)
	}
	return e.accept(ctx, window, adm, call, up, m, pre, sum, len(data))
}

// pinned reads the file of an ordinary call by its upload: it pins a
// waiting upload or reads the pinned copy. record is set for a used
// upload: the call goes to the record it became. done is set when the
// upload itself answers the call: a pinned one whose copy is gone gives the
// report of its attempt, if any.
func (e *Intake) pinned(ctx, window context.Context, up Upload, call Call) ([]byte, [32]byte, *uuid.UUID, Outcome, bool, error) {
	pin, err := e.Pinner.Pin(window, up.ID, call.UserID, call.ExpectedSha256, call.Actor)
	switch {
	case errors.Is(err, ErrUploadSnapshotGone):
		id, found, aerr := lastAttemptOfUpload(ctx, e.Pool, up.ID)
		if aerr != nil {
			return nil, [32]byte{}, nil, Outcome{}, true, aerr
		}
		if found {
			return nil, [32]byte{}, nil, Outcome{Kind: OutcomeReport, AttemptID: id}, true, nil
		}
		return nil, [32]byte{}, nil, Outcome{}, true, err
	case err != nil:
		return nil, pin.SHA256, nil, Outcome{}, false, err
	}
	if pin.Used {
		windowRead(window, "upload record")
		recordID, rerr := uploadRecord(window, e.Pool, up.ID)
		if rerr != nil {
			return nil, [32]byte{}, nil, Outcome{}, true, e.inWindow(ctx, window, rerr)
		}
		return nil, [32]byte{}, &recordID, Outcome{}, false, nil
	}
	return pin.Bytes, pin.SHA256, nil, Outcome{}, false, nil
}

// used answers an ordinary call by the upload up, which became the record
// recordID, to a caller who may still create issues in the project of the
// record (INV-30); ErrImportNotFound to any other. Whatever the parameters
// of the call (INV-32): a running record is «in progress», a failed one
// gives its report, a partial one is continued with its own parameters
// while the bytes of the upload are there (data, or its pinned copy) and
// gives its stored outcome once they are gone, any other gives its stored
// outcome.
//
// pinStart, when set, is the start of the pin phase of the call, not
// observed yet: it ends after the read of the copy of the upload when the
// record continues, and here otherwise.
func (e *Intake) used(ctx, window context.Context, adm Admission, call Call, up Upload, recordID uuid.UUID,
	data []byte, pinStart time.Time) (Outcome, bool, error) {
	observePin := func() {
		if !pinStart.IsZero() {
			call.observePin(pinStart)
			pinStart = time.Time{}
		}
	}
	// A phase cut short by an error is observed too.
	defer observePin()
	windowRead(window, "by used upload")
	rec, err := LoadRecordByID(window, e.Pool, recordID)
	if err != nil || rec == nil {
		return Outcome{}, false, e.inWindow(ctx, window, errors.Join(err, ErrUploadNotFound))
	}
	ok, err := e.mayCreate(window, rec.Project)
	if err != nil {
		return Outcome{}, false, e.inWindow(ctx, window, err)
	}
	if !ok {
		return Outcome{}, false, ErrImportNotFound
	}
	branch := ClassifyUsed(*rec)
	if branch != BranchContinue || data != nil {
		observePin()
	}
	switch branch {
	case BranchRunning:
		return Outcome{Kind: OutcomeRunning, RecordID: rec.ID, Sha256: rec.Sha256, ImportID: rec.ImportID,
			AcceptedAt: rec.AcceptedAt}, false, nil
	case BranchReport:
		return e.storedIn(ctx, window, *rec, OutcomeReport)
	case BranchContinue:
		if data == nil {
			data, err = e.uploadCopy(window, up)
			observePin()
			if errors.Is(err, ErrUploadSnapshotGone) {
				return e.storedIn(ctx, window, *rec, OutcomeResult)
			}
			if err != nil {
				return Outcome{}, false, e.inWindow(ctx, window, err)
			}
		}
		return e.continueFile(ctx, window, adm, call, &up, *rec, data)
	}
	return e.storedIn(ctx, window, *rec, OutcomeResult)
}

// mayCreate tells whether the caller of ctx may create issues in project
// now: the right to be given the outcome of a record there (INV-30). The
// authority of a call by a key is the user's relation narrowed by the
// grant of the key, so the key must grant writes as well, as it must for
// the writes of the import (Authority.Recheck).
func (e *Intake) mayCreate(ctx context.Context, project uuid.UUID) (bool, error) {
	windowRead(ctx, "may create")
	if keyID, ok := auth.APIKeyIDFrom(ctx); ok && keyID != uuid.Nil {
		grant, ok := auth.KeyGrantFrom(ctx)
		if !ok || !authz.KeyMeets(grant, authz.KeyRequirement{Right: authz.KeyRightWrite}) {
			return false, nil
		}
	}
	if _, err := authz.Can(ctx, e.Pool, authz.FromContext(ctx), authz.ActionWrite, project); err != nil {
		if errors.Is(err, authz.ErrNotVisible) || errors.Is(err, authz.ErrForbidden) {
			return false, nil
		}
		return false, fmt.Errorf("checking the right to create issues in project %s: %w", project, err)
	}
	return true, nil
}

// uploadInScope refuses with ErrUploadNotFound an upload whose project the
// scope of the request does not reach (a key limited to other projects):
// nothing of the upload is read or changed for such a call.
func (e *Intake) uploadInScope(ctx context.Context, up Upload) error {
	windowRead(ctx, "upload in scope")
	if _, err := authz.ProjectAccess(ctx, e.Pool, authz.FromContext(ctx), up.ProjectID); err != nil {
		if errors.Is(err, authz.ErrNotVisible) {
			return ErrUploadNotFound
		}
		return fmt.Errorf("checking the scope of the call for the project of upload %s: %w", up.ID, err)
	}
	return nil
}

// dryRunBytes reads the file a dry run checks without pinning it: the
// uploaded object of a waiting upload, the copy of a pinned or used one.
func (e *Intake) dryRunBytes(window context.Context, up Upload, expected *[32]byte) ([]byte, [32]byte, error) {
	var (
		data []byte
		err  error
	)
	switch up.State {
	case "waiting":
		if up.Kind == UploadKindAttachment && up.AttachmentID == nil {
			return nil, [32]byte{}, ErrUploadMissing
		}
		data, err = e.Pinner.IO.GetObjectExact(window, up.UploadKey, up.SizeBytes)
		switch {
		case errors.Is(err, attachments.ErrObjectNotFound):
			return nil, [32]byte{}, ErrUploadMissing
		case errors.Is(err, attachments.ErrObjectSizeMismatch):
			return nil, [32]byte{}, err
		case err != nil:
			return nil, [32]byte{}, callError(window, fmt.Errorf("%w: %w", ErrPinStorage, err))
		}
	case "pinned", "used":
		data, err = e.Pinner.ReadPinned(window, Pinned{SHA256: up.SnapshotSHA256, Key: up.SnapshotKey, Size: up.SizeBytes})
		if err != nil {
			return nil, [32]byte{}, err
		}
	default:
		return nil, [32]byte{}, ErrUploadMissing
	}
	sum := sha256.Sum256(data)
	if expected != nil && *expected != sum {
		return nil, sum, ErrSha256Mismatch
	}
	return data, sum, nil
}

// stored answers a call with the last snapshot of rec.
func (e *Intake) stored(ctx context.Context, rec Record, kind OutcomeKind) (Outcome, bool, error) {
	id, found, err := LastSnapshot(ctx, e.Pool, rec.ID)
	if err != nil {
		return Outcome{}, false, err
	}
	if !found {
		// Terminalization records the snapshot with the state; a terminal
		// record without one has lost it.
		return Outcome{}, false, fmt.Errorf("import record %s in state %s has no snapshot", rec.ID, rec.State)
	}
	return Outcome{Kind: kind, RecordID: rec.ID, SnapshotID: id, Sha256: rec.Sha256, ImportID: rec.ImportID}, false, nil
}

// storedIn is stored read by a call within its window: the end of the
// window ends the read, and the call answers import_precheck_timeout
// (INV-19).
func (e *Intake) storedIn(ctx, window context.Context, rec Record, kind OutcomeKind) (Outcome, bool, error) {
	windowRead(window, "stored")
	out, given, err := e.stored(window, rec, kind)
	return out, given, e.inWindow(ctx, window, err)
}

// accept accepts the call as a new record, in one transaction with the
// identity and defaults of the call (CaptureAuthority), the reservation of
// the snapshot's quota, the upload turned used and the slot given to the
// record. A concurrent acceptance of the pair or of the upload sends the
// call to its classification again.
func (e *Intake) accept(ctx, window context.Context, adm Admission, call Call, up *Upload, m *Manifest, pre Precheck,
	sum [32]byte, size int) (Outcome, bool, error) {
	out := Outcome{Kind: OutcomeAccepted, Manifest: m, Precheck: pre, Sha256: sum, ImportID: m.ImportID,
		Atomic: call.Options.Atomic, PassNo: 1}
	err := e.windowTx(ctx, window, func(ctx context.Context, tx pgx.Tx) error {
		auth, err := CaptureAuthority(ctx, tx, CallInput{ProjectID: pre.ProjectID, RootParentID: m.RootParentID,
			Kind: call.Options.Kind, AssignByDefault: call.AssignByDefault})
		if err != nil {
			return err
		}
		defaults, err := auth.DefaultsJSON()
		if err != nil {
			return err
		}
		var keyID *uuid.UUID
		if auth.APIKeyID != uuid.Nil {
			keyID = &auth.APIKeyID
		}
		token := uuid.Must(uuid.NewRandom())
		// One start of E for the executor, the cap of its lease and the
		// janitor: the monotonic clock is read before the statement that
		// writes accepted_at (by the clock of that statement), so the time
		// the statement and the commit of the acceptance take counts in E,
		// and no move of the wall clock does.
		clock, mark := e.Clock, e.Clock.Elapsed()
		err = tx.QueryRow(ctx, `
INSERT INTO imports (project_id, import_id, sha256, atomic, dup_check, call_kind, state, created_by,
                     api_key_id, actor_session_id, defaults, executor_token, accepted_at)
VALUES ($1, $2, $3, $4, $5, $6, 'running', $7, $8, $9, $10, $11, clock_timestamp())
ON CONFLICT (project_id, import_id) WHERE state IN ('running', 'succeeded', 'partial') DO NOTHING
RETURNING id`, pre.ProjectID, m.ImportID, sum[:], call.Options.Atomic, call.Options.DupCheck, call.Options.Kind,
			auth.UserID, keyID, auth.SessionID, defaults, token).Scan(&out.RecordID)
		if acceptedSeam != nil && err == nil {
			acceptedSeam(out.RecordID)
		}
		out.sinceAccepted = func() time.Duration { return clock.Elapsed() - mark }
		if errors.Is(err, pgx.ErrNoRows) {
			return errReclassify
		}
		if err != nil {
			return fmt.Errorf("accepting the import: %w", err)
		}
		if err := writePlan(ctx, tx, out.RecordID, m, pre.Warnings); err != nil {
			return err
		}
		if out.LeaseUntil, err = startLease(ctx, tx, out.RecordID, token); err != nil {
			return err
		}
		if err := e.Quota.Reserve(ctx, tx, pre.ProjectID, out.RecordID, 1, max(int64(size), 1), call.UserID); err != nil {
			return err
		}
		if up != nil {
			tag, err := tx.Exec(ctx, `
UPDATE import_uploads SET state = 'used', import_record_id = $2
 WHERE id = $1 AND state = 'pinned' AND project_id = $3`, up.ID, out.RecordID, pre.ProjectID)
			if err != nil {
				return fmt.Errorf("marking the upload used: %w", err)
			}
			if tag.RowsAffected() != 1 {
				return errReclassify
			}
		}
		if err := adm.ToRecord(ctx, tx, out.RecordID); err != nil {
			return err
		}
		out.ExecutorToken, out.Authority = token, auth
		return nil
	})
	countReservation(err)
	if err != nil {
		return Outcome{}, false, err
	}
	return out, true, nil
}

// countReservation counts the reservation of a pass by the end of the
// transaction that opened the pass: reserved once it committed, refused
// when the quota refused it.
func countReservation(err error) {
	switch {
	case err == nil:
		importReservationEventsTotal.WithLabelValues("reserved").Inc()
	case errors.Is(err, ErrStorageQuotaExceeded):
		importReservationEventsTotal.WithLabelValues("refused").Inc()
	}
}

// inWindow is err of a step of the call run in its window: a step cut by
// the end of the window answers import_precheck_timeout (INV-19). Not
// wrapped: a call whose window ended is not classified again.
func (e *Intake) inWindow(ctx, window context.Context, err error) error {
	if err != nil && window.Err() != nil && ctx.Err() == nil {
		return fmt.Errorf("%w: %v", ErrPrecheckTimeout, err)
	}
	return err
}

// acceptedSeam, when set by a test, runs in the accepting transaction right
// after the record is written.
var acceptedSeam func(recordID uuid.UUID)

// commitBudget bounds the commit of a transaction of the entry, which the
// end of the window does not cut.
const commitBudget = 5 * time.Second

// windowTx runs fn in one transaction of the entry whose statements all
// fall within the window of the call (INV-19): the waits for the pair, the
// upload and the quota included. A window that ends before the commit
// rolls the transaction back and answers import_precheck_timeout; the
// commit itself runs past the window, so an acceptance is never left half
// known to the call.
func (e *Intake) windowTx(ctx, window context.Context, fn func(context.Context, pgx.Tx) error) error {
	timedOut := func(err error) error { return e.inWindow(ctx, window, err) }
	tx, err := e.Pool.BeginTx(window, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return timedOut(fmt.Errorf("opening the transaction of the call: %w", err))
	}
	defer func() {
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), commitBudget)
		defer cancel()
		_ = tx.Rollback(rctx)
	}()
	if err := fn(window, tx); err != nil {
		return timedOut(err)
	}
	windowRead(window, "commit")
	if err := window.Err(); err != nil {
		return timedOut(err)
	}
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), commitBudget)
	defer cancel()
	if err := tx.Commit(cctx); err != nil {
		return fmt.Errorf("committing the transaction of the call: %w", err)
	}
	return nil
}

// attemptRow is an attempt to store.
type attemptRow struct {
	project  *uuid.UUID
	importID *string
	owner    *uuid.UUID
	upload   *uuid.UUID
	state    string
	sum      [32]byte
	options  CallOptions
	manifest *Manifest
	warnings []Diagnostic
}

func attemptOf(project, owner, upload *uuid.UUID, sum [32]byte, call Call) attemptRow {
	return attemptRow{project: project, owner: owner, upload: upload, state: "rejected", sum: sum, options: call.Options}
}

// keyed gives the attempt the key of its pair.
func (r *attemptRow) keyed(project uuid.UUID, importID string) {
	r.project, r.importID = &project, &importID
	if r.owner == nil {
		r.owner = &project
	}
}

// reject stores a rejected attempt (or a dry run with findings) with its
// report and answers OutcomeRejected with code.
func (e *Intake) reject(ctx, window context.Context, adm Admission, row attemptRow, code string, findings []Diagnostic) (Outcome, bool, error) {
	id, err := e.storeAttempt(ctx, window, adm, row, findings)
	if err != nil {
		return Outcome{}, false, err
	}
	codes := make([]string, len(findings))
	for i, d := range findings {
		codes[i] = d.Code
	}
	return Outcome{Kind: OutcomeRejected, Code: code, AttemptID: id, Sha256: row.sum, Manifest: row.manifest,
		ErrorCount: len(findings), ErrorCodes: ErrorCodes(codes)}, true, nil
}

// storeAttempt stores the attempt with its report — a Snapshot document:
// the items and edges of the manifest by key and type, no ids — and gives
// the slot to the report. An attempt with a project is keyed by the importId
// of its manifest (INV-25).
func (e *Intake) storeAttempt(ctx, window context.Context, adm Admission, row attemptRow, findings []Diagnostic) (uuid.UUID, error) {
	if row.project != nil && row.importID == nil && row.manifest != nil {
		row.importID = &row.manifest.ImportID
	}
	report := Snapshot{Schema: ResultSchema, State: ResultRejected, Sha256: hex.EncodeToString(row.sum[:]),
		Options: ResultOptions{Atomic: row.options.Atomic, DupCheck: row.options.DupCheck},
		Items:   []SnapshotItem{}, Edges: []SnapshotEdge{}, Warnings: []SnapshotDiagnostic{}, Errors: []SnapshotDiagnostic{}}
	if row.sum == ([32]byte{}) {
		// The file was refused before its bytes were read.
		report.Sha256 = ""
	}
	if row.state == "dry_run" && len(findings) == 0 {
		report.State = ResultValid
	}
	// The project of the report is the project the attempt is keyed by, or,
	// for an attempt without a key, the project of its upload: a file sent
	// in the call itself and refused before its project was read names
	// none (the nil UUID, which the rendering leaves out).
	switch {
	case row.project != nil:
		report.Project = *row.project
	case row.owner != nil:
		report.Project = *row.owner
	}
	if m := row.manifest; m != nil {
		report.ImportID = m.ImportID
		for _, it := range m.Items {
			report.Items = append(report.Items, SnapshotItem{Key: it.Key, Parent: it.Parent, ExternalRef: it.ExternalRef})
		}
		for _, ed := range m.Edges {
			report.Edges = append(report.Edges, SnapshotEdge{Path: edgePath(ed.Index), From: ed.From, Type: ed.Type})
		}
		// The close links the items draw, as the snapshot of a pass lists
		// them (BuildSnapshot): a valid dry run counts the edges the import
		// would write (sk-1199). A refusal lists the rows of the file.
		for _, it := range m.Items {
			if c, ok := closeLinkOf(it); ok && report.State == ResultValid && !sameAsManifestEdge(m, c) {
				report.Edges = append(report.Edges, SnapshotEdge{Path: itemPath(it.Index) + ".closeTarget", From: c.from(), Type: c.Link})
			}
		}
	}
	for _, d := range row.warnings {
		report.Warnings = append(report.Warnings, SnapshotDiagnostic{ReportDiagnostic: d.Report()})
	}
	for _, d := range findings {
		report.Errors = append(report.Errors, SnapshotDiagnostic{ReportDiagnostic: d.Report()})
	}
	var id uuid.UUID
	err := e.windowTx(ctx, window, func(ctx context.Context, tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `
INSERT INTO import_attempts (project_id, import_id, owner_project_id, upload_id, created_by, state, report, expires_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, now() + make_interval(secs => $8))
RETURNING id`, row.project, row.importID, row.owner, row.upload, adm.UserID, row.state, report,
			AttemptReportTerm.Seconds()).Scan(&id); err != nil {
			return fmt.Errorf("storing the import attempt: %w", err)
		}
		return adm.ToReport(ctx, tx, id)
	})
	if err != nil {
		return uuid.Nil, err
	}
	importOutcomesTotal.WithLabelValues(report.State).Inc()
	return id, nil
}

// lastAttemptOfUpload is the newest attempt of the upload, if any.
func lastAttemptOfUpload(ctx context.Context, pool *pgxpool.Pool, upload uuid.UUID) (uuid.UUID, bool, error) {
	var id uuid.UUID
	err := pool.QueryRow(ctx, `
SELECT id FROM import_attempts WHERE upload_id = $1 ORDER BY created_at DESC LIMIT 1`, upload).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, false, nil
	}
	if err != nil {
		return uuid.Nil, false, fmt.Errorf("reading the attempts of the upload: %w", err)
	}
	return id, true, nil
}

// uploadRecord is the record a used upload went to.
func uploadRecord(ctx context.Context, pool *pgxpool.Pool, upload uuid.UUID) (uuid.UUID, error) {
	var id uuid.UUID
	if err := pool.QueryRow(ctx, `SELECT import_record_id FROM import_uploads WHERE id = $1`, upload).Scan(&id); err != nil {
		return uuid.Nil, fmt.Errorf("reading the record of the upload: %w", err)
	}
	return id, nil
}

// windowReadSeam, when set by a test, runs before a read the call makes
// within its window; read names it.
var windowReadSeam func(window context.Context, read string)

func windowRead(window context.Context, read string) {
	if windowReadSeam != nil {
		windowReadSeam(window, read)
	}
}

// pairSeam, when set by a test, runs before a call by an upload reads the
// binding of the upload and the record of its pair.
var pairSeam func(upload uuid.UUID)

// pinnedSeam, when set by a test, runs after a call read the file of its
// upload, before it reads the record of its pair.
var pinnedSeam func(upload uuid.UUID)

// usedBy is the record a used upload became; nil while it is not used.
func usedBy(ctx context.Context, q interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}, upload uuid.UUID) (*uuid.UUID, error) {
	var id *uuid.UUID
	err := q.QueryRow(ctx, `SELECT import_record_id FROM import_uploads WHERE id = $1 AND state = 'used'`, upload).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading the record of the upload: %w", err)
	}
	return id, nil
}

// windowContext is ctx ended by clock after d: the window of the call.
func windowContext(ctx context.Context, clock Clock, d time.Duration) (context.Context, context.CancelFunc) {
	w, cancel := context.WithCancelCause(ctx)
	timer := clock.NewTimer(d)
	go func() {
		select {
		case <-timer.C():
			cancel(context.DeadlineExceeded)
		case <-w.Done():
			timer.Stop()
		}
	}()
	return w, func() { cancel(context.Canceled) }
}

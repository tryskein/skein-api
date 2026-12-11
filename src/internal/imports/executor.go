package imports

// executor.go — the executor of an accepted import (R-8, INV-19, INV-20,
// INV-24, INV-30, INV-31, ADR-2).
//
// An atomic (all) pass is one write transaction: every issue of the
// manifest under the id planned for it, the child counter of each new
// parent right after its insert, the edges and close links, the states of
// the items and edges, the result snapshot with its quota, the effects of
// the pass and, last, the fencing statement. The ids of existing counters
// (the project counter, the children of existing parents) are reserved
// before the transaction opens, under the hold protocol of issues
// (ReserveCounterRange, ReserveChildRange), so no ordinary create waits
// for the import longer than L. The execution runs detached from the call
// that accepted it, within its own term E, and holds a lease it renews
// while it runs.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"skein-api/internal/auth"
	"skein-api/internal/dependencies"
	"skein-api/internal/errcode"
	"skein-api/internal/issueops"
	"skein-api/internal/issues"
	"skein-api/internal/notifications"
	"skein-api/internal/projects"
)

// ErrAdmissionClosed — the process is stopping its executors and admits no
// new import call (INV-20); the call is answered import_admission_closed
// and holds no slot and no count.
var ErrAdmissionClosed = errors.New("the process is stopping and admits no new import")

// TerminalizeBudget bounds the transaction by which an executor ends its
// own pass after a failure, a timeout or a stop. It is well below the
// budget of the background workers at shutdown.
const TerminalizeBudget = 4 * time.Second

// hashPlanAttempts is how many plans of hash ids an atomic pass tries when
// a planned id collides with an issue created meanwhile.
const hashPlanAttempts = 5

// The causes that end an execution early.
var (
	errExecutionTimeout = errors.New("the import did not finish within its execution limit")
	errStopping         = errors.New("the process is stopping its import executors")
	errExecutionEnded   = errors.New("the execution of the import ended")
)

// Seams of the tests of the executor; nil in the process.
var (
	// allPlanSeam runs after the ids of a pass are planned, before its
	// write transaction: tops are the ids planned for the top items.
	allPlanSeam func(recordID uuid.UUID, tops []string)
	// allInsertSeam runs in the write transaction after each issue is
	// inserted (and, for a new parent, its child counter initialised);
	// inserted counts the issues so far. An error rolls the pass back.
	allInsertSeam func(ctx context.Context, recordID uuid.UUID, inserted int) error
	// allWritesSeam runs in the write transaction after every write of the
	// pass and before its end. An error rolls the pass back.
	allWritesSeam func(ctx context.Context, recordID uuid.UUID) error
	// allFenceSeam runs between the fencing statement and the commit.
	allFenceSeam func(recordID uuid.UUID)
	// allCommitSeam runs right after the commit, before the executor goes on.
	allCommitSeam func(recordID uuid.UUID)
)

// Executor runs accepted imports. Build one at startup; Stop it before the
// servers stop.
type Executor struct {
	Pool   *pgxpool.Pool
	Issues *issues.Store
	Keys   KeyStatusReader
	Clock  Clock

	mu       sync.Mutex
	stopping bool
	// live holds the cancellation of each execution under way, by the
	// execution: a pass of a record started while the execution of its
	// last pass still ends has its own entry, which that one does not
	// remove.
	live map[*Execution]context.CancelCauseFunc
	wg   sync.WaitGroup
	// passes bounds the executions that work in the database at the same
	// time: each holds one slot from its first statement to its end (the
	// reservation of ids, the write transaction, the terminalization) and
	// uses one connection at a time, so importers never take more than
	// their share of the pool.
	passes chan struct{}
	// pulses bounds the renewals of the leases under way at the same
	// time: every running execution renews its lease, the ones waiting
	// for a pass slot included.
	pulses chan struct{}
}

// NewExecutor builds the executor of the process. Its executions take at
// most PassConnections plus PulseConnections of the pool's connections.
func NewExecutor(pool *pgxpool.Pool, store *issues.Store, keys KeyStatusReader, clock Clock) *Executor {
	maxConns := pool.Config().MaxConns
	return &Executor{
		Pool: pool, Issues: store, Keys: keys, Clock: clock,
		live:   map[*Execution]context.CancelCauseFunc{},
		passes: make(chan struct{}, PassConnections(maxConns)),
		pulses: make(chan struct{}, PulseConnections(maxConns)),
	}
}

// Admitting tells whether the executor still admits new import calls.
func (x *Executor) Admitting() bool {
	if x == nil {
		return true
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	return !x.stopping
}

// Execution is one running execution.
type Execution struct {
	RecordID uuid.UUID
	done     chan struct{}
	result   ExecutionResult
}

// Done is closed when the execution has ended.
func (e *Execution) Done() <-chan struct{} { return e.done }

// Result is the end of the execution; read it after Done.
func (e *Execution) Result() ExecutionResult { return e.result }

// ExecutionResult is how an execution ended.
type ExecutionResult struct {
	// State is the terminal state the execution wrote; "" when it wrote
	// none (Lost, or Err).
	State string
	// Code is the first code of the findings of a failed pass.
	Code string
	// Lost — the execution lost its lease or was fenced: the janitor or a
	// repeat ends the pass.
	Lost bool
	// HandedOver — the execution ended without ending its pass: it gave
	// up its lease with its findings (Code first), and the janitor or a
	// repeat ends the pass with them.
	HandedOver bool
	// Err is an error that left the record running for the janitor.
	Err error
}

// executionEndSeam, when set by a test, runs when an execution has ended
// its pass, before its registration is removed.
var executionEndSeam func(recordID uuid.UUID)

// Start runs the execution of an accepted record. It is detached from the
// cancellation of ctx (the call that accepted it answers within its window
// and the execution goes on), keeps its values, and ends within E. When the
// executor is already stopping, the record is ended at once as failed.
func (x *Executor) Start(ctx context.Context, out Outcome) *Execution {
	ex := &Execution{RecordID: out.RecordID, done: make(chan struct{})}
	x.mu.Lock()
	if x.stopping {
		x.mu.Unlock()
		ex.result = x.endOwn(ctx, out, []Diagnostic{DiagExecutorLost()}, false)
		countPassEnd(ex.result.State)
		close(ex.done)
		return ex
	}
	ectx, cancel := context.WithCancelCause(context.WithoutCancel(ctx))
	x.live[ex] = cancel
	x.wg.Add(1)
	x.mu.Unlock()

	go func() {
		defer x.wg.Done()
		defer close(ex.done)
		ex.result = x.run(ectx, cancel, out)
		countPassEnd(ex.result.State)
		cancel(errExecutionEnded)
		if executionEndSeam != nil {
			executionEndSeam(out.RecordID)
		}
		x.mu.Lock()
		delete(x.live, ex)
		x.mu.Unlock()
	}()
	return ex
}

// Stop closes the admission, cancels every live execution and waits until
// each has ended its record, or until ctx ends.
func (x *Executor) Stop(ctx context.Context) error {
	x.mu.Lock()
	x.stopping = true
	for _, cancel := range x.live {
		cancel(errStopping)
	}
	x.mu.Unlock()
	done := make(chan struct{})
	go func() {
		x.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("stopping the import executors: %w", ctx.Err())
	}
}

func (x *Executor) run(ctx context.Context, cancel context.CancelCauseFunc, out Outcome) ExecutionResult {
	l := newLease(out.RecordID, out.ExecutorToken, out.LeaseUntil)
	// E is counted from the acceptance, as the cap of the lease is: the
	// time the acceptance took to commit and the execution to start is part
	// of it.
	limit := ExecutionLimit
	if out.sinceAccepted != nil {
		limit = min(max(ExecutionLimit-out.sinceAccepted(), 0), ExecutionLimit)
	}
	if executionLimitSeam != nil {
		executionLimitSeam(out.RecordID, limit)
	}
	timer := x.Clock.NewTimer(limit)
	go func() {
		select {
		case <-timer.C():
			cancel(errExecutionTimeout)
		case <-ctx.Done():
			timer.Stop()
		}
	}()
	pctx, stopPulse := context.WithCancel(ctx)
	go l.pulse(pctx, x.Pool, x.pulses, cancel)
	defer stopPulse()

	// The wait for a pass slot is part of the execution and ends with E.
	var (
		res  ExecutionResult
		err  error
		pass bool
	)
	waited := time.Now()
	select {
	case x.passes <- struct{}{}:
		pass = true
	default:
		// Every slot is taken: the execution waits for one.
		if passSlotSeam != nil {
			passSlotSeam(out.RecordID)
		}
		select {
		case x.passes <- struct{}{}:
			pass = true
		case <-ctx.Done():
			err = fmt.Errorf("waiting for a pass slot: %w", context.Cause(ctx))
		}
	}
	// The wait is observed however it ended: a slot, or E or a stop
	// cutting it short.
	observePhase(phaseSlotWait, waited)
	if pass {
		defer func() { <-x.passes }()
		wrote := time.Now()
		if out.Atomic == AtomicPerNode {
			res, err = x.runPerNode(ctx, l, out)
		} else {
			res, err = x.runAll(ctx, l, out)
		}
		observePhase(phaseWrite, wrote)
	}
	endOwn := func(diags []Diagnostic) ExecutionResult { return x.endOwn(ctx, out, diags, pass) }
	if err == nil {
		stopPulse()
		// The lease of the committed pass is removed, and the charge of its
		// snapshot moved to the counter of the space, within a budget of
		// their own: a busy pool leaves them to the janitor and the sweep
		// instead of holding the end of the execution (and Stop) past E.
		dctx, dcancel := context.WithTimeout(context.WithoutCancel(ctx), TerminalizeBudget)
		derr := dropLease(dctx, x.Pool, out.RecordID)
		_, serr := SettleCharges(dctx, x.Pool, out.RecordID)
		dcancel()
		if derr != nil {
			slog.WarnContext(ctx, "import lease left for the janitor", "record", out.RecordID, "error", derr.Error())
		}
		if serr != nil {
			slog.WarnContext(ctx, "import storage charge left for the sweep", "record", out.RecordID, "error", serr.Error())
		}
		return res
	}
	cause := context.Cause(ctx)
	switch {
	case errors.Is(err, errFenced), errors.Is(cause, errLeaseLost):
		slog.WarnContext(ctx, "import executor lost its lease", "record", out.RecordID)
		return ExecutionResult{Lost: true}
	case errors.Is(cause, errExecutionTimeout):
		reason := "the import did not finish within its execution limit; nothing was written"
		if out.Atomic == AtomicPerNode {
			reason = "the import did not finish within its execution limit; the units it had not committed were not written"
		}
		return endOwn([]Diagnostic{{Code: errcode.ImportTimeout.String(), Reason: reason}})
	case errors.Is(cause, errStopping):
		return endOwn([]Diagnostic{DiagExecutorLost()})
	}
	var ref *refusal
	switch {
	case errors.As(err, &ref):
		return endOwn(ref.diags)
	case errors.Is(err, ErrGrantRevoked):
		return endOwn([]Diagnostic{{Code: errcode.ImportGrantRevoked.String(),
			Reason: "the key of the original call no longer grants this write"}})
	case errors.Is(err, issues.ErrSerializationRetry):
		reason := "the write of the import kept losing serialization races; nothing was written, the same file may be imported again"
		if out.Atomic == AtomicPerNode {
			reason = "the write of the import kept losing serialization races; the units it had not committed were not written, the same file may be imported again"
		}
		return endOwn([]Diagnostic{{Code: errcode.ImportFailed.String(), Reason: reason}})
	}
	slog.ErrorContext(ctx, "import execution failed", "record", out.RecordID, "error", err.Error())
	return endOwn([]Diagnostic{DiagExecutorLost()})
}

// executionLimitSeam, when set by a test, receives the time an execution is
// given until its E.
var executionLimitSeam func(recordID uuid.UUID, limit time.Duration)

// passSlotSeam, when set by a test, runs when an execution found every pass
// slot taken, right before it waits for one.
var passSlotSeam func(recordID uuid.UUID)

// writeAttemptSeam, when set by a test, runs at the start of each attempt
// of a write transaction (a pass of all, a unit of per-node), before the
// attempt checks the authority; an error it returns ends the attempt.
var writeAttemptSeam func(recordID uuid.UUID, attempt int) error

// rowsQuerier reads rows: a pool or a transaction.
type rowsQuerier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// allAttemptSeam, when set by a test, runs as each attempt of the write
// transaction of an atomic pass begins.
var allAttemptSeam func(recordID uuid.UUID)

// endOwn ends the executor's own pass with diags as its cause — failed for
// all, the state its committed units accumulated for per-node — in a context
// detached from the execution's, within TerminalizeBudget. The cause is
// first stored with the lease, which is given up (handOver): whoever ends
// the pass — this execution, the janitor of any replica, a repeat — ends
// it with diags. The execution then ends the pass itself in its pass slot:
// the one it holds (pass), or one it gets within the budget. Without a slot
// it leaves the end to the janitor and returns at once, so a mass end of
// executions (E of a queue of passes, the stop) takes no connection beyond
// the slots of the executor and stays within the budget.
func (x *Executor) endOwn(ctx context.Context, out Outcome, diags []Diagnostic, pass bool) ExecutionResult {
	tctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), TerminalizeBudget)
	defer cancel()
	code := ""
	if len(diags) > 0 {
		code = diags[0].Code
	}
	herr := x.handOver(tctx, out, diags)
	if herr != nil {
		slog.WarnContext(ctx, "import executor could not store the cause of its end", "record", out.RecordID, "error", herr.Error())
	}
	if !pass {
		select {
		case x.passes <- struct{}{}:
			pass = true
			defer func() { <-x.passes }()
		case <-tctx.Done():
		}
	}
	var err error
	if pass {
		var (
			ended bool
			state string
		)
		state, ended, err = terminalize(tctx, x.Pool, out.RecordID, TerminalizeBy{Token: out.ExecutorToken, Errors: diags})
		switch {
		case err == nil && ended:
			return ExecutionResult{State: state, Code: code}
		case err == nil:
			return ExecutionResult{Lost: true}
		}
	}
	if herr == nil {
		return ExecutionResult{HandedOver: true, Code: code}
	}
	if err == nil {
		err = herr
	}
	slog.ErrorContext(ctx, "import executor could not end its pass; the janitor will", "record", out.RecordID, "error", err.Error())
	return ExecutionResult{Err: err}
}

// handOverSeam, when set by a test, runs before an execution gives up its
// lease with the cause of its end.
var handOverSeam func(recordID uuid.UUID)

// handOver stores diags with the lease of out and gives the lease up: it
// expires at once, so the janitor takes the pass on its next round with
// diags as the cause. One short statement, in a slot of the statements on
// leases. A lease that is gone (the pass ended, or another took it) is left
// as it is.
func (x *Executor) handOver(ctx context.Context, out Outcome, diags []Diagnostic) error {
	if handOverSeam != nil {
		handOverSeam(out.RecordID)
	}
	doc, err := encodeEndErrors(diags)
	if err != nil {
		return err
	}
	select {
	case x.pulses <- struct{}{}:
	case <-ctx.Done():
		return fmt.Errorf("waiting to give up the lease of the import: %w", ctx.Err())
	}
	defer func() { <-x.pulses }()
	if _, err := x.Pool.Exec(ctx, `
UPDATE import_leases SET end_errors = $3, expires_at = LEAST(expires_at, clock_timestamp())
 WHERE import_record_id = $1 AND token = $2`, out.RecordID, out.ExecutorToken, doc); err != nil {
		return fmt.Errorf("giving up the lease of the import: %w", err)
	}
	return nil
}

// refusal — the live state refuses the pass: diags name why; nothing was
// written.
type refusal struct{ diags []Diagnostic }

func (r *refusal) Error() string {
	return fmt.Sprintf("the import was refused at write: %d findings, first %s", len(r.diags), r.diags[0].Code)
}

func refuse(code, path, key, reason string) *refusal {
	return &refusal{diags: []Diagnostic{{Code: code, Path: path, Key: key, Reason: reason}}}
}

// allTarget is what the executor knows of the target project.
type allTarget struct {
	ID     uuid.UUID
	Prefix string
	Mode   string
}

// runAll executes an atomic pass and returns the end it committed.
func (x *Executor) runAll(ctx context.Context, l *lease, out Outcome) (ExecutionResult, error) {
	m := out.Manifest
	var t allTarget
	t.ID = out.Precheck.ProjectID
	if err := x.Pool.QueryRow(ctx, `SELECT id_prefix, default_id_mode FROM projects WHERE id = $1`, t.ID).
		Scan(&t.Prefix, &t.Mode); err != nil {
		return ExecutionResult{}, fmt.Errorf("loading the target project: %w", err)
	}
	for attempt := 1; ; attempt++ {
		plan, err := x.planTops(ctx, m, t)
		if err != nil {
			return ExecutionResult{}, err
		}
		if allPlanSeam != nil {
			allPlanSeam(out.RecordID, plan.topIDs())
		}
		// The identity of the original call, for the transaction; the
		// authority itself is checked again by each attempt.
		tctx, err := out.Authority.Recheck(ctx, x.Pool, x.Keys, x.Clock.Now(), t.ID, nil)
		if err != nil {
			return ExecutionResult{}, err
		}
		var res ExecutionResult
		n := 0
		err = issues.RunImportTx(tctx, x.Pool, "importAll", func(tx pgx.Tx) error {
			l.attempt()
			n++
			if writeAttemptSeam != nil {
				if err := writeAttemptSeam(out.RecordID, n); err != nil {
					return err
				}
			}
			if allAttemptSeam != nil {
				allAttemptSeam(out.RecordID)
			}
			// Each attempt, a retry after a serialization failure as well,
			// checks the authority of the original call before it writes
			// (INV-30).
			externals, err := visibleExternalProjects(tctx, tx, m, out.Authority.UserID)
			if err != nil {
				return err
			}
			wctx, err := out.Authority.Recheck(tctx, tx, x.Keys, x.Clock.Now(), t.ID, externals)
			if err != nil {
				return err
			}
			var werr error
			res, werr = x.writeAll(wctx, tx, l, out, t, plan)
			return werr
		})
		if err == nil {
			if allCommitSeam != nil {
				allCommitSeam(out.RecordID)
			}
			return res, nil
		}
		// A planned hash id an issue took meanwhile: plan the pass again.
		var collided *hashCollision
		if errors.As(err, &collided) && attempt < hashPlanAttempts {
			continue
		}
		if collided != nil {
			return ExecutionResult{}, refuse(errcode.IDTaken.String(), itemPath(collided.item), m.Items[collided.item].Key,
				"the ids drawn for the import kept colliding with issues created meanwhile")
		}
		return ExecutionResult{}, err
	}
}

// hashCollision — a planned hash id was taken by an issue created after
// the plan; item is the index of the top item an atomic pass wrote it for.
type hashCollision struct {
	err  error
	item int
}

func (h *hashCollision) Error() string { return "a planned hash id was taken: " + h.err.Error() }
func (h *hashCollision) Unwrap() error { return h.err }

// topPlan is the id of each top item, by item index.
type topPlan map[int]string

// topIDs are the planned ids of the top items, in the order of the items.
func (p topPlan) topIDs() []string {
	out := make([]string, 0, len(p))
	for _, i := range slices.Sorted(maps.Keys(p)) {
		out = append(out, p[i])
	}
	return out
}

// planTops plans the ids of the top items: an explicit id in a custom
// project, a range of the child counter of root.parentId, a range of the
// project counter, or hash ids drawn now. Ranges are reserved under the
// hold protocol, bounded by the importers that may wait for a connection.
func (x *Executor) planTops(ctx context.Context, m *Manifest, t allTarget) (topPlan, error) {
	plan := topPlan{}
	var free []int
	for i, it := range m.Items {
		if it.Parent != "" {
			continue
		}
		if it.ID != "" && m.RootParentID == "" {
			canonical, _, err := issues.ValidateCustomID(it.ID, t.Prefix)
			if err != nil {
				return nil, refuse(errcode.ValidationError.String(), itemPath(i)+".id", it.Key, err.Error())
			}
			plan[i] = canonical
			continue
		}
		free = append(free, i)
	}
	if len(free) == 0 {
		return plan, nil
	}
	var ids []string
	switch {
	case m.RootParentID != "":
		r, err := x.reserveRange(ctx, func(ctx context.Context) (issues.IDRange, error) {
			return issues.ReserveChildRange(ctx, x.Pool, t.ID, m.RootParentID, len(free), issues.ReserveOptions{Budget: LockHoldRenew})
		})
		if isForeignKeyViolation(err) {
			// root.parentId was deleted after the acceptance: its child
			// counter has no issue to hang on. The same refusal as the
			// check inside the write gives it (INV-28).
			return nil, refuse(errcode.ParentNotFound.String(), rootParentPath, "", reasonUnreachable)
		}
		if err != nil {
			return nil, err
		}
		ids = RangeIDs(m.RootParentID, ".", r)
	case t.Mode == "hash":
		var err error
		if ids, err = HashIDs(t.Prefix, len(free)); err != nil {
			return nil, err
		}
	case t.Mode == "custom":
		return nil, refuse(errcode.IDRequired.String(), itemPath(free[0])+".id", m.Items[free[0]].Key,
			"a top item of a custom project needs an explicit id")
	default:
		r, err := x.reserveRange(ctx, func(ctx context.Context) (issues.IDRange, error) {
			return issues.ReserveCounterRange(ctx, x.Pool, t.ID, len(free), issues.ReserveOptions{Budget: LockHoldRenew})
		})
		if err != nil {
			return nil, err
		}
		ids = RangeIDs(t.Prefix, "-", r)
	}
	for k, i := range free {
		plan[i] = ids[k]
	}
	return plan, nil
}

// reserveRange runs one reservation of ids within the pass slot of the
// execution: the wait for the locks and for the counter fall within ctx,
// which ends with E, and the lease is renewed meanwhile.
func (x *Executor) reserveRange(ctx context.Context, reserve func(context.Context) (issues.IDRange, error)) (issues.IDRange, error) {
	if reserveSeam != nil {
		reserveSeam(ctx)
	}
	return reserve(ctx)
}

// isForeignKeyViolation tells a row that refers to a row that is gone.
func isForeignKeyViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23503"
}

// reserveSeam, when set by a test, runs before the reservation.
var reserveSeam func(ctx context.Context)

// visibleExternalProjects are the projects of the existing issues m names
// (root.parentId, toId, closeTargetId) that the user still sees: the
// authority is checked against them. One the user no longer sees is left to
// the check inside the write, which names it not found or not visible.
func visibleExternalProjects(ctx context.Context, pool rowsQuerier, m *Manifest, userID uuid.UUID) ([]uuid.UUID, error) {
	var ids []string
	if m.RootParentID != "" {
		ids = append(ids, m.RootParentID)
	}
	for _, e := range m.Edges {
		if e.ToID != "" {
			ids = append(ids, e.ToID)
		}
	}
	for _, it := range m.Items {
		if it.CloseTargetID != "" {
			ids = append(ids, it.CloseTargetID)
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := pool.Query(ctx, `SELECT DISTINCT project_id FROM issues WHERE id = ANY($1)`, ids)
	if err != nil {
		return nil, fmt.Errorf("reading the projects the import links to: %w", err)
	}
	all, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return nil, fmt.Errorf("reading the projects the import links to: %w", err)
	}
	var out []uuid.UUID
	for _, p := range all {
		if _, err := projects.EnsureProjectVisible(ctx, pool, p, userID); err != nil {
			if errors.Is(err, projects.ErrProjectNotVisible) {
				continue
			}
			return nil, fmt.Errorf("checking the reach of project %s: %w", p, err)
		}
		out = append(out, p)
	}
	return out, nil
}

// writeAll is the write transaction of an atomic pass.
func (x *Executor) writeAll(ctx context.Context, tx pgx.Tx, l *lease, out Outcome, t allTarget, plan topPlan) (ExecutionResult, error) {
	m := out.Manifest
	a := out.Authority
	role, _ := auth.UserRoleFrom(ctx)
	caller := issues.DependenciesCaller{UserID: a.UserID, Role: role}

	// The first statement, so an attempt repeated after a serialization
	// failure stops at once when the record was ended meanwhile.
	if err := l.running(ctx, tx); err != nil {
		return ExecutionResult{}, err
	}
	diags, err := recheckInTx(ctx, tx, m, t.ID, t.Prefix, out.Precheck.Custom, caller)
	if err != nil {
		return ExecutionResult{}, err
	}
	if len(diags) > 0 {
		return ExecutionResult{}, &refusal{diags: diags}
	}

	var username string
	if err := tx.QueryRow(ctx, `SELECT username FROM users WHERE id = $1`, a.UserID).Scan(&username); err != nil {
		return ExecutionResult{}, fmt.Errorf("reading the author of the import: %w", err)
	}
	actorRole := "agent"
	if a.Defaults.Kind == issues.SourceHuman {
		actorRole = "human"
	}
	ia := issues.Actor{UserID: a.UserID, Username: username, Role: actorRole, SessionID: a.SessionID}
	da := dependencies.Actor{UserID: a.UserID, Username: username, Role: actorRole, SessionID: a.SessionID}

	children := map[string][]int{}
	for i, it := range m.Items {
		if it.Parent != "" {
			children[it.Parent] = append(children[it.Parent], i)
		}
	}
	ids := make([]string, len(m.Items))
	node := make([]string, len(m.Items))
	var queue []int
	for i, it := range m.Items {
		if it.Parent == "" {
			ids[i], node[i] = plan[i], plan[i]
			queue = append(queue, i)
		}
	}
	keyIndex := make(map[string]int, len(m.Items))
	for i, it := range m.Items {
		keyIndex[it.Key] = i
	}

	foreign, err := foreignAncestors(ctx, tx, m, keyIndex, a)
	if err != nil {
		return ExecutionResult{}, err
	}

	inserted := 0
	for len(queue) > 0 {
		i := queue[0]
		queue = queue[1:]
		it := m.Items[i]
		in := createInput(it, a.Defaults, foreign[i], m.ImportID, ids[i])
		switch {
		case it.Parent != "":
			p := keyIndex[it.Parent]
			in.ParentID = &ids[p]
			if m.Items[p].Status == issues.StatusClosed {
				in.Import.ClosedParentFromImport = ids[p]
			}
		case m.RootParentID != "":
			root := m.RootParentID
			in.ParentID = &root
		}
		in.DependenciesCaller = &caller
		if _, err := x.Issues.CreateImportedInTx(ctx, tx, t.ID, t.Prefix, t.Mode, in, a.UserID, ia); err != nil {
			if errors.Is(err, issues.ErrIDTaken) && t.Mode == "hash" && it.Parent == "" && m.RootParentID == "" {
				return ExecutionResult{}, &hashCollision{err: err, item: i}
			}
			if retryableTx(err) {
				return ExecutionResult{}, err
			}
			f := issueops.MapCreateError(ctx, err, a.UserID, t.ID)
			if f.Code == issueops.ErrCodeInternalError {
				return ExecutionResult{}, err
			}
			return ExecutionResult{}, refuse(f.Code, itemPath(i), it.Key, f.Message)
		}
		if kids := children[it.Key]; len(kids) > 0 {
			kidIDs, err := NewParentChildIDs(ctx, tx, m, ids[i], len(kids))
			if err != nil {
				return ExecutionResult{}, err
			}
			for k, c := range kids {
				ids[c], node[c] = kidIDs[k], node[i]
				queue = append(queue, c)
			}
		}
		inserted++
		if allInsertSeam != nil {
			if err := allInsertSeam(ctx, out.RecordID, inserted); err != nil {
				return ExecutionResult{}, err
			}
		}
	}

	counters := CompletedCounters{Created: len(m.Items), Edges: map[string]int{}}
	depCaller := dependencies.CallerAccess{UserID: a.UserID, Role: role}
	for i, e := range m.Edges {
		to := e.ToID
		if to == "" {
			to = ids[keyIndex[e.To]]
		}
		in := dependencies.CreateDepInput{ToID: to, Type: e.Type, AcyclicProven: true}
		if e.Gate != "" {
			g := e.Gate
			in.Gate = &g
		}
		if _, err := dependencies.CreateInTx(ctx, tx, ids[keyIndex[e.From]], in, depCaller, da); err != nil {
			// A lost serialization race ends this attempt of the
			// transaction, which RunImportTx runs again; it is not a
			// finding of the edge.
			if retryableTx(err) {
				return ExecutionResult{}, err
			}
			f := issueops.MapDepAddError(ctx, err, a.UserID, ids[keyIndex[e.From]], to, e.Type)
			if f.Code == issueops.ErrCodeInternalError {
				return ExecutionResult{}, err
			}
			return ExecutionResult{}, refuse(f.Code, edgePath(i), e.From, f.Message)
		}
		counters.Edges[e.Type]++
	}
	for i, it := range m.Items {
		if _, ok := closeLinkType[it.CloseOutcome]; !ok || (it.CloseTarget == "" && it.CloseTargetID == "") {
			continue
		}
		target := it.CloseTargetID
		if target == "" {
			target = ids[keyIndex[it.CloseTarget]]
		}
		state, err := issues.LinkImportCloseTarget(ctx, tx, ids[i], target, it.CloseOutcome, caller, ia)
		if err != nil {
			var conflict *issues.ErrCloseTargetConflict
			if errors.As(err, &conflict) {
				return ExecutionResult{}, refuse(errcode.CloseTargetConflict.String(), itemPath(i)+".closeTarget", it.Key, err.Error())
			}
			if retryableTx(err) {
				return ExecutionResult{}, err
			}
			f := issueops.MapCreateError(ctx, err, a.UserID, t.ID)
			if f.Code == issueops.ErrCodeInternalError {
				return ExecutionResult{}, err
			}
			return ExecutionResult{}, refuse(f.Code, itemPath(i)+".closeTarget", it.Key, f.Message)
		}
		if state == issues.CloseLinkCreated {
			counters.Edges[closeLinkType[it.CloseOutcome]]++
		}
	}

	if _, err := tx.Exec(ctx, `
UPDATE import_items i SET planned_issue_id = u.id, state = 'applied'
  FROM unnest($2::int[], $3::text[]) AS u(idx, id)
 WHERE i.import_record_id = $1 AND i.item_index = u.idx`, out.RecordID, indexes(len(ids)), ids); err != nil {
		return ExecutionResult{}, fmt.Errorf("recording the items applied: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE import_edges SET state = 'written' WHERE import_record_id = $1`, out.RecordID); err != nil {
		return ExecutionResult{}, fmt.Errorf("recording the edges written: %w", err)
	}
	if allWritesSeam != nil {
		if err := allWritesSeam(ctx, out.RecordID); err != nil {
			return ExecutionResult{}, err
		}
	}

	created, err := createdIssues(ctx, tx, ids, node)
	if err != nil {
		return ExecutionResult{}, err
	}
	// The row of the record is locked before the snapshot is recorded and
	// charged, in the order Terminalize takes them: the record, then the
	// storage of the space. A terminalization that ended the record
	// meanwhile fails this attempt, and the next one stops at its first
	// statement.
	rec, err := scanPassRecord(tx.QueryRow(ctx, `SELECT `+passRecordColumns+` FROM imports WHERE id = $1 FOR UPDATE`, out.RecordID))
	if err != nil {
		return ExecutionResult{}, fmt.Errorf("reading the import record: %w", err)
	}
	if _, err := finishPass(ctx, tx, rec, passEnd{State: ResultSucceeded,
		Created: created, Counters: counters, HoldCharge: true}); err != nil {
		return ExecutionResult{}, err
	}
	if err := l.fence(ctx, tx, ResultSucceeded); err != nil {
		return ExecutionResult{}, err
	}
	if allFenceSeam != nil {
		allFenceSeam(out.RecordID)
	}
	return ExecutionResult{State: ResultSucceeded}, nil
}

func indexes(n int) []int32 {
	out := make([]int32, n)
	for i := range out {
		out[i] = int32(i)
	}
	return out
}

// createdIssues reads the issues the pass created as they stand in tx: the
// status and the resolved assignee of each, with its node.
func createdIssues(ctx context.Context, tx pgx.Tx, ids, node []string) ([]CreatedIssue, error) {
	rows, err := tx.Query(ctx, `SELECT id, status, assignee_user_id FROM issues WHERE id = ANY($1)`, ids)
	if err != nil {
		return nil, fmt.Errorf("reading the issues the import created: %w", err)
	}
	type row struct {
		status   string
		assignee *uuid.UUID
	}
	byID := map[string]row{}
	for rows.Next() {
		var (
			id string
			r  row
		)
		if err := rows.Scan(&id, &r.status, &r.assignee); err != nil {
			rows.Close()
			return nil, fmt.Errorf("reading an issue the import created: %w", err)
		}
		byID[id] = r
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading the issues the import created: %w", err)
	}
	out := make([]CreatedIssue, 0, len(ids))
	for i, id := range ids {
		r, ok := byID[id]
		if !ok {
			return nil, fmt.Errorf("the issue %s the import created is not found", id)
		}
		out = append(out, CreatedIssue{IssueID: id, Status: r.status, Assignee: r.assignee, Node: node[i]})
	}
	return out, nil
}

// foreignAncestors tells, per item, whether someone else's ancestor keeps
// the default from assigning it, as an ordinary create decides it: the
// nearest ancestor with an assignee decides. Inside the manifest that is
// the nearest ancestor item with an explicit assignee — someone other
// than the creator, or an entry that resolves to no user, is someone
// else; an ancestor item without one is assigned the creator by the same
// default or is passed over. Above the manifest the rule decided at the
// root parent on acceptance (Defaults.ForeignAncestor) stands.
func foreignAncestors(ctx context.Context, tx notifications.RowQuerier, m *Manifest, keyIndex map[string]int, a Authority) ([]bool, error) {
	foreign := make([]bool, len(m.Items))
	if a.Defaults.Assignee == "" {
		return foreign, nil
	}
	decided := make([]bool, len(m.Items))
	var decide func(i int) error
	decide = func(i int) error {
		if decided[i] {
			return nil
		}
		it := m.Items[i]
		switch {
		case it.Parent == "":
			foreign[i] = a.Defaults.ForeignAncestor
		case m.Items[keyIndex[it.Parent]].Assignee != nil && *m.Items[keyIndex[it.Parent]].Assignee != "":
			id, err := notifications.ResolveAssigneeIdentity(ctx, tx, *m.Items[keyIndex[it.Parent]].Assignee)
			if err != nil {
				return fmt.Errorf("resolving the assignee of item %s: %w", it.Parent, err)
			}
			foreign[i] = id == uuid.Nil || id != a.UserID
		default:
			p := keyIndex[it.Parent]
			if err := decide(p); err != nil {
				return err
			}
			foreign[i] = foreign[p]
		}
		decided[i] = true
		return nil
	}
	for i := range m.Items {
		if err := decide(i); err != nil {
			return nil, err
		}
	}
	return foreign, nil
}

// createInput is the create of one item: its fields, the defaults fixed at
// acceptance (INV-30), whether someone else's ancestor stands above it and
// the import's target status under the planned id.
func createInput(it Item, d Defaults, foreign bool, importID, id string) issues.CreateIssueInput {
	status := it.Status
	if status == "" {
		status = issues.StatusOpen
	}
	// The review flag is the input of the create, set in the literal: the
	// card fields of the review are filled only by their gate.
	var review *bool
	switch {
	case it.WantsReview != nil:
		review = it.WantsReview
	case status == issues.StatusOpen || status == issues.StatusInProgress:
		r := d.Review
		review = &r
	}
	in := issues.CreateIssueInput{
		Title:              it.Title,
		Description:        deref(it.Description),
		Type:               it.Type,
		Priority:           3,
		Source:             d.Kind,
		SourceContext:      it.SourceContext,
		Design:             deref(it.Design),
		AcceptanceCriteria: deref(it.AcceptanceCriteria),
		Notes:              deref(it.Notes),
		Labels:             it.Labels,
		ExternalRef:        it.ExternalRef,
		ReviewRequired:     review,
		Import: &issues.ImportCreate{
			ImportID: importID, Status: status, CloseOutcome: it.CloseOutcome,
			ClosedReason: deref(it.ClosedReason), PresetID: id,
		},
	}
	if it.Priority != nil {
		in.Priority = *it.Priority
	}
	switch it.Kind {
	case "directed":
		in.Source = issues.SourceAgentDirected
	case "autonomous":
		in.Source = issues.SourceAgentAutonomous
	}
	if it.ComponentIDs != nil {
		in.ComponentIDs, in.ComponentIDsExplicit = it.ComponentIDs, true
	}
	switch {
	case it.Assignee != nil:
		in.Assignee = it.Assignee
	case !it.Unassigned && d.Assignee != "" && !foreign && status != issues.StatusStanding:
		a := d.Assignee
		in.Assignee, in.Import.DefaultAssignee = &a, true
	}
	return in
}

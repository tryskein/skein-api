package imports

// precheck_db.go — the precheck of a manifest against the database, without
// any write (R-6): the rights of the caller in the target project and, for
// each item and edge, the rules skein_create and skein_dep_add apply to the
// same members — parent, assignee, components, explicit id, close target,
// targets of edges — plus the warnings of matching externalRef and similar
// issues. Everything is read in one read-only transaction; the duplicate
// search runs on the pool, as skein_create runs it, outside any write.
//
// A finding about an issue outside the manifest names it by its path in the
// manifest, never by its id, and says the same whether the issue is missing,
// hidden or in another space (INV-22, INV-29).

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"skein-api/internal/authz"
	"skein-api/internal/dependencies"
	"skein-api/internal/errcode"
	"skein-api/internal/issueops"
	"skein-api/internal/issues"
	"skein-api/internal/projects"
)

// MaxSimilar is the most similar issues a warning names for one item.
const MaxSimilar = 5

// DBChecker runs the precheck against the database.
type DBChecker struct {
	Pool     *pgxpool.Pool
	Projects *projects.Store
	Deps     *dependencies.Store
}

// CheckOptions are the parameters of the call the precheck serves.
type CheckOptions struct {
	// UserID is the caller.
	UserID uuid.UUID
	// ProjectID is the project the call resolved the handle of the
	// manifest to: the check uses it and does not resolve the handle
	// again, so the record, the upload and the check name one project.
	// uuid.Nil resolves the handle.
	ProjectID uuid.UUID
	// PerNode is atomic=per-node.
	PerNode bool
	// DupCheck is dupCheck=warn: each item is compared with the issues of
	// the project.
	DupCheck bool
	// Progress is what the passes of a partial record of the same file
	// left: the check reads only what is still to write — the items not
	// applied, the edges still waiting, root.parentId while a top item is
	// not applied (INV-32, R-6). nil checks the whole manifest.
	Progress *Progress
}

// Precheck is the outcome of the precheck of a manifest.
type Precheck struct {
	// ProjectID is the target project.
	ProjectID uuid.UUID
	// Custom tells that the project gives top-level issues explicit ids.
	Custom bool
	// Diagnostics are the defects of the manifest and of its references,
	// in the order of INV-22; any of them refuses the import.
	Diagnostics []Diagnostic
	// Warnings never refuse the import.
	Warnings []Diagnostic
	// Units are the units of commitment in their order (CheckGraph).
	Units []Unit
}

// The reason of every finding about an issue outside the manifest: one
// text, whatever the state of the issue (INV-29).
const reasonUnreachable = "the issue does not exist or is not visible"

// Check prechecks a parsed manifest for the caller. A refusal of the whole
// call — the project unreachable, the caller without the right — is the
// failure; every other defect is a diagnostic of the result. ctx is the
// window of the call: a precheck that has not finished when the window ends
// — its result included, even one that came in as it ended — answers
// import_precheck_timeout (INV-19); a refusal of the call stands.
func (c DBChecker) Check(ctx context.Context, m *Manifest, opt CheckOptions) (Precheck, *issueops.Failure) {
	p, f := c.check(ctx, m, opt)
	if ctx.Err() != nil && (f == nil || f.Code == issueops.ErrCodeInternalError) {
		// A result after the window, or a step outside this file (resolving
		// the project, the gate of rights) that failed as it ended.
		return Precheck{}, internalFailure(ctx, "precheck", ctx.Err())
	}
	return p, f
}

func (c DBChecker) check(ctx context.Context, m *Manifest, opt CheckOptions) (Precheck, *issueops.Failure) {
	projectID := opt.ProjectID
	if projectID == uuid.Nil {
		resolved, perr := issueops.ResolveProjectHandle(ctx, c.Pool, c.Projects, m.Project, opt.UserID)
		if perr != nil {
			return Precheck{}, issueops.ProjectFailure(perr)
		}
		projectID = resolved
	}
	actions := []authz.Action{authz.ActionWrite}
	for _, it := range m.Items {
		if it.Assignee != nil {
			actions = append(actions, authz.ActionAssign)
			break
		}
	}
	if f := issueops.ProjectActionGate(ctx, c.Pool, "skein_import", m.Project, projectID, opt.UserID, actions...); f != nil {
		return Precheck{}, f
	}
	// Only the two fields the check uses: the project card with its
	// counters (projects.Store.GetProject) aggregates every issue and
	// dependency of the project and, on a large project, can take the whole
	// window of the call.
	var prefix, idMode string
	if err := c.Pool.QueryRow(ctx, `SELECT id_prefix, default_id_mode FROM projects WHERE id = $1`, projectID).
		Scan(&prefix, &idMode); err != nil {
		return Precheck{}, internalFailure(ctx, "load project", err)
	}
	custom := idMode == "custom"

	graph := CheckGraph(m, GraphOptions{CustomProject: custom, PerNode: opt.PerNode})
	p := Precheck{ProjectID: projectID, Custom: custom, Units: graph.Units,
		Diagnostics: graph.Diagnostics, Warnings: graph.Warnings}

	tx, err := c.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return Precheck{}, internalFailure(ctx, "begin read-only transaction", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	r := &dbRun{tx: tx, m: m, projectID: projectID, prefix: prefix, custom: custom,
		caller: issues.DependenciesCaller{UserID: opt.UserID}}
	if pg := opt.Progress; pg != nil {
		r.skipItem, r.skipEdge = pg.Applied, func(e int) bool { return !pg.Waiting(e) }
		r.skipRoot = pg.TopApplied(m)
	}
	for _, step := range []func(context.Context) error{
		r.checkRoot, r.checkItems, r.checkEdges, r.matchExternalRefs,
	} {
		if err := step(ctx); err != nil {
			return Precheck{}, internalFailure(ctx, "precheck query", err)
		}
	}
	if err := tx.Rollback(ctx); err != nil {
		return Precheck{}, internalFailure(ctx, "end read-only transaction", err)
	}
	if opt.DupCheck {
		if err := r.similar(ctx, c.Deps); err != nil {
			return Precheck{}, internalFailure(ctx, "duplicate search", err)
		}
	}

	p.Diagnostics = append(p.Diagnostics, r.diags...)
	p.Warnings = append(p.Warnings, r.warns...)
	m.place(p.Diagnostics)
	m.place(p.Warnings)
	SortDiagnostics(p.Diagnostics)
	SortDiagnostics(p.Warnings)
	return p, nil
}

// internalFailure is the answer for a step that could not finish. The end
// of the call's window — its deadline or its cancellation — before the
// precheck is done is import_precheck_timeout (INV-19); any other error is
// internal_error.
func internalFailure(ctx context.Context, what string, err error) *issueops.Failure {
	if ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		slog.WarnContext(ctx, "import precheck ran out of its window", "step", what, "error", err.Error())
		return issueops.Fail(errcode.ImportPrecheckTimeout.String(),
			"the precheck of the import did not finish within the response window", nil)
	}
	slog.ErrorContext(ctx, "import precheck failed", "step", what, "error", err.Error())
	return issueops.Fail(issueops.ErrCodeInternalError, "the precheck of the import failed", nil)
}

type dbRun struct {
	tx        pgx.Tx
	m         *Manifest
	projectID uuid.UUID
	prefix    string
	custom    bool
	caller    issues.DependenciesCaller
	// skipItem and skipEdge leave an item or an edge out of the check, and
	// skipRoot root.parentId: what a pass already wrote, or what another
	// unit of per-node writes. nil checks every one.
	skipItem, skipEdge func(int) bool
	skipRoot           bool
	// rootStanding tells that root.parentId is a standing issue.
	rootStanding bool
	diags        []Diagnostic
	warns        []Diagnostic
}

func (r *dbRun) itemOut(i int) bool { return r.skipItem != nil && r.skipItem(i) }
func (r *dbRun) edgeOut(i int) bool { return r.skipEdge != nil && r.skipEdge(i) }

func (r *dbRun) itemDiag(i int, code, path, reason string) {
	r.diags = append(r.diags, Diagnostic{Code: code, Path: path, Key: r.m.Items[i].Key, Reason: reason,
		section: sectionItems, index: i})
}

// checkRoot checks root.parentId as skein_create checks parentId: one
// answer for a missing, hidden or other-space parent; a closed parent
// refuses children.
func (r *dbRun) checkRoot(ctx context.Context) error {
	id := r.m.RootParentID
	if id == "" || r.skipRoot {
		return nil
	}
	top := func(code, reason string) {
		r.diags = append(r.diags, Diagnostic{Code: code, Path: "root.parentId", Reason: reason, section: sectionTop})
	}
	var projectID uuid.UUID
	var status string
	err := r.tx.QueryRow(ctx, `SELECT project_id, status FROM issues WHERE id = $1`, id).Scan(&projectID, &status)
	if errors.Is(err, pgx.ErrNoRows) {
		top(errcode.ParentNotFound.String(), reasonUnreachable)
		return nil
	}
	if err != nil {
		return fmt.Errorf("loading root.parentId: %w", err)
	}
	if projectID != r.projectID {
		same, err := projects.SameSpace(ctx, r.tx, projectID, r.projectID)
		if err != nil {
			return err
		}
		if !same {
			top(errcode.ParentNotFound.String(), reasonUnreachable)
			return nil
		}
		if _, err := projects.EnsureProjectVisible(ctx, r.tx, projectID, r.caller.UserID); err != nil {
			if errors.Is(err, projects.ErrProjectNotVisible) {
				top(errcode.ParentNotFound.String(), reasonUnreachable)
				return nil
			}
			return err
		}
	}
	switch status {
	case issues.StatusClosed:
		top(errcode.ParentClosed.String(), "root.parentId is closed and takes no children")
	case issues.StatusStanding:
		r.rootStanding = true
	}
	return nil
}

// checkItems checks the members of each item that name something in the
// database.
func (r *dbRun) checkItems(ctx context.Context) error {
	ids := map[string]bool{}
	for _, it := range r.m.Items {
		if r.itemOut(it.Index) {
			continue
		}
		i, path := it.Index, itemPath(it.Index)
		if r.rootStanding && it.Parent == "" && it.Status == issues.StatusStanding {
			r.itemDiag(i, errcode.NestedStandingForbidden.String(), path+".status",
				"a standing item cannot be the child of a standing issue")
		}
		if it.Assignee != nil && *it.Assignee != "" {
			err := issues.CheckAssigneeChoice(ctx, r.tx, *it.Assignee, r.projectID)
			switch {
			case errors.Is(err, issues.ErrAssigneeNotAllowed):
				r.itemDiag(i, errcode.AssigneeNotAllowed.String(), path+".assignee",
					"the assignee chosen by id may not work in this project")
			case err != nil:
				return err
			}
		}
		if len(it.ComponentIDs) > 0 {
			err := issues.AssertComponentsInProject(ctx, r.tx, r.projectID, it.ComponentIDs)
			var wrong *issues.ErrComponentsWrongProject
			switch {
			case errors.As(err, &wrong):
				r.itemDiag(i, errcode.ComponentsWrongProject.String(), path+".componentIds",
					"a component is not a component of the project")
			case err != nil:
				return err
			}
		}
		if err := r.checkExplicitID(ctx, it, ids); err != nil {
			return err
		}
		if it.CloseTargetID != "" {
			if ok, err := r.reachable(ctx, it.CloseTargetID); err != nil {
				return err
			} else if !ok {
				r.itemDiag(i, errcode.IssueNotFound.String(), path+".closeTargetId", reasonUnreachable)
			}
		}
	}
	return nil
}

// checkExplicitID checks the id of a top-level item of a custom project:
// the form skein_create requires, and not taken. A taken id the caller
// cannot see is left to the write, which refuses it too.
func (r *dbRun) checkExplicitID(ctx context.Context, it Item, seen map[string]bool) error {
	if it.ID == "" || !r.custom || it.Parent != "" || r.m.RootParentID != "" {
		return nil
	}
	path := itemPath(it.Index) + ".id"
	canonical, _, err := issues.ValidateCustomID(it.ID, r.prefix)
	if err != nil {
		r.itemDiag(it.Index, errcode.ValidationError.String(), path, "the id must be the project prefix, a dash and a suffix of a-z, 0-9, _ . -")
		return nil
	}
	if seen[canonical] {
		r.itemDiag(it.Index, errcode.IDTaken.String(), path, "another item has the same id")
		return nil
	}
	seen[canonical] = true
	var projectID uuid.UUID
	err = r.tx.QueryRow(ctx, `SELECT project_id FROM issues WHERE id = $1`, canonical).Scan(&projectID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("checking explicit id: %w", err)
	}
	if _, err := projects.EnsureProjectVisible(ctx, r.tx, projectID, r.caller.UserID); err != nil {
		if errors.Is(err, projects.ErrProjectNotVisible) {
			return nil
		}
		return err
	}
	r.itemDiag(it.Index, errcode.IDTaken.String(), path, "an issue already has this id")
	return nil
}

// reachable tells that an issue outside the manifest may be the end of an
// edge or the close target of an item of the project: it exists, lies in
// the space of the project and the caller sees it — the rule of
// skein_dep_add and of closing.
func (r *dbRun) reachable(ctx context.Context, id string) (bool, error) {
	_, err := issues.EnsureCloseTargetVisible(ctx, r.tx, id, r.projectID, r.caller)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, dependencies.ErrTargetNotFound), errors.Is(err, dependencies.ErrDependencyTargetNotVisible):
		return false, nil
	}
	return false, err
}

// checkEdges checks each edge to an existing issue: reachable, and not a
// blocking edge at a standing issue.
func (r *dbRun) checkEdges(ctx context.Context) error {
	for _, e := range r.m.Edges {
		if e.ToID == "" || e.To != "" || r.edgeOut(e.Index) {
			continue
		}
		path := edgePath(e.Index) + ".toId"
		diag := func(code, reason string) {
			r.diags = append(r.diags, Diagnostic{Code: code, Path: path, Key: e.From, Reason: reason,
				section: sectionEdges, index: e.Index})
		}
		ok, err := r.reachable(ctx, e.ToID)
		if err != nil {
			return err
		}
		if !ok {
			diag(errcode.IssueNotFound.String(), reasonUnreachable)
			continue
		}
		if e.Type != dependencies.DepBlocks && e.Type != dependencies.DepWaitsFor {
			continue
		}
		var status string
		if err := r.tx.QueryRow(ctx, `SELECT status FROM issues WHERE id = $1`, e.ToID).Scan(&status); err != nil {
			return fmt.Errorf("loading edge target status: %w", err)
		}
		if status == issues.StatusStanding {
			diag(errcode.BlockerTargetStanding.String(), "a "+e.Type+" edge cannot point at a standing issue")
		}
	}
	return nil
}

// matchExternalRefs warns of an item whose externalRef an issue of the
// project already has, naming that issue; the item is still created
// (SC-018).
func (r *dbRun) matchExternalRefs(ctx context.Context) error {
	for _, it := range r.m.Items {
		if it.ExternalRef == nil || strings.TrimSpace(*it.ExternalRef) == "" || r.itemOut(it.Index) {
			continue
		}
		rows, err := r.tx.Query(ctx,
			`SELECT id FROM issues WHERE project_id = $1 AND external_ref = $2 ORDER BY id`,
			r.projectID, *it.ExternalRef)
		if err != nil {
			return fmt.Errorf("matching externalRef: %w", err)
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return fmt.Errorf("matching externalRef: %w", err)
		}
		if len(ids) == 0 {
			continue
		}
		r.warns = append(r.warns, Diagnostic{Code: WarningExternalRefDuplicate, Path: itemPath(it.Index) + ".externalRef",
			Key: it.Key, Reason: "an issue of the project has the same externalRef", Existing: ids,
			section: sectionItems, index: it.Index})
	}
	return nil
}

// similar runs the duplicate search of skein_create for each item and
// warns of at most MaxSimilar similar issues of the project. A search that
// could not use the semantic layer is one dup_check_degraded warning; it
// never refuses the import.
func (r *dbRun) similar(ctx context.Context, deps *dependencies.Store) error {
	degraded := false
	for _, it := range r.m.Items {
		if it.Title == "" || r.itemOut(it.Index) {
			continue
		}
		description := ""
		if it.Description != nil {
			description = *it.Description
		}
		report, err := deps.CheckDuplicates(ctx, r.projectID, it.Title, description)
		if err != nil {
			return err
		}
		degraded = degraded || report.Degraded
		if len(report.Candidates) == 0 {
			continue
		}
		ids := make([]string, 0, min(len(report.Candidates), MaxSimilar))
		for _, c := range report.Candidates[:min(len(report.Candidates), MaxSimilar)] {
			ids = append(ids, c.ID)
		}
		r.warns = append(r.warns, Diagnostic{Code: WarningPossibleDuplicate, Path: itemPath(it.Index),
			Key: it.Key, Reason: "issues of the project are similar to the item", Existing: ids,
			section: sectionItems, index: it.Index})
	}
	if degraded {
		r.warns = append(r.warns, Diagnostic{Code: WarningDupCheckDegraded, Path: "",
			Reason: "the duplicate search ran without its semantic layer", section: sectionTop})
	}
	return nil
}

// recheckInTx runs the checks of the database against the live state again,
// inside the write transaction tx of the executor (SC-022, R-6): the root
// parent, the items and the edges, for the user of the original call. A
// change since the precheck gives the finding of the same code the precheck
// gives, and the transaction, which saw the same state, writes nothing. The
// graph of the manifest and its duplicates do not change and are not
// checked again.
func recheckInTx(ctx context.Context, tx pgx.Tx, m *Manifest, projectID uuid.UUID, prefix string, custom bool,
	caller issues.DependenciesCaller,
) ([]Diagnostic, error) {
	return recheck(ctx, &dbRun{tx: tx, m: m, projectID: projectID, prefix: prefix, custom: custom, caller: caller})
}

// recheckUnitInTx is recheckInTx of one unit of per-node, inside its write
// transaction: root.parentId for the unit of the root, the items of the
// unit and its edges.
func recheckUnitInTx(ctx context.Context, tx pgx.Tx, m *Manifest, u Unit, projectID uuid.UUID, prefix string,
	custom bool, caller issues.DependenciesCaller,
) ([]Diagnostic, error) {
	items, edges := map[int]bool{}, map[int]bool{}
	for _, i := range u.Items {
		items[i] = true
	}
	for _, e := range u.Edges {
		edges[e] = true
	}
	return recheck(ctx, &dbRun{tx: tx, m: m, projectID: projectID, prefix: prefix, custom: custom, caller: caller,
		skipItem: func(i int) bool { return !items[i] }, skipEdge: func(e int) bool { return !edges[e] },
		skipRoot: u.Parent != ""})
}

func recheck(ctx context.Context, r *dbRun) ([]Diagnostic, error) {
	for _, step := range []func(context.Context) error{r.checkRoot, r.checkItems, r.checkEdges} {
		if err := step(ctx); err != nil {
			return nil, err
		}
	}
	r.m.place(r.diags)
	SortDiagnostics(r.diags)
	return r.diags, nil
}

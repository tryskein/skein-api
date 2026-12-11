package imports

// pernode.go — atomic=per-node (INV-28, R-7, INV-18, INV-31, INV-32, R-6).
//
// A pass of per-node commits the manifest unit by unit, in the order of the
// units (CheckGraph): the unit of the root holds the items without a parent,
// the unit of a node its direct children. Each unit is one write
// transaction: its issues under the ids planned for them, the child counter
// of each new parent right after its insert (the ids of its children are
// planned there and kept with the items, so a later pass inserts the same
// ones), the edges whose second end the unit writes, the close links of its
// closed items, the states of its items and edges and its contribution to
// the outcome of the pass; its last statement is the fencing statement over
// the row of the record. A unit refused by the live state leaves its items
// failed with the code, the units that depend on it not started and its
// edges waiting; the other units go on. The pass ends with one
// terminalization (Terminalize), which reads the contributions of the units
// it committed. A continuation — the same file again while the record is
// partial — reopens the record for one more pass, which writes what is
// left.

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"skein-api/internal/auth"
	"skein-api/internal/authz"
	"skein-api/internal/dependencies"
	"skein-api/internal/errcode"
	"skein-api/internal/issueops"
	"skein-api/internal/issues"
)

// Seams of the tests of per-node; nil in the process.
var (
	// unitWritesSeam runs in the transaction of a unit after its writes,
	// before its fencing statement. A *refusal refuses the unit; any other
	// error ends the pass.
	unitWritesSeam func(ctx context.Context, recordID uuid.UUID, passNo int, u Unit) error
	// unitFenceSeam runs between the fencing statement of a unit and its
	// commit.
	unitFenceSeam func(recordID uuid.UUID, u Unit)
	// unitCommitSeam runs right after a unit committed.
	unitCommitSeam func(recordID uuid.UUID, u Unit)
	// unitPlanSeam runs after the ids of the top items of a unit are
	// planned, before its transaction.
	unitPlanSeam func(recordID uuid.UUID, tops []string)
)

// Progress is what the committed passes of a record left.
type Progress struct {
	// IDs is the issue of each applied item, by index; "" for an item not
	// applied.
	IDs []string
	// Planned is the id planned for each item not applied — by the unit
	// that created its parent; "" when none is planned.
	Planned []string
	// Edges is the state of each edge of edges[], by index.
	Edges []string
	// Closes is the state of the close link of each item that draws one
	// apart from edges[], by item index.
	Closes map[int]string
}

// Applied tells that item i was applied.
func (p *Progress) Applied(i int) bool { return i < len(p.IDs) && p.IDs[i] != "" }

// Waiting tells that edge e of edges[] is still to write.
func (p *Progress) Waiting(e int) bool { return e >= len(p.Edges) || p.Edges[e] == EdgeWaiting }

// TopApplied tells that every item without a parent in m was applied.
func (p *Progress) TopApplied(m *Manifest) bool {
	for _, it := range m.Items {
		if it.Parent == "" && !p.Applied(it.Index) {
			return false
		}
	}
	return true
}

// LoadProgress reads the progress of record recordID as q sees it.
func LoadProgress(ctx context.Context, q interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}, recordID uuid.UUID) (*Progress, error) {
	p := &Progress{Closes: map[int]string{}}
	rows, err := q.Query(ctx, `
SELECT item_index, state, planned_issue_id FROM import_items
 WHERE import_record_id = $1 ORDER BY item_index`, recordID)
	if err != nil {
		return nil, fmt.Errorf("reading the items of the import: %w", err)
	}
	for rows.Next() {
		var (
			idx     int
			state   string
			planned *string
		)
		if err := rows.Scan(&idx, &state, &planned); err != nil {
			rows.Close()
			return nil, fmt.Errorf("reading an item of the import: %w", err)
		}
		if idx != len(p.IDs) {
			rows.Close()
			return nil, fmt.Errorf("the items of import record %s are not contiguous at %d", recordID, idx)
		}
		id, plan := "", deref(planned)
		if state == "applied" {
			id, plan = plan, ""
		}
		p.IDs, p.Planned = append(p.IDs, id), append(p.Planned, plan)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading the items of the import: %w", err)
	}
	rows, err = q.Query(ctx, `
SELECT origin, position, state FROM import_edges WHERE import_record_id = $1 ORDER BY origin DESC, position`, recordID)
	if err != nil {
		return nil, fmt.Errorf("reading the edges of the import: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			origin, state string
			pos           int
		)
		if err := rows.Scan(&origin, &pos, &state); err != nil {
			return nil, fmt.Errorf("reading an edge of the import: %w", err)
		}
		if origin == originCloseTarget {
			p.Closes[pos] = state
			continue
		}
		if pos != len(p.Edges) {
			return nil, fmt.Errorf("the edges of import record %s are not contiguous at %d", recordID, pos)
		}
		p.Edges = append(p.Edges, state)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading the edges of the import: %w", err)
	}
	return p, nil
}

// Remaining is the part of m a partial record of the same file still has
// to write: the items not applied and the edges still waiting, each with
// its index in m.
func Remaining(m *Manifest, p *Progress) *Manifest {
	out := *m
	out.Items, out.Edges = nil, nil
	for _, it := range m.Items {
		if !p.Applied(it.Index) {
			out.Items = append(out.Items, it)
		}
	}
	for _, e := range m.Edges {
		if p.Waiting(e.Index) {
			out.Edges = append(out.Edges, e)
		}
	}
	return &out
}

// passView is what a pass of per-node knows of its record while it runs:
// the progress it read at its start and the units it committed since.
type passView struct {
	m        *Manifest
	keyIndex map[string]int
	children map[string][]int
	pg       *Progress
	// foreign tells, per item, whether someone else's ancestor keeps the
	// default from assigning it (foreignAncestors), read once per pass.
	foreign []bool
}

func newPassView(m *Manifest, pg *Progress) (*passView, error) {
	if len(pg.IDs) != len(m.Items) || len(pg.Edges) != len(m.Edges) {
		return nil, fmt.Errorf("the record holds %d items and %d edges, the manifest %d and %d",
			len(pg.IDs), len(pg.Edges), len(m.Items), len(m.Edges))
	}
	v := &passView{m: m, keyIndex: make(map[string]int, len(m.Items)), children: map[string][]int{}, pg: pg}
	for i, it := range m.Items {
		v.keyIndex[it.Key] = i
		if it.Parent != "" {
			v.children[it.Parent] = append(v.children[it.Parent], i)
		}
	}
	return v, nil
}

// done tells that every item of u was applied: the unit committed in an
// earlier pass or earlier in this one.
func (v *passView) done(u Unit) bool {
	for _, i := range u.Items {
		if !v.pg.Applied(i) {
			return false
		}
	}
	return true
}

// ready tells that the units u depends on have committed: the unit of its
// parent, and the unit of the close target by key of each closed item.
func (v *passView) ready(u Unit) bool {
	if u.Parent != "" && !v.pg.Applied(v.keyIndex[u.Parent]) {
		return false
	}
	in := map[int]bool{}
	for _, i := range u.Items {
		in[i] = true
	}
	for _, i := range u.Items {
		it := v.m.Items[i]
		if _, ok := closeLinkType[it.CloseOutcome]; !ok || it.CloseTarget == "" {
			continue
		}
		if j := v.keyIndex[it.CloseTarget]; !in[j] && !v.pg.Applied(j) {
			return false
		}
	}
	return true
}

// unitEdges are the waiting edges of edges[] the unit u writes: one end in
// u and the other applied, in u or an existing issue (INV-28: an edge is
// written by the unit of its second end).
func (v *passView) unitEdges(u Unit) []int {
	in := map[int]bool{}
	for _, i := range u.Items {
		in[i] = true
	}
	var out []int
	for _, e := range v.m.Edges {
		if !v.pg.Waiting(e.Index) {
			continue
		}
		from := v.keyIndex[e.From]
		to, toKnown := -1, e.ToID != ""
		if e.To != "" {
			to = v.keyIndex[e.To]
			toKnown = in[to] || v.pg.Applied(to)
		}
		if (in[from] || (to >= 0 && in[to])) && (in[from] || v.pg.Applied(from)) && toKnown {
			out = append(out, e.Index)
		}
	}
	return out
}

// unitDone is what a committed unit changed in the view.
type unitDone struct {
	ids     map[int]string
	planned map[int]string
	// edges are the states the unit gave its edges of edges[]; codes the
	// codes of those it refused.
	edges    map[int]string
	codes    map[int]string
	closings []int
}

func (v *passView) commit(d unitDone) {
	for i, id := range d.ids {
		v.pg.IDs[i], v.pg.Planned[i] = id, ""
	}
	for i, id := range d.planned {
		v.pg.Planned[i] = id
	}
	for e, s := range d.edges {
		v.pg.Edges[e] = s
	}
	for _, i := range d.closings {
		v.pg.Closes[i] = EdgeWritten
	}
}

// runPerNode executes a pass of per-node and returns the end it committed.
func (x *Executor) runPerNode(ctx context.Context, l *lease, out Outcome) (ExecutionResult, error) {
	m := out.Manifest
	var t allTarget
	t.ID = out.Precheck.ProjectID
	if err := x.Pool.QueryRow(ctx, `SELECT id_prefix, default_id_mode FROM projects WHERE id = $1`, t.ID).
		Scan(&t.Prefix, &t.Mode); err != nil {
		return ExecutionResult{}, fmt.Errorf("loading the target project: %w", err)
	}
	pg, err := LoadProgress(ctx, x.Pool, out.RecordID)
	if err != nil {
		return ExecutionResult{}, err
	}
	v, err := newPassView(m, pg)
	if err != nil {
		return ExecutionResult{}, err
	}
	if v.foreign, err = foreignAncestors(ctx, x.Pool, m, v.keyIndex, out.Authority); err != nil {
		return ExecutionResult{}, err
	}
	for idx, u := range out.Precheck.Units {
		if ctx.Err() != nil {
			return ExecutionResult{}, fmt.Errorf("the pass stopped before unit %d: %w", idx, context.Cause(ctx))
		}
		if v.done(u) || !v.ready(u) {
			continue
		}
		if err := x.runUnit(ctx, l, out, t, v, idx, u); err != nil {
			return ExecutionResult{}, err
		}
	}
	state, ended, err := terminalize(ctx, x.Pool, out.RecordID, TerminalizeBy{Token: out.ExecutorToken})
	if err != nil {
		return ExecutionResult{}, err
	}
	if !ended {
		return ExecutionResult{}, errFenced
	}
	return ExecutionResult{State: state}, nil
}

// runUnit runs unit u, the idx-th unit of the pass: its write
// transaction, or, when the live state refuses it, the record of its
// failure. An error ends the pass.
func (x *Executor) runUnit(ctx context.Context, l *lease, out Outcome, t allTarget, v *passView, idx int, u Unit) error {
	m := out.Manifest
	for attempt := 1; ; attempt++ {
		var plan topPlan
		if u.Parent == "" {
			var err error
			if plan, err = x.planTops(ctx, m, t); err != nil {
				var ref *refusal
				if errors.As(err, &ref) {
					return x.failUnit(ctx, l, out, idx, u, ref.diags)
				}
				return err
			}
			if unitPlanSeam != nil {
				unitPlanSeam(out.RecordID, plan.topIDs())
			}
		}
		// The identity of the original call, for the transaction; the
		// authority itself is checked again by each attempt.
		tctx, err := out.Authority.Recheck(ctx, x.Pool, x.Keys, x.Clock.Now(), t.ID, nil)
		if err != nil {
			return err
		}
		var done unitDone
		n := 0
		err = issues.RunImportTx(tctx, x.Pool, "importUnit", func(tx pgx.Tx) error {
			l.attempt()
			n++
			if writeAttemptSeam != nil {
				if err := writeAttemptSeam(out.RecordID, n); err != nil {
					return err
				}
			}
			// Each attempt, a retry after a serialization failure as well,
			// checks the authority before it writes (INV-30): a revoked key
			// or a lost write on the target project ends the pass; a key
			// that no longer reaches the existing issue a link of this unit
			// names refuses only this unit.
			wctx, err := out.Authority.Recheck(tctx, tx, x.Keys, x.Clock.Now(), t.ID, nil)
			if err != nil {
				return err
			}
			lost, err := unreachedTargets(wctx, tx, t.ID, unitTargets(m, v, u))
			if err != nil {
				return err
			}
			if len(lost) > 0 {
				return &refusal{diags: lost}
			}
			var werr error
			done, werr = x.writeUnit(wctx, tx, l, out, t, v, idx, u, plan)
			return werr
		})
		if err == nil {
			v.commit(done)
			if unitCommitSeam != nil {
				unitCommitSeam(out.RecordID, u)
			}
			return nil
		}
		var (
			ref      *refusal
			collided *hashCollision
		)
		switch {
		case errors.As(err, &collided) && attempt < hashPlanAttempts:
			continue
		case collided != nil:
			return x.failUnit(ctx, l, out, idx, u, []Diagnostic{unitDiag(errcode.IDTaken.String(), itemPath(u.Items[0]),
				m.Items[u.Items[0]].Key, "the ids drawn for the unit kept colliding with issues created meanwhile")})
		case errors.As(err, &ref):
			return x.failUnit(ctx, l, out, idx, u, ref.diags)
		case errors.Is(err, issues.ErrSerializationRetry):
			// A unit that kept losing its serialization races is refused
			// for this pass: the units committed stay, a repeat writes it.
			return x.failUnit(ctx, l, out, idx, u, []Diagnostic{unitDiag(errcode.ImportFailed.String(),
				itemPath(u.Items[0]), m.Items[u.Items[0]].Key,
				"the write of the unit kept losing serialization races; the same file may be imported again")})
		}
		return err
	}
}

// unitTarget is an existing issue a link of a unit names: its id, the path
// of the reference in the manifest and the key of the item it is on.
type unitTarget struct {
	id, path, key string
}

// unitTargets are the existing issues the links unit u writes in this pass
// name: root.parentId for the unit of the top items, the toId of its
// waiting edges and the closeTargetId of its items.
func unitTargets(m *Manifest, v *passView, u Unit) []unitTarget {
	var out []unitTarget
	if u.Parent == "" && m.RootParentID != "" {
		out = append(out, unitTarget{id: m.RootParentID, path: rootParentPath})
	}
	for _, i := range v.unitEdges(u) {
		if e := m.Edges[i]; e.ToID != "" {
			out = append(out, unitTarget{id: e.ToID, path: edgePath(i) + ".toId", key: e.From})
		}
	}
	for _, i := range u.Items {
		if it := m.Items[i]; it.CloseTargetID != "" {
			out = append(out, unitTarget{id: it.CloseTargetID, path: itemPath(i) + ".closeTargetId", key: it.Key})
		}
	}
	return out
}

// unreachedTargets are the findings import_grant_revoked of the targets
// whose project the user and the key of the original call, as wctx
// carries them, no longer reach together: the key narrowed, or the user
// lost the project (INV-30). A target in the project of the import, and an
// issue that no longer exists, are left to the check inside the write.
func unreachedTargets(wctx context.Context, q rowsQuerier, project uuid.UUID, targets []unitTarget) ([]Diagnostic, error) {
	if len(targets) == 0 {
		return nil, nil
	}
	ids := make([]string, len(targets))
	for k, t := range targets {
		ids[k] = t.id
	}
	rows, err := q.Query(wctx, `SELECT id, project_id FROM issues WHERE id = ANY($1)`, ids)
	if err != nil {
		return nil, fmt.Errorf("reading the projects the unit links to: %w", err)
	}
	projectOf := map[string]uuid.UUID{}
	for rows.Next() {
		var (
			id string
			p  uuid.UUID
		)
		if err := rows.Scan(&id, &p); err != nil {
			rows.Close()
			return nil, fmt.Errorf("reading the projects the unit links to: %w", err)
		}
		projectOf[id] = p
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading the projects the unit links to: %w", err)
	}
	scope := authz.FromContext(wctx)
	reached := map[uuid.UUID]bool{}
	var out []Diagnostic
	for _, t := range targets {
		p, ok := projectOf[t.id]
		if !ok || p == project {
			continue
		}
		r, known := reached[p]
		if !known {
			_, err := authz.ProjectAccess(wctx, q, scope, p)
			switch {
			case err == nil:
				r = true
			case errors.Is(err, authz.ErrNotVisible):
				r = false
			default:
				return nil, fmt.Errorf("checking the reach of external project %s: %w", p, err)
			}
			reached[p] = r
		}
		if !r {
			out = append(out, unitDiag(errcode.ImportGrantRevoked.String(), t.path, t.key,
				"the user or the key of the original call no longer reaches the project of this existing issue"))
		}
	}
	return out, nil
}

// unitDiag is a finding of a unit, placed in the order of INV-22 by its
// path.
func unitDiag(code, path, key, reason string) Diagnostic {
	d := Diagnostic{Code: code, Path: path, Key: key, Reason: reason}
	return placedByPath(d)
}

// placedByPath sets the section and the index of a finding from the
// element of items or edges its path names.
func placedByPath(d Diagnostic) Diagnostic {
	var idx int
	switch {
	case scanPath(d.Path, "items[%d]", &idx):
		d.section, d.index = sectionItems, idx
	case scanPath(d.Path, "edges[%d]", &idx):
		d.section, d.index = sectionEdges, idx
	default:
		d.section, d.index = sectionTop, 0
	}
	return d
}

func scanPath(path, format string, idx *int) bool {
	n, err := fmt.Sscanf(path, format, idx)
	return err == nil && n == 1
}

// failUnit records, in a fenced transaction of its own, that unit u was
// refused with diags: each of its items failed with its own finding, or the
// first finding of the unit when it has none of its own (failedItems), its
// edges left waiting, and the findings as the contribution of the unit to
// the pass, so whoever ends the pass reports them.
func (x *Executor) failUnit(ctx context.Context, l *lease, out Outcome, idx int, u Unit, diags []Diagnostic) error {
	for i := range diags {
		if diags[i].section == sectionTop {
			diags[i] = placedByPath(diags[i])
		}
	}
	out.Manifest.place(diags)
	SortDiagnostics(diags)
	stored := encodeStored(diags)
	failed := failedItems(out.Manifest, u, diags)
	items, codes := make([]int32, len(failed)), make([]string, len(failed))
	for k, f := range failed {
		items[k], codes[k] = int32(f.Index), f.Code
	}
	return issues.RunImportTx(ctx, x.Pool, "importUnitFailure", func(tx pgx.Tx) error {
		l.attempt()
		if err := l.running(ctx, tx); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
UPDATE import_items i SET state = 'failed', error_code = f.code
  FROM unnest($2::int[], $3::text[]) AS f(item_index, code)
 WHERE i.import_record_id = $1 AND i.item_index = f.item_index`, out.RecordID, items, codes); err != nil {
			return fmt.Errorf("recording the failed items of the unit: %w", err)
		}
		if err := insertContribution(ctx, tx, out.RecordID, out.PassNo, idx,
			unitContribution{Errors: stored, Failed: failed}); err != nil {
			return err
		}
		return l.fenceUnit(ctx, tx)
	})
}

// failedItem is an item of a refused unit with the finding it failed by:
// the code and the path the finding is at, which tells the existing issue
// it concerns (INV-29).
type failedItem struct {
	Index int    `json:"index"`
	Code  string `json:"code"`
	Path  string `json:"path,omitempty"`
}

// failedItems gives each item of u the finding it failed by: the first
// finding of its own — at the item or one of its members, or at an edge of
// edges[] that leaves it (the finding carries its key) — else the first
// finding of the unit (diags, sorted).
func failedItems(m *Manifest, u Unit, diags []Diagnostic) []failedItem {
	out := make([]failedItem, len(u.Items))
	for k, i := range u.Items {
		d := diags[0]
		own, key := itemPath(i), m.Items[i].Key
		for _, c := range diags {
			if c.Path == own || strings.HasPrefix(c.Path, own+".") ||
				(c.section == sectionEdges && c.Key == key) {
				d = c
				break
			}
		}
		out[k] = failedItem{Index: i, Code: d.Code, Path: d.Path}
	}
	return out
}

func insertContribution(ctx context.Context, tx pgx.Tx, recordID uuid.UUID, passNo, idx int, c unitContribution) error {
	if c.Counters.Edges == nil {
		c.Counters.Edges = map[string]int{}
	}
	if _, err := tx.Exec(ctx, `
INSERT INTO import_unit_contributions (import_record_id, pass_no, unit_index, contribution)
VALUES ($1, $2, $3, $4)`, recordID, passNo, idx, c); err != nil {
		return fmt.Errorf("recording the contribution of the unit: %w", err)
	}
	return nil
}

// writeUnit is the write transaction of unit u.
func (x *Executor) writeUnit(ctx context.Context, tx pgx.Tx, l *lease, out Outcome, t allTarget, v *passView,
	idx int, u Unit, plan topPlan) (unitDone, error) {
	m := out.Manifest
	a := out.Authority
	role, _ := auth.UserRoleFrom(ctx)
	caller := issues.DependenciesCaller{UserID: a.UserID, Role: role}
	done := unitDone{ids: map[int]string{}, planned: map[int]string{}, edges: map[int]string{}, codes: map[int]string{}}

	if err := l.running(ctx, tx); err != nil {
		return unitDone{}, err
	}
	edges := v.unitEdges(u)
	check := u
	check.Edges = edges
	diags, err := recheckUnitInTx(ctx, tx, m, check, t.ID, t.Prefix, out.Precheck.Custom, caller)
	if err != nil {
		return unitDone{}, err
	}
	if len(diags) > 0 {
		return unitDone{}, &refusal{diags: diags}
	}

	// The ids of the unit: planned for the top items now, by the unit of
	// the parent for its children.
	ids := map[int]string{}
	for _, i := range u.Items {
		id := v.pg.Planned[i]
		if u.Parent == "" {
			id = plan[i]
		}
		if id == "" {
			return unitDone{}, fmt.Errorf("no id is planned for item %d of the import", i)
		}
		ids[i] = id
	}
	// An id taken by an issue the import did not create — an explicit id
	// given by hand meanwhile — refuses the unit before any insert: the
	// unit never collides with it (R-6).
	if err := takenIDs(ctx, tx, m, t, u, ids); err != nil {
		return unitDone{}, err
	}

	var username string
	if err := tx.QueryRow(ctx, `SELECT username FROM users WHERE id = $1`, a.UserID).Scan(&username); err != nil {
		return unitDone{}, fmt.Errorf("reading the author of the import: %w", err)
	}
	actorRole := "agent"
	if a.Defaults.Kind == issues.SourceHuman {
		actorRole = "human"
	}
	ia := issues.Actor{UserID: a.UserID, Username: username, Role: actorRole, SessionID: a.SessionID}
	da := dependencies.Actor{UserID: a.UserID, Username: username, Role: actorRole, SessionID: a.SessionID}
	foreign := v.foreign
	idOf := func(i int) string {
		if id, ok := ids[i]; ok {
			return id
		}
		return v.pg.IDs[i]
	}

	for _, i := range u.Items {
		it := m.Items[i]
		in := createInput(it, a.Defaults, foreign[i], m.ImportID, ids[i])
		switch {
		case it.Parent != "":
			p := v.keyIndex[it.Parent]
			parent := idOf(p)
			in.ParentID = &parent
			if m.Items[p].Status == issues.StatusClosed {
				in.Import.ClosedParentFromImport = parent
			}
		case m.RootParentID != "":
			root := m.RootParentID
			in.ParentID = &root
		}
		in.DependenciesCaller = &caller
		if _, err := x.Issues.CreateImportedInTx(ctx, tx, t.ID, t.Prefix, t.Mode, in, a.UserID, ia); err != nil {
			if errors.Is(err, issues.ErrIDTaken) && t.Mode == "hash" && it.Parent == "" && m.RootParentID == "" && it.ID == "" {
				return unitDone{}, &hashCollision{err: err}
			}
			if retryableTx(err) {
				return unitDone{}, err
			}
			f := issueops.MapCreateError(ctx, err, a.UserID, t.ID)
			if f.Code == issueops.ErrCodeInternalError {
				return unitDone{}, err
			}
			return unitDone{}, &refusal{diags: []Diagnostic{unitDiag(f.Code, itemPath(i), it.Key, f.Message)}}
		}
		if kids := v.children[it.Key]; len(kids) > 0 {
			kidIDs, err := NewParentChildIDs(ctx, tx, m, ids[i], len(kids))
			if err != nil {
				return unitDone{}, err
			}
			for k, c := range kids {
				done.planned[c] = kidIDs[k]
			}
		}
	}

	counters := CompletedCounters{Created: len(u.Items), Edges: map[string]int{}}
	var stored []storedDiagnostic
	written, refused, err := x.writeUnitEdges(ctx, tx, m, v, ids, edges, caller.UserID, role, da)
	if err != nil {
		return unitDone{}, err
	}
	for _, e := range written {
		done.edges[e.index] = EdgeWritten
		if e.created {
			counters.Edges[m.Edges[e.index].Type]++
		}
	}
	for _, d := range refused {
		done.edges[d.index], done.codes[d.index] = EdgeRefused, d.Code
		stored = append(stored, encodeStored([]Diagnostic{d.Diagnostic})...)
	}

	for _, i := range u.Items {
		it := m.Items[i]
		c, ok := closeLinkOf(it)
		if !ok {
			continue
		}
		target := it.CloseTargetID
		if target == "" {
			target = idOf(v.keyIndex[it.CloseTarget])
		}
		state, err := issues.LinkImportCloseTarget(ctx, tx, ids[i], target, it.CloseOutcome, caller, ia)
		if err != nil {
			var conflict *issues.ErrCloseTargetConflict
			if errors.As(err, &conflict) {
				return unitDone{}, &refusal{diags: []Diagnostic{unitDiag(errcode.CloseTargetConflict.String(),
					itemPath(i)+".closeTarget", it.Key, err.Error())}}
			}
			if retryableTx(err) {
				return unitDone{}, err
			}
			f := issueops.MapCreateError(ctx, err, a.UserID, t.ID)
			if f.Code == issueops.ErrCodeInternalError {
				return unitDone{}, err
			}
			return unitDone{}, &refusal{diags: []Diagnostic{unitDiag(f.Code, itemPath(i)+".closeTarget", it.Key, f.Message)}}
		}
		if state == issues.CloseLinkCreated {
			counters.Edges[c.Link]++
		}
		if !sameAsManifestEdge(m, c) {
			done.closings = append(done.closings, i)
		}
	}

	if err := recordUnitRows(ctx, tx, out.RecordID, ids, done); err != nil {
		return unitDone{}, err
	}
	unitIDs := make([]string, 0, len(u.Items))
	nodes := make([]string, 0, len(u.Items))
	for _, i := range u.Items {
		j := i
		for m.Items[j].Parent != "" {
			j = v.keyIndex[m.Items[j].Parent]
		}
		unitIDs, nodes = append(unitIDs, ids[i]), append(nodes, idOf(j))
	}
	created, err := createdIssues(ctx, tx, unitIDs, nodes)
	if err != nil {
		return unitDone{}, err
	}
	counters.Errors = len(stored)
	if err := insertContribution(ctx, tx, out.RecordID, out.PassNo, idx,
		unitContribution{Created: created, Counters: counters, Errors: stored}); err != nil {
		return unitDone{}, err
	}
	if unitWritesSeam != nil {
		if err := unitWritesSeam(ctx, out.RecordID, out.PassNo, u); err != nil {
			return unitDone{}, err
		}
	}
	if err := l.fenceUnit(ctx, tx); err != nil {
		return unitDone{}, err
	}
	if unitFenceSeam != nil {
		unitFenceSeam(out.RecordID, u)
	}
	done.ids = ids
	return done, nil
}

// takenIDs refuses the unit when an issue holds an id planned for one of
// its items: id_taken of that item, or a hash collision to plan again.
func takenIDs(ctx context.Context, tx pgx.Tx, m *Manifest, t allTarget, u Unit, ids map[int]string) error {
	planned := make([]string, 0, len(ids))
	for _, id := range ids {
		planned = append(planned, id)
	}
	rows, err := tx.Query(ctx, `SELECT id FROM issues WHERE id = ANY($1::text[])`, planned)
	if err != nil {
		return fmt.Errorf("checking the ids planned for the unit: %w", err)
	}
	taken, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return fmt.Errorf("checking the ids planned for the unit: %w", err)
	}
	if len(taken) == 0 {
		return nil
	}
	held := map[string]bool{}
	for _, id := range taken {
		held[id] = true
	}
	var diags []Diagnostic
	for _, i := range u.Items {
		if !held[ids[i]] {
			continue
		}
		it := m.Items[i]
		if t.Mode == "hash" && it.Parent == "" && m.RootParentID == "" && it.ID == "" {
			return &hashCollision{err: issues.ErrIDTaken}
		}
		path := itemPath(i)
		if it.ID != "" {
			path += ".id"
		}
		diags = append(diags, unitDiag(errcode.IDTaken.String(), path, it.Key, "an issue already has the id planned for the item"))
	}
	return &refusal{diags: diags}
}

// unitEdge is an edge of edges[] the unit wrote; created tells that the
// unit inserted it, not found it already in the live graph.
type unitEdge struct {
	index   int
	created bool
}

// writeUnitEdges writes the edges of edges[] the unit holds. An edge whose
// end is an issue an earlier pass created and people deleted since is
// refused for good (target_deleted): the issue is not created again
// (INV-11) and the unit commits without the edge. The triple of an edge
// already in the live graph is not inserted twice. Every other edge is
// written through the ordinary rules, the walk of the live graph for
// cycles included: per-node checks every cycle against the live graph, as
// it stands when the unit commits (INV-28).
func (x *Executor) writeUnitEdges(ctx context.Context, tx pgx.Tx, m *Manifest, v *passView, ids map[int]string,
	edges []int, user uuid.UUID, role string, da dependencies.Actor) ([]unitEdge, []unitRefusal, error) {
	idOf := func(key string) (string, bool) {
		i := v.keyIndex[key]
		if id, ok := ids[i]; ok {
			return id, true
		}
		return v.pg.IDs[i], false
	}
	// The ends created by earlier units that people may have deleted.
	var earlier []string
	for _, e := range edges {
		ed := m.Edges[e]
		if id, own := idOf(ed.From); !own {
			earlier = append(earlier, id)
		}
		if ed.To != "" {
			if id, own := idOf(ed.To); !own {
				earlier = append(earlier, id)
			}
		}
	}
	present := map[string]bool{}
	if len(earlier) > 0 {
		rows, err := tx.Query(ctx, `SELECT id FROM issues WHERE id = ANY($1::text[])`, earlier)
		if err != nil {
			return nil, nil, fmt.Errorf("reading the ends of the edges of the unit: %w", err)
		}
		found, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return nil, nil, fmt.Errorf("reading the ends of the edges of the unit: %w", err)
		}
		for _, id := range found {
			present[id] = true
		}
	}
	depCaller := dependencies.CallerAccess{UserID: user, Role: role}
	var (
		written []unitEdge
		refused []unitRefusal
	)
	for _, e := range edges {
		ed := m.Edges[e]
		from, ownFrom := idOf(ed.From)
		to, ownTo := ed.ToID, true
		if ed.To != "" {
			to, ownTo = idOf(ed.To)
		}
		if (!ownFrom && !present[from]) || (!ownTo && ed.To != "" && !present[to]) {
			refused = append(refused, unitRefusal{index: e, Diagnostic: unitDiag(errcode.TargetDeleted.String(), edgePath(e), ed.From,
				reasonTargetDeleted)})
			continue
		}
		var exists bool
		if err := tx.QueryRow(ctx, `
SELECT EXISTS (SELECT 1 FROM dependencies WHERE from_id = $1 AND to_id = $2 AND type = $3)`, from, to, ed.Type).
			Scan(&exists); err != nil {
			return nil, nil, fmt.Errorf("reading an edge of the unit: %w", err)
		}
		if exists {
			written = append(written, unitEdge{index: e})
			continue
		}
		in := dependencies.CreateDepInput{ToID: to, Type: ed.Type}
		if ed.Gate != "" {
			g := ed.Gate
			in.Gate = &g
		}
		if _, err := dependencies.CreateInTx(ctx, tx, from, in, depCaller, da); err != nil {
			// A lost serialization race ends this attempt of the unit's
			// transaction, which RunImportTx runs again.
			if retryableTx(err) {
				return nil, nil, err
			}
			f := issueops.MapDepAddError(ctx, err, user, from, to, ed.Type)
			if f.Code == issueops.ErrCodeInternalError {
				return nil, nil, err
			}
			return nil, nil, &refusal{diags: []Diagnostic{unitDiag(f.Code, edgePath(e), ed.From, f.Message)}}
		}
		written = append(written, unitEdge{index: e, created: true})
	}
	return written, refused, nil
}

// reasonTargetDeleted is the reason of an edge refused for good because
// people deleted an issue the import created for one of its ends.
const reasonTargetDeleted = "an issue this import created for an end of the edge was deleted; it is not created again"

// unitRefusal is an edge refused for good by its unit, with the finding.
type unitRefusal struct {
	Diagnostic
	index int
}

// recordUnitRows writes the states the unit leaves: its items applied
// under their ids, the ids planned for the children of its new parents,
// its edges written or refused, its close links written.
func recordUnitRows(ctx context.Context, tx pgx.Tx, recordID uuid.UUID, ids map[int]string, d unitDone) error {
	idx, values := indexedIDs(ids)
	if _, err := tx.Exec(ctx, `
UPDATE import_items i SET planned_issue_id = u.id, state = 'applied', error_code = NULL
  FROM unnest($2::int[], $3::text[]) AS u(idx, id)
 WHERE i.import_record_id = $1 AND i.item_index = u.idx`, recordID, idx, values); err != nil {
		return fmt.Errorf("recording the items applied: %w", err)
	}
	if len(d.planned) > 0 {
		idx, values := indexedIDs(d.planned)
		if _, err := tx.Exec(ctx, `
UPDATE import_items i SET planned_issue_id = u.id
  FROM unnest($2::int[], $3::text[]) AS u(idx, id)
 WHERE i.import_record_id = $1 AND i.item_index = u.idx`, recordID, idx, values); err != nil {
			return fmt.Errorf("recording the ids planned for the children: %w", err)
		}
	}
	var (
		written       []int32
		refused       []int32
		refusedCodes  []string
		closesWritten []int32
	)
	for e, s := range d.edges {
		switch s {
		case EdgeWritten:
			written = append(written, int32(e))
		case EdgeRefused:
			refused, refusedCodes = append(refused, int32(e)), append(refusedCodes, d.codes[e])
		}
	}
	for _, i := range d.closings {
		closesWritten = append(closesWritten, int32(i))
	}
	if len(written) > 0 {
		if _, err := tx.Exec(ctx, `
UPDATE import_edges SET state = 'written', error_code = NULL
 WHERE import_record_id = $1 AND origin = 'edge' AND position = ANY($2::int[])`, recordID, written); err != nil {
			return fmt.Errorf("recording the edges written: %w", err)
		}
	}
	if len(closesWritten) > 0 {
		if _, err := tx.Exec(ctx, `
UPDATE import_edges SET state = 'written', error_code = NULL
 WHERE import_record_id = $1 AND origin = 'close_target' AND position = ANY($2::int[])`, recordID, closesWritten); err != nil {
			return fmt.Errorf("recording the close links written: %w", err)
		}
	}
	if len(refused) > 0 {
		if _, err := tx.Exec(ctx, `
UPDATE import_edges e SET state = 'refused', error_code = u.code
  FROM unnest($2::int[], $3::text[]) AS u(pos, code)
 WHERE e.import_record_id = $1 AND e.origin = 'edge' AND e.position = u.pos`, recordID, refused, refusedCodes); err != nil {
			return fmt.Errorf("recording the edges refused: %w", err)
		}
	}
	return nil
}

func indexedIDs(ids map[int]string) ([]int32, []string) {
	idx := make([]int32, 0, len(ids))
	values := make([]string, 0, len(ids))
	for i, id := range ids {
		idx, values = append(idx, int32(i)), append(values, id)
	}
	return idx, values
}

// continueFile continues the partial record rec with data, its file sent
// again or the copy of its upload (INV-32, R-6): with the parameters the
// record was accepted with, under the authority and defaults of its
// original call (INV-30), for one more pass that writes what is left. The
// check runs within the window of the call as for a new record; its
// findings about the units still to write refuse no continuation — each
// unit meets them again in its own transaction and is refused alone, the
// other units are written. up is the upload of the call, nil for a file
// sent with it.
//
// A call continues only the pass it met first: when another call reopened
// the record meanwhile and that pass ended partial again, this call is one
// operation with it and answers its outcome (INV-17, INV-32).
func (e *Intake) continueFile(ctx, window context.Context, adm Admission, call Call, up *Upload, rec Record,
	data []byte) (Outcome, bool, error) {
	if call.seen != nil {
		if pass, ok := (*call.seen)[rec.ID]; ok && pass != rec.PassNo {
			return e.storedIn(ctx, window, rec, OutcomeResult)
		}
		(*call.seen)[rec.ID] = rec.PassNo
	}
	sum := sha256.Sum256(data)
	if sum != rec.Sha256 {
		return Outcome{}, false, fmt.Errorf("the file of the continuation of import record %s is not its file", rec.ID)
	}
	call.observeSize(data)
	m, parsed := Parse(data)
	if m == nil || len(parsed) > 0 {
		return Outcome{}, false, fmt.Errorf("the file of partial import record %s does not parse as it did", rec.ID)
	}
	windowRead(window, "progress")
	pg, err := LoadProgress(window, e.Pool, rec.ID)
	if err != nil {
		return Outcome{}, false, e.inWindow(ctx, window, err)
	}
	if precheckSeam != nil {
		precheckSeam(window)
	}
	// The check runs with the dupCheck of the record: its warnings are the
	// warnings of this pass (FR-013).
	checked := time.Now()
	pre, f := e.Checker.Check(window, m, CheckOptions{UserID: call.UserID, ProjectID: rec.Project,
		PerNode: true, Progress: pg, DupCheck: rec.Options.DupCheck == DupCheckWarn})
	observePhase(phasePrecheck, checked)
	if f != nil {
		if f.Code == errcode.ImportPrecheckTimeout.String() {
			return Outcome{}, false, fmt.Errorf("%w: %w", ErrPrecheckTimeout, f)
		}
		return Outcome{}, false, f
	}
	if pre.Units == nil {
		return Outcome{}, false, fmt.Errorf("the file of partial import record %s has no units", rec.ID)
	}
	return e.acceptContinuation(ctx, window, adm, call, up, rec, m, pre, len(data))
}

// uploadCopy reads the copy of a used upload: its pinned snapshot while it
// is kept — for path (b), while the winning attempt that holds it is there
// (the cleanup removes the attempt when it queues the bytes).
// ErrUploadSnapshotGone when the copy is gone.
func (e *Intake) uploadCopy(window context.Context, up Upload) ([]byte, error) {
	windowRead(window, "upload copy")
	cur, err := FindUpload(window, e.Pool, up.ID, up.CreatedBy)
	if err != nil {
		return nil, err
	}
	if cur.Kind == UploadKindProject {
		var held bool
		if err := e.Pool.QueryRow(window, `
SELECT EXISTS (SELECT 1 FROM import_pin_attempts WHERE upload_id = $1 AND state = 'won')`, cur.ID).Scan(&held); err != nil {
			return nil, fmt.Errorf("reading the copy of the upload: %w", err)
		}
		if !held {
			return nil, ErrUploadSnapshotGone
		}
	}
	if cur.SnapshotKey == "" {
		return nil, ErrUploadSnapshotGone
	}
	return e.Pinner.ReadPinned(window, Pinned{SHA256: cur.SnapshotSHA256, Key: cur.SnapshotKey, Size: cur.SizeBytes})
}

// remainingUnitFindings are the findings of a dry run of the partial record
// whose progress is pg: the refusals the write of its units left would meet
// in the live state, which the check of the file does not read (FR-009,
// INV-32, R-6). The dry run runs a pass over a state of its own, a copy of
// pg, by the rules of the write: the units in the order of a pass, a unit
// only when it is not done and ready (the units of its parent and of the
// close target by key of its items written), the edges the unit would
// write chosen as the write chooses them. A unit that passes is taken as
// written — its items applied and its edges in the graph — so the units
// and edges after it meet it; a refused unit changes nothing, and the units
// under it are never ready. Its checks: a parent the import applied that
// people closed (parent_closed) or made standing (nested_standing_forbidden)
// since, an id planned for a child that an issue holds now (id_taken), and
// an edge that would close a cycle of blocking links through the live
// graph (dependency_cycle).
func (e *Intake) remainingUnitFindings(window context.Context, m *Manifest, pre Precheck, pg *Progress,
	project uuid.UUID) ([]Diagnostic, error) {
	sim := &Progress{IDs: slices.Clone(pg.IDs), Planned: slices.Clone(pg.Planned), Edges: slices.Clone(pg.Edges),
		Closes: maps.Clone(pg.Closes)}
	v, err := newPassView(m, sim)
	if err != nil {
		return nil, err
	}
	// The end of an edge in the graph of the dry run: the issue of an item
	// the import applied or an existing issue, the planned id of an item,
	// or a name of its own for an item no id is planned for yet. An item
	// the dry run takes as written keeps that name as its id.
	node := func(key string) string {
		i := v.keyIndex[key]
		switch {
		case sim.Applied(i):
			return sim.IDs[i]
		case sim.Planned[i] != "":
			return sim.Planned[i]
		}
		return itemNode + key
	}
	var out []Diagnostic
	err = pgx.BeginTxFunc(window, e.Pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly},
		func(tx pgx.Tx) error {
			t := allTarget{ID: project}
			if err := tx.QueryRow(window, `SELECT id_prefix, default_id_mode FROM projects WHERE id = $1`, project).
				Scan(&t.Prefix, &t.Mode); err != nil {
				return fmt.Errorf("loading the target project: %w", err)
			}
			added := map[string][]string{}
			for _, u := range pre.Units {
				if v.done(u) || !v.ready(u) {
					continue
				}
				diags, err := simulatedUnitFindings(window, tx, m, t, pg, u)
				if err != nil {
					return err
				}
				var edges [][2]string
				chosen := v.unitEdges(u)
				for _, ei := range chosen {
					ed := m.Edges[ei]
					if ed.Type != dependencies.DepBlocks && ed.Type != dependencies.DepWaitsFor {
						continue
					}
					from, to := node(ed.From), ed.ToID
					if ed.To != "" {
						to = node(ed.To)
					}
					cycle, err := closesCycle(window, tx, added, from, to)
					if err != nil {
						return err
					}
					if cycle {
						diags = append(diags, unitDiag(errcode.DependencyCycle.String(), edgePath(ei), ed.From,
							"the edge would close a cycle of blocking links through the live graph"))
						continue
					}
					// The next edges of the unit meet this one, as in the
					// write transaction of the unit.
					edges = append(edges, [2]string{from, to})
					added[from] = append(added[from], to)
				}
				if len(diags) > 0 {
					// A refused unit writes none of its edges.
					for j := len(edges) - 1; j >= 0; j-- {
						f := edges[j][0]
						added[f] = added[f][:len(added[f])-1]
					}
					out = append(out, diags...)
					continue
				}
				// The unit is taken as written.
				for _, i := range u.Items {
					sim.IDs[i] = node(m.Items[i].Key)
				}
				for _, ei := range chosen {
					sim.Edges[ei] = EdgeWritten
				}
			}
			return nil
		})
	if err != nil {
		return nil, err
	}
	m.place(out)
	SortDiagnostics(out)
	return out, nil
}

// simulatedUnitFindings are the findings of the live state on unit u in a
// dry run: the status of the parent the import applied (pg holds the
// progress of the record, not of the dry run) and the ids planned for the
// children of that parent. A unit whose parent only the dry run takes as
// written meets neither: its parent is as the file gives it, and no id is
// planned for it yet.
func simulatedUnitFindings(ctx context.Context, tx pgx.Tx, m *Manifest, t allTarget, pg *Progress, u Unit) ([]Diagnostic, error) {
	if u.Parent == "" {
		return nil, nil
	}
	p := -1
	for i, it := range m.Items {
		if it.Key == u.Parent {
			p = i
			break
		}
	}
	if p < 0 || !pg.Applied(p) {
		return nil, nil
	}
	var diags []Diagnostic
	var status string
	if err := tx.QueryRow(ctx, `SELECT status FROM issues WHERE id = $1`, pg.IDs[p]).Scan(&status); err != nil &&
		!errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("reading the parent of a unit: %w", err)
	}
	first := u.Items[0]
	switch {
	case status == issues.StatusClosed && m.Items[p].Status != issues.StatusClosed:
		diags = append(diags, unitDiag(errcode.ParentClosed.String(), itemPath(first), m.Items[first].Key,
			"the parent the import created for the unit was closed since"))
	case status == issues.StatusStanding:
		diags = append(diags, unitDiag(errcode.NestedStandingForbidden.String(), itemPath(first), m.Items[first].Key,
			"the parent the import created for the unit was made standing since; a standing issue takes no children"))
	}
	ids := map[int]string{}
	for _, i := range u.Items {
		ids[i] = pg.Planned[i]
	}
	var ref *refusal
	if err := takenIDs(ctx, tx, m, t, u, ids); errors.As(err, &ref) {
		diags = append(diags, ref.diags...)
	} else if err != nil {
		return nil, err
	}
	return diags, nil
}

// itemNode starts the name of an item no id is planned for in the graph of
// a dry run; no issue id has a space.
const itemNode = "item "

// closesCycle tells whether the blocking edge from → to would close a
// cycle in the blocks ∪ waits-for graph of tx with the edges added
// (from → to, by from) a dry run takes as written: whether from is
// reachable from to.
func closesCycle(ctx context.Context, tx pgx.Tx, added map[string][]string, from, to string) (bool, error) {
	if from == to {
		return true, nil
	}
	seen := map[string]bool{to: true}
	frontier := []string{to}
	for len(frontier) > 0 {
		var next []string
		visit := func(id string) bool {
			if id == from {
				return true
			}
			if !seen[id] {
				seen[id] = true
				next = append(next, id)
			}
			return false
		}
		for _, id := range frontier {
			for _, n := range added[id] {
				if visit(n) {
					return true, nil
				}
			}
		}
		existing := make([]string, 0, len(frontier))
		for _, id := range frontier {
			if !strings.HasPrefix(id, itemNode) {
				existing = append(existing, id)
			}
		}
		rows, err := tx.Query(ctx, `
SELECT to_id FROM dependencies WHERE from_id = ANY($1::text[]) AND type = ANY($2::text[])`,
			existing, []string{dependencies.DepBlocks, dependencies.DepWaitsFor})
		if err != nil {
			return false, fmt.Errorf("walking the blocking links: %w", err)
		}
		live, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return false, fmt.Errorf("walking the blocking links: %w", err)
		}
		for _, n := range live {
			if visit(n) {
				return true, nil
			}
		}
		frontier = next
	}
	return false, nil
}

// continuedSeam, when set by a test, runs in the transaction that reopens
// a partial record, right after the record is reopened.
var continuedSeam func(recordID uuid.UUID, passNo int)

// acceptContinuation reopens the partial record rec for its next pass, in
// one transaction: the record running again under a new executor and
// lease, its acceptance moved to now (E and the cap of the lease count
// from it), the reservation of the quota for the snapshot of the pass, the
// upload of the call used by the record, and the slot of the call given to
// the record in place of the slot of its report. The record is taken at
// the pass the call met (rec.PassNo): a record another call reopened
// meanwhile sends the call to its classification again, which answers the
// pass of that call.
func (e *Intake) acceptContinuation(ctx, window context.Context, adm Admission, call Call, up *Upload, rec Record,
	m *Manifest, pre Precheck, size int) (Outcome, bool, error) {
	out := Outcome{Kind: OutcomeAccepted, RecordID: rec.ID, Manifest: m, Precheck: pre, Sha256: rec.Sha256,
		ImportID: rec.ImportID, Atomic: AtomicPerNode}
	err := e.windowTx(ctx, window, func(ctx context.Context, tx pgx.Tx) error {
		token := uuid.Must(uuid.NewRandom())
		clock, mark := e.Clock, e.Clock.Elapsed()
		err := tx.QueryRow(ctx, `
UPDATE imports SET state = 'running', pass_no = pass_no + 1, executor_token = $2,
                   accepted_at = clock_timestamp(), finished_at = NULL
 WHERE id = $1 AND state = 'partial' AND sha256 = $3 AND pass_no = $4
RETURNING pass_no`, rec.ID, token, rec.Sha256[:], rec.PassNo).Scan(&out.PassNo)
		out.sinceAccepted = func() time.Duration { return clock.Elapsed() - mark }
		if errors.Is(err, pgx.ErrNoRows) {
			return errReclassify
		}
		if err != nil {
			return fmt.Errorf("reopening the partial import: %w", err)
		}
		if continuedSeam != nil {
			continuedSeam(rec.ID, out.PassNo)
		}
		if err := writePassWarnings(ctx, tx, rec.ID, pre.Warnings); err != nil {
			return err
		}
		// A lease the executor of the last pass left behind goes first.
		if _, err := tx.Exec(ctx, `DELETE FROM import_leases WHERE import_record_id = $1`, rec.ID); err != nil {
			return fmt.Errorf("removing the lease of the last pass: %w", err)
		}
		if out.LeaseUntil, err = startLease(ctx, tx, rec.ID, token); err != nil {
			return err
		}
		if err := e.Quota.Reserve(ctx, tx, rec.Project, rec.ID, out.PassNo, max(int64(size), 1), call.UserID); err != nil {
			return err
		}
		if up != nil {
			tag, err := tx.Exec(ctx, `
UPDATE import_uploads SET state = 'used', import_record_id = $2
 WHERE id = $1 AND project_id = $3 AND (state = 'pinned' OR (state = 'used' AND import_record_id = $2))`,
				up.ID, rec.ID, rec.Project)
			if err != nil {
				return fmt.Errorf("marking the upload used: %w", err)
			}
			if tag.RowsAffected() != 1 {
				return errReclassify
			}
		}
		if _, err := tx.Exec(ctx, `
DELETE FROM import_report_slots WHERE import_record_id = $1 AND state = 'report'`, rec.ID); err != nil {
			return fmt.Errorf("taking the report slot of the partial import: %w", err)
		}
		if err := adm.ToRecord(ctx, tx, rec.ID); err != nil {
			return err
		}
		a, err := LoadAuthority(ctx, tx, rec.ID)
		if err != nil {
			return err
		}
		out.ExecutorToken, out.Authority = token, a
		return nil
	})
	countReservation(err)
	if err != nil {
		return Outcome{}, false, err
	}
	return out, true, nil
}

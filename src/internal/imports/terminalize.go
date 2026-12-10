package imports

// terminalize.go — the end of a pass (INV-20, INV-31, INV-33): exactly one
// transaction per pass moves the record out of running and, with it, writes
// the result snapshot, gives the report slot on, releases the quota
// reservation and writes the effects of the issues the pass created. The
// executor of an atomic pass ends it inside its own write transaction
// (finishPass, then the fencing statement); an executor that failed, the
// janitor and a repeat end it with Terminalize, which takes the locks in the
// order of the decision: the row of imports first, then the lease, then the
// contributions of the units. A unit fenced before the lease expired is
// therefore read; none can commit after.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"skein-api/internal/dependencies"
	"skein-api/internal/errcode"
	"skein-api/internal/issues"
	"skein-api/internal/projects"
)

// passRecord is what the end of a pass reads of its record.
type passRecord struct {
	ID        uuid.UUID
	Project   uuid.UUID
	ImportID  string
	Sha256    [32]byte
	Atomic    string
	DupCheck  string
	CallKind  string
	State     string
	Token     *uuid.UUID
	PassNo    int
	CreatedBy uuid.UUID
	SessionID string
}

const passRecordColumns = `id, project_id, import_id, sha256, atomic, dup_check, call_kind, state,
       executor_token, pass_no, created_by, actor_session_id`

func scanPassRecord(row pgx.Row) (passRecord, error) {
	var (
		r   passRecord
		sum []byte
	)
	if err := row.Scan(&r.ID, &r.Project, &r.ImportID, &sum, &r.Atomic, &r.DupCheck, &r.CallKind, &r.State,
		&r.Token, &r.PassNo, &r.CreatedBy, &r.SessionID); err != nil {
		return passRecord{}, err
	}
	copy(r.Sha256[:], sum)
	return r, nil
}

// passEnd is how a pass ended.
type passEnd struct {
	State    string
	Errors   []Diagnostic
	Created  []CreatedIssue
	Counters CompletedCounters
	// HoldCharge keeps the charge of the snapshot in the reservation of
	// the pass instead of the counter of the space: the long write
	// transaction of an atomic pass, which SettleCharges follows.
	HoldCharge bool
}

// unitContribution is what a committed unit adds to the outcome of its pass
// (import_unit_contributions.contribution).
type unitContribution struct {
	Created  []CreatedIssue    `json:"created"`
	Counters CompletedCounters `json:"counters"`
	// Errors are the findings of the unit: why it was refused, or the
	// edges it refused for good.
	Errors []storedDiagnostic `json:"errors,omitempty"`
	// Failed are the items of a refused unit, each with the finding it
	// failed by.
	Failed []failedItem `json:"failed,omitempty"`
}

// finishPass writes, inside tx, everything the end of a pass writes except
// the move of the record out of running, which the caller makes (the
// executor by its fencing statement, Terminalize by its update): the
// snapshot built from the rows of the record as tx sees them, the report
// slot and the effects. It returns the snapshot it recorded.
func finishPass(ctx context.Context, tx pgx.Tx, rec passRecord, end passEnd) (uuid.UUID, error) {
	snap, err := passSnapshot(ctx, tx, rec, end)
	if err != nil {
		return uuid.Nil, err
	}
	snapID, _, err := recordSnapshot(ctx, tx, rec.ID, rec.Project, rec.PassNo, snap, len(end.Created) > 0, end.HoldCharge)
	if err != nil {
		return uuid.Nil, err
	}
	// The slot of the record: a success holds no report and frees it; a
	// failed or partial record holds its report (INV-25).
	slotSQL := `UPDATE import_report_slots SET state = 'report' WHERE import_record_id = $1 AND state = 'record'`
	if end.State == ResultSucceeded {
		slotSQL = `DELETE FROM import_report_slots WHERE import_record_id = $1 AND state = 'record'`
	}
	if _, err := tx.Exec(ctx, slotSQL, rec.ID); err != nil {
		return uuid.Nil, fmt.Errorf("passing the report slot of the import on: %w", err)
	}
	actor, err := recordActor(ctx, tx, rec)
	if err != nil {
		return uuid.Nil, err
	}
	if _, _, err := WritePassEffects(ctx, tx, PassEffects{
		RecordID: rec.ID, PassNo: rec.PassNo, Project: rec.Project, ImportID: rec.ImportID, State: end.State,
		Created: end.Created, Counters: end.Counters, Caller: rec.CreatedBy, Actor: actor,
	}); err != nil {
		return uuid.Nil, err
	}
	return snapID, nil
}

// passSnapshot builds the snapshot of the end of a pass from the rows of
// its record as tx sees them: the one builder of every end of a pass. The
// warnings are those stored when this pass was opened (at acceptance, or
// when a continuation reopened the record), so a failed pass carries them as
// a successful one does (INV-33).
func passSnapshot(ctx context.Context, tx pgx.Tx, rec passRecord, end passEnd) (Snapshot, error) {
	plan, err := loadPlan(ctx, tx, rec.ID, rec.ImportID)
	if err != nil {
		return Snapshot{}, err
	}
	var (
		partial *SnapshotPartial
		gone    map[int]bool
	)
	if rec.Atomic == AtomicPerNode {
		partial = partialOf(plan)
		// The edges earlier passes wrote may have been removed by people
		// since; the snapshot follows the live graph at the end of the pass.
		var err error
		if _, gone, err = changedLinks(ctx, tx, plan); err != nil {
			return Snapshot{}, err
		}
	}
	return BuildSnapshot(ctx, tx, SnapshotInput{
		ImportID: rec.ImportID, Project: rec.Project, State: end.State, Sha256: rec.Sha256,
		Options: ResultOptions{Atomic: rec.Atomic, DupCheck: rec.DupCheck}, PassNo: rec.PassNo,
		Manifest: plan.Manifest, IssueIDs: plan.IssueIDs, EdgeStates: plan.EdgeStates,
		Warnings: plan.Warnings, Errors: end.Errors, Partial: partial, GoneEdges: gone,
	})
}

// partialOf is the detail of a per-node pass (FR-013) from the rows of its
// record: the items committed over all its passes, those not started and
// those whose unit was refused, with the code, the edges still waiting and
// those refused for good — the close links among them, by the path of
// their closed item. Each refusal keeps the path of the finding it came
// from, so the snapshot names the existing issue it concerns.
func partialOf(plan recordPlan) *SnapshotPartial {
	p := &SnapshotPartial{Committed: []string{}, NotStarted: []string{}, Failed: []PartialFinding{},
		WaitingEdges: []string{}, RefusedEdges: []PartialFinding{}}
	m := plan.Manifest
	for i, it := range m.Items {
		switch plan.ItemStates[i] {
		case "applied":
			p.Committed = append(p.Committed, it.Key)
		case "failed":
			p.Failed = append(p.Failed, PartialFinding{Key: it.Key, Code: plan.ItemCodes[i], Origin: plan.ItemOrigins[i]})
		default:
			p.NotStarted = append(p.NotStarted, it.Key)
		}
	}
	// A refused link is about its existing target, when it has one.
	link := func(path, state, code, origin string) {
		switch state {
		case EdgeWaiting:
			p.WaitingEdges = append(p.WaitingEdges, path)
		case EdgeRefused:
			p.RefusedEdges = append(p.RefusedEdges, PartialFinding{Path: path, Code: code, Origin: origin})
		}
	}
	for i, e := range m.Edges {
		origin := ""
		if e.ToID != "" {
			origin = edgePath(i) + ".toId"
		}
		link(edgePath(i), plan.EdgeStates[i], plan.EdgeCodes[i], origin)
	}
	for i, it := range m.Items {
		if l, ok := plan.Closes[i]; ok {
			origin := ""
			if it.CloseTargetID != "" {
				origin = itemPath(i) + ".closeTargetId"
			}
			link(itemPath(i)+".closeTarget", l.State, l.Code, origin)
		}
	}
	return p
}

// recordActor is the actor of the original call of the record (INV-30): its
// user and holder, a human for a human call and an agent otherwise.
func recordActor(ctx context.Context, tx pgx.Tx, rec passRecord) (projects.Actor, error) {
	var username string
	if err := tx.QueryRow(ctx, `SELECT username FROM users WHERE id = $1`, rec.CreatedBy).Scan(&username); err != nil {
		return projects.Actor{}, fmt.Errorf("reading the author of the import: %w", err)
	}
	role := "agent"
	if rec.CallKind == issues.SourceHuman {
		role = "human"
	}
	return projects.Actor{UserID: rec.CreatedBy, Username: username, Role: role, SessionID: rec.SessionID}, nil
}

// TerminalizeBy says who ends a pass with Terminalize.
type TerminalizeBy struct {
	// Token is the executor's own token: it ends its pass whatever the
	// lease. uuid.Nil — the janitor or a repeat: only a pass whose lease
	// has expired is ended.
	Token uuid.UUID
	// SkipLocked — the janitor's pass: a record whose row is held (a unit
	// between its fencing statement and its commit) is skipped, not waited
	// for.
	SkipLocked bool
	// Errors are the findings of the end: the refusal of the executor, or
	// the loss of the executor (DiagExecutorLost).
	Errors []Diagnostic
}

// errNotTerminalized — the record was not ended by this call.
var errNotTerminalized = errors.New("the import record was not terminalized by this call")

// terminalizeSeam, when set by a test, runs inside Terminalize right after
// the row of imports is locked.
var terminalizeSeam func(recordID uuid.UUID)

// Terminalize ends the running pass of recordID, once. It reports whether
// this call ended it: false when the record is no longer running, runs
// under another executor (Token), still holds a live lease (janitor,
// repeat), or is held by a unit about to commit (SkipLocked). The call
// that ended the pass counts its outcome after the commit (countPassEnd),
// as the executor and the janitor count theirs.
func Terminalize(ctx context.Context, pool *pgxpool.Pool, recordID uuid.UUID, by TerminalizeBy) (bool, error) {
	state, ended, err := terminalize(ctx, pool, recordID, by)
	if err == nil && ended {
		countPassEnd(state)
	}
	return ended, err
}

// terminalize is Terminalize; it also returns the state the record ended in.
func terminalize(ctx context.Context, pool *pgxpool.Pool, recordID uuid.UUID, by TerminalizeBy) (string, bool, error) {
	var state string
	err := issues.RunImportTx(ctx, pool, "terminalizeImport", func(tx pgx.Tx) error {
		lock := `FOR UPDATE`
		if by.SkipLocked {
			lock = `FOR UPDATE SKIP LOCKED`
		}
		rec, err := scanPassRecord(tx.QueryRow(ctx, `SELECT `+passRecordColumns+` FROM imports WHERE id = $1 `+lock, recordID))
		if errors.Is(err, pgx.ErrNoRows) {
			return errNotTerminalized
		}
		if err != nil {
			return fmt.Errorf("locking the import record: %w", err)
		}
		if terminalizeSeam != nil {
			terminalizeSeam(recordID)
		}
		if rec.State != RecordRunning {
			return errNotTerminalized
		}
		if by.Token != uuid.Nil {
			if rec.Token == nil || *rec.Token != by.Token {
				return errNotTerminalized
			}
			if _, err := tx.Exec(ctx, `DELETE FROM import_leases WHERE import_record_id = $1`, rec.ID); err != nil {
				return fmt.Errorf("removing the lease of the import: %w", err)
			}
		} else {
			var (
				live   bool
				stored []byte
			)
			if err := tx.QueryRow(ctx, `
WITH gone AS (
    DELETE FROM import_leases WHERE import_record_id = $1 AND expires_at <= clock_timestamp() RETURNING end_errors)
SELECT EXISTS (SELECT 1 FROM import_leases WHERE import_record_id = $1 AND expires_at > clock_timestamp()),
       (SELECT end_errors FROM gone)`,
				rec.ID).Scan(&live, &stored); err != nil {
				return fmt.Errorf("removing the expired lease of the import: %w", err)
			}
			if live {
				return errNotTerminalized
			}
			// The findings the executor gave up its lease with are the
			// known cause of the end, whoever ends the pass.
			if stored != nil {
				diags, err := storedEndErrors(stored)
				if err != nil {
					return err
				}
				by.Errors = diags
			}
		}

		end, err := contributedEnd(ctx, tx, rec)
		if err != nil {
			return err
		}
		end.addCause(by.Errors)
		if _, err := tx.Exec(ctx, `UPDATE imports SET state = $2, finished_at = now() WHERE id = $1`, rec.ID, end.State); err != nil {
			return fmt.Errorf("ending the import record: %w", err)
		}
		state = end.State
		_, err = finishPass(ctx, tx, rec, end)
		return err
	})
	if errors.Is(err, errNotTerminalized) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return state, true, nil
}

// addCause adds the cause of the end of a pass (the refusal of its
// executor, its loss, the end of E or of the process) to an end that left
// work undone: a succeeded end — every unit committed before the executor
// stopped — is the same as the end its executor would have written, with no
// finding (INV-18, INV-31).
func (end *passEnd) addCause(cause []Diagnostic) {
	if end.State != ResultSucceeded {
		end.Errors = append(end.Errors, cause...)
	}
	SortDiagnostics(end.Errors)
}

// contributedEnd is the end of a pass ended by Terminalize: the effects of
// the units the pass committed (their contributions) and the state the
// whole import accumulated over its passes (INV-18). Failed when no pass
// committed any unit — every pass of all ends here so; succeeded when every
// item was created and every edge and close link written, and the links
// the import wrote are all still in the live graph; partial otherwise. A
// link that people removed or changed since its pass wrote it is a finding
// link_changed_after_import (INV-28). The findings of the units of the pass
// come with it; the caller adds the cause of the end (addCause).
func contributedEnd(ctx context.Context, tx pgx.Tx, rec passRecord) (passEnd, error) {
	end := passEnd{State: ResultFailed, Counters: CompletedCounters{Edges: map[string]int{}}}
	rows, err := tx.Query(ctx, `
SELECT contribution FROM import_unit_contributions
 WHERE import_record_id = $1 AND pass_no = $2 ORDER BY unit_index`, rec.ID, rec.PassNo)
	if err != nil {
		return passEnd{}, fmt.Errorf("reading the contributions of the pass: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return passEnd{}, fmt.Errorf("reading a contribution of the pass: %w", err)
		}
		var c unitContribution
		if err := json.Unmarshal(raw, &c); err != nil {
			return passEnd{}, fmt.Errorf("decoding a contribution of the pass: %w", err)
		}
		end.Created = append(end.Created, c.Created...)
		end.Counters.Created += c.Counters.Created
		end.Counters.Errors += c.Counters.Errors
		for t, n := range c.Counters.Edges {
			end.Counters.Edges[t] += n
		}
		end.Errors = append(end.Errors, decodeStored(c.Errors)...)
	}
	if err := rows.Err(); err != nil {
		return passEnd{}, fmt.Errorf("reading the contributions of the pass: %w", err)
	}
	rows.Close()
	if rec.Atomic != AtomicPerNode {
		return end, nil
	}
	plan, err := loadPlan(ctx, tx, rec.ID, rec.ImportID)
	if err != nil {
		return passEnd{}, err
	}
	applied, complete := false, true
	for _, s := range plan.ItemStates {
		applied = applied || s == "applied"
		complete = complete && s == "applied"
	}
	for _, s := range plan.EdgeStates {
		complete = complete && s == EdgeWritten
	}
	for _, l := range plan.Closes {
		complete = complete && l.State == EdgeWritten
	}
	if !applied {
		return end, nil
	}
	end.Errors = append(end.Errors, standingRefusals(plan, end.Errors)...)
	changed, _, err := changedLinks(ctx, tx, plan)
	if err != nil {
		return passEnd{}, err
	}
	end.Errors = append(end.Errors, changed...)
	end.State = ResultPartial
	if complete && len(changed) == 0 {
		end.State = ResultSucceeded
	}
	return end, nil
}

// standingRefusals are the findings of the edges and close links an
// earlier pass refused for good, which the units of this pass did not
// report again (found): every end of a partial import states why it is not
// complete, so a repeat answers the same findings.
func standingRefusals(plan recordPlan, found []Diagnostic) []Diagnostic {
	reasonOf := func(code string) string {
		if code == errcode.TargetDeleted.String() {
			return reasonTargetDeleted
		}
		return "an earlier pass of this import refused the link for good"
	}
	reported := map[string]bool{}
	for _, d := range found {
		reported[d.Path] = true
	}
	var out []Diagnostic
	m := plan.Manifest
	for i, e := range m.Edges {
		if plan.EdgeStates[i] == EdgeRefused && !reported[edgePath(i)] {
			out = append(out, Diagnostic{Code: plan.EdgeCodes[i], Path: edgePath(i), Key: e.From, Reason: reasonOf(plan.EdgeCodes[i]),
				section: sectionEdges, index: i})
		}
	}
	for i, it := range m.Items {
		path := itemPath(i) + ".closeTarget"
		if l, ok := plan.Closes[i]; ok && l.State == EdgeRefused && !reported[path] {
			out = append(out, Diagnostic{Code: l.Code, Path: path, Key: it.Key, Reason: reasonOf(l.Code),
				section: sectionItems, index: i})
		}
	}
	return out
}

// changedLinks compares every link the passes of a record wrote with the
// live graph in tx: the parent of each applied item (its parent item, or
// root.parentId), each edge of edges[] written and each close link
// written. A link the live graph no longer holds — removed, or replaced by
// another parent — is a finding link_changed_after_import at the path of
// the item, the edge or the close target (INV-28). gone are the edges of
// edges[] whose link (from, to, type) the live graph no longer holds at
// all; an edge whose waits-for gate alone changed is a finding but stays
// in the graph.
func changedLinks(ctx context.Context, tx pgx.Tx, plan recordPlan) (changed []Diagnostic, gone map[int]bool, err error) {
	m := plan.Manifest
	keyIndex := make(map[string]int, len(m.Items))
	for i, it := range m.Items {
		keyIndex[it.Key] = i
	}
	// gate is the canonical gate of a waits-for link, as the write stored
	// it in metadata.gate; "" for none and for the other types.
	type link struct {
		from, to, typ, gate string
		diag                Diagnostic
	}
	var links []link
	const reason = "a link this import wrote is no longer in the live graph: people removed or changed it since"
	diag := func(path, key string, section, index int) Diagnostic {
		return Diagnostic{Code: errcode.LinkChangedAfterImport.String(), Path: path, Key: key, Reason: reason,
			section: section, index: index}
	}
	for i, it := range m.Items {
		id := plan.IssueIDs[i]
		if id == "" {
			continue
		}
		parent := m.RootParentID
		if it.Parent != "" {
			parent = plan.IssueIDs[keyIndex[it.Parent]]
		}
		if parent != "" {
			links = append(links, link{from: id, to: parent, typ: dependencies.DepParentChild,
				diag: diag(itemPath(i), it.Key, sectionItems, i)})
		}
	}
	for i, e := range m.Edges {
		if plan.EdgeStates[i] != EdgeWritten {
			continue
		}
		to := e.ToID
		if e.To != "" {
			to = plan.IssueIDs[keyIndex[e.To]]
		}
		gate := ""
		if e.Type == dependencies.DepWaitsFor {
			gate = strings.TrimSpace(e.Gate)
		}
		links = append(links, link{from: plan.IssueIDs[keyIndex[e.From]], to: to, typ: e.Type, gate: gate,
			diag: diag(edgePath(i), e.From, sectionEdges, i)})
	}
	for i, it := range m.Items {
		l, ok := plan.Closes[i]
		c, draws := closeLinkOf(it)
		if !ok || !draws || l.State != EdgeWritten {
			continue
		}
		from, to := c.FromID, c.ToID
		if c.FromKey != "" {
			from = plan.IssueIDs[keyIndex[c.FromKey]]
		}
		if c.ToKey != "" {
			to = plan.IssueIDs[keyIndex[c.ToKey]]
		}
		links = append(links, link{from: from, to: to, typ: c.Link,
			diag: diag(itemPath(i)+".closeTarget", it.Key, sectionItems, i)})
	}
	if len(links) == 0 {
		return nil, nil, nil
	}
	n := len(links)
	froms, tos, types, gates := make([]string, n), make([]string, n), make([]string, n), make([]string, n)
	for k, l := range links {
		froms[k], tos[k], types[k], gates[k] = l.from, l.to, l.typ, l.gate
	}
	rows, err := tx.Query(ctx, `
SELECT u.k - 1,
       NOT EXISTS (SELECT 1 FROM dependencies d WHERE d.from_id = u.f AND d.to_id = u.t AND d.type = u.ty)
  FROM unnest($1::text[], $2::text[], $3::text[], $4::text[]) WITH ORDINALITY AS u(f, t, ty, g, k)
 WHERE NOT EXISTS (SELECT 1 FROM dependencies d WHERE d.from_id = u.f AND d.to_id = u.t AND d.type = u.ty
                      AND COALESCE(d.metadata->>'gate', '') = u.g)
 ORDER BY u.k`, froms, tos, types, gates)
	if err != nil {
		return nil, nil, fmt.Errorf("comparing the links of the import with the live graph: %w", err)
	}
	defer rows.Close()
	gone = map[int]bool{}
	for rows.Next() {
		var (
			k      int64
			absent bool
		)
		if err := rows.Scan(&k, &absent); err != nil {
			return nil, nil, fmt.Errorf("comparing the links of the import with the live graph: %w", err)
		}
		d := links[k].diag
		changed = append(changed, d)
		if absent && d.section == sectionEdges {
			gone[d.index] = true
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("comparing the links of the import with the live graph: %w", err)
	}
	return changed, gone, nil
}

// DiagExecutorLost is the finding of a pass whose executor stopped before
// it ended the pass: it died, lost its lease or its process stopped.
// Nothing of an atomic pass was written, and nothing of a unit of per-node
// that had not committed; the same file may be imported again.
func DiagExecutorLost() Diagnostic {
	return Diagnostic{Code: errcode.ImportFailed.String(),
		Reason: "the execution of the import stopped before it finished; nothing it had not committed was written"}
}

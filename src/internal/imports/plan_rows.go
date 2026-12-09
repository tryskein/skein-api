package imports

// plan_rows.go — the structure of the manifest a record applies, kept in
// the rows of the record (import_items, import_edges, imports.root_parent_id,
// imports.warnings):
// what the result snapshot of a pass is built from (INV-33). The transaction
// that accepts the record writes it; every terminalization — the executor's,
// the janitor's, a repeat's — reads it back with the states of the items
// and edges, so a pass has one snapshot whoever ends it (INV-31). Titles,
// descriptions and other bodies are not kept.

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// The origins of an edge row (import_edges.origin).
const (
	originEdge        = "edge"
	originCloseTarget = "close_target"
)

// writePlan writes, inside the accepting transaction tx, the structure of m
// for the record recordID: an item row per item (pending, no planned id),
// an edge row per edge and a close_target row per close link a closed item
// draws apart from the manifest's edges (all waiting).
func writePlan(ctx context.Context, tx pgx.Tx, recordID uuid.UUID, m *Manifest, warnings []Diagnostic) error {
	raw, err := encodeWarnings(warnings)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE imports SET root_parent_id = $2, warnings = $3 WHERE id = $1`,
		recordID, nonEmpty(m.RootParentID), raw); err != nil {
		return fmt.Errorf("recording root.parentId and the warnings of the import: %w", err)
	}
	n := len(m.Items)
	idx := make([]int32, n)
	keys := make([]string, n)
	parents := make([]*string, n)
	outcomes := make([]*string, n)
	targetKeys := make([]*string, n)
	targetIDs := make([]*string, n)
	for i, it := range m.Items {
		idx[i], keys[i] = int32(i), it.Key
		parents[i] = nonEmpty(it.Parent)
		outcomes[i] = nonEmpty(it.CloseOutcome)
		targetKeys[i] = nonEmpty(it.CloseTarget)
		targetIDs[i] = nonEmpty(it.CloseTargetID)
	}
	if n > 0 {
		if _, err := tx.Exec(ctx, `
INSERT INTO import_items (import_record_id, item_index, item_key, parent_key, close_outcome, close_target_key, close_target_id)
SELECT $1, i, k, p, o, tk, ti
  FROM unnest($2::int[], $3::text[], $4::text[], $5::text[], $6::text[], $7::text[]) AS u(i, k, p, o, tk, ti)`,
			recordID, idx, keys, parents, outcomes, targetKeys, targetIDs); err != nil {
			return fmt.Errorf("recording the items of the import: %w", err)
		}
	}

	var (
		origins           []string
		positions         []int32
		types             []string
		fromKeys, fromIDs []*string
		toKeys, toIDs, gs []*string
	)
	for i, e := range m.Edges {
		origins, positions = append(origins, originEdge), append(positions, int32(i))
		fromKeys, fromIDs, types = append(fromKeys, nonEmpty(e.From)), append(fromIDs, nil), append(types, e.Type)
		toKeys, toIDs, gs = append(toKeys, nonEmpty(e.To)), append(toIDs, nonEmpty(e.ToID)), append(gs, nonEmpty(e.Gate))
	}
	// The close link of an item is kept in its canonical direction (INV-24);
	// one edges[] already draws is not kept twice.
	for i, it := range m.Items {
		c, ok := closeLinkOf(it)
		if !ok || sameAsManifestEdge(m, c) {
			continue
		}
		origins, positions = append(origins, originCloseTarget), append(positions, int32(i))
		fromKeys, fromIDs, types = append(fromKeys, nonEmpty(c.FromKey)), append(fromIDs, nonEmpty(c.FromID)), append(types, c.Link)
		toKeys, toIDs, gs = append(toKeys, nonEmpty(c.ToKey)), append(toIDs, nonEmpty(c.ToID)), append(gs, nil)
	}
	if len(origins) > 0 {
		if _, err := tx.Exec(ctx, `
INSERT INTO import_edges (import_record_id, origin, position, from_key, from_id, to_key, to_id, type, gate)
SELECT $1, o, p, fk, fi, tk, ti, t, g
  FROM unnest($2::text[], $3::int[], $4::text[], $5::text[], $6::text[], $7::text[], $8::text[], $9::text[])
       AS u(o, p, fk, fi, tk, ti, t, g)`,
			recordID, origins, positions, fromKeys, fromIDs, toKeys, toIDs, types, gs); err != nil {
			return fmt.Errorf("recording the edges of the import: %w", err)
		}
	}
	return nil
}

// encodeWarnings is the stored form of the warnings of the check that
// accepted a pass.
func encodeWarnings(warnings []Diagnostic) ([]byte, error) {
	stored := make([]ReportDiagnostic, 0, len(warnings))
	for _, w := range warnings {
		stored = append(stored, w.Report())
	}
	raw, err := json.Marshal(stored)
	if err != nil {
		return nil, fmt.Errorf("encoding the warnings of the import: %w", err)
	}
	return raw, nil
}

// writePassWarnings records, inside the transaction that reopens the
// record for its next pass, the warnings of the check that accepted that
// pass: its snapshot reports them, and the snapshots of the passes before
// it keep their own.
func writePassWarnings(ctx context.Context, tx pgx.Tx, recordID uuid.UUID, warnings []Diagnostic) error {
	raw, err := encodeWarnings(warnings)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE imports SET warnings = $2 WHERE id = $1`, recordID, raw); err != nil {
		return fmt.Errorf("recording the warnings of the pass: %w", err)
	}
	return nil
}

func nonEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// recordPlan is the structure of a record read back: the manifest as far as
// a snapshot needs it, the id of each item its passes created ("" for one
// not created) and the state of each manifest edge.
type recordPlan struct {
	Manifest   *Manifest
	IssueIDs   []string
	EdgeStates []string
	// ItemStates and ItemCodes are the state of each item and the code of
	// a failed one; EdgeCodes the code of each edge refused.
	ItemStates []string
	ItemCodes  []string
	// ItemOrigins are the paths of the findings the failed items failed
	// by, from the last contribution that refused each ("" when unknown).
	ItemOrigins []string
	EdgeCodes   []string
	// Closes are the close links drawn apart from edges[], by the index of
	// the closed item.
	Closes map[int]planLink
	// Warnings are the warnings of the check that accepted the record.
	Warnings []ReportDiagnostic
}

// loadPlan reads the structure of the record recordID with the states its
// committed passes left, as tx sees them.
func loadPlan(ctx context.Context, tx pgx.Tx, recordID uuid.UUID, importID string) (recordPlan, error) {
	m := &Manifest{ImportID: importID}
	var (
		root     *string
		warnings []ReportDiagnostic
	)
	if err := tx.QueryRow(ctx, `SELECT root_parent_id, warnings FROM imports WHERE id = $1`, recordID).
		Scan(&root, &warnings); err != nil {
		return recordPlan{}, fmt.Errorf("reading the root and the warnings of the import: %w", err)
	}
	if root != nil {
		m.RootParentID = *root
	}

	var ids, itemStates, itemCodes []string
	rows, err := tx.Query(ctx, `
SELECT item_index, item_key, parent_key, close_outcome, close_target_key, close_target_id, state, planned_issue_id, error_code
  FROM import_items WHERE import_record_id = $1 ORDER BY item_index`, recordID)
	if err != nil {
		return recordPlan{}, fmt.Errorf("reading the items of the import: %w", err)
	}
	for rows.Next() {
		var (
			it                                        Item
			parent, outcome, tKey, tID, planned, code *string
			state                                     string
		)
		if err := rows.Scan(&it.Index, &it.Key, &parent, &outcome, &tKey, &tID, &state, &planned, &code); err != nil {
			rows.Close()
			return recordPlan{}, fmt.Errorf("reading an item of the import: %w", err)
		}
		it.Parent, it.CloseOutcome, it.CloseTarget, it.CloseTargetID = deref(parent), deref(outcome), deref(tKey), deref(tID)
		if it.Index != len(m.Items) {
			rows.Close()
			return recordPlan{}, fmt.Errorf("the items of import record %s are not contiguous at %d", recordID, it.Index)
		}
		m.Items = append(m.Items, it)
		id := ""
		if state == "applied" && planned != nil {
			id = *planned
		}
		ids, itemStates, itemCodes = append(ids, id), append(itemStates, state), append(itemCodes, deref(code))
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return recordPlan{}, fmt.Errorf("reading the items of the import: %w", err)
	}

	var states, codes []string
	rows, err = tx.Query(ctx, `
SELECT position, from_key, to_key, to_id, type, gate, state, error_code
  FROM import_edges WHERE import_record_id = $1 AND origin = 'edge' ORDER BY position`, recordID)
	if err != nil {
		return recordPlan{}, fmt.Errorf("reading the edges of the import: %w", err)
	}
	for rows.Next() {
		var (
			e                    Edge
			to, toID, gate, code *string
			state                string
		)
		if err := rows.Scan(&e.Index, &e.From, &to, &toID, &e.Type, &gate, &state, &code); err != nil {
			rows.Close()
			return recordPlan{}, fmt.Errorf("reading an edge of the import: %w", err)
		}
		e.To, e.ToID, e.Gate = deref(to), deref(toID), deref(gate)
		if e.Index != len(m.Edges) {
			rows.Close()
			return recordPlan{}, fmt.Errorf("the edges of import record %s are not contiguous at %d", recordID, e.Index)
		}
		m.Edges = append(m.Edges, e)
		states, codes = append(states, state), append(codes, deref(code))
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return recordPlan{}, fmt.Errorf("reading the edges of the import: %w", err)
	}
	closes := map[int]planLink{}
	rows, err = tx.Query(ctx, `
SELECT position, state, error_code FROM import_edges WHERE import_record_id = $1 AND origin = 'close_target'`, recordID)
	if err != nil {
		return recordPlan{}, fmt.Errorf("reading the close links of the import: %w", err)
	}
	for rows.Next() {
		var (
			pos  int
			l    planLink
			code *string
		)
		if err := rows.Scan(&pos, &l.State, &code); err != nil {
			rows.Close()
			return recordPlan{}, fmt.Errorf("reading a close link of the import: %w", err)
		}
		l.Code = deref(code)
		closes[pos] = l
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return recordPlan{}, fmt.Errorf("reading the close links of the import: %w", err)
	}
	origins, err := itemOrigins(ctx, tx, recordID, len(m.Items))
	if err != nil {
		return recordPlan{}, err
	}
	return recordPlan{Manifest: m, IssueIDs: ids, EdgeStates: states, Warnings: warnings,
		ItemStates: itemStates, ItemCodes: itemCodes, ItemOrigins: origins, EdgeCodes: codes, Closes: closes}, nil
}

// itemOrigins reads, for each item of the record, the path of the finding
// the last unit that refused it gave it (its contributions, in the order of
// the passes); "" for an item no unit refused.
func itemOrigins(ctx context.Context, tx pgx.Tx, recordID uuid.UUID, n int) ([]string, error) {
	out := make([]string, n)
	rows, err := tx.Query(ctx, `
SELECT contribution->'failed' FROM import_unit_contributions
 WHERE import_record_id = $1 AND contribution ? 'failed'
 ORDER BY pass_no, unit_index`, recordID)
	if err != nil {
		return nil, fmt.Errorf("reading the refused units of the import: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var failed []failedItem
		if err := rows.Scan(&failed); err != nil {
			return nil, fmt.Errorf("reading a refused unit of the import: %w", err)
		}
		for _, f := range failed {
			if f.Index >= 0 && f.Index < n {
				out[f.Index] = f.Path
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading the refused units of the import: %w", err)
	}
	return out, nil
}

// planLink is the state of a close link of the record, with the code of a
// refusal.
type planLink struct {
	State string
	Code  string
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

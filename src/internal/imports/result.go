package imports

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"skein-api/internal/attachments"
	"skein-api/internal/dependencies"
)

// ResultSchema is the schema of the result file and of the report (FR-013).
const ResultSchema = "skein-import-result/v1"

// The states of a result document: those of an import record, and those of
// an attempt that did not become one.
const (
	ResultSucceeded = "succeeded"
	ResultPartial   = "partial"
	ResultFailed    = "failed"
	ResultRejected  = "rejected"
	ResultValid     = "valid"
)

// MaxErrorCodes is the most codes errorCodes names; the rest are summed
// under ErrorCodesOther.
const MaxErrorCodes = 10

// ErrorCodesOther is the key of errorCodes that sums the codes past
// MaxErrorCodes.
const ErrorCodesOther = "other"

// ResultOptions are the write options of the import.
type ResultOptions struct {
	// Atomic is the write mode of the import.
	Atomic string `json:"atomic"`
	// DupCheck is the duplicate check of the import: off or warn.
	DupCheck string `json:"dupCheck"`
}

// Snapshot is the immutable result of one terminal pass (INV-33), and the
// report of an attempt: what the pass found, as it was when the pass ended.
// It is stored, never served: a reader gets its rendering (Render), which
// applies the reader's horizon. Target projects and the statuses of blocking
// targets are kept for that; the ids of issues outside the target project
// are not kept at all (INV-29).
type Snapshot struct {
	Schema   string        `json:"schema"`
	ImportID string        `json:"importId"`
	Project  uuid.UUID     `json:"project"`
	State    string        `json:"state"`
	Sha256   string        `json:"sha256"`
	Options  ResultOptions `json:"options"`
	PassNo   int           `json:"passNo,omitempty"`
	// Items in the order of the manifest.
	Items []SnapshotItem `json:"items"`
	// Edges are the edges of the manifest and the links of close targets.
	Edges    []SnapshotEdge       `json:"edges"`
	Warnings []SnapshotDiagnostic `json:"warnings"`
	// Errors are all the diagnostics of the pass or the attempt, in the
	// order of INV-22.
	Errors  []SnapshotDiagnostic `json:"errors"`
	Partial *SnapshotPartial     `json:"partial,omitempty"`
}

// SnapshotItem is one item as the pass left it. ID is empty for an item the
// pass did not create.
type SnapshotItem struct {
	Key         string  `json:"key"`
	Parent      string  `json:"parent,omitempty"`
	ID          string  `json:"id,omitempty"`
	Version     int     `json:"version,omitempty"`
	Status      string  `json:"status,omitempty"`
	ExternalRef *string `json:"externalRef,omitempty"`
}

// SnapshotEdge is one edge as the pass left it: its path in the manifest,
// its source key, type and state, and for a blocking edge the project and
// the status of its target at the end of the pass.
type SnapshotEdge struct {
	Path string `json:"path"`
	// From is where the edge starts: the key of an item, or, for the
	// supersedes link of an item closed as superseded by an existing issue,
	// the id of that issue (the link starts at its target, INV-24).
	From  string `json:"from"`
	Type  string `json:"type"`
	State string `json:"state"`
	// Target is the project and status of the target of a written blocks
	// or waits-for edge.
	Target *SnapshotTarget `json:"target,omitempty"`
}

// SnapshotTarget is a blocking target at the end of the pass.
type SnapshotTarget struct {
	Project uuid.UUID `json:"project"`
	Status  string    `json:"status"`
}

// SnapshotDiagnostic is a finding of the snapshot. TargetProject is the
// project of the existing issue a finding about toId or closeTargetId
// concerns; a reader who does not see it gets only the code of an
// unreachable target.
type SnapshotDiagnostic struct {
	ReportDiagnostic
	TargetProject *uuid.UUID `json:"targetProject,omitempty"`
}

// SnapshotPartial is the detail of a per-node pass (FR-013): the items
// committed and not started, the failed items with their codes, the edges
// waiting and refused for good, by path.
type SnapshotPartial struct {
	// Committed are the keys of the items written.
	Committed []string `json:"committed"`
	// NotStarted are the keys of the items no unit reached.
	NotStarted []string `json:"notStarted"`
	// Failed are the items whose unit was refused, with the code.
	Failed []PartialFinding `json:"failed"`
	// WaitingEdges are the paths of the edges that wait for an item not
	// written yet.
	WaitingEdges []string `json:"waitingEdges"`
	// RefusedEdges are the edges refused for good, with the code.
	RefusedEdges []PartialFinding `json:"refusedEdges"`
}

// PartialFinding is a failed item (by key) or a refused edge (by path) with
// its code; TargetProject as in SnapshotDiagnostic.
type PartialFinding struct {
	// Key is the key of a failed item.
	Key string `json:"key,omitempty"`
	// Path is the path of a refused edge.
	Path string `json:"path,omitempty"`
	// Code is the code of the refusal.
	Code string `json:"code"`
	// TargetProject is the project of the existing issue the refusal is
	// about, when the reader sees it.
	TargetProject *uuid.UUID `json:"targetProject,omitempty"`
	// Origin is the path of the finding the refusal came from: BuildSnapshot
	// turns it into TargetProject, and the reader's horizon masks a hidden
	// target by it as it masks the finding itself. Stored in the snapshot,
	// never rendered.
	Origin string `json:"origin,omitempty" swaggerignore:"true"`
}

// The states of an edge in a snapshot (import_edges.state).
const (
	EdgeWritten = "written"
	EdgeWaiting = "waiting"
	EdgeRefused = "refused"
)

// SnapshotInput is what the terminal transaction of a pass knows of it.
type SnapshotInput struct {
	ImportID string
	Project  uuid.UUID
	State    string
	Sha256   [32]byte
	Options  ResultOptions
	PassNo   int
	Manifest *Manifest
	// IssueIDs are the ids of the items, by index; "" for an item the
	// pass did not create.
	IssueIDs []string
	// EdgeStates are the states of edges[], by index.
	EdgeStates []string
	// Warnings are the warnings as the report shows them: those stored at
	// acceptance for a pass of a record.
	Warnings []ReportDiagnostic
	Errors   []Diagnostic
	Partial  *SnapshotPartial
	// GoneEdges are the edges[] the record wrote that are no longer in the
	// live graph as the pass ends (changedLinks): they block nothing, so
	// they carry no target (INV-29).
	GoneEdges map[int]bool
}

// closeLinkType is the type of the link a close outcome draws to its close
// target.
var closeLinkType = map[string]string{"duplicate": dependencies.DepDuplicates, "superseded": dependencies.DepSupersedes}

// closeEnds is the close link of an item in its canonical direction, the
// one the live graph holds (INV-24): a duplicate starts at the closed item
// and points at its target; a supersedes link starts at the target and
// points at the item it supersedes. Each end is a key of the manifest or
// the id of an existing issue.
type closeEnds struct {
	Link            string
	FromKey, FromID string
	ToKey, ToID     string
}

// closeLinkOf is the close link item it draws; ok is false for an item that
// draws none.
func closeLinkOf(it Item) (closeEnds, bool) {
	link, ok := closeLinkType[it.CloseOutcome]
	if !ok || (it.CloseTarget == "" && it.CloseTargetID == "") {
		return closeEnds{}, false
	}
	c := closeEnds{Link: link}
	if link == dependencies.DepSupersedes {
		c.FromKey, c.FromID, c.ToKey = it.CloseTarget, it.CloseTargetID, it.Key
	} else {
		c.FromKey, c.ToKey, c.ToID = it.Key, it.CloseTarget, it.CloseTargetID
	}
	return c, true
}

// from is the start of the link as the snapshot names it.
func (c closeEnds) from() string {
	if c.FromKey != "" {
		return c.FromKey
	}
	return c.FromID
}

// BuildSnapshot builds, inside the terminal transaction tx of a pass, its
// snapshot: the items with the version, status and externalRef of their
// issues as they are in tx, every edge with its state and, for a written
// blocking edge, the project and status of its target, and the findings,
// with the project of the existing issue each finding about toId or
// closeTargetId concerns.
func BuildSnapshot(ctx context.Context, tx pgx.Tx, in SnapshotInput) (Snapshot, error) {
	m := in.Manifest
	if len(in.IssueIDs) != len(m.Items) || len(in.EdgeStates) != len(m.Edges) {
		return Snapshot{}, fmt.Errorf("snapshot input: %d ids for %d items, %d edge states for %d edges",
			len(in.IssueIDs), len(m.Items), len(in.EdgeStates), len(m.Edges))
	}
	s := Snapshot{
		Schema: ResultSchema, ImportID: in.ImportID, Project: in.Project, State: in.State,
		Sha256: hex.EncodeToString(in.Sha256[:]), Options: in.Options, PassNo: in.PassNo,
		Items: make([]SnapshotItem, len(m.Items)), Edges: []SnapshotEdge{},
		Warnings: []SnapshotDiagnostic{}, Errors: []SnapshotDiagnostic{}, Partial: in.Partial,
	}

	created := make([]string, 0, len(in.IssueIDs))
	for _, id := range in.IssueIDs {
		if id != "" {
			created = append(created, id)
		}
	}
	live, err := readIssues(ctx, tx, created)
	if err != nil {
		return Snapshot{}, err
	}
	byKey := make(map[string]int, len(m.Items))
	for i, it := range m.Items {
		byKey[it.Key] = i
		si := SnapshotItem{Key: it.Key, Parent: it.Parent}
		if id := in.IssueIDs[i]; id != "" {
			si.ID = id
			if row, ok := live[id]; ok {
				si.Version, si.Status, si.ExternalRef = row.version, row.status, row.externalRef
			}
		}
		s.Items[i] = si
	}

	// The existing issues the manifest names: targets of edges and close
	// targets.
	var external []string
	for _, e := range m.Edges {
		if e.ToID != "" {
			external = append(external, e.ToID)
		}
	}
	for _, it := range m.Items {
		if it.CloseTargetID != "" {
			external = append(external, it.CloseTargetID)
		}
	}
	if m.RootParentID != "" {
		external = append(external, m.RootParentID)
	}
	targets, err := readIssues(ctx, tx, external)
	if err != nil {
		return Snapshot{}, err
	}

	for i, e := range m.Edges {
		se := SnapshotEdge{Path: edgePath(i), From: e.From, Type: e.Type, State: in.EdgeStates[i]}
		if se.State == EdgeWritten && !in.GoneEdges[i] && (e.Type == dependencies.DepBlocks || e.Type == dependencies.DepWaitsFor) {
			switch {
			case e.ToID != "":
				if t, ok := targets[e.ToID]; ok {
					se.Target = &SnapshotTarget{Project: t.project, Status: t.status}
				}
			default:
				if j, ok := byKey[e.To]; ok && s.Items[j].ID != "" {
					se.Target = &SnapshotTarget{Project: in.Project, Status: s.Items[j].Status}
				}
			}
		}
		s.Edges = append(s.Edges, se)
	}
	for i, it := range m.Items {
		c, ok := closeLinkOf(it)
		if !ok || in.IssueIDs[i] == "" || sameAsManifestEdge(m, c) {
			continue
		}
		s.Edges = append(s.Edges, SnapshotEdge{Path: itemPath(i) + ".closeTarget", From: c.from(), Type: c.Link, State: EdgeWritten})
	}

	for _, d := range in.Warnings {
		s.Warnings = append(s.Warnings, SnapshotDiagnostic{ReportDiagnostic: d})
	}
	if in.Partial != nil {
		p := *in.Partial
		concern := func(in []PartialFinding) []PartialFinding {
			out := make([]PartialFinding, len(in))
			for k, f := range in {
				if id := concernedIssue(m, f.Origin); id != "" {
					if t, ok := targets[id]; ok {
						project := t.project
						f.TargetProject = &project
					}
				}
				out[k] = f
			}
			return out
		}
		p.Failed, p.RefusedEdges = concern(p.Failed), concern(p.RefusedEdges)
		s.Partial = &p
	}
	for _, d := range in.Errors {
		sd := SnapshotDiagnostic{ReportDiagnostic: d.Report()}
		if id := concernedIssue(m, d.Path); id != "" {
			if t, ok := targets[id]; ok {
				p := t.project
				sd.TargetProject = &p
			}
		}
		s.Errors = append(s.Errors, sd)
	}
	return s, nil
}

// sameAsManifestEdge reports whether edges[] already draws the close link
// c, compared by its canonical triple (start, type, end): then the link is
// one edge (INV-24) and counts once. An edge of edges[] starts at a key, so
// a link that starts at an existing issue is never one of them.
func sameAsManifestEdge(m *Manifest, c closeEnds) bool {
	if c.FromKey == "" {
		return false
	}
	for _, e := range m.Edges {
		if e.From == c.FromKey && e.Type == c.Link &&
			((c.ToKey != "" && e.To == c.ToKey) || (c.ToID != "" && e.ToID == c.ToID)) {
			return true
		}
	}
	return false
}

// rootParentPath is the path of root.parentId in the manifest.
const rootParentPath = "root.parentId"

var concernPath = regexp.MustCompile(`^(edges|items)\[(\d+)\]\.(toId|closeTargetId)$`)

// concernedIssue is the existing issue a finding at path concerns: the toId
// of an edge, the closeTargetId of an item or root.parentId; "" for any
// other path.
func concernedIssue(m *Manifest, path string) string {
	if path == rootParentPath {
		return m.RootParentID
	}
	sub := concernPath.FindStringSubmatch(path)
	if sub == nil {
		return ""
	}
	i, err := strconv.Atoi(sub[2])
	if err != nil {
		return ""
	}
	switch {
	case sub[1] == "edges" && i < len(m.Edges):
		return m.Edges[i].ToID
	case sub[1] == "items" && i < len(m.Items):
		return m.Items[i].CloseTargetID
	}
	return ""
}

type liveIssue struct {
	project     uuid.UUID
	version     int
	status      string
	externalRef *string
}

// readIssues reads the project, version, status and externalRef of the
// issues ids, as they are in tx. An id with no issue is absent.
func readIssues(ctx context.Context, tx pgx.Tx, ids []string) (map[string]liveIssue, error) {
	out := make(map[string]liveIssue, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := tx.Query(ctx,
		`SELECT id, project_id, version, status, external_ref FROM issues WHERE id = ANY($1::text[])`, ids)
	if err != nil {
		return nil, fmt.Errorf("reading the issues of the snapshot: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var r liveIssue
		if err := rows.Scan(&id, &r.project, &r.version, &r.status, &r.externalRef); err != nil {
			return nil, fmt.Errorf("reading the issues of the snapshot: %w", err)
		}
		out[id] = r
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading the issues of the snapshot: %w", err)
	}
	return out, nil
}

// ErrorCodes is the errorCodes of a refusal and of a partial result: code →
// number of findings with it. At most MaxErrorCodes codes are named — the
// most frequent, a tie going to the code found first — and the findings of
// every other code are summed under ErrorCodesOther, so the values always
// sum to the number of findings. nil for no findings.
func ErrorCodes(codes []string) map[string]int {
	if len(codes) == 0 {
		return nil
	}
	count := map[string]int{}
	var order []string
	for _, c := range codes {
		if _, seen := count[c]; !seen {
			order = append(order, c)
		}
		count[c]++
	}
	sort.SliceStable(order, func(i, j int) bool { return count[order[i]] > count[order[j]] })
	out := make(map[string]int, min(len(order), MaxErrorCodes+1))
	for i, c := range order {
		if i < MaxErrorCodes {
			out[c] = count[c]
			continue
		}
		out[ErrorCodesOther] += count[c]
	}
	return out
}

// RecordSnapshot records, inside the terminal transaction tx of pass passNo
// of record recordID in project, its snapshot s, and releases the pass's
// reservation. A pass that committed no new unit (progressed false) and
// whose findings equal those of the record's last snapshot records nothing
// and gives back the last one; any other pass records s (INV-33). The new
// snapshot's size, the octet_length of its document, is charged to the
// space. It returns the id of the snapshot that stands for the pass and
// whether it is new.
func RecordSnapshot(ctx context.Context, tx pgx.Tx, recordID, project uuid.UUID, passNo int, s Snapshot, progressed bool) (uuid.UUID, bool, error) {
	return recordSnapshot(ctx, tx, recordID, project, passNo, s, progressed, false)
}

// recordSnapshot is RecordSnapshot; hold keeps the charge of a new
// snapshot in the reservation of the pass, turned charged, instead of
// charging the counter of the space. The counter is a row every write of
// storage in the space updates: a long serializable transaction that
// updates it fails whenever one of them commits meanwhile. The held charge
// counts in the quota of the imports as the reservation did, and
// SettleCharges moves it to the counter.
func recordSnapshot(ctx context.Context, tx pgx.Tx, recordID, project uuid.UUID, passNo int, s Snapshot,
	progressed, hold bool) (uuid.UUID, bool, error) {
	if err := ReleaseReservation(ctx, tx, recordID, passNo); err != nil {
		return uuid.Nil, false, err
	}
	if !progressed {
		lastID, last, found, err := lastSnapshot(ctx, tx, recordID)
		if err != nil {
			return uuid.Nil, false, err
		}
		if found {
			same, err := sameFindings(last.Errors, s.Errors)
			if err != nil {
				return uuid.Nil, false, err
			}
			if same {
				return lastID, false, nil
			}
		}
	}
	doc, err := json.Marshal(s)
	if err != nil {
		return uuid.Nil, false, fmt.Errorf("encoding the snapshot: %w", err)
	}
	var id uuid.UUID
	var size int64
	if err := tx.QueryRow(ctx, `
INSERT INTO import_result_snapshots (import_record_id, pass_no, document, size_bytes)
SELECT $1, $2, d, octet_length(d::text) FROM (SELECT $3::jsonb AS d) x
RETURNING id, size_bytes`, recordID, passNo, doc).Scan(&id, &size); err != nil {
		return uuid.Nil, false, fmt.Errorf("recording the snapshot of pass %d: %w", passNo, err)
	}
	if hold {
		if _, err := tx.Exec(ctx, `
INSERT INTO import_storage_reservations (space_id, import_record_id, pass_no, bytes, charged)
SELECT p.space_id, $2, $3, $4, true FROM projects p WHERE p.id = $1`, project, recordID, passNo, size); err != nil {
			return uuid.Nil, false, fmt.Errorf("holding the charge of the snapshot of pass %d: %w", passNo, err)
		}
		return id, true, nil
	}
	if err := attachments.AdjustStorage(ctx, tx, project, size); err != nil {
		return uuid.Nil, false, err
	}
	return id, true, nil
}

// LastSnapshot is the id of the last snapshot of record recordID — the one a
// repeat gives back (INV-33) — and whether there is one.
func LastSnapshot(ctx context.Context, q interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}, recordID uuid.UUID) (uuid.UUID, bool, error) {
	var id uuid.UUID
	err := q.QueryRow(ctx, `
SELECT id FROM import_result_snapshots WHERE import_record_id = $1 ORDER BY pass_no DESC LIMIT 1`,
		recordID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, false, nil
	}
	if err != nil {
		return uuid.Nil, false, fmt.Errorf("reading the last snapshot of import %s: %w", recordID, err)
	}
	return id, true, nil
}

func lastSnapshot(ctx context.Context, tx pgx.Tx, recordID uuid.UUID) (uuid.UUID, Snapshot, bool, error) {
	var id uuid.UUID
	var raw []byte
	err := tx.QueryRow(ctx, `
SELECT id, document FROM import_result_snapshots
 WHERE import_record_id = $1 ORDER BY pass_no DESC LIMIT 1`, recordID).Scan(&id, &raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, Snapshot{}, false, nil
	}
	if err != nil {
		return uuid.Nil, Snapshot{}, false, fmt.Errorf("reading the last snapshot of import %s: %w", recordID, err)
	}
	var s Snapshot
	if err := json.Unmarshal(raw, &s); err != nil {
		return uuid.Nil, Snapshot{}, false, fmt.Errorf("decoding the last snapshot of import %s: %w", recordID, err)
	}
	return id, s, true, nil
}

// sameFindings reports whether two lists of findings are the same findings
// in the same order.
func sameFindings(a, b []SnapshotDiagnostic) (bool, error) {
	ja, err := json.Marshal(a)
	if err != nil {
		return false, fmt.Errorf("encoding findings: %w", err)
	}
	jb, err := json.Marshal(b)
	if err != nil {
		return false, fmt.Errorf("encoding findings: %w", err)
	}
	return bytes.Equal(ja, jb), nil
}

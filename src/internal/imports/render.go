package imports

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"skein-api/internal/attachments"
	"skein-api/internal/authz"
	"skein-api/internal/dependencies"
	"skein-api/internal/errcode"
	"skein-api/internal/status"
)

const (
	// ResultTokenTag prefixes every result token: neither an API key nor a
	// monitor or descriptor token, it reads one rendering only.
	ResultTokenTag = "skr_"
	// resultTokenRandomBytes is the entropy of a result token.
	resultTokenRandomBytes = 32
	// ResultTokenLength is the fixed length of a result token.
	ResultTokenLength = len(ResultTokenTag) + (resultTokenRandomBytes*8+5)/6
	// ReportAvailable is how long a report — of a failed record or of an
	// attempt — is available after it is created (INV-25).
	ReportAvailable = 24 * time.Hour
	// MinReportRemainder is the least remaining life of a report that is
	// still issued; a report with less left is treated as expired.
	MinReportRemainder = time.Minute
	// renderingInsertTries bounds the retries of an issue that found its
	// rendering removed by the sweep between the insert and the lock.
	renderingInsertTries = 3
)

var (
	// ErrReportExpired — the report has less than MinReportRemainder left,
	// or none; it is answered as a report that is not there.
	ErrReportExpired = errors.New("the import report has expired")
	// ErrResultSourceNotFound — no snapshot or attempt report with this id
	// for this reader.
	ErrResultSourceNotFound = errors.New("the import result is not found")
	// ErrResultTokenInvalid — the result token is malformed, unknown or
	// past its term.
	ErrResultTokenInvalid = errors.New("the result token is not valid")
)

// Results issues result tokens: it renders a snapshot or an attempt report
// for the reader once per distinct rendering, and points each token at the
// stored rendering, so a download never renders again (INV-29). Build one
// at startup.
type Results struct {
	Pool *pgxpool.Pool
	// LinkTTL is the term of a result link: the lifetime of the instance's
	// attachment links.
	LinkTTL time.Duration
	// now is the clock of token terms; nil is the system clock.
	now func() time.Time
	// beforeRenderingInsert is a test seam: it runs after the rendering is
	// built and before it is inserted.
	beforeRenderingInsert func()
}

// ResultSource is what a token reads: exactly one of a snapshot of a record
// and the report of an attempt.
type ResultSource struct {
	SnapshotID uuid.UUID
	AttemptID  uuid.UUID
}

// ResultToken is an issued token. Token is the plaintext, shown once.
type ResultToken struct {
	Token       string
	ExpiresAt   time.Time
	RenderingID uuid.UUID
	// Document is the rendering the token reads, as stored: the same bytes
	// Read serves for the token.
	Document []byte
	// FindingCodes are the codes of every error of the source, in its
	// order — the snapshot or the attempt whole, not the findings the
	// rendering carries (at most MaxReportDiagnostics).
	FindingCodes []string
}

// Reader is who the rendering is for: the user the token is issued to and
// the scope of the request (the key's limit included).
type Reader struct {
	UserID uuid.UUID
	Scope  authz.Scope
}

func (r *Results) clock() time.Time {
	if r.now != nil {
		return r.now()
	}
	return time.Now()
}

// Issue renders src for reader under the reader's horizon now, stores the
// rendering unless the same one is stored already, and issues a token that
// reads it. The term of the token is the smaller of LinkTTL and the
// remaining life of the report (ReportAvailable from its creation, for the
// snapshot of a failed record and for an attempt); a report with less than
// MinReportRemainder left gives ErrReportExpired. The report of an attempt
// is issued only to its author.
//
// A new rendering of a snapshot is charged to the space of the record's
// project, without refusal at an exhausted quota; it is given back when the
// rendering is removed (SweepRenderings).
func (r *Results) Issue(ctx context.Context, src ResultSource, reader Reader) (ResultToken, error) {
	if (src.SnapshotID == uuid.Nil) == (src.AttemptID == uuid.Nil) {
		return ResultToken{}, fmt.Errorf("a result source names exactly one of a snapshot and an attempt")
	}
	var (
		out   ResultToken
		fresh bool
	)
	err := pgx.BeginTxFunc(ctx, r.Pool, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		snap, project, lifeEnd, err := loadSource(ctx, tx, src, reader.UserID)
		if err != nil {
			return err
		}
		now := r.clock()
		expires := now.Add(r.LinkTTL)
		if !lifeEnd.IsZero() {
			if lifeEnd.Sub(now) < MinReportRemainder {
				return ErrReportExpired
			}
			if lifeEnd.Before(expires) {
				expires = lifeEnd
			}
		}
		rendered := time.Now()
		doc, err := Render(ctx, tx, snap, reader.Scope)
		observePhase(phaseRender, rendered)
		if err != nil {
			return err
		}
		body, err := json.Marshal(doc)
		if err != nil {
			return fmt.Errorf("encoding the rendering: %w", err)
		}
		digest := sha256.Sum256(body)
		if r.beforeRenderingInsert != nil {
			r.beforeRenderingInsert()
		}
		renderingID, stored, inserted, err := storeRendering(ctx, tx, src, project, digest, body)
		if err != nil {
			return err
		}
		fresh = inserted
		token, tokenDigest, err := newResultToken()
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
INSERT INTO import_result_tokens (token_digest, rendering_id, user_id, expires_at)
VALUES ($1, $2, $3, $4)`, tokenDigest[:], renderingID, reader.UserID, expires); err != nil {
			return fmt.Errorf("issuing the result token: %w", err)
		}
		codes := make([]string, len(snap.Errors))
		for i, d := range snap.Errors {
			codes[i] = d.Code
		}
		out = ResultToken{Token: token, ExpiresAt: expires, RenderingID: renderingID, Document: stored, FindingCodes: codes}
		return nil
	})
	if err != nil {
		return ResultToken{}, err
	}
	result := "reused"
	if fresh {
		result = "rendered"
	}
	importRenderingsTotal.WithLabelValues(result).Inc()
	return out, nil
}

// loadSource reads the snapshot or the attempt report of src, the project
// a rendering of it is charged to (uuid.Nil: not charged) and the end of
// its life (zero: the permanent snapshot of a record that was not failed).
func loadSource(ctx context.Context, tx pgx.Tx, src ResultSource, reader uuid.UUID) (Snapshot, uuid.UUID, time.Time, error) {
	var (
		raw     []byte
		created time.Time
		project uuid.UUID
		state   string
	)
	if src.SnapshotID != uuid.Nil {
		err := tx.QueryRow(ctx, `
SELECT s.document, s.created_at, i.project_id, i.state
  FROM import_result_snapshots s JOIN imports i ON i.id = s.import_record_id
 WHERE s.id = $1`, src.SnapshotID).Scan(&raw, &created, &project, &state)
		if errors.Is(err, pgx.ErrNoRows) {
			return Snapshot{}, uuid.Nil, time.Time{}, ErrResultSourceNotFound
		}
		if err != nil {
			return Snapshot{}, uuid.Nil, time.Time{}, fmt.Errorf("reading snapshot %s: %w", src.SnapshotID, err)
		}
	} else {
		var author uuid.UUID
		err := tx.QueryRow(ctx, `SELECT report, created_at, created_by FROM import_attempts WHERE id = $1`,
			src.AttemptID).Scan(&raw, &created, &author)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && author != reader) {
			return Snapshot{}, uuid.Nil, time.Time{}, ErrResultSourceNotFound
		}
		if err != nil {
			return Snapshot{}, uuid.Nil, time.Time{}, fmt.Errorf("reading attempt %s: %w", src.AttemptID, err)
		}
		state = ResultRejected
	}
	var s Snapshot
	if err := json.Unmarshal(raw, &s); err != nil {
		return Snapshot{}, uuid.Nil, time.Time{}, fmt.Errorf("decoding the import result: %w", err)
	}
	var lifeEnd time.Time
	if src.AttemptID != uuid.Nil || state == ResultFailed {
		lifeEnd = created.Add(ReportAvailable)
	}
	return s, project, lifeEnd, nil
}

// storeRendering inserts the rendering (src, digest) unless it is stored
// already, charging a new rendering of a snapshot to project, and returns
// its id, its document as stored and whether this call inserted it. The
// pair is unique in the table, so two first issues of one rendering store
// one row and charge it once. The existing row is locked against the sweep
// until the token that points at it commits.
func storeRendering(ctx context.Context, tx pgx.Tx, src ResultSource, project uuid.UUID, digest [32]byte, body []byte) (uuid.UUID, []byte, bool, error) {
	srcCol, srcID := "snapshot_id", src.SnapshotID
	if src.AttemptID != uuid.Nil {
		srcCol, srcID = "attempt_id", src.AttemptID
	}
	for range renderingInsertTries {
		var (
			id     uuid.UUID
			size   int64
			stored []byte
		)
		err := tx.QueryRow(ctx, `
INSERT INTO import_renderings (`+srcCol+`, digest, document, size_bytes)
SELECT $1, $2, d, octet_length(d::text) FROM (SELECT $3::jsonb AS d) x
ON CONFLICT (`+srcCol+`, digest) WHERE `+srcCol+` IS NOT NULL DO NOTHING
RETURNING id, size_bytes, document`, srcID, digest[:], body).Scan(&id, &size, &stored)
		switch {
		case err == nil:
			if project != uuid.Nil {
				if err := attachments.AdjustStorage(ctx, tx, project, size); err != nil {
					return uuid.Nil, nil, false, err
				}
			}
			return id, stored, true, nil
		case !errors.Is(err, pgx.ErrNoRows):
			return uuid.Nil, nil, false, fmt.Errorf("storing the rendering: %w", err)
		}
		err = tx.QueryRow(ctx, `
SELECT id, document FROM import_renderings WHERE `+srcCol+` = $1 AND digest = $2 FOR KEY SHARE`,
			srcID, digest[:]).Scan(&id, &stored)
		if err == nil {
			return id, stored, false, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return uuid.Nil, nil, false, fmt.Errorf("reading the stored rendering: %w", err)
		}
		// The sweep removed the row between the insert and the lock: insert
		// it again.
	}
	return uuid.Nil, nil, false, fmt.Errorf("storing the rendering: removed by the sweep %d times", renderingInsertTries)
}

// newResultToken draws a result token and its sha256 digest.
func newResultToken() (string, [32]byte, error) {
	buf := make([]byte, resultTokenRandomBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", [32]byte{}, fmt.Errorf("result token entropy: %w", err)
	}
	plaintext := ResultTokenTag + base64.RawURLEncoding.EncodeToString(buf)
	return plaintext, sha256.Sum256([]byte(plaintext)), nil
}

// Read returns the rendering a live result token points at, as it was
// stored when the token was issued; ErrResultTokenInvalid for a malformed,
// unknown or expired token.
func (r *Results) Read(ctx context.Context, token string) ([]byte, error) {
	if len(token) != ResultTokenLength || token[:len(ResultTokenTag)] != ResultTokenTag {
		return nil, ErrResultTokenInvalid
	}
	digest := sha256.Sum256([]byte(token))
	var doc []byte
	err := r.Pool.QueryRow(ctx, `
SELECT r.document FROM import_result_tokens t JOIN import_renderings r ON r.id = t.rendering_id
 WHERE t.token_digest = $1 AND t.expires_at > $2`, digest[:], r.clock()).Scan(&doc)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrResultTokenInvalid
	}
	if err != nil {
		return nil, fmt.Errorf("reading the result: %w", err)
	}
	return doc, nil
}

// SweepRenderings removes, inside tx, the expired result tokens and every
// rendering no live token points at, giving back to its space what a
// rendering of a snapshot was charged. A rendering a token is being issued
// for is locked by that issue and left for the next sweep. It returns the
// number of renderings removed.
func SweepRenderings(ctx context.Context, tx pgx.Tx, now time.Time) (int, error) {
	if _, err := tx.Exec(ctx, `DELETE FROM import_result_tokens WHERE expires_at <= $1`, now); err != nil {
		return 0, fmt.Errorf("removing expired result tokens: %w", err)
	}
	rows, err := tx.Query(ctx, `
SELECT r.id FROM import_renderings r
 WHERE NOT EXISTS (SELECT 1 FROM import_result_tokens t WHERE t.rendering_id = r.id)
   FOR UPDATE SKIP LOCKED`)
	if err != nil {
		return 0, fmt.Errorf("selecting idle renderings: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return 0, fmt.Errorf("selecting idle renderings: %w", err)
	}
	if len(ids) == 0 {
		return 0, nil
	}
	refunds, err := tx.Query(ctx, `
WITH gone AS (
  DELETE FROM import_renderings r
   WHERE r.id = ANY($1::uuid[])
     AND NOT EXISTS (SELECT 1 FROM import_result_tokens t WHERE t.rendering_id = r.id)
  RETURNING r.snapshot_id, r.size_bytes)
SELECT i.project_id, sum(g.size_bytes)::bigint, count(*)
  FROM gone g
  LEFT JOIN import_result_snapshots s ON s.id = g.snapshot_id
  LEFT JOIN imports i ON i.id = s.import_record_id
 GROUP BY i.project_id`, ids)
	if err != nil {
		return 0, fmt.Errorf("removing idle renderings: %w", err)
	}
	type refund struct {
		project *uuid.UUID
		bytes   int64
		n       int
	}
	list, err := pgx.CollectRows(refunds, func(row pgx.CollectableRow) (refund, error) {
		var f refund
		return f, row.Scan(&f.project, &f.bytes, &f.n)
	})
	if err != nil {
		return 0, fmt.Errorf("removing idle renderings: %w", err)
	}
	removed := 0
	for _, f := range list {
		removed += f.n
		if f.project == nil {
			continue
		}
		if err := attachments.AdjustStorage(ctx, tx, *f.project, -f.bytes); err != nil {
			return 0, err
		}
	}
	return removed, nil
}

// ResultDocument is the result file and the report as a reader gets them
// (FR-013).
type ResultDocument struct {
	// Schema is the format of the document: skein-import-result/v1.
	Schema string `json:"schema"`
	// ImportID is the importId of the manifest; empty when it was not read.
	ImportID string `json:"importId"`
	// Project is the project of the import; absent from the report of a
	// file sent in the call itself and refused before its project was read
	// (too large, unreadable, of an unknown schema, without importId or
	// project, past the count of items or edges, or naming a project the
	// caller does not reach).
	Project *uuid.UUID `json:"project,omitempty"`
	// State is succeeded, partial, failed, rejected or valid (a dry run that
	// found nothing).
	State string `json:"state" enums:"succeeded,partial,failed,rejected,valid"`
	// Sha256 is the sha256 of the file, as hex.
	Sha256 string `json:"sha256"`
	// Options are the write options of the import.
	Options ResultOptions `json:"options"`
	// Summary counts the nodes, the items and the edges by type.
	Summary ResultSummary `json:"summary"`
	// Items are the items in manifest order, with their ids; absent for a
	// dry run and a refusal.
	Items []ResultItem `json:"items,omitempty"`
	// Nodes are the items with children; absent for a dry run and a
	// refusal.
	Nodes []ResultNode `json:"nodes,omitempty"`
	// Warnings are the findings that did not stop the import.
	Warnings []ReportDiagnostic `json:"warnings"`
	// Partial details a per-node pass.
	Partial *SnapshotPartial `json:"partial,omitempty"`
	// Errors are the first findings of a refusal or a failure, at most 200.
	Errors []ReportDiagnostic `json:"errors,omitempty"`
	// ErrorCount counts every finding of a refusal or a failure.
	ErrorCount int `json:"errorCount,omitempty"`
	// ErrorCodes counts the findings by code: the 10 most frequent codes,
	// the findings of the rest summed under "other".
	ErrorCodes map[string]int `json:"errorCodes,omitempty"`
}

// ResultSummary counts the nodes, the items and the edges by type.
type ResultSummary struct {
	// Nodes counts the items with children.
	Nodes int `json:"nodes"`
	// Items counts the items: of a partial result, the items written.
	Items int `json:"items"`
	// Edges counts the edges by their type, by state: succeeded and valid
	// — the edges of the import, close links included; partial — the
	// edges written, close links included; rejected — the edge rows of
	// the file that reached the report, none when the check stopped
	// before the rows (size, count, syntax, schema); failed — the rows of
	// the snapshot of the pass.
	Edges map[string]int `json:"edges"`
}

// ResultItem is an item of the result file, in manifest order.
type ResultItem struct {
	// Key is the key of the item in the manifest.
	Key string `json:"key"`
	// ID is the id of the issue of the item.
	ID string `json:"id,omitempty"`
	// Version is the version of the issue when the pass wrote it.
	Version int `json:"version,omitempty"`
	// Status is the status of the issue when the pass wrote it.
	Status string `json:"status,omitempty"`
	// ExternalRef is the externalRef of the item, when it has one.
	ExternalRef *string `json:"externalRef,omitempty"`
}

// ResultNode is an item with children: the number of its children and how
// many of them are blocked and unblocked for the reader, and the blocking
// links of its children to issues the reader does not see (INV-29).
type ResultNode struct {
	// Key is the key of the item in the manifest.
	Key string `json:"key"`
	// ID is the id of the issue of the item.
	ID string `json:"id"`
	// Children counts its children.
	Children int `json:"children"`
	// Blocked counts its children blocked for the reader.
	Blocked int `json:"blocked"`
	// Unblocked counts its children not blocked for the reader.
	Unblocked int `json:"unblocked"`
	// UnavailableBlockingLinks counts the blocking links of its children to
	// issues the reader does not see.
	UnavailableBlockingLinks int `json:"unavailableBlockingLinks"`
}

// Render renders snapshot s for a reader with scope: blocked children are
// counted by the reader's isBlocked — written blocks / waits-for edges to a
// target that still gates readiness by its status in the snapshot and lies
// in the reader's horizon — and the blocking links to targets outside the
// horizon count as unavailable, only in the reader's own non-personal
// spaces, as in the issue listing. A finding about an existing issue the
// reader does not see gives only the code of an unreachable target. A valid
// (dry run) result carries no ids: no items and no nodes, only counts.
func Render(ctx context.Context, q pgx.Tx, s Snapshot, scope authz.Scope) (ResultDocument, error) {
	h, err := newHorizon(ctx, q, scope, s)
	if err != nil {
		return ResultDocument{}, err
	}
	d := ResultDocument{
		Schema: s.Schema, ImportID: s.ImportID, State: s.State, Sha256: s.Sha256,
		Options: s.Options, Warnings: []ReportDiagnostic{},
		Summary: ResultSummary{Edges: map[string]int{}},
	}
	if s.Project != uuid.Nil {
		project := s.Project
		d.Project = &project
	}
	// A partial per-node pass counts what it wrote: it leaves items
	// without an id and edges waiting or refused (sk-1203). Every other
	// result counts the items and edges it lists.
	partial := s.State == ResultPartial
	for _, it := range s.Items {
		if !partial || it.ID != "" {
			d.Summary.Items++
		}
	}
	for _, e := range s.Edges {
		if !partial || e.State == EdgeWritten {
			d.Summary.Edges[e.Type]++
		}
	}

	edgesFrom := map[string][]SnapshotEdge{}
	for _, e := range s.Edges {
		edgesFrom[e.From] = append(edgesFrom[e.From], e)
	}
	children := map[string][]SnapshotItem{}
	for _, it := range s.Items {
		if it.Parent != "" && it.ID != "" {
			children[it.Parent] = append(children[it.Parent], it)
		}
	}
	// A valid dry run creates nothing: its nodes are the items of the
	// manifest with children, counted by key (the summary without ids).
	parentKeys := map[string]bool{}
	for _, it := range s.Items {
		if it.Parent != "" {
			parentKeys[it.Parent] = true
		}
	}
	for _, it := range s.Items {
		if s.State == ResultValid {
			if parentKeys[it.Key] {
				d.Summary.Nodes++
			}
			continue
		}
		kids := children[it.Key]
		if len(kids) == 0 {
			continue
		}
		d.Summary.Nodes++
		if it.ID == "" {
			continue
		}
		n := ResultNode{Key: it.Key, ID: it.ID, Children: len(kids)}
		for _, c := range kids {
			blocked := false
			for _, e := range edgesFrom[c.Key] {
				if e.State != EdgeWritten || e.Target == nil ||
					(e.Type != dependencies.DepBlocks && e.Type != dependencies.DepWaitsFor) {
					continue
				}
				v := h.target(*e.Target)
				if v.gates {
					blocked = true
				}
				if v.hiddenCountable {
					n.UnavailableBlockingLinks++
				}
			}
			if blocked {
				n.Blocked++
			}
		}
		n.Unblocked = n.Children - n.Blocked
		d.Nodes = append(d.Nodes, n)
	}

	if s.State != ResultValid {
		for _, it := range s.Items {
			d.Items = append(d.Items, ResultItem{Key: it.Key, ID: it.ID, Version: it.Version, Status: it.Status,
				ExternalRef: it.ExternalRef})
		}
	} else {
		d.Nodes = nil
	}
	for _, w := range s.Warnings {
		r := h.finding(w)
		if s.State == ResultValid {
			r.Existing = nil
		}
		d.Warnings = append(d.Warnings, r)
	}
	if s.Partial != nil {
		p := *s.Partial
		p.Failed = h.findings(p.Failed)
		p.RefusedEdges = h.findings(p.RefusedEdges)
		d.Partial = &p
	}
	if len(s.Errors) > 0 {
		codes := make([]string, len(s.Errors))
		for i, e := range s.Errors {
			r := h.finding(e)
			codes[i] = r.Code
			if i < MaxReportDiagnostics {
				d.Errors = append(d.Errors, r)
			}
		}
		d.ErrorCount = len(s.Errors)
		d.ErrorCodes = ErrorCodes(codes)
	}
	return d, nil
}

// horizon is the reader's view of the projects a snapshot names.
type horizon struct {
	visible map[uuid.UUID]bool
	// targets maps a target (project, status) to its verdict.
	targets map[SnapshotTarget]targetVerdict
}

type targetVerdict struct {
	// gates — the target blocks for the reader: in the horizon and still
	// gating readiness.
	gates bool
	// hiddenCountable — outside the horizon, in one of the reader's own
	// non-personal spaces: an unavailable blocking link.
	hiddenCountable bool
}

// newHorizon evaluates, for every project and blocking target of s, the
// same SQL rules the issue listing applies (authz.VisibleExpr,
// status.GatesReadiness, authz.HiddenCountableExpr), so the counters of a
// rendering and of the listing cannot drift apart.
func newHorizon(ctx context.Context, q pgx.Tx, scope authz.Scope, s Snapshot) (horizon, error) {
	unrestricted, visible, err := scope.Bind(ctx, q)
	if err != nil {
		return horizon{}, fmt.Errorf("binding the reader's horizon: %w", err)
	}
	spaces, err := scope.BindSpaces(ctx, q)
	if err != nil {
		return horizon{}, fmt.Errorf("binding the reader's spaces: %w", err)
	}
	var (
		projects []uuid.UUID
		statuses []string
	)
	seen := map[SnapshotTarget]bool{}
	add := func(t SnapshotTarget) {
		if !seen[t] {
			seen[t] = true
			projects = append(projects, t.Project)
			statuses = append(statuses, t.Status)
		}
	}
	add(SnapshotTarget{Project: s.Project})
	for _, e := range s.Edges {
		if e.Target != nil {
			add(*e.Target)
		}
	}
	for _, d := range s.Errors {
		if d.TargetProject != nil {
			add(SnapshotTarget{Project: *d.TargetProject})
		}
	}
	if s.Partial != nil {
		for _, f := range append(append([]PartialFinding{}, s.Partial.Failed...), s.Partial.RefusedEdges...) {
			if f.TargetProject != nil {
				add(SnapshotTarget{Project: *f.TargetProject})
			}
		}
	}
	rows, err := q.Query(ctx, `
SELECT t.project_id, t.status,
       `+authz.VisibleExpr("t.project_id", "$1", "$2")+`,
       `+status.GatesReadiness("t")+` AND `+authz.VisibleExpr("t.project_id", "$1", "$2")+`,
       `+authz.HiddenCountableExpr("t.project_id", "$1", "$2", "$3")+`
  FROM unnest($4::uuid[], $5::text[]) AS t(project_id, status)`,
		unrestricted, visible, spaces, projects, statuses)
	if err != nil {
		return horizon{}, fmt.Errorf("evaluating the reader's horizon: %w", err)
	}
	defer rows.Close()
	h := horizon{visible: map[uuid.UUID]bool{}, targets: map[SnapshotTarget]targetVerdict{}}
	for rows.Next() {
		var t SnapshotTarget
		var vis bool
		var v targetVerdict
		if err := rows.Scan(&t.Project, &t.Status, &vis, &v.gates, &v.hiddenCountable); err != nil {
			return horizon{}, fmt.Errorf("evaluating the reader's horizon: %w", err)
		}
		h.visible[t.Project] = vis
		h.targets[t] = v
	}
	if err := rows.Err(); err != nil {
		return horizon{}, fmt.Errorf("evaluating the reader's horizon: %w", err)
	}
	return h, nil
}

func (h horizon) target(t SnapshotTarget) targetVerdict { return h.targets[t] }

// finding is d as the reader may see it: about an issue outside the
// reader's horizon, only the code of an unreachable target.
func (h horizon) finding(d SnapshotDiagnostic) ReportDiagnostic {
	r := d.ReportDiagnostic
	code, hidden := h.masked(r.Code, r.Path, d.TargetProject)
	if !hidden {
		return r
	}
	return ReportDiagnostic{Code: code, Path: r.Path, Key: r.Key, Reason: reasonUnreachable, Line: r.Line, Column: r.Column}
}

// findings are the failed items and refused links of a per-node pass as
// the reader may see them: masked by the path of the finding each came
// from, as finding masks that finding (INV-29).
func (h horizon) findings(in []PartialFinding) []PartialFinding {
	out := make([]PartialFinding, len(in))
	for i, f := range in {
		origin := f.Origin
		if origin == "" {
			origin = f.Path
		}
		f.Code, _ = h.masked(f.Code, origin, f.TargetProject)
		f.TargetProject, f.Origin = nil, ""
		out[i] = f
	}
	return out
}

// masked is the code of a finding at path about an existing issue of
// project tp as the reader may see it: outside the reader's horizon, the
// code of an unreachable target — parent_not_found for root.parentId,
// issue_not_found otherwise — and hidden true.
func (h horizon) masked(code, path string, tp *uuid.UUID) (string, bool) {
	if tp == nil || h.visible[*tp] {
		return code, false
	}
	if path == rootParentPath {
		return errcode.ParentNotFound.String(), true
	}
	return errcode.IssueNotFound.String(), true
}

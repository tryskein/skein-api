package issues

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/pgvector/pgvector-go"

	"skein-api/internal/assignee"
	"skein-api/internal/authz"
	"skein-api/internal/delegation"
	"skein-api/internal/storage"
)

// QueryEmbedder is the minimal embedder interface for the optional
// semantic rerank on the cross-project /issues search path. Mirrors the
// shape used by `internal/projects` so a single *search.Embedder
// instance satisfies both via structural typing — kept here so the
// `issues` package doesn't have to import `projects` or `search`.
type QueryEmbedder interface {
	EmbedSingle(ctx context.Context, text string) ([]float32, error)
	Available() bool
}

// ErrSemanticSearchUnavailable is returned by ListAllIssues for a continued
// page of a mixed walk (its cursor says the semantic layer took part on the
// first page) when that layer cannot be read: no embedder is configured,
// the embedder is unavailable or fails, or its query fails. The page would
// otherwise lack the semantic tier the earlier pages paged through.
// Transient: the same request may succeed later.
var ErrSemanticSearchUnavailable = errors.New("semantic search unavailable")

// listAllSemanticThreshold mirrors the projects-side cosine-similarity
// floor: rows below this don't participate in the semantic merge.
const listAllSemanticThreshold = 0.6

// listAllSemanticTopK caps the number of semantic candidates the rerank
// pulls when the FTS layer came back thin.
const listAllSemanticTopK = 20

// listAllFTSThinThreshold is the FTS-result count below which we trigger
// the optional semantic rerank. If FTS yielded ≥ N hits we skip the
// embedder round-trip.
const listAllFTSThinThreshold = 20

// issueIDLooseRe matches strings that *look* like full issue ids of the
// form `prefix-N[.N…]` (e.g. `demo-2`, `demo-2.5`). Used to boost exact-
// id matches to the top of the FTS result set when the user types an
// issue id into the search box.
var issueIDLooseRe = regexp.MustCompile(`^[a-z][a-z0-9_-]*-\d+(\.\d+)*$`)

// ListAllIssuesArgs is the filter set for the cross-project list path
// (GET /api/v1/issues). All filters mirror the project-scoped
// ListIssuesArgs semantics where they overlap; new knobs (Q for FTS,
// SortBy, Caller / Role for visibility) are scoped to this surface.
//
// Visibility predicate: the access relation (authz) for Scope — an issue
// is listed only if its project is in the scope's visible set.
type ListAllIssuesArgs struct {
	// Space narrows the list to one space's projects (its short id); ""
	// — every space (sk-674.18 T032).
	Space string
	// Caller is the resolved caller's user id. Required — drives the
	// visibility predicate, the iAssigned column, and the "assignee=me"
	// / "createdBy=me" resolution.
	Caller uuid.UUID
	// CallerUsername is the caller's canonical username (lowercased at
	// the handler boundary). Empty is allowed — the assignee=me resolve
	// path goes through the user-id (ua.id) JOIN, not the username.
	//
	// Where it is still consulted (the sk-34 Delegated chain) it GATES the
	// predicate; the handle comparison itself runs through
	// assignee.MatchesCaller on the caller's id (sk-523).
	CallerUsername string
	// Scope is the caller's horizon (authz.FromContext): the list holds
	// only issues of projects the access relation grants it. Required —
	// the zero Scope sees nothing.
	Scope authz.Scope

	// Q is the search box value — searched against the issue's stored
	// tsv_ru / tsv_en generated columns (title + description +
	// acceptance_criteria + design + notes; see migration 000006).
	// When Q looks like a full issue id (`prefix-N[.N…]`) we additionally
	// boost the row whose id matches it exactly so typing `demo-2.5`
	// jumps the right row to the top.
	Q string

	// Status is a single status filter ("open" | "in_progress" | ...).
	// Empty means "no filter" — same default behaviour as ListByUser
	// (caller sees every status including closed; the UI passes a
	// concrete status when it wants the open-only Inbox/board scope).
	Status string
	// Type is a single type filter ("bug" | "feature" | ...). Empty =
	// no filter.
	Type string
	// OriginGroup maps the wire-level origin filter to a set of
	// issues.source values, identical semantics to ListIssuesArgs.
	// Pointer so nil = no filter.
	OriginGroup *string
	// Source narrows by the exact issues.source value, validated at the
	// handler boundary (ValidateSource); intersects OriginGroup when both
	// are set. Pointer so nil = no filter.
	Source *string

	// AssigneeUserID resolves "assignee=me" without forcing the caller
	// to know the assignee's username. Mutually exclusive with Assignee.
	AssigneeUserID *uuid.UUID
	// Assignee is the free-form username equality filter (resolves to
	// `i.assignee = $1`). Mutually exclusive with AssigneeUserID.
	Assignee *string
	// CreatedBy filters on issues.created_by. Powers the cross-project
	// Outbox surface ("tasks I originated"); the handler restricts
	// wire values to "me" → caller.UserID.
	CreatedBy *uuid.UUID
	// CreatedByExclude is the symmetric inverse of CreatedBy. Powers the
	// "On me" cross-project lens: assignee=me AND created_by != me.
	CreatedByExclude *uuid.UUID
	// AcceptedAtNull, when non-nil and true, restricts the result to
	// `accepted_at IS NULL`.
	AcceptedAtNull *bool
	// AcceptedAtNotNull is the symmetric inverse — restricts to
	// `accepted_at IS NOT NULL`. Powers the "On me" lens prefix.
	AcceptedAtNotNull *bool

	// IsBlocked filters by the derived blocked-ness flag (sk-31). Nil
	// = no filter; same EXISTS predicate as the SELECT-list column.
	IsBlocked *bool

	// The filters below mirror ListIssuesArgs one for one (sk-807): the
	// same predicates, applied inside buildAllIssuesWhere, so the plain
	// path, the FTS path (exact-id boost included), the semantic rerank and
	// the COUNT all see them before LIMIT.
	//
	// Priorities is a set (priority = ANY); empty = no filter. 0 is a
	// priority like any other, never "not set".
	Priorities []int
	// Labels matches issues carrying at least one of them (any-of, exact
	// spelling); an issue with two of the labels is one row. Empty = no
	// filter.
	Labels []string
	// ParentID narrows to the children of that issue through the
	// parent-child edge. A child may live in another project of the
	// parent's space (sk-35); the caller's visibility still applies to the
	// child row, so a child in a project out of reach is not listed. Nil =
	// no filter.
	ParentID *string
	// Pinned filters on the pinned flag; nil = no filter (never "false").
	Pinned *bool

	// The filters of the synchronisation pass, as in ListIssuesArgs: the
	// time window (…Since inclusive, …Before exclusive), the ids, the
	// exact author. Applied in buildAllIssuesWhere, so the plain path, the
	// search path and the count see them alike.
	UpdatedSince, UpdatedBefore *time.Time
	CreatedSince, CreatedBefore *time.Time
	IDs                         []string
	CreatedByUser               *uuid.UUID

	// Cursor is the raw cursor: the search path's (Q set), and the plain
	// path's for the callers that pass it undecoded. CursorTime/CursorID
	// are the plain path's position already decoded by the caller;
	// exclusive with Cursor.
	Cursor     *string
	CursorTime *time.Time
	CursorID   *string
	Limit      int
	// SortBy is the row order — "updated" (default) | "created". Search
	// (Q != "") always orders by FTS score first, with the SortBy column
	// as tiebreaker so search results stay stable across pages.
	SortBy string
	// Order is the direction of the plain walk: "" or "desc" (default),
	// "asc" — the oldest first. A search (Q set) orders by relevance and
	// takes only the default.
	Order string

	// Embedder is the optional cosine-similarity embedder for the
	// semantic rerank layer. nil falls back to FTS-only. Available()
	// short-circuits when the embedder is up but Ollama is down.
	Embedder QueryEmbedder
}

// ListAllIssues runs the cross-project issues query. Visibility is the
// caller's project_members horizon (admin: all). Pagination is keyset
// on (updated_at DESC, id DESC) by default, or (score DESC, id DESC)
// when Q is non-empty.
//
// Two-phase when Q != "":
//
//  1. FTS layer over tsv_ru / tsv_en with ts_rank_cd scoring + alias-
//     style boost for exact id match, keyset-paged on (score, id).
//  2. Optional semantic layer — when the whole full-text match set is
//     thin (fewer than listAllFTSThinThreshold rows) and the embedder is
//     available on the first page, the walk is mixed: on every page the
//     rows only the semantic layer finds follow the full-text hits, by
//     cosine distance. Otherwise the walk is full text.
//
// The cursor carries the walk mode (search_cursor.go) and the exact
// position, so a walk keeps its mode whatever the embedder does later: a
// first page whose semantic layer fails falls back to a full-text walk,
// which continues as full text; a continued page of a mixed walk that
// cannot read the layer returns ErrSemanticSearchUnavailable. A cursor the
// walk cannot continue — malformed, from before the walk mode and in the
// semantic tier, or naming a mixed walk for a search whose full-text match
// set is not thin — returns ErrInvalidCursor.
//
// Total is exact: SELECT COUNT(*) with the same WHERE clause as the row
// query (sans cursor), plus the semantic rows of a mixed walk — the
// number of rows a walk over every page yields. Cheap on
// typical visibility horizons (5-50 projects, a few thousand issues) —
// revisit when datasets push past ~1M visible rows.
func (s *Store) ListAllIssues(ctx context.Context, args ListAllIssuesArgs) (*ListResult, error) {
	if args.Limit < 1 {
		args.Limit = ListIssuesDefaultLimit
	}
	if args.Limit > ListIssuesMaxLimit {
		args.Limit = ListIssuesMaxLimit
	}

	if args.Cursor != nil && *args.Cursor != "" && (args.CursorTime != nil || args.CursorID != nil) {
		return nil, errors.New("listing all issues: Cursor and CursorTime/CursorID are exclusive")
	}
	q := strings.TrimSpace(args.Q)
	if q != "" {
		if args.Order != "" && args.Order != OrderDesc {
			return nil, errors.New("listing all issues: a search orders by relevance only")
		}
		if args.CursorTime != nil || args.CursorID != nil {
			return nil, errors.New("listing all issues: a search continues by its raw cursor")
		}
		return s.listAllIssuesWithSearch(ctx, args, q)
	}
	return s.listAllIssuesPlain(ctx, args)
}

// listAllIssuesPlain is the no-query path: keyset-paginated by
// (sort column DESC, id DESC).
func (s *Store) listAllIssuesPlain(ctx context.Context, args ListAllIssuesArgs) (*ListResult, error) {
	h, hErr := s.horizon(ctx)
	if hErr != nil {
		return nil, hErr
	}
	scopeU, scopeV, shErr := args.Scope.Bind(ctx, s.pool)
	if shErr != nil {
		return nil, shErr
	}
	sh := readerHorizon{unrestricted: scopeU, visible: scopeV}
	sortColumn := "updated_at"
	if args.SortBy == "created" {
		sortColumn = "created_at"
	}

	whereClauses, whereParams := buildAllIssuesWhere(h, sh, args)
	rowParams := append([]any(nil), whereParams...)
	addRowParam := func(v any) string {
		rowParams = append(rowParams, v)
		return fmt.Sprintf("$%d", len(rowParams))
	}

	// Snapshot the where-without-cursor clauses for the COUNT query
	// before adding the cursor clause (count is unfiltered by cursor).
	countClauses := append([]string(nil), whereClauses...)
	countParams := append([]any(nil), whereParams...)

	dir := walkDirection(args.Order)
	var (
		cursorTime *time.Time
		cursorID   *string
	)
	if args.Cursor != nil && *args.Cursor != "" {
		t, idStr, err := DecodeCursor(*args.Cursor)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrInvalidCursor, err)
		}
		cursorTime, cursorID = &t, &idStr
	} else if args.CursorTime != nil && args.CursorID != nil {
		cursorTime, cursorID = args.CursorTime, args.CursorID
	}
	if cursorTime != nil {
		whereClauses = append(whereClauses, fmt.Sprintf(
			"(i.%s, i.id) %s (%s, %s)",
			sortColumn, dir.after, addRowParam(*cursorTime), addRowParam(*cursorID),
		))
	}

	limitPh := addRowParam(args.Limit + 1)

	callerPh := addRowParam(args.Caller)
	iAssignedExpr := fmt.Sprintf(
		"(i.created_by = %s AND ua.id IS NOT NULL AND ua.id <> %s)",
		callerPh, callerPh)

	// sk-291 — epic progress is scoped to the caller's horizon.
	epicUnrestricted, epicCaller := h.unrestricted, h.visible
	epicProgressCols := epicProgressProjection(addRowParam(epicUnrestricted), addRowParam(epicCaller), addRowParam(h.spaces))
	parentCol := parentIDForReader(h, addRowParam)

	// Admin caller with zero other filters produces an empty clauses
	// list; collapse to a constant-true predicate so the SQL stays
	// syntactically valid (`WHERE TRUE` rather than `WHERE  ORDER BY`).
	whereSQL := "TRUE"
	if len(whereClauses) > 0 {
		whereSQL = strings.Join(whereClauses, " AND ")
	}

	sql := fmt.Sprintf(`
SELECT i.id, i.project_id, `+parentCol+`, i.version, i.title,
       i.type, i.priority, i.status, i.pinned, i.assignee,
       i.created_by, uc.username, ua.id, `+issueSummaryPersonCols+`,
       i.created_at, i.updated_at, i.row_seq,
       `+rowComponentsLabelsCols+`,
       i.accepted_at, i.close_outcome,
       %s AS i_assigned,
       %s AS is_blocked,
       %s
  FROM issues i
  LEFT JOIN users uc ON uc.id = i.created_by
  `+assignee.LeftJoin("ua", "i")+`
 WHERE %s
 ORDER BY i.%s %s, i.id %s
 LIMIT %s`, iAssignedExpr, readerBlockedBinder(h, addRowParam)(), epicProgressCols,
		whereSQL, sortColumn, dir.sql, dir.sql, limitPh)

	items, err := s.queryIssueSummaries(ctx, sql, rowParams, args.Limit+1)
	if err != nil {
		return nil, err
	}

	hasMore := false
	if len(items) > args.Limit {
		hasMore = true
		items = items[:args.Limit]
	}

	var nextCursor *string
	if hasMore && len(items) > 0 {
		last := items[len(items)-1]
		t := last.UpdatedAt
		if sortColumn == "created_at" {
			t = last.CreatedAt
		}
		c := EncodeCursor(t, last.ID, args.SortBy, args.Order)
		nextCursor = &c
	}

	total, err := s.countAllIssues(ctx, countClauses, countParams)
	if err != nil {
		return nil, err
	}

	return &ListResult{Items: items, Total: total, NextCursor: nextCursor, HasMore: hasMore}, nil
}

// listAllIssuesWithSearch is the FTS+semantic path. Score expression
// matches the projects/list_search.go shape — ts_rank_cd over both
// language tsvectors plus an exact-id boost when Q looks like a full
// issue id.
func (s *Store) listAllIssuesWithSearch(ctx context.Context, args ListAllIssuesArgs, q string) (*ListResult, error) {
	h, hErr := s.horizon(ctx)
	if hErr != nil {
		return nil, hErr
	}
	scopeU, scopeV, shErr := args.Scope.Bind(ctx, s.pool)
	if shErr != nil {
		return nil, shErr
	}
	sh := readerHorizon{unrestricted: scopeU, visible: scopeV}
	whereClauses, whereParams := buildAllIssuesWhere(h, sh, args)
	baseClauses := append([]string(nil), whereClauses...)

	addWhereParam := func(v any) string {
		whereParams = append(whereParams, v)
		return fmt.Sprintf("$%d", len(whereParams))
	}

	// Match clause: row participates if either tsvector matches OR the
	// id is an exact match for the typed-out issue id. qLowerPh only
	// gets registered when exactIDMatch is true — an unreferenced
	// parameter would trigger "could not determine data type of
	// parameter" on the planner side.
	qPh := addWhereParam(q)
	qLower := strings.ToLower(q)
	exactIDMatch := issueIDLooseRe.MatchString(qLower)
	var qLowerPh string
	if exactIDMatch {
		qLowerPh = addWhereParam(qLower)
	}

	matchClauses := []string{
		fmt.Sprintf("i.tsv_ru @@ websearch_to_tsquery('russian', %s)", qPh),
		fmt.Sprintf("i.tsv_en @@ websearch_to_tsquery('english', %s)", qPh),
	}
	if exactIDMatch {
		matchClauses = append(matchClauses, fmt.Sprintf("LOWER(i.id) = %s", qLowerPh))
	}
	matchClause := "(" + strings.Join(matchClauses, " OR ") + ")"
	whereClauses = append(whereClauses, matchClause)

	// Score expression mirrors the projects list_search.go shape: sum
	// of both language ts_rank_cd values plus a fixed boost for an
	// exact id match. ts_rank_cd cannot range across a non-FTS row
	// (when Q doesn't match either tsvector but i.id == q does), so
	// the COALESCE keeps the score finite in that branch.
	scoreParts := []string{
		fmt.Sprintf("COALESCE(ts_rank_cd(i.tsv_ru, websearch_to_tsquery('russian', %s)), 0)", qPh),
		fmt.Sprintf("COALESCE(ts_rank_cd(i.tsv_en, websearch_to_tsquery('english', %s)), 0)", qPh),
	}
	if exactIDMatch {
		scoreParts = append(scoreParts, fmt.Sprintf(
			"CASE WHEN LOWER(i.id) = %s THEN 1.0 ELSE 0 END", qLowerPh,
		))
	}
	scoreExpr := "(" + strings.Join(scoreParts, " + ") + ")"

	var cur *searchCursor
	if args.Cursor != nil && *args.Cursor != "" {
		c, err := decodeSearchCursor(*args.Cursor)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrInvalidCursor, err)
		}
		cur = c
	}

	// The full-text total: the count of the whole match set, not of one
	// page. It decides whether the semantic layer takes part in a new walk.
	ftsTotal, err := s.countAllIssues(ctx, whereClauses, whereParams)
	if err != nil {
		return nil, err
	}
	semanticWanted := ftsTotal < listAllFTSThinThreshold && args.Embedder != nil

	// The walk mode. A new walk (no cursor) takes the semantic layer when
	// it is wanted and can be read, and falls back to full text when it
	// cannot. A continued walk keeps the mode of its cursor, whatever the
	// embedder does now: a full-text walk stays full text, a mixed walk
	// needs its semantic layer on every page. The cursor is not signed, so
	// the server decides whether its mode may be taken: a mixed walk only
	// for a thin full-text match set, as on a first page, and a cursor
	// naming it for any other search is refused (a mixed page costs an
	// embedder call and a vector scan). A cursor written before the mode
	// existed and positioned in the full-text tier (decodeSearchCursor
	// refuses one in the semantic tier) continues as a full-text walk,
	// whatever the embedder does now: its key alone does not tell which
	// walk it came from, and a full-text page needs no semantic layer.
	mode := searchModeFTS
	semanticRequired := false
	switch {
	case cur == nil:
		if semanticWanted && args.Embedder.Available() {
			mode = searchModeMixed
		}
	case cur.mode == searchModeMixed:
		if ftsTotal >= listAllFTSThinThreshold {
			return nil, fmt.Errorf("%w: a mixed walk for a search of %d full-text matches", ErrInvalidCursor, ftsTotal)
		}
		mode, semanticRequired = searchModeMixed, true
	}

	var semantic []scoredRow
	if mode == searchModeMixed {
		var semErr error
		switch {
		case args.Embedder == nil:
			semErr = errors.New("no embedder is configured")
		case !args.Embedder.Available():
			semErr = errors.New("the embedder is not available")
		default:
			semantic, semErr = s.semanticRerankAllIssues(ctx, args, q, baseClauses, whereParams, matchClause)
		}
		if semErr != nil {
			if semanticRequired {
				return nil, fmt.Errorf("%w: %w", ErrSemanticSearchUnavailable, semErr)
			}
			slog.WarnContext(ctx, "all-issues semantic rerank failed; FTS-only result returned",
				"queryLen", len(q), "error", semErr.Error())
			mode, semantic = searchModeFTS, nil
		}
	}

	// The full-text tier is paged by the database: keyset on (score, id)
	// after the cursor. A cursor in the semantic tier is past every
	// full-text row.
	var scored []scoredRow
	if cur == nil || !cur.pos.semantic {
		scored, err = s.searchFTSPage(ctx, h, args, whereClauses, whereParams, scoreExpr, cur)
		if err != nil {
			return nil, err
		}
	}

	total := ftsTotal
	if mode == searchModeMixed {
		total += len(semantic)
		if len(scored) <= args.Limit {
			for _, r := range semantic {
				if cur == nil || cur.pos.before(r.pos) {
					scored = append(scored, r)
				}
			}
		}
	}

	hasMore := false
	if len(scored) > args.Limit {
		hasMore = true
		scored = scored[:args.Limit]
	}

	items := make([]IssueSummary, len(scored))
	for i, r := range scored {
		items[i] = r.item
	}

	var nextCursor *string
	if hasMore && len(scored) > 0 {
		c := encodeSearchCursor(scored[len(scored)-1].pos, mode)
		nextCursor = &c
	}

	return &ListResult{Items: items, Total: total, NextCursor: nextCursor, HasMore: hasMore}, nil
}

// searchFTSPage reads at most args.Limit+1 full-text matches after cur (a
// position in the full-text tier, or nil), ordered by score descending,
// then id descending. The cursor compares the exact score it carries.
func (s *Store) searchFTSPage(
	ctx context.Context,
	h readerHorizon,
	args ListAllIssuesArgs,
	whereClauses []string,
	whereParams []any,
	scoreExpr string,
	cur *searchCursor,
) ([]scoredRow, error) {
	rowParams := append([]any(nil), whereParams...)
	addRowParam := func(v any) string {
		rowParams = append(rowParams, v)
		return fmt.Sprintf("$%d", len(rowParams))
	}

	var cursorClause string
	if cur != nil {
		scorePh := addRowParam(cur.pos.key)
		idPh := addRowParam(cur.pos.id)
		cursorClause = fmt.Sprintf(" AND (%[1]s < %[2]s OR (%[1]s = %[2]s AND i.id < %[3]s))",
			scoreExpr, scorePh, idPh,
		)
	}

	limitPh := addRowParam(args.Limit + 1)

	callerPh := addRowParam(args.Caller)
	iAssignedExpr := fmt.Sprintf(
		"(i.created_by = %s AND ua.id IS NOT NULL AND ua.id <> %s)",
		callerPh, callerPh)

	// sk-291 — epic progress is scoped to the caller's horizon.
	epicUnrestricted, epicCaller := h.unrestricted, h.visible
	epicProgressCols := epicProgressProjection(addRowParam(epicUnrestricted), addRowParam(epicCaller), addRowParam(h.spaces))
	parentCol := parentIDForReader(h, addRowParam)

	sql := fmt.Sprintf(`
SELECT i.id, i.project_id, `+parentCol+`, i.version, i.title,
       i.type, i.priority, i.status, i.pinned, i.assignee,
       i.created_by, uc.username, ua.id, `+issueSummaryPersonCols+`,
       i.created_at, i.updated_at, i.row_seq,
       `+rowComponentsLabelsCols+`,
       i.accepted_at, i.close_outcome,
       %[1]s AS i_assigned,
       %[6]s AS is_blocked,
       %[7]s,
       %[2]s AS score
  FROM issues i
  LEFT JOIN users uc ON uc.id = i.created_by
  `+assignee.LeftJoin("ua", "i")+`
 WHERE %[3]s%[4]s
 ORDER BY score DESC, i.id DESC
 LIMIT %[5]s`,
		iAssignedExpr, scoreExpr,
		strings.Join(whereClauses, " AND "),
		cursorClause, limitPh, readerBlockedBinder(h, addRowParam)(),
		epicProgressCols)

	rows, err := s.pool.Query(ctx, sql, rowParams...)
	if err != nil {
		return nil, fmt.Errorf("listing all issues with search: %w", err)
	}
	defer rows.Close()
	scored := make([]scoredRow, 0, args.Limit+1)
	for rows.Next() {
		var score float64
		item, err := scanIssueSummaryRow(rows, &score)
		if err != nil {
			return nil, fmt.Errorf("scanning all-issues row: %w", err)
		}
		scored = append(scored, scoredRow{item: item, pos: searchPos{key: score, id: item.ID}})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating list-all search rows: %w", err)
	}
	return scored, nil
}

// scoredRow is one row of the search path with its position in the walk
// order.
type scoredRow struct {
	item IssueSummary
	pos  searchPos
}

// errZeroQueryVector: the embedder returned a vector that is all zeros in
// half precision, whose cosine distance to every row is undefined (NaN).
var errZeroQueryVector = errors.New("zero query embedding vector")

// halfPrecisionZero reports whether x becomes zero in the halfvec the
// distance is computed in. The query is sent as float32 text and the
// database rounds each value to the nearest half-precision value, ties to
// even: the smallest non-zero one is 2^-24, so a magnitude up to half of
// it (2^-25, the tie included) becomes zero. A vector whose every value
// does would have a NaN distance to every row, and the NaN predicate of
// the query would drop the whole semantic tier without a word.
func halfPrecisionZero(x float32) bool {
	return math.Abs(float64(x)) <= 0x1p-25
}

// semanticRerankAllIssues embeds the query and runs an HNSW cosine
// scan against issues.embedding, filtered by the same visibility +
// status/type/origin clauses as the FTS layer (baseClauses; params are
// the parameters of the full-text query, matchClause among them). The
// match clause does not filter — semantic search exists to find rows the
// FTS layer missed — but marks the full-text matches among the K nearest
// rows, which are left out: the full-text tier lists them.
//
// Returns the rows of similarity (1 − cosine distance) at least
// listAllSemanticThreshold that are not full-text matches, each keyed by
// its exact distance, in the walk order (distance ascending, id
// descending) — the same order the top K is cut in.
func (s *Store) semanticRerankAllIssues(
	ctx context.Context,
	args ListAllIssuesArgs,
	q string,
	baseClauses []string,
	params []any,
	matchClause string,
) ([]scoredRow, error) {
	h, hErr := s.horizon(ctx)
	if hErr != nil {
		return nil, hErr
	}
	embedCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	vec, err := args.Embedder.EmbedSingle(embedCtx, q)
	if err != nil {
		return nil, err
	}
	if len(vec) == 0 {
		return nil, errors.New("empty embedding vector")
	}
	if !slices.ContainsFunc(vec, func(x float32) bool { return !halfPrecisionZero(x) }) {
		return nil, errZeroQueryVector
	}

	rowParams := append([]any(nil), params...)
	addRowParam := func(v any) string {
		rowParams = append(rowParams, v)
		return fmt.Sprintf("$%d", len(rowParams))
	}

	embedPh := addRowParam(pgvector.NewHalfVector(vec))
	thresholdPh := addRowParam(listAllSemanticThreshold)
	limitPh := addRowParam(listAllSemanticTopK)

	callerPh := addRowParam(args.Caller)
	iAssignedExpr := fmt.Sprintf(
		"(i.created_by = %s AND ua.id IS NOT NULL AND ua.id <> %s)",
		callerPh, callerPh)

	// sk-291 — epic progress is scoped to the caller's horizon.
	epicUnrestricted, epicCaller := h.unrestricted, h.visible
	epicProgressCols := epicProgressProjection(addRowParam(epicUnrestricted), addRowParam(epicCaller), addRowParam(h.spaces))
	parentCol := parentIDForReader(h, addRowParam)

	// A stored vector of zeros has no cosine distance: pgvector answers
	// NaN, which PostgreSQL sorts above every number and finds >= any
	// threshold, so the row would pass the similarity floor. It is left
	// out explicitly; the query vector is checked above.
	where := strings.Join(append(append([]string(nil), baseClauses...),
		"i.embedding IS NOT NULL",
		fmt.Sprintf("(i.embedding <=> %s::halfvec) <> 'NaN'::float8", embedPh)), " AND ")

	// The top K is cut in the walk order of the semantic tier — exact
	// distance ascending, then id descending byte by byte (COLLATE "C",
	// as searchPos.before compares) — and the distance itself is the key
	// the cursor carries, so the set every page reads is a prefix of the
	// order the pages walk, ties at the K-th distance included.
	sql := fmt.Sprintf(`
WITH semantic_hits AS (
    SELECT i.id, (i.embedding <=> %[1]s::halfvec) AS distance, %[8]s AS fts_hit
      FROM issues i
     WHERE %[5]s
     ORDER BY i.embedding <=> %[1]s::halfvec, i.id COLLATE "C" DESC
     LIMIT %[3]s
)
SELECT i.id, i.project_id, `+parentCol+`, i.version, i.title,
       i.type, i.priority, i.status, i.pinned, i.assignee,
       i.created_by, uc.username, ua.id, `+issueSummaryPersonCols+`,
       i.created_at, i.updated_at, i.row_seq,
       `+rowComponentsLabelsCols+`,
       i.accepted_at, i.close_outcome,
       %[4]s AS i_assigned,
       %[6]s AS is_blocked,
       %[7]s,
       sh.distance AS score
  FROM semantic_hits sh
  JOIN issues i ON i.id = sh.id
  LEFT JOIN users uc ON uc.id = i.created_by
  `+assignee.LeftJoin("ua", "i")+`
 WHERE (1 - sh.distance) >= %[2]s AND NOT sh.fts_hit
 ORDER BY sh.distance, i.id COLLATE "C" DESC`, embedPh, thresholdPh, limitPh, iAssignedExpr, where, readerBlockedBinder(h, addRowParam)(),
		epicProgressCols, matchClause)

	// The visibility filter is applied to the HNSW candidates: the index
	// scan must go on until it leaves enough rows (sk-674.3).
	tx, err := storage.BeginVectorScan(ctx, s.pool)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, sql, rowParams...)
	if err != nil {
		return nil, fmt.Errorf("semantic rerank all issues: %w", err)
	}
	defer rows.Close()
	out := make([]scoredRow, 0, listAllSemanticTopK)
	for rows.Next() {
		var distance float64
		item, err := scanIssueSummaryRow(rows, &distance)
		if err != nil {
			return nil, fmt.Errorf("scanning semantic rerank row: %w", err)
		}
		out = append(out, scoredRow{item: item, pos: searchPos{semantic: true, key: distance, id: item.ID}})
	}
	return out, rows.Err()
}

// buildAllIssuesWhere assembles the shared visibility + filter clauses
// for both the plain and search paths. Returns the WHERE-clause list and
// the parameter slice (positional, $1.. as accumulated). Cursor and
// match clauses are appended by callers.
// buildAllIssuesWhere — visibility is args.Scope's (sh, bound by the
// caller); the isBlocked filter reads the reader's horizon (h).
func buildAllIssuesWhere(h, sh readerHorizon, args ListAllIssuesArgs) ([]string, []any) {
	var (
		clauses []string
		params  []any
	)
	addParam := func(v any) string {
		params = append(params, v)
		return fmt.Sprintf("$%d", len(params))
	}

	clauses = append(clauses, authz.ProjectVisibleExpr("i", addParam(sh.unrestricted), addParam(sh.visible)))
	// sk-674.18 T032: the page filter `space=` — the issues of one space's
	// projects, the space taken from the issue's PROJECT (not its id
	// prefix); an unknown short id matches nothing.
	if args.Space != "" {
		clauses = append(clauses, fmt.Sprintf(
			"i.project_id IN (SELECT pj_s.id FROM projects pj_s JOIN spaces sp_s ON sp_s.id = pj_s.space_id WHERE sp_s.short_id = %s)",
			addParam(args.Space)))
	}

	if args.Status != "" {
		clauses = append(clauses, fmt.Sprintf("i.status = %s", addParam(args.Status)))
	}
	if args.Type != "" {
		clauses = append(clauses, fmt.Sprintf("i.type = %s", addParam(args.Type)))
	}
	if args.OriginGroup != nil {
		switch *args.OriginGroup {
		case OriginHumanDriven:
			clauses = append(clauses, fmt.Sprintf(
				"i.source = ANY(%s)",
				addParam(HumanDrivenSources)))
		case OriginAgentAutonomous:
			clauses = append(clauses, fmt.Sprintf(
				"i.source = %s",
				addParam(SourceAgentAutonomous)))
		case OriginAll:
			// no filter
		}
	}
	if args.Source != nil {
		clauses = append(clauses, fmt.Sprintf("i.source = %s", addParam(*args.Source)))
	}
	if args.AssigneeUserID != nil {
		clauses = append(clauses, assignee.MatchesCaller("i", addParam(*args.AssigneeUserID)))
	} else if args.Assignee != nil {
		clauses = append(clauses, fmt.Sprintf("LOWER(i.assignee) = LOWER(%s)", addParam(*args.Assignee)))
	}
	if args.CreatedBy != nil {
		// sk-34 — Delegated lens extension. See the matching branch in
		// store.go::ListIssues for the rationale + predicate. The
		// cross-project list mirrors the project-scoped path one-for-
		// one: when CallerUsername is populated, the OR-chain widens
		// to "created_by = me OR me ∈ previous_assignees AND ...";
		// otherwise we degrade to the strict pre-sk-34 predicate.
		callerPh := addParam(*args.CreatedBy)
		clauses = append(clauses, delegation.Predicate("i", callerPh, args.CallerUsername != ""))
	}
	if args.CreatedByExclude != nil {
		clauses = append(clauses, fmt.Sprintf("i.created_by <> %s", addParam(*args.CreatedByExclude)))
	}
	if args.AcceptedAtNull != nil && *args.AcceptedAtNull {
		clauses = append(clauses, "i.accepted_at IS NULL")
	}
	if args.AcceptedAtNotNull != nil && *args.AcceptedAtNotNull {
		clauses = append(clauses, "i.accepted_at IS NOT NULL")
	}
	if args.IsBlocked != nil {
		// sk-423: the reader's blocked-ness, the same fragment the row
		// projections render (each query binds its own copy of the horizon).
		blocked := readerBlockedBinder(h, addParam)()
		if *args.IsBlocked {
			clauses = append(clauses, blocked)
		} else {
			clauses = append(clauses, "NOT "+blocked)
		}
	}
	// sk-807: the predicates of ListIssues (store.go#ListIssues),
	// verbatim, so a filter means the same with and without a project.
	if len(args.Priorities) > 0 {
		clauses = append(clauses, fmt.Sprintf("i.priority = ANY(%s)", addParam(args.Priorities)))
	}
	if len(args.Labels) > 0 {
		clauses = append(clauses, fmt.Sprintf(`EXISTS (
    SELECT 1 FROM issue_labels il
     WHERE il.issue_id = i.id AND il.label = ANY(%s)
)`, addParam(args.Labels)))
	}
	if args.ParentID != nil {
		// Unlike the project mode, the parent must be visible too, in the
		// scope the rows are listed in, or a child listed under a hidden
		// parent would disclose the edge that the parent projection
		// (store.go#parentIDForReaderExpr) withholds. A hidden parent and a
		// missing one both list nothing.
		clauses = append(clauses, fmt.Sprintf(`EXISTS (
    SELECT 1 FROM dependencies d
      JOIN issues par ON par.id = d.to_id
     WHERE d.from_id = i.id AND d.to_id = %s AND d.type = 'parent-child'
       AND %s
)`, addParam(*args.ParentID),
			authz.ProjectVisibleExpr("par", addParam(sh.unrestricted), addParam(sh.visible))))
	}
	if args.Pinned != nil {
		clauses = append(clauses, fmt.Sprintf("i.pinned = %s", addParam(*args.Pinned)))
	}
	clauses = append(clauses, syncFilters{
		UpdatedSince: args.UpdatedSince, UpdatedBefore: args.UpdatedBefore,
		CreatedSince: args.CreatedSince, CreatedBefore: args.CreatedBefore,
		IDs: args.IDs, CreatedByUser: args.CreatedByUser,
	}.clauses(addParam)...)

	return clauses, params
}

// rowScanner is the single method scanIssueSummaryRow needs from
// pgx.Rows — declared consumer-side so the helper stays testable without
// a live pool.
type rowScanner interface {
	Scan(dest ...any) error
}

// scanIssueSummaryRow scans one row of the shared all-issues projection
// (the column list is identical across the plain, FTS-search and
// semantic-rerank paths) and applies the nullable→field mapping every
// caller repeated verbatim. Keeping the 24-column order in ONE place is
// the point: a projection change that misses a scan site fails at
// runtime, not at compile time.
//
// sk-489 T005 widened it from 21 to 23: `close_outcome` on the row and the
// fourth progress leg `epic_no_work`. Three query builders share this
// scanner, so the count is stated once and the three of them cannot drift.
// (Recounted after review: the doc block said "22 at 20 -> 22", while
// the `dest` literal carried 21 elements before the change and 23 after. The delta was right, both
// absolute numbers were one too low, and the skew was inherited.)
//
// score is nil for the plain path (no score column) and non-nil for the
// search / rerank paths, which append a trailing score to the same
// projection; when non-nil it is filled from that column. The error is
// returned unwrapped so each caller keeps its own context message.
//
// sk-622.21 T026 widened it from 23 to 24: `row_seq` (the row freshness
// order, K16) right after `updated_at`. The column is NOT NULL since
// migration 000064, so it scans straight into IssueSummary.RowSeq.
//
// sk-622.21 R26 item 2 widened it from 24 to 26: `component_ids` and `labels`
// (rowComponentsLabelsCols) right after `row_seq`, so a row's labels and
// components come from the same statement — the same snapshot — as its
// rowSeq.
func scanIssueSummaryRow(rows rowScanner, score *float64) (IssueSummary, error) {
	var (
		item              IssueSummary
		parentID          *string
		assignee          *string
		createdByUsername *string
		assigneeUserID    *uuid.UUID
		acceptedAt        *time.Time
		closeOutcome      *string
		iAssigned         bool
		isBlocked         bool
		epicTotal         *int
		epicClosed        *int
		epicUnavailable   *int
		epicNoWork        *int
	)
	dest := []any{
		&item.ID, &item.ProjectID, &parentID, &item.Version, &item.Title,
		&item.Type, &item.Priority, &item.Status, &item.Pinned, &assignee,
		&item.CreatedBy, &createdByUsername, &assigneeUserID, &item.AssigneeStatus, &item.CreatedByStatus, &item.SpaceID,
		&item.CreatedAt, &item.UpdatedAt, &item.RowSeq,
		&item.ComponentIDs, &item.Labels,
		&acceptedAt, &closeOutcome,
		&iAssigned,
		&isBlocked,
		&epicTotal, &epicClosed, &epicUnavailable, &epicNoWork,
	}
	if score != nil {
		dest = append(dest, score)
	}
	if err := rows.Scan(dest...); err != nil {
		return IssueSummary{}, err
	}
	item.ParentID = parentID
	item.Assignee = assignee
	item.CreatedByUsername = createdByUsername
	item.AssigneeUserID = assigneeUserID
	item.AcceptedAt = acceptedAt
	item.CloseOutcome = closeOutcome
	item.IAssigned = iAssigned
	item.IsBlocked = isBlocked
	item.EpicProgress = epicProgressFrom(epicTotal, epicClosed, epicUnavailable, epicNoWork)
	normalizeComponentsLabels(&item.ComponentIDs, &item.Labels)
	return item, nil
}

// queryIssueSummaries runs the SQL projected by listAllIssuesPlain (no
// score column) and returns IssueSummary rows. Same scan shape as the
// other list paths. capacity is the expected max row count (typically Limit+1).
func (s *Store) queryIssueSummaries(ctx context.Context, sql string, params []any, capacity int) ([]IssueSummary, error) {
	rows, err := s.pool.Query(ctx, sql, params...)
	if err != nil {
		return nil, fmt.Errorf("listing all issues: %w", err)
	}
	defer rows.Close()
	items := make([]IssueSummary, 0, capacity)
	for rows.Next() {
		item, err := scanIssueSummaryRow(rows, nil)
		if err != nil {
			return nil, fmt.Errorf("scanning all-issues row: %w", err)
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

// countAllIssues runs `SELECT count(*) FROM issues i ...` against the
// same WHERE clauses as the row query (sans cursor).
//
// No clause names the users join (the assignee=me filter is
// assignee.MatchesCaller on the issue row), so the count joins nothing: the
// row query's assignee join brings at most one user per issue (package
// assignee) and so never changes the number of issues. Joining it here was
// the cost (sk-674.18 EXPLAIN gate, sk-712): the admin's unfiltered
// COUNT became markedly slower on the baseline corpus.
func (s *Store) countAllIssues(ctx context.Context, clauses []string, params []any) (int, error) {
	where := ""
	if len(clauses) > 0 {
		where = "WHERE " + strings.Join(clauses, " AND ")
	}
	sql := "SELECT COUNT(*) FROM issues i " + where
	var n int
	if err := s.pool.QueryRow(ctx, sql, params...).Scan(&n); err != nil {
		return 0, fmt.Errorf("counting all issues: %w", err)
	}
	return n, nil
}

// scoreToCursorTime / scoreFromCursorTime pack a float64 search score
// into a time.Time so the existing EncodeCursor / DecodeCursor pair
// keeps working without a schema change. Mirrors the helper in
// internal/projects/list_search.go. It is the legacy key of a search
// cursor (searchPos.legacyKey), rounded to 1e-9: a key may be negative (a
// semantic row), and a time before the epoch carries it. The key is
// clamped to ±maxCursorScore.
func scoreToCursorTime(score float64) time.Time {
	score = max(min(score, maxCursorScore), -maxCursorScore)
	return time.Unix(0, int64(score*1e9)).UTC()
}

// maxCursorScore bounds the legacy key a search cursor carries: no search
// cursor holds a time further than this many seconds from the epoch.
const maxCursorScore = 1e6

func scoreFromCursorTime(t time.Time) float64 {
	return float64(t.UnixNano()) / 1e9
}

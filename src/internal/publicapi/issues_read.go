package publicapi

// issues_read.go — the reads of issues of the public API (spec sk-878.3.1,
// "API surface"): listIssues, listReadyIssues, getIssue, listIssueEvents,
// listDependencies, listComments, getIssueMovePlan and search. Each reads
// through the store methods the MCP tool of the same name reads through,
// with the same visibility: an issue whose project is out of the key's
// scope answers exactly as a missing one (INV-2), and an edge to such an
// issue is redacted, as for a project the owner does not see (US-3).

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"skein-api/internal/accounts"
	"skein-api/internal/authz"
	"skein-api/internal/dependencies"
	"skein-api/internal/errcode"
	"skein-api/internal/issues"
	"skein-api/internal/mcp/tools"
	"skein-api/internal/projects"
	"skein-api/internal/search"
	"skein-api/internal/users"
)

// The operationIds of the issue reads.
const (
	OperationListIssues       = "listIssues"
	OperationListReadyIssues  = "listReadyIssues"
	OperationGetIssue         = "getIssue"
	OperationListIssueEvents  = "listIssueEvents"
	OperationListDependencies = "listDependencies"
	OperationListComments     = "listComments"
	OperationGetIssueMovePlan = "getIssueMovePlan"
	OperationSearch           = "search"

	// OperationCreateIssue and OperationCloseIssue are the operations a move
	// plan prepares.
	OperationCreateIssue = "createIssue"
	OperationCloseIssue  = "closeIssue"
)

// The ranges of limit= of the issue lists.
var (
	issueListLimit = Limit{Min: 1, Max: issues.ListIssuesMaxLimit, Default: tools.ListLimitDefault}
	readyLimit     = Limit{Min: 1, Max: 100, Default: 25}
	eventListLimit = Limit{Min: 1, Max: 100, Default: 20}
	commentLimit   = Limit{Min: 1, Max: 100, Default: 50}
	searchLimit    = Limit{Min: 1, Max: search.MaxPageLimit, Default: tools.SearchLimitDefault}
	// searchQueryMaxLength is the most characters (code points) of a
	// search query.
	searchQueryMaxLength = 500
)

// issuesAPI serves the issue resources.
type issuesAPI struct {
	pool     *pgxpool.Pool
	issues   *issues.Store
	deps     *dependencies.Store
	projects *projects.Store
	search   *search.Service
	users    *users.Store
	embedder issues.QueryEmbedder
}

// writeIssueNotFound answers an issue that does not exist or is out of
// reach, named by the path or referenced by the request.
func writeIssueNotFound(w http.ResponseWriter, origin Origin, id string) {
	writeCode(w, errcode.IssueNotFound, origin, "issue does not exist or is not visible", map[string]any{"issueId": id})
}

// pathIssueID is the {issue} of the path: a hierarchical id. A value that is
// not one names no issue — 404.
func pathIssueID(w http.ResponseWriter, r *http.Request) (string, bool) {
	id := strings.TrimSpace(chi.URLParam(r, "issue"))
	if id == "" || !strings.Contains(id, "-") {
		writeIssueNotFound(w, OriginPath, id)
		return "", false
	}
	return id, true
}

// visibleIssue reads the issue of the path and checks that its project is
// visible to the caller within the key's scope — the gate of skein_show. A
// missing issue and one out of reach are the same 404.
func (a *issuesAPI) visibleIssue(w http.ResponseWriter, r *http.Request) (*issues.IssueDetail, bool) {
	id, ok := pathIssueID(w, r)
	if !ok {
		return nil, false
	}
	issue, err := a.issues.GetIssue(r.Context(), id)
	if errors.Is(err, issues.ErrNotFound) {
		writeIssueNotFound(w, OriginPath, id)
		return nil, false
	}
	if err != nil {
		WriteInternalError(w, r, "reading an issue", err)
		return nil, false
	}
	_, err = projects.EnsureProjectVisible(r.Context(), a.pool, issue.ProjectID, callerOf(r))
	if errors.Is(err, projects.ErrProjectNotVisible) {
		writeIssueNotFound(w, OriginPath, id)
		return nil, false
	}
	if err != nil {
		WriteInternalError(w, r, "checking an issue's visibility", err)
		return nil, false
	}
	return issue, true
}

// referencedProject resolves a project named by a query parameter, as the
// MCP tools resolve a project argument: UUID, prefix, alias, name or a
// confident fuzzy match among the projects within reach. The refusals are
// the MCP tools' codes from the origin of a reference (422).
func (a *issuesAPI) referencedProject(w http.ResponseWriter, r *http.Request, handle string) (uuid.UUID, bool) {
	id, err := tools.ResolveProjectHandle(r.Context(), a.pool, a.projects, handle, callerOf(r))
	if err == nil {
		return id, true
	}
	var val *tools.ValidationProjectError
	var ambig *tools.AmbiguousProjectError
	var missing *tools.ProjectNotFoundError
	switch {
	case errors.As(err, &val):
		writeCode(w, errcode.ValidationError, OriginParse, val.Message, map[string]any{"field": val.Field})
	case errors.As(err, &ambig):
		writeCode(w, errcode.AmbiguousProject, OriginDomain, "project handle matched multiple projects — pick one and re-call",
			map[string]any{"q": ambig.Query, "candidates": ambig.Candidates})
	case errors.As(err, &missing):
		writeCode(w, errcode.ProjectNotFound, OriginBody, "project does not exist or is not visible", map[string]any{"q": missing.Query})
	default:
		WriteInternalError(w, r, "resolving a project handle", err)
	}
	return uuid.Nil, false
}

// query is the parsed query of a request: one value per parameter.
type query struct {
	w   http.ResponseWriter
	r   *http.Request
	bad bool
}

// one returns the single value of name; false when absent. A repeated
// parameter is refused (400).
func (q *query) one(name string) (string, bool) {
	v, ok := q.oneRaw(name)
	return strings.TrimSpace(v), ok
}

// oneRaw is one without the trimming: for a parameter whose own rule
// refuses white space (ids), which trimming would hide.
func (q *query) oneRaw(name string) (string, bool) {
	vals, ok := q.r.URL.Query()[name]
	if !ok || q.bad {
		return "", false
	}
	if len(vals) != 1 {
		q.fail(name + " must be given once")
		return "", false
	}
	return vals[0], true
}

// list returns the comma-separated values of name.
func (q *query) list(name string) []string {
	v, ok := q.one(name)
	if !ok || v == "" {
		return nil
	}
	var out []string
	for _, s := range strings.Split(v, ",") {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// fail answers 400 validation_error once.
func (q *query) fail(detail string) {
	if !q.bad {
		q.bad = true
		WriteProblem(q.w, Problem{Code: errcode.ValidationError, Origin: OriginParse, Detail: detail})
	}
}

// failField answers 400 validation_error once, naming the parameter in
// field.
func (q *query) failField(name, detail string) {
	if !q.bad {
		q.bad = true
		WriteProblem(q.w, Problem{Code: errcode.ValidationError, Origin: OriginParse, Detail: detail,
			Extensions: map[string]any{"field": name}})
	}
}

// choice checks v against the allowed values.
func (q *query) choice(name, v string, allowed ...string) bool {
	for _, a := range allowed {
		if v == a {
			return true
		}
	}
	q.fail(name + " must be one of " + strings.Join(allowed, ", "))
	return false
}

// listIssuesArgs are the filters of listIssues shared by its two modes.
type listIssuesFilters struct {
	assignee         *string
	assigneeMe       bool
	createdBy        *uuid.UUID
	createdByExclude *uuid.UUID
	acceptedNull     *bool
	acceptedNotNull  *bool
	origin           string
	isBlocked        *bool
	sortBy           string
	limit            int
	cursor           string
	cursorTime       time.Time
	cursorID         string
	// search: the request lists by q (without project); its cursor is a
	// search cursor, passed raw.
	search bool
	// order is the direction of the walk, "" — the default desc.
	order string
	// The time window, each bound already rounded up to the microsecond.
	updatedSince, updatedBefore *time.Time
	createdSince, createdBefore *time.Time
	// ids are the named issue ids, lowered, each once; nil — no filter.
	ids []string
	// authorName is the username of createdBy=<name>, lowered; resolved
	// once the request has passed every check (resolveAuthor).
	authorName        string
	statuses          []string
	priorities        []int
	parentID          *string
	pinned            *bool
	source            *string
	labels            []string
	projectOnlyFilter []string
}

// listIssues lists issues of one project or of every project within reach.
//
// @Summary List issues
// @Description Returns a page of issues — the same list as the MCP tool skein_list, in its two modes:
// @Description - with project (a UUID, prefix, alias or name of a project within reach): the issues of that project, newest change first, with the filters statuses, priority, assignee, createdBy, acceptedAt, origin, parentId, pinned, source, text, labels, isBlocked;
// @Description - without project: the issues of every project the key's owner sees within the key's scope, with q (search over the title, the description, the acceptance criteria, the design and the notes, ordered by relevance — see below), space, one status, type, priority, assignee, createdBy, acceptedAt, origin, parentId (children in any project within reach, including other projects of the parent's space), pinned, source, labels, isBlocked.
// @Description Search with q: full-text matches come first, ordered by their score (an id-shaped q puts that issue first). When the instance has an embedder and the whole full-text match set has fewer than 20 issues on the first page, the issues the meaning of q finds (up to 20 nearest, similarity at least 0.6) that are not full-text matches follow them, by distance, on every page of the walk; the cursor carries that choice. If that semantic layer cannot be read on the first page, the walk holds the full-text matches only, on every page; a continued page of a walk that includes it is refused with 503 semantic_search_unavailable (retryable) rather than answered without it. A search cursor of an earlier version (it does not carry the walk) in the full-text matches continues them as a full-text walk and never needs the semantic layer.
// @Description A filter of the other mode is refused, never ignored: q, space and type with project; text without project (its refusal names it in field and points to q). Each item is the issue's summary: its fields, labels, components, assignee, its lock holder and whether it is blocked — counted over the blockers the caller sees and the hidden ones of his spaces, as everywhere (US-3). Keyset paging: pass nextCursor back as cursor while hasMore is true. Read-only.
// @Description Synchronising a copy of the list (see docs/public-api.md, "Listing issues for synchronisation"): updatedSince and createdSince are inclusive bounds, updatedBefore and createdBefore exclusive (RFC 3339; a bound is rounded up to the microsecond the server keeps, and Since must be before Before as sent); they apply in every mode, and with q they narrow the search, which stays ordered by relevance. order=asc walks the oldest first by sortBy, ties broken by id; it does not apply with q. ids names up to 100 full issue ids (repeats count once; an id that does not exist or is out of reach is simply absent); it does not apply with q. createdBy takes me, not-me or a username (case-insensitive): the issues that user created; an unknown username gives an empty list. me and not-me are reserved, so a user named not-me is not selected by name.
// @Description A cursor carries the sortBy and order it was issued for: a cursor of another pair is refused (400). A cursor issued before this was recorded is accepted with the default order desc and refused with order=asc. A search cursor (q) keeps its own rules; with q, a cursor of a walk without q is refused (400) when it carries its pair, or, issued before the pair, when its time is beyond the scores a search cursor of that form carried (see docs/public-api.md).
// @Description The cycle that keeps a copy of a set of issues up to date — the bound of a pass, the overlap window, the replacement rule by rowSeq, the fields a pass does not track and the full reconciliation that finds disappearances — is in docs/public-api.md, "Synchronising issues".
// @Tags Issues
// @Produce json
// @Security SkeinApiKey[read]
// @Param project query string false "Project handle: UUID, prefix, alias or name. Omitted: every project within reach"
// @Param q query string false "Full-text query (without project only)"
// @Param space query string false "Short id of a space (without project only)"
// @Param type query string false "Issue type (without project only)"
// @Param statuses query string false "Comma-separated statuses: open, in_progress, deferred, closed, standing; at most one without project"
// @Param priority query int false "Exact priority 0..4"
// @Param assignee query string false "Assignee username, or me"
// @Param createdBy query string false "me, not-me or a username (case-insensitive): the issues that user created; an unknown username gives an empty list"
// @Param acceptedAt query string false "null or not-null"
// @Param origin query string false "human-driven, agent-autonomous or all"
// @Param parentId query string false "Exact parent id: the children of that issue"
// @Param pinned query bool false "The pinned flag"
// @Param source query string false "Exact source: human, agent_directed, agent_autonomous or api; intersects origin"
// @Param text query string false "Title substring (with project only; without project use q)"
// @Param labels query string false "Comma-separated labels, any of them (exact spelling)"
// @Param isBlocked query string false "true or false"
// @Param sortBy query string false "updated (default) or created"
// @Param limit query int false "Page size, 1..500 (default 25); a value outside the range is refused, never clamped" minimum(1) maximum(500) default(25)
// @Param order query string false "asc or desc (default): the direction of the walk by sortBy, ties broken by id; asc does not apply with q" Enums(asc, desc) default(desc)
// @Param updatedSince query string false "Issues updated at or after this moment (RFC 3339, inclusive)" format(date-time)
// @Param updatedBefore query string false "Issues updated before this moment (RFC 3339, exclusive); later than updatedSince" format(date-time)
// @Param createdSince query string false "Issues created at or after this moment (RFC 3339, inclusive)" format(date-time)
// @Param createdBefore query string false "Issues created before this moment (RFC 3339, exclusive); later than createdSince" format(date-time)
// @Param ids query []string false "Comma-separated full issue ids, 1..100; not with q" collectionFormat(csv) extensions(x-max-items=100,x-explode=false)
// @Param cursor query string false "The nextCursor of the previous page"
// @Param fields query string false "Comma-separated fields of each item to return (plus id)"
// @Success 200 {object} List[issues.IssueSummary] "A page of issues"
// @Failure 400 {object} ProblemDocument "Unknown or repeated parameter, a value outside its set, a filter of the other mode, limit out of range, a bound that is not RFC 3339 or a Since not before its Before (field names the parameter), more than 100 ids or one that is not a full issue id (field ids), order=asc or ids with q, a createdBy that is not me, not-me or a username, or me or not-me in another case (field createdBy), a cursor of another sortBy or order, a cursor issued before the pair was recorded with order=asc, a cursor of a walk without q sent with q, a foreign cursor or one the walk cannot continue — malformed or tampered, a search cursor of an earlier version in the semantic rows, a mixed walk for a search of 20 or more full-text matches; restart from the first page (code validation_error)"
// @Failure 401 {object} ProblemDocument "No key, or the key is invalid, expired or revoked (code unauthenticated)"
// @Failure 403 {object} ProblemDocument "The key lacks the read right (code insufficient_scope)"
// @Failure 422 {object} ProblemDocument "The project of the filter is not within reach (code project_not_found) or ambiguous (code ambiguous_project)"
// @Failure 429 {object} ProblemDocument "Rate limited (code rate_limited, Retry-After)"
// @Failure 500 {object} ProblemDocument "Internal error (code internal_error)"
// @Failure 503 {object} ProblemDocument "The database is unavailable (code database_unavailable); a continued page of a search with q whose first page included the semantic layer, which could not be read now (code semantic_search_unavailable, retryable)"
// @Router /api/v1/issues [get]
// @ID listIssues
func (a *issuesAPI) listIssues(w http.ResponseWriter, r *http.Request) {
	if !CheckQuery(w, r, listIssuesParams...) {
		return
	}
	req, ok := a.parseIssueList(w, r, true)
	if !ok {
		return
	}
	if req.noAuthor {
		writeEmptyIssueList(w, r)
		return
	}
	ctx := r.Context()
	var res *issues.ListResult
	var err error
	if req.inProject {
		res, err = a.issues.ListIssues(ctx, req.project)
	} else {
		res, err = a.issues.ListAllIssues(ctx, req.all)
	}
	if errors.Is(err, issues.ErrInvalidCursor) {
		WriteParseError(w, ErrBadCursor)
		return
	}
	if errors.Is(err, issues.ErrSemanticSearchUnavailable) {
		slog.WarnContext(ctx, "public API: listing issues: semantic layer unavailable on a continued page",
			"error", err.Error())
		writeCode(w, errcode.SemanticSearchUnavailable, OriginDomain,
			"the semantic layer of this search is unavailable; repeat the same request later", nil)
		return
	}
	if err != nil {
		WriteInternalError(w, r, "listing issues", err)
		return
	}
	items := res.Items
	if items == nil {
		items = []issues.IssueSummary{}
	}
	WriteJSON(w, r, http.StatusOK, List[issues.IssueSummary]{Items: items, NextCursor: res.NextCursor, HasMore: res.HasMore})
}

// listIssuesParams are the query parameters of listIssues (fields aside,
// which CheckQuery lets through on every read).
var listIssuesParams = []string{"project", "q", "space", "type", "statuses", "priority", "assignee", "createdBy",
	"acceptedAt", "origin", "parentId", "pinned", "source", "text", "labels", "isBlocked", "sortBy", "limit", "cursor",
	"order", "ids", "updatedSince", "updatedBefore", "createdSince", "createdBefore"}

// issueListRequest is a request of the issue list, read and checked: the
// arguments of the mode it is in, or noAuthor when createdBy names a user
// no one is (the answer is then empty, after every refusal).
type issueListRequest struct {
	inProject bool
	project   issues.ListIssuesArgs
	all       issues.ListAllIssuesArgs
	noAuthor  bool
}

// parseIssueList reads the query of the issue list in the order of its
// refusals: the filters, the mode's own filters, the project of the
// filter, then the author. It answers the refusal itself and returns
// false. listIssues and countIssues share it, so both refuse alike.
// takesQ says whether the operation takes the search q (listIssues does,
// countIssues does not): the refusal of a title fragment without project
// points to q only where q is accepted.
func (a *issuesAPI) parseIssueList(w http.ResponseWriter, r *http.Request, takesQ bool) (issueListRequest, bool) {
	var req issueListRequest
	q := &query{w: w, r: r}
	f, ok := a.listFilters(q)
	if !ok {
		return req, false
	}
	ctx := r.Context()
	callerID := callerOf(r)
	handle, inProject := q.one("project")
	if q.bad {
		return req, false
	}
	req.inProject = inProject
	if inProject {
		for _, name := range []string{"q", "space", "type"} {
			if _, sent := r.URL.Query()[name]; sent {
				q.fail(name + " applies only without project")
				return req, false
			}
		}
		args, ok := a.projectListArgs(q, f)
		if !ok {
			return req, false
		}
		projectID, ok := a.referencedProject(w, r, handle)
		if !ok {
			return req, false
		}
		args.ProjectID = projectID
		req.project = args
	} else {
		for _, name := range f.projectOnlyFilter {
			if takesQ {
				q.failField(name, name+" applies only with project (a title fragment); without project use q, "+
					"the full-text search over the title, the description, the acceptance criteria, "+
					"the design and the notes, ordered by relevance")
			} else {
				q.failField(name, name+" applies only with project (a title fragment): add project to count "+
					"by a title fragment; a search has no count")
			}
			return req, false
		}
		args := issues.ListAllIssuesArgs{Caller: callerID, Scope: authz.FromContext(ctx), Embedder: a.embedder}
		args.Space, _ = q.one("space")
		args.Q, _ = q.one("q")
		if t, sent := q.one("type"); sent && t != "" {
			canon, verr := issues.ValidateType(t)
			if verr != nil {
				q.fail(verr.Error())
				return req, false
			}
			args.Type = canon
		}
		if len(f.statuses) > 1 {
			q.fail("without project, statuses takes a single status")
			return req, false
		} else if len(f.statuses) == 1 {
			args.Status = f.statuses[0]
		}
		if f.origin != "" {
			o := f.origin
			args.OriginGroup = &o
		}
		if f.assigneeMe {
			id := callerID
			args.AssigneeUserID = &id
		} else {
			args.Assignee = f.assignee
		}
		args.CreatedBy, args.CreatedByExclude = f.createdBy, f.createdByExclude
		args.AcceptedAtNull, args.AcceptedAtNotNull = f.acceptedNull, f.acceptedNotNull
		args.IsBlocked, args.SortBy, args.Limit = f.isBlocked, f.sortBy, f.limit
		args.Priorities, args.ParentID, args.Pinned = f.priorities, f.parentID, f.pinned
		args.Source, args.Labels = f.source, f.labels
		args.Order, args.IDs = f.order, f.ids
		args.UpdatedSince, args.UpdatedBefore = f.updatedSince, f.updatedBefore
		args.CreatedSince, args.CreatedBefore = f.createdSince, f.createdBefore
		if f.search {
			// A search orders by relevance and names no ids.
			if f.order == issues.OrderAsc {
				q.failField("order", "order=asc does not apply with q: a search is ordered by relevance")
				return req, false
			}
			if f.ids != nil {
				q.failField("ids", "ids does not apply with q")
				return req, false
			}
		}
		if f.cursor != "" {
			if f.search {
				c := f.cursor
				args.Cursor = &c
			} else {
				t, id := f.cursorTime, f.cursorID
				args.CursorTime, args.CursorID = &t, &id
			}
		}
		if q.bad {
			return req, false
		}
		req.all = args
	}
	author, known, err := a.resolveAuthor(ctx, f)
	if err != nil {
		WriteInternalError(w, r, "listing issues: resolving the author", err)
		return req, false
	}
	req.noAuthor = !known
	req.project.CreatedByUser, req.all.CreatedByUser = author, author
	return req, true
}

// writeEmptyIssueList answers listIssues with an empty page: the filter
// names an author no user is.
func writeEmptyIssueList(w http.ResponseWriter, r *http.Request) {
	WriteJSON(w, r, http.StatusOK, List[issues.IssueSummary]{Items: []issues.IssueSummary{}})
}

// listFilters reads the filters of both modes of listIssues, as skein_list
// reads them.
func (a *issuesAPI) listFilters(q *query) (listIssuesFilters, bool) {
	var f listIssuesFilters
	callerID := callerOf(q.r)
	for _, s := range q.list("statuses") {
		v, err := issues.ValidateStatus(s)
		if err != nil {
			q.fail(err.Error())
			return f, false
		}
		f.statuses = append(f.statuses, v)
	}
	if v, ok := q.one("assignee"); ok && v != "" {
		if v == "me" {
			f.assigneeMe = true
		} else {
			f.assignee = &v
		}
	}
	if v, ok := q.one("createdBy"); ok {
		// me and not-me are reserved selectors: they win over a user of
		// that name (me cannot be a username at all).
		switch name := strings.ToLower(v); {
		case v == "me":
			id := callerID
			f.createdBy = &id
		case v == "not-me":
			id := callerID
			f.createdByExclude = &id
		case name == "me" || name == "not-me":
			// The reserved selectors are written in lower case only:
			// another spelling is neither the selector nor a username.
			q.failField("createdBy", "createdBy must be me or not-me in lower case, or a username")
			return f, false
		case accounts.UsernameRegex.MatchString(name):
			f.authorName = name
		default:
			q.failField("createdBy", "createdBy must be me, not-me or a username")
			return f, false
		}
	}
	if v, ok := q.one("acceptedAt"); ok && q.choice("acceptedAt", v, "null", "not-null") {
		t := true
		if v == "null" {
			f.acceptedNull = &t
		} else {
			f.acceptedNotNull = &t
		}
	}
	if v, ok := q.one("origin"); ok && q.choice("origin", v, issues.OriginHumanDriven, issues.OriginAgentAutonomous, issues.OriginAll) {
		f.origin = v
	}
	if v, ok := q.one("isBlocked"); ok && q.choice("isBlocked", v, "true", "false") {
		b := v == "true"
		f.isBlocked = &b
	}
	if v, ok := q.one("sortBy"); ok && q.choice("sortBy", v, "updated", "created") {
		f.sortBy = v
	}
	// sk-807: priority, parentId, pinned, source and labels filter both
	// modes alike; only text (a title fragment) is the project mode's —
	// without project the full-text search is q.
	// An empty priority or pinned is no filter, as an empty source,
	// parentId or labels is.
	if v, ok := q.one("priority"); ok && v != "" {
		p, err := strconv.Atoi(v)
		if err != nil || issues.ValidatePriority(p) != nil {
			q.fail("priority must be an integer in [0, 4]")
			return f, false
		}
		f.priorities = []int{p}
	}
	if v, ok := q.one("parentId"); ok && v != "" {
		if !strings.Contains(v, "-") {
			q.fail(`parentId must be a full hierarchical id like "demo-42"`)
			return f, false
		}
		f.parentID = &v
	}
	if v, ok := q.one("pinned"); ok && v != "" && q.choice("pinned", v, "true", "false") {
		b := v == "true"
		f.pinned = &b
	}
	if v, ok := q.one("source"); ok && v != "" {
		canon, err := issues.ValidateSource(v)
		if err != nil {
			q.fail(err.Error())
			return f, false
		}
		f.source = &canon
	}
	for _, l := range q.list("labels") {
		canon, err := issues.ValidateLabel(l)
		if err != nil {
			q.fail("labels: " + err.Error())
			return f, false
		}
		f.labels = append(f.labels, canon)
	}
	if v, ok := q.one("text"); ok && v != "" {
		f.projectOnlyFilter = append(f.projectOnlyFilter, "text")
	}
	limit, err := ParseLimit(q.r, issueListLimit)
	if err != nil {
		q.fail(err.Error())
		return f, false
	}
	f.limit = limit
	if v, ok := q.one("order"); ok && q.choice("order", v, issues.OrderAsc, issues.OrderDesc) {
		f.order = v
	}
	if !q.window(&f) || !q.ids(&f) {
		return f, false
	}
	f.search = strings.TrimSpace(q.r.URL.Query().Get("q")) != ""
	if c, ok := q.one("cursor"); ok && c != "" {
		// One reading of the cursor for both modes. A search cursor goes
		// on raw and carries no sort pair; a list cursor must be of the
		// request's pair (issues.CheckCursorOrder).
		pos, err := issues.DecodeCursorPosition(c)
		if err == nil && !f.search {
			err = issues.CheckCursorOrder(pos, f.sortBy, f.order)
		}
		if err == nil && f.search {
			// The whole form of a search cursor, before any answer that
			// skips the walk (an unknown author).
			err = issues.CheckSearchCursor(c)
		}
		if err != nil {
			q.fail(ErrBadCursor.Error())
			return f, false
		}
		f.cursor, f.cursorTime, f.cursorID = c, pos.Time, pos.ID
	}
	return f, !q.bad
}

// syncWindowBounds are the four time bounds of listIssues: a pair of
// updated_at and a pair of created_at, each Since inclusive and Before
// exclusive.
var syncWindowBounds = [2][2]string{{"updatedSince", "updatedBefore"}, {"createdSince", "createdBefore"}}

// window reads the time bounds into f. Each is an RFC 3339 date-time. The
// order of a pair is checked on the moments as sent — Since must be before
// Before — and only then is each bound rounded up to the microsecond the
// database keeps; a pair that rounds to one moment is an empty window, not
// a refusal.
func (q *query) window(f *listIssuesFilters) bool {
	dst := [2][2]**time.Time{{&f.updatedSince, &f.updatedBefore}, {&f.createdSince, &f.createdBefore}}
	for i, pair := range syncWindowBounds {
		var raw [2]*time.Time
		for j, name := range pair {
			v, ok := q.one(name)
			if !ok {
				continue
			}
			t, err := time.Parse(time.RFC3339Nano, v)
			if err != nil {
				q.failField(name, name+" must be an RFC 3339 date-time")
				return false
			}
			raw[j] = &t
		}
		if raw[0] != nil && raw[1] != nil && !raw[0].Before(*raw[1]) {
			q.failField(pair[1], pair[1]+" must be later than "+pair[0])
			return false
		}
		for j := range raw {
			if raw[j] != nil {
				up := ceilMicrosecond(*raw[j])
				*dst[i][j] = &up
			}
		}
	}
	return !q.bad
}

// ceilMicrosecond is t rounded up to the microsecond, in UTC.
func ceilMicrosecond(t time.Time) time.Time {
	t = t.UTC()
	if down := t.Truncate(time.Microsecond); !down.Equal(t) {
		return down.Add(time.Microsecond)
	}
	return t
}

// listIDsMax is the most ids one listIssues names.
const listIDsMax = 100

// ids reads ids into f: one parameter, 1..listIDsMax comma-separated full
// issue ids (issues.ValidFullID), repeats collapsed. One malformed element
// refuses the whole request.
func (q *query) ids(f *listIssuesFilters) bool {
	v, ok := q.oneRaw("ids")
	if !ok {
		return !q.bad
	}
	parts := strings.Split(v, ",")
	if len(parts) > listIDsMax {
		q.failField("ids", fmt.Sprintf("ids takes at most %d issue ids", listIDsMax))
		return false
	}
	seen := make(map[string]bool, len(parts))
	f.ids = make([]string, 0, len(parts))
	for _, p := range parts {
		if !issues.ValidFullID(p) {
			q.failField("ids", fmt.Sprintf("ids: %q is not a full issue id like \"demo-42\"", p))
			return false
		}
		id := strings.ToLower(p)
		if !seen[id] {
			seen[id] = true
			f.ids = append(f.ids, id)
		}
	}
	return true
}

// resolveAuthor resolves createdBy=<name> to the user's id. known is false
// for a name no user has: the list is then empty. Called once the request
// has passed every check, so an unknown author never hides a refusal.
func (a *issuesAPI) resolveAuthor(ctx context.Context, f listIssuesFilters) (id *uuid.UUID, known bool, err error) {
	if f.authorName == "" {
		return nil, true, nil
	}
	uid, err := a.users.ResolveByUsername(ctx, f.authorName)
	if errors.Is(err, users.ErrUserNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return &uid, true, nil
}

// projectListArgs reads the filters of the project mode of listIssues.
func (a *issuesAPI) projectListArgs(q *query, f listIssuesFilters) (issues.ListIssuesArgs, bool) {
	callerID := callerOf(q.r)
	args := issues.ListIssuesArgs{Caller: &callerID, Statuses: f.statuses, Priorities: f.priorities,
		ParentID: f.parentID, Pinned: f.pinned, Source: f.source, Labels: f.labels}
	if f.assigneeMe {
		id := callerID
		args.AssigneeUserID = &id
	} else {
		args.Assignee = f.assignee
	}
	args.CreatedBy, args.CreatedByExclude = f.createdBy, f.createdByExclude
	args.AcceptedAtNull, args.AcceptedAtNotNull = f.acceptedNull, f.acceptedNotNull
	if f.origin != "" {
		args.OriginGroups = []string{f.origin}
	}
	if v, ok := q.one("text"); ok && v != "" {
		args.Text = &v
	}
	args.Limit, args.SortBy, args.IsBlocked = f.limit, f.sortBy, f.isBlocked
	args.Order, args.IDs = f.order, f.ids
	args.UpdatedSince, args.UpdatedBefore = f.updatedSince, f.updatedBefore
	args.CreatedSince, args.CreatedBefore = f.createdSince, f.createdBefore
	if f.cursor != "" {
		t, id := f.cursorTime, f.cursorID
		args.CursorTime, args.CursorID = &t, &id
	}
	return args, !q.bad
}

// readyCursor is the keyset position of a page of listReadyIssues: the last
// row's priority, updated_at and id.
type readyCursor struct {
	Priority  int       `json:"p"`
	UpdatedAt time.Time `json:"u"`
	ID        string    `json:"i"`
}

// listReadyIssues lists the unblocked open issues of a project.
//
// @Summary List ready issues
// @Description Returns the open issues of a project that nothing blocks — no open blocks or waits-for edge, counting the blockers the caller cannot see (US-3) — by priority, then the most recently updated, then id: the same list as the MCP tool skein_ready. Keyset paging: pass nextCursor back as cursor while hasMore is true (skein_ready has no cursor). Read-only.
// @Tags Issues
// @Produce json
// @Security SkeinApiKey[read]
// @Param project query string true "Project handle: UUID, prefix, alias or name"
// @Param assignee query string false "Exact assignee username"
// @Param priorityMax query int false "Issues with priority <= N (0..4)"
// @Param type query string false "Exact issue type"
// @Param limit query int false "How many, 1..100 (default 25); a value outside the range is refused, never clamped" minimum(1) maximum(100) default(25)
// @Param cursor query string false "The nextCursor of the previous page"
// @Param fields query string false "Comma-separated fields of each item to return (plus id)"
// @Success 200 {object} List[dependencies.IssueSummary] "The ready issues"
// @Failure 400 {object} ProblemDocument "project missing, an unknown parameter, a value out of range, a cursor this list did not issue (code validation_error)"
// @Failure 401 {object} ProblemDocument "No key, or the key is invalid, expired or revoked (code unauthenticated)"
// @Failure 403 {object} ProblemDocument "The key lacks the read right (code insufficient_scope)"
// @Failure 422 {object} ProblemDocument "The project is not within reach (code project_not_found) or ambiguous (code ambiguous_project)"
// @Failure 429 {object} ProblemDocument "Rate limited (code rate_limited, Retry-After)"
// @Failure 500 {object} ProblemDocument "Internal error (code internal_error)"
// @Failure 503 {object} ProblemDocument "The database is unavailable (code database_unavailable)"
// @Router /api/v1/issues/ready [get]
// @ID listReadyIssues
func (a *issuesAPI) listReadyIssues(w http.ResponseWriter, r *http.Request) {
	if !CheckQuery(w, r, "project", "assignee", "priorityMax", "type", "limit", "cursor") {
		return
	}
	q := &query{w: w, r: r}
	handle, ok := q.one("project")
	if q.bad {
		return
	}
	if !ok || handle == "" {
		q.fail("project is required")
		return
	}
	var filters dependencies.ReadyFilters
	if v, ok := q.one("assignee"); ok && v != "" {
		filters.Assignee = &v
	}
	if v, ok := q.one("priorityMax"); ok {
		p, err := strconv.Atoi(v)
		if err != nil || p < 0 || p > 4 {
			q.fail("priorityMax must be in [0, 4]")
			return
		}
		filters.Priority = &p
	}
	if v, ok := q.one("type"); ok && v != "" {
		canon, err := issues.ValidateType(v)
		if err != nil {
			q.fail(err.Error())
			return
		}
		filters.Type = &canon
	}
	limit, err := ParseLimit(r, readyLimit)
	if err != nil {
		q.fail(err.Error())
		return
	}
	if c, ok := q.one("cursor"); ok && c != "" {
		var cur readyCursor
		if err := DecodeCursor(c, &cur); err != nil {
			WriteParseError(w, err)
			return
		}
		filters.After = &dependencies.ReadyPosition{Priority: cur.Priority, UpdatedAt: cur.UpdatedAt, ID: cur.ID}
	}
	if q.bad {
		return
	}
	projectID, ok := a.referencedProject(w, r, handle)
	if !ok {
		return
	}
	items, err := a.deps.ListReady(r.Context(), projectID, filters, limit+1)
	if err != nil {
		WriteInternalError(w, r, "listing ready issues", err)
		return
	}
	out := List[dependencies.IssueSummary]{Items: items}
	if len(items) > limit {
		last := items[limit-1]
		out.Items, out.HasMore = items[:limit], true
		c, err := EncodeCursor(readyCursor{Priority: last.Priority, UpdatedAt: last.UpdatedAt, ID: last.ID})
		if err != nil {
			WriteInternalError(w, r, "encoding a cursor", err)
			return
		}
		out.NextCursor = &c
	}
	if out.Items == nil {
		out.Items = []dependencies.IssueSummary{}
	}
	WriteJSON(w, r, http.StatusOK, out)
}

// includeDepsCounts is the value of include= that adds the counters of
// links and children to getIssue.
const includeDepsCounts = "depsCounts"

// IssueWithCounts is the answer of getIssue with include=depsCounts: the
// issue and the counters the MCP tool skein_show gives by default. The
// counters are pointers so the schema marks them optional — they are
// absent without include — while a zero count is still sent as 0.
type IssueWithCounts struct {
	issues.IssueDetail
	// DepsCounts are the issue's links by direction (up — the issue's
	// parent side, down — its children side), type and the status of the
	// other side. A link whose other side the caller cannot see — out of
	// the owner's reach or of the key's scope — is counted only in the
	// unavailable bucket of its cell, and only when that side lies in a
	// space of the caller's own that is not a personal one; otherwise it
	// is in no bucket.
	DepsCounts *dependencies.DependencyCounts `json:"depsCounts,omitempty"`
	// ChildrenCount is the number of children the caller sees, standing
	// ones excepted.
	ChildrenCount *int `json:"childrenCount,omitempty"`
	// UnclosedChildrenCount is the number of children the caller sees in
	// open, in_progress or deferred.
	UnclosedChildrenCount *int `json:"unclosedChildrenCount,omitempty"`
}

// parseInclude reads include=: one occurrence, a comma-separated list of
// the allowed values. An unknown value, an empty element or a repeat is
// 400 with field include.
func parseInclude(q *query, allowed ...string) map[string]bool {
	vals, present := q.r.URL.Query()["include"]
	if !present {
		return nil
	}
	if len(vals) != 1 {
		q.failField("include", "include must be given once")
		return nil
	}
	out := map[string]bool{}
	for _, v := range strings.Split(vals[0], ",") {
		v = strings.TrimSpace(v)
		if v == "" {
			q.failField("include", "include must not hold an empty element")
			return nil
		}
		if !slices.Contains(allowed, v) {
			q.failField("include", "include must be a comma-separated list of: "+strings.Join(allowed, ", "))
			return nil
		}
		out[v] = true
	}
	return out
}

// getIssue reads one issue.
//
// @Summary Get an issue
// @Description Returns the issue named by the path — its hierarchical id — with every field, its labels, components, commits, its lock holder (the MCP session or the REST executor api:<keyId>[:<workerId>] holding it) and its blockers as the caller sees them. The ETag header is the issue's version: send it as If-Match with a change. The ETag validates the version, not the representation — labels and the review flag change without a new version — so no 304 is ever answered. The same issue as the MCP tool skein_show; an issue out of reach answers as a missing one. Read-only.
// @Description
// @Description include=depsCounts adds the counters skein_show gives: depsCounts (links by direction, type and the other side's status; a link whose other side is out of the caller's reach or the key's scope counts only in the unavailable bucket of its cell, and only when that side is in a non-personal space of the caller's own), childrenCount (children seen, standing ones excepted) and unclosedChildrenCount (children seen in open, in_progress or deferred), all within the owner's reach narrowed by the key's scope. Without include the answer and its ETag are the same as before; with it the ETag is still the version and the other members do not change. fields= may name a counter only together with include=depsCounts.
// @Tags Issues
// @Produce json
// @Security SkeinApiKey[read]
// @Param issue path string true "The issue's hierarchical id, e.g. sk-42"
// @Param include query string false "Comma-separated additions to the issue, given once: depsCounts — the counters of links and children"
// @Param fields query string false "Comma-separated fields to return (plus id)"
// @Success 200 {object} IssueWithCounts "The issue; ETag is its version. depsCounts, childrenCount and unclosedChildrenCount are present only with include=depsCounts"
// @Header 200 {string} ETag "The version of the issue, as a strong entity tag"
// @Failure 400 {object} ProblemDocument "Unknown parameter or field, an include that is repeated, empty or unknown (field include), a counter in fields without include=depsCounts (code validation_error)"
// @Failure 401 {object} ProblemDocument "No key, or the key is invalid, expired or revoked (code unauthenticated)"
// @Failure 403 {object} ProblemDocument "The key lacks the read right (code insufficient_scope)"
// @Failure 404 {object} ProblemDocument "No such issue within reach (code issue_not_found)"
// @Failure 429 {object} ProblemDocument "Rate limited (code rate_limited, Retry-After)"
// @Failure 500 {object} ProblemDocument "Internal error (code internal_error)"
// @Failure 503 {object} ProblemDocument "The database is unavailable (code database_unavailable)"
// @Router /api/v1/issues/{issue} [get]
// @ID getIssue
func (a *issuesAPI) getIssue(w http.ResponseWriter, r *http.Request) {
	if !CheckQuery(w, r, "include") {
		return
	}
	q := &query{w: w, r: r}
	include := parseInclude(q, includeDepsCounts)
	if q.bad {
		return
	}
	issue, ok := a.visibleIssue(w, r)
	if !ok {
		return
	}
	SetETag(w, issue.Version)
	if !include[includeDepsCounts] {
		WriteJSON(w, r, http.StatusOK, issue)
		return
	}
	ctx := r.Context()
	scope := authz.FromContext(ctx)
	deps, err := a.deps.CountDependencies(ctx, issue.ID, scope)
	if err != nil {
		WriteInternalError(w, r, "counting an issue's links", err)
		return
	}
	children, err := a.issues.CountChildren(ctx, issue.ID, scope)
	if err != nil {
		WriteInternalError(w, r, "counting an issue's children", err)
		return
	}
	WriteJSON(w, r, http.StatusOK, IssueWithCounts{
		IssueDetail:           *issue,
		DepsCounts:            deps,
		ChildrenCount:         &children.Total,
		UnclosedChildrenCount: &children.Unclosed,
	})
}

// eventCursor is the position of a page of events: the id of its last
// event.
type eventCursor struct {
	Before int64 `json:"b"`
}

// listIssueEvents lists the events of an issue.
//
// @Summary List the events of an issue
// @Description Returns the events of the issue named by the path, newest first — creation, every field and status change, claims, closes, links, comments — each with its time, type, the actor, the actor's type (human or agent; a write by key is an agent's) and session, the field it changed and its reason. The same events as the events block of the MCP tool skein_show. Keyset paging: pass nextCursor back as cursor while hasMore is true. Read-only.
// @Tags Issues
// @Produce json
// @Security SkeinApiKey[read]
// @Param issue path string true "The issue's hierarchical id"
// @Param limit query int false "Page size, 1..100 (default 20); a value outside the range is refused, never clamped" minimum(1) maximum(100) default(20)
// @Param cursor query string false "The nextCursor of the previous page"
// @Param fields query string false "Comma-separated fields of each item to return (plus id)"
// @Success 200 {object} List[issues.EventDTO] "A page of events"
// @Failure 400 {object} ProblemDocument "Unknown parameter or field, limit out of range, a foreign cursor (code validation_error)"
// @Failure 401 {object} ProblemDocument "No key, or the key is invalid, expired or revoked (code unauthenticated)"
// @Failure 403 {object} ProblemDocument "The key lacks the read right (code insufficient_scope)"
// @Failure 404 {object} ProblemDocument "No such issue within reach (code issue_not_found)"
// @Failure 429 {object} ProblemDocument "Rate limited (code rate_limited, Retry-After)"
// @Failure 500 {object} ProblemDocument "Internal error (code internal_error)"
// @Failure 503 {object} ProblemDocument "The database is unavailable (code database_unavailable)"
// @Router /api/v1/issues/{issue}/events [get]
// @ID listIssueEvents
func (a *issuesAPI) listIssueEvents(w http.ResponseWriter, r *http.Request) {
	if !CheckQuery(w, r, "limit", "cursor") {
		return
	}
	limit, err := ParseLimit(r, eventListLimit)
	if err != nil {
		WriteParseError(w, err)
		return
	}
	var before *int64
	if c := r.URL.Query().Get("cursor"); c != "" {
		var cur eventCursor
		if err := DecodeCursor(c, &cur); err != nil {
			WriteParseError(w, err)
			return
		}
		before = &cur.Before
	}
	issue, ok := a.visibleIssue(w, r)
	if !ok {
		return
	}
	events, err := a.issues.ListEventsPage(r.Context(), issue.ID, before, limit+1)
	if err != nil {
		WriteInternalError(w, r, "listing events", err)
		return
	}
	out := List[issues.EventDTO]{Items: events}
	if len(events) > limit {
		out.Items, out.HasMore = events[:limit], true
		c, err := EncodeCursor(eventCursor{Before: events[limit-1].ID})
		if err != nil {
			WriteInternalError(w, r, "encoding a cursor", err)
			return
		}
		out.NextCursor = &c
	}
	WriteJSON(w, r, http.StatusOK, out)
}

// DependencyItem is one edge of an issue, seen from the issue: direction
// outgoing — the issue is its from-side; incoming — its to-side.
type DependencyItem struct {
	// Direction is outgoing or incoming.
	Direction string `json:"direction"`
	dependencies.DependencyEdge
}

// listDependencies lists the edges of an issue.
//
// @Summary List the dependencies of an issue
// @Description Returns the edges of the issue named by the path — blocks, waits-for, related, discovered-from, supersedes, duplicates, parent-child — outgoing (the issue is the from-side) then incoming, each with the other end's summary. An edge whose other end the caller cannot see within the key's scope is returned redacted: no issue, a synthetic hidden-N id — as for a project the owner does not see (US-3). type and direction narrow the list. The same edges as the deps block of the MCP tool skein_show. Not paged: every edge, nextCursor is always null. Read-only.
// @Tags Issues
// @Produce json
// @Security SkeinApiKey[read]
// @Param issue path string true "The issue's hierarchical id"
// @Param type query string false "Edge type: blocks, waits-for, related, discovered-from, supersedes, duplicates, parent-child"
// @Param direction query string false "outgoing, incoming or both (default)"
// @Param fields query string false "Comma-separated fields of each item to return"
// @Success 200 {object} List[DependencyItem] "The edges"
// @Failure 400 {object} ProblemDocument "Unknown parameter or field, a type or direction outside its set (code validation_error)"
// @Failure 401 {object} ProblemDocument "No key, or the key is invalid, expired or revoked (code unauthenticated)"
// @Failure 403 {object} ProblemDocument "The key lacks the read right (code insufficient_scope)"
// @Failure 404 {object} ProblemDocument "No such issue within reach (code issue_not_found)"
// @Failure 429 {object} ProblemDocument "Rate limited (code rate_limited, Retry-After)"
// @Failure 500 {object} ProblemDocument "Internal error (code internal_error)"
// @Failure 503 {object} ProblemDocument "The database is unavailable (code database_unavailable)"
// @Router /api/v1/issues/{issue}/dependencies [get]
// @ID listDependencies
func (a *issuesAPI) listDependencies(w http.ResponseWriter, r *http.Request) {
	if !CheckQuery(w, r, "type", "direction") {
		return
	}
	q := &query{w: w, r: r}
	typ, _ := q.one("type")
	if typ != "" {
		canon, err := dependencies.ValidateType(typ)
		if err != nil {
			q.fail(err.Error())
		}
		typ = canon
	}
	direction := "both"
	if v, ok := q.one("direction"); ok && q.choice("direction", v, "outgoing", "incoming", "both") {
		direction = v
	}
	if q.bad {
		return
	}
	issue, ok := a.visibleIssue(w, r)
	if !ok {
		return
	}
	list, err := a.deps.List(r.Context(), issue.ID, authz.FromContext(r.Context()))
	if err != nil {
		WriteInternalError(w, r, "listing dependencies", err)
		return
	}
	items := []DependencyItem{}
	add := func(dir string, edges []dependencies.DependencyEdge) {
		if direction != "both" && direction != dir {
			return
		}
		for _, e := range edges {
			if typ == "" || e.Type == typ {
				items = append(items, DependencyItem{Direction: dir, DependencyEdge: e})
			}
		}
	}
	add("outgoing", list.Outgoing)
	add("incoming", list.Incoming)
	WriteJSON(w, r, http.StatusOK, List[DependencyItem]{Items: items})
}

// commentCursor is the position of a page of comments.
type commentCursor struct {
	CreatedAt time.Time `json:"t"`
	ID        uuid.UUID `json:"i"`
}

// listComments lists the comments of an issue.
//
// @Summary List the comments of an issue
// @Description Returns the comments of the issue named by the path, oldest first, each with its author, the author's kind (human, agent_directed, agent_autonomous, api), its version, the mentions it makes and its edit and delete times; a deleted comment stays in the thread as a tombstone with an empty body. The same thread as the comments of the MCP tool skein_show. Keyset paging: pass nextCursor back as cursor while hasMore is true. Read-only.
// @Description
// @Description since narrows the thread to the comments created strictly after the moment (an exclusive bound on the creation time; an edit after it does not bring an older comment in). The order and the paging stay: since is not part of the cursor, so send the same since with every continuation.
// @Tags Issues
// @Produce json
// @Security SkeinApiKey[read]
// @Param issue path string true "The issue's hierarchical id"
// @Param since query string false "RFC 3339 moment: only comments created strictly after it" format(date-time)
// @Param limit query int false "Page size, 1..100 (default 50); a value outside the range is refused, never clamped" minimum(1) maximum(100) default(50)
// @Param cursor query string false "The nextCursor of the previous page"
// @Param fields query string false "Comma-separated fields of each item to return (plus id)"
// @Success 200 {object} List[issues.CommentDTO] "A page of comments"
// @Failure 400 {object} ProblemDocument "Unknown parameter or field, limit out of range, a foreign cursor, since repeated or not RFC 3339 (field since) (code validation_error)"
// @Failure 401 {object} ProblemDocument "No key, or the key is invalid, expired or revoked (code unauthenticated)"
// @Failure 403 {object} ProblemDocument "The key lacks the read right (code insufficient_scope)"
// @Failure 404 {object} ProblemDocument "No such issue within reach (code issue_not_found)"
// @Failure 429 {object} ProblemDocument "Rate limited (code rate_limited, Retry-After)"
// @Failure 500 {object} ProblemDocument "Internal error (code internal_error)"
// @Failure 503 {object} ProblemDocument "The database is unavailable (code database_unavailable)"
// @Router /api/v1/issues/{issue}/comments [get]
// @ID listComments
func (a *issuesAPI) listComments(w http.ResponseWriter, r *http.Request) {
	if !CheckQuery(w, r, "limit", "cursor", "since") {
		return
	}
	limit, err := ParseLimit(r, commentLimit)
	if err != nil {
		WriteParseError(w, err)
		return
	}
	opts := issues.ListCommentsOpts{First: limit + 1}
	if vals, ok := r.URL.Query()["since"]; ok {
		q := &query{w: w, r: r}
		if len(vals) != 1 {
			q.failField("since", "since must be given once")
			return
		}
		since, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(vals[0]))
		if err != nil {
			q.failField("since", "since must be an RFC 3339 date-time")
			return
		}
		opts.Since = &since
	}
	if c := r.URL.Query().Get("cursor"); c != "" {
		var cur commentCursor
		if err := DecodeCursor(c, &cur); err != nil {
			WriteParseError(w, err)
			return
		}
		opts.After = &issues.CommentKey{CreatedAt: cur.CreatedAt, ID: cur.ID}
	}
	issue, ok := a.visibleIssue(w, r)
	if !ok {
		return
	}
	comments, _, err := a.issues.ListComments(r.Context(), issue.ID, issues.CommentOriginAll, opts)
	if err != nil {
		WriteInternalError(w, r, "listing comments", err)
		return
	}
	out := List[issues.CommentDTO]{Items: comments}
	if out.Items == nil {
		out.Items = []issues.CommentDTO{}
	}
	if len(comments) > limit {
		last := comments[limit-1]
		out.Items, out.HasMore = comments[:limit], true
		c, err := EncodeCursor(commentCursor{CreatedAt: last.CreatedAt, ID: last.ID})
		if err != nil {
			WriteInternalError(w, r, "encoding a cursor", err)
			return
		}
		out.NextCursor = &c
	}
	WriteJSON(w, r, http.StatusOK, out)
}

// MoveStep is one request of a move plan: the operation, its method and
// path, the headers and the body to send.
type MoveStep struct {
	// OperationID names the operation: createIssue, then closeIssue.
	OperationID string `json:"operationId"`
	// Method and Path of the request.
	Method string `json:"method"`
	Path   string `json:"path"`
	// Headers to send (If-Match of the close).
	Headers map[string]string `json:"headers,omitempty"`
	// Body of the request; placeholders in angle brackets are filled in by
	// the client.
	Body map[string]any `json:"body"`
	// Comment says what the client decides before sending.
	Comment string `json:"comment"`
}

// MoveTarget is the project of a move plan.
type MoveTarget struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	IDPrefix string `json:"idPrefix"`
}

// MovePlan is the answer of getIssueMovePlan.
type MovePlan struct {
	// Supported is false: an issue never changes its project in place.
	Supported bool `json:"supported"`
	// Reason explains the copy-and-close workflow.
	Reason string `json:"reason"`
	// Source is the source issue's card minus the fields the copy carries.
	Source map[string]any `json:"source"`
	// TargetProject is the project the copy goes to.
	TargetProject MoveTarget `json:"targetProject"`
	// TargetComponents are the target's components to pick from.
	TargetComponents []tools.MoveComponent `json:"targetComponents"`
	// NextSteps are the two requests that make the move.
	NextSteps []MoveStep `json:"nextSteps"`
}

// moveNewIDPlaceholder stands for the id createIssue answers in step 1.
const moveNewIDPlaceholder = "<NEW-ID-FROM-createIssue-RESPONSE>"

// getIssueMovePlan plans moving an issue to another project.
//
// @Summary Plan moving an issue to another project
// @Description Returns the plan of moving the issue named by the path to the project of targetProject — the same plan as the MCP tool skein_move. Skein has no in-place move: the hierarchical id lives in commits, chats and other references, so the move is a copy in the target plus a supersedes edge plus a close of the source. The plan only prepares: nextSteps are createIssue on the target with the source's fields (a supersedes edge to the source, a moved-from footer) and closeIssue of the source as superseded, its If-Match the source's version now. Pick a component, run step 1, put the new id into step 2's placeholders, run step 2.
// @Description
// @Description Allowed when the key's owner may write in both projects, and the two are in one space (a target in another space is answered as a missing project). Writes nothing.
// @Tags Issues
// @Produce json
// @Security SkeinApiKey[read]
// @Param issue path string true "The issue's hierarchical id"
// @Param targetProject query string true "The target project: UUID, prefix, alias or name"
// @Param fields query string false "Comma-separated fields to return"
// @Success 200 {object} MovePlan "The plan"
// @Failure 400 {object} ProblemDocument "targetProject missing, an unknown parameter or field (code validation_error)"
// @Failure 401 {object} ProblemDocument "No key, or the key is invalid, expired or revoked (code unauthenticated)"
// @Failure 403 {object} ProblemDocument "The key lacks the read right (code insufficient_scope); the owner may not write in the source or the target (code forbidden)"
// @Failure 404 {object} ProblemDocument "No such issue within reach (code issue_not_found)"
// @Failure 422 {object} ProblemDocument "The target is not within reach or in another space (code project_not_found), ambiguous (code ambiguous_project), or the issue's own project (code validation_error)"
// @Failure 429 {object} ProblemDocument "Rate limited (code rate_limited, Retry-After)"
// @Failure 500 {object} ProblemDocument "Internal error (code internal_error)"
// @Failure 503 {object} ProblemDocument "The database is unavailable (code database_unavailable)"
// @Router /api/v1/issues/{issue}/move-plan [get]
// @ID getIssueMovePlan
func (a *issuesAPI) getIssueMovePlan(w http.ResponseWriter, r *http.Request) {
	if !CheckQuery(w, r, "targetProject") {
		return
	}
	q := &query{w: w, r: r}
	target, ok := q.one("targetProject")
	if q.bad {
		return
	}
	if !ok || target == "" {
		q.fail("targetProject is required")
		return
	}
	ctx := r.Context()
	callerID := callerOf(r)
	id, ok := pathIssueID(w, r)
	if !ok {
		return
	}
	source, err := a.issues.GetIssue(ctx, id)
	if errors.Is(err, issues.ErrNotFound) {
		writeIssueNotFound(w, OriginPath, id)
		return
	}
	if err != nil {
		WriteInternalError(w, r, "reading an issue", err)
		return
	}
	if !a.actionGate(w, r, source.ProjectID, func() { writeIssueNotFound(w, OriginPath, id) }) {
		return
	}
	targetID, ok := a.referencedProject(w, r, target)
	if !ok {
		return
	}
	same, err := projects.SameSpace(ctx, a.pool, source.ProjectID, targetID)
	if err != nil {
		WriteInternalError(w, r, "comparing spaces", err)
		return
	}
	notTarget := func() {
		writeCode(w, errcode.ProjectNotFound, OriginBody, "project does not exist or is not visible", map[string]any{"q": target})
	}
	if !same {
		notTarget()
		return
	}
	if !a.actionGate(w, r, targetID, notTarget) {
		return
	}
	if targetID == source.ProjectID {
		writeCode(w, errcode.ValidationError, OriginDomain, "issue is already in the target project — nothing to move",
			map[string]any{"issueId": id, "currentProjectId": source.ProjectID.String(), "targetProjectId": targetID.String()})
		return
	}
	targetProj, err := a.projects.GetProject(ctx, targetID)
	if err != nil {
		WriteInternalError(w, r, "reading the target project", err)
		return
	}
	components, err := a.projects.ListComponents(ctx, targetID, "false", callerID, "")
	if err != nil {
		WriteInternalError(w, r, "listing the target's components", err)
		return
	}
	kit, err := tools.BuildMoveKit(source, targetProj, components)
	if err != nil {
		WriteInternalError(w, r, "building the move plan", err)
		return
	}
	create := map[string]any{}
	for k, v := range kit.CreateArgs {
		if k != "project" {
			create[k] = v
		}
	}
	WriteJSON(w, r, http.StatusOK, MovePlan{
		Supported: false,
		Reason: "Skein has no in-place project change for issues: the hierarchical id is embedded in commits, chats " +
			"and other references. The move is a copy in the target project with a supersedes edge to the source, " +
			"then a close of the source as superseded. Run the two nextSteps in order.",
		Source:           kit.Source,
		TargetProject:    MoveTarget{ID: targetProj.ID.String(), Name: targetProj.Name, IDPrefix: targetProj.IDPrefix},
		TargetComponents: kit.Components,
		NextSteps: []MoveStep{
			{
				OperationID: OperationCreateIssue, Method: http.MethodPost,
				Path: PathPrefix + "projects/" + targetProj.ID.String() + "/issues", Body: create,
				Comment: "Pick a componentId from targetComponents (or leave componentIds empty), then send. " +
					"Copy the id of the answer into step 2's placeholders.",
			},
			{
				OperationID: OperationCloseIssue, Method: http.MethodPost,
				Path:    PathPrefix + "issues/" + source.ID + "/close",
				Headers: map[string]string{"If-Match": fmt.Sprintf("%q", strconv.Itoa(source.Version))},
				Body: map[string]any{
					"reason":       fmt.Sprintf("moved to %s in project %s — <one-sentence why>", moveNewIDPlaceholder, targetProj.IDPrefix),
					"closeOutcome": issues.CloseOutcomeSuperseded,
					"closeTarget":  moveNewIDPlaceholder,
				},
				Comment: "Replace the placeholder in reason and closeTarget with the id of step 1 and add a one-sentence why. " +
					"If-Match is the source's version now: a change in between answers 412 — read the issue again.",
			},
		},
	})
}

// actionGate checks that the caller may write in project — the gate of the
// MCP tools (issueActionGate, projectActionGate). notVisible answers a
// project out of reach as the operation's missing object.
func (a *issuesAPI) actionGate(w http.ResponseWriter, r *http.Request, project uuid.UUID, notVisible func()) bool {
	_, err := projects.EnsureProjectAction(r.Context(), a.pool, project, callerOf(r), authz.ActionWrite)
	switch {
	case err == nil:
		return true
	case errors.Is(err, projects.ErrProjectNotVisible):
		notVisible()
	case errors.Is(err, projects.ErrProjectActionForbidden):
		writeCode(w, errcode.Forbidden, OriginDomain, "the action is not allowed in this project", nil)
	default:
		WriteInternalError(w, r, "checking the project action", err)
	}
	return false
}

// SearchPage is a page of search: the list envelope plus degraded, as the
// MCP tool skein_search answers it.
type SearchPage struct {
	// Items are the hits, by relevance.
	Items []search.Item `json:"items"`
	// NextCursor is the cursor of the next page, null on the last one.
	NextCursor *string `json:"nextCursor" extensions:"x-nullable"`
	// HasMore — another page follows.
	HasMore bool `json:"hasMore"`
	// Degraded — the meaning reranking was unavailable and the hits are
	// ordered by full-text relevance only.
	Degraded bool `json:"degraded"`
}

func (SearchPage) itemType() reflect.Type { return reflect.TypeFor[search.Item]() }

// search searches issues, comments, projects and components.
//
// @Summary Search
// @Description Searches the issues, comments, projects and components the key's owner sees within the key's scope — full-text, reranked by meaning when the instance has an embedder — the same search as the MCP tool skein_search. kinds narrows what is searched; the issue filters apply to issues only. Keyset paging: pass nextCursor back as cursor while hasMore is true. Read-only.
// @Description
// @Description `snippet` of a hit wraps lexical matches in the literal markers `<b>` and `</b>` (it may also come without markers, or empty for a match by id) and carries the user's text unescaped: sanitize it before rendering it as HTML, or strip the markers and render it as text.
// @Tags Search
// @Produce json
// @Security SkeinApiKey[read]
// @Param query query string true "The query, 1..500 characters" minlength(1) maxlength(500)
// @Param project query string false "Narrow to one project: UUID, prefix, alias or name"
// @Param space query string false "Narrow to one space by its short id"
// @Param kinds query string false "Comma-separated kinds: issue, comment, project, component (default all)"
// @Param statuses query string false "Comma-separated issue statuses"
// @Param priorities query string false "Comma-separated issue priorities 0..4"
// @Param types query string false "Comma-separated issue types"
// @Param labels query string false "Comma-separated issue labels"
// @Param source query string false "Issue source: human, agent_directed, agent_autonomous or api"
// @Param commentAuthorKinds query string false "Comma-separated comment author kinds: human, agent_directed, agent_autonomous, api"
// @Param limit query int false "Page size, 1..100 (default 25); a value outside the range is refused, never clamped" minimum(1) maximum(100) default(25)
// @Param cursor query string false "The nextCursor of the previous page"
// @Param fields query string false "Comma-separated fields of each item to return (plus id)"
// @Success 200 {object} SearchPage "A page of hits; degraded marks a page ordered by full-text relevance only"
// @Failure 400 {object} ProblemDocument "query missing or too long, an unknown parameter or field, a value outside its set, a foreign cursor (code validation_error)"
// @Failure 401 {object} ProblemDocument "No key, or the key is invalid, expired or revoked (code unauthenticated)"
// @Failure 403 {object} ProblemDocument "The key lacks the read right (code insufficient_scope)"
// @Failure 422 {object} ProblemDocument "The project is not within reach (code project_not_found) or ambiguous (code ambiguous_project)"
// @Failure 429 {object} ProblemDocument "Rate limited (code rate_limited, Retry-After)"
// @Failure 500 {object} ProblemDocument "Internal error (code internal_error)"
// @Failure 503 {object} ProblemDocument "The database is unavailable (code database_unavailable)"
// @Router /api/v1/search [get]
// @ID search
func (a *issuesAPI) searchAll(w http.ResponseWriter, r *http.Request) {
	if !CheckQuery(w, r, "query", "project", "space", "kinds", "statuses", "priorities", "types", "labels",
		"source", "commentAuthorKinds", "limit", "cursor") {
		return
	}
	q := &query{w: w, r: r}
	text, _ := q.one("query")
	if q.bad {
		return
	}
	if text == "" {
		q.fail("query is required")
		return
	}
	if utf8.RuneCountInString(text) > searchQueryMaxLength {
		q.fail(fmt.Sprintf("query must be at most %d characters", searchQueryMaxLength))
		return
	}
	params := search.Params{Query: text, CallerID: callerOf(r)}
	params.Space, _ = q.one("space")
	params.Cursor, _ = q.one("cursor")
	for _, k := range q.list("kinds") {
		if !search.IsValidKind(k) {
			q.fail("kinds must be of issue, comment, project, component")
			return
		}
		params.Kinds = appendKind(params.Kinds, search.Kind(k))
	}
	if len(params.Kinds) == 0 {
		params.Kinds = search.AllKinds
	}
	for _, s := range q.list("statuses") {
		v, err := issues.ValidateStatus(s)
		if err != nil {
			q.fail(err.Error())
			return
		}
		params.Filters.Statuses = append(params.Filters.Statuses, v)
	}
	for _, s := range q.list("priorities") {
		p, err := strconv.Atoi(s)
		if err != nil || p < 0 || p > 4 {
			q.fail("priorities must be in [0, 4]")
			return
		}
		params.Filters.Priorities = append(params.Filters.Priorities, p)
	}
	params.Filters.Types = q.list("types")
	params.Filters.Labels = q.list("labels")
	if v, ok := q.one("source"); ok && v != "" && q.choice("source", v, issues.SourceHuman, issues.SourceAgentDirected, issues.SourceAgentAutonomous, issues.SourceAPI) {
		params.Filters.Source = &v
	}
	for _, k := range q.list("commentAuthorKinds") {
		if !q.choice("commentAuthorKinds", k, issues.CommentAuthorKindHuman, issues.CommentAuthorKindAgentDirected,
			issues.CommentAuthorKindAgentAutonomous, issues.CommentAuthorKindAPI) {
			return
		}
		params.Filters.CommentAuthorKinds = append(params.Filters.CommentAuthorKinds, k)
	}
	limit, err := ParseLimit(r, searchLimit)
	if err != nil {
		q.fail(err.Error())
		return
	}
	params.Limit = limit
	if q.bad {
		return
	}
	if handle, ok := q.one("project"); ok && handle != "" {
		pid, ok := a.referencedProject(w, r, handle)
		if !ok {
			return
		}
		params.Project = &pid
	}
	res, err := a.search.Search(r.Context(), params)
	if errors.Is(err, search.ErrInvalidCursor) {
		WriteParseError(w, ErrBadCursor)
		return
	}
	if err != nil {
		WriteInternalError(w, r, "searching", err)
		return
	}
	items := res.Items
	if items == nil {
		items = []search.Item{}
	}
	WriteJSON(w, r, http.StatusOK, SearchPage{Items: items, NextCursor: res.NextCursor, HasMore: res.HasMore, Degraded: res.Degraded})
}

func appendKind(kinds []search.Kind, k search.Kind) []search.Kind {
	for _, have := range kinds {
		if have == k {
			return kinds
		}
	}
	return append(kinds, k)
}

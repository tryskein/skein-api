package publicapi

import (
	"net/http"

	"skein-api/internal/authz"
	"skein-api/internal/errcode"
)

// OperationCountIssues is the operationId of the issue count.
const OperationCountIssues = "countIssues"

// IssueCount is the answer of countIssues.
type IssueCount struct {
	// Count is the number of issues the list of the same filters walks.
	Count int `json:"count"`
}

// countIssuesParams are listIssues' parameters a count takes: none of the
// walk (cursor, limit, sortBy, order) and no search (q). A count is not a
// search: q has no count, so it is refused as an unknown parameter.
var countIssuesParams = []string{"project", "space", "type", "statuses", "priority", "assignee", "createdBy",
	"acceptedAt", "origin", "parentId", "pinned", "source", "text", "labels", "isBlocked",
	"ids", "updatedSince", "updatedBefore", "createdSince", "createdBefore"}

// CountIssuesRoute is GET /api/v1/issues/count: the number of issues
// listIssues walks with the same filters, read and refused exactly as
// listIssues reads and refuses them (parseIssueList). ProductRoutes holds
// its row; nothing else registers it.
func CountIssuesRoute(d Deps) Route {
	ia := &issuesAPI{
		pool: d.Pool, issues: d.Issues, deps: d.Dependencies, projects: d.Projects,
		search: d.Search, embedder: d.IssuesEmbedder, users: d.Users,
	}
	return Route{
		OperationID: OperationCountIssues,
		Method:      http.MethodGet,
		Path:        PathPrefix + "issues/count",
		Auth:        AuthKey,
		Key:         authz.KeyRequirement{Right: authz.KeyRightRead},
		Object:      ObjectNone,
		Handler:     http.HandlerFunc(ia.countIssues),
	}
}

// countIssues answers the number of issues of the filters.
//
// @Summary Count issues
// @Description Returns the exact number of issues listIssues would walk with the same filters, within the visibility of the key's owner and the key's scope: the count of a full walk, without walking it.
// @Description The filters, their modes and their refusals are those of listIssues: with project, the issues of that project (statuses, priority, assignee, createdBy, acceptedAt, origin, parentId, pinned, source, text, labels, isBlocked); without project, every project within reach (space, one status, type, priority, assignee, createdBy, acceptedAt, origin, parentId, pinned, source, labels, isBlocked). A filter of the other mode is refused, never ignored. The bounds updatedSince, updatedBefore, createdSince and createdBefore and the list ids apply in both modes, as in listIssues.
// @Description A filter that matches nothing counts 0: an unknown createdBy username, a space without matching issues, a parentId whose parent is hidden (without project). Only a project out of reach is refused (422).
// @Description The walk's parameters (cursor, limit, sortBy, order) and the search q are unknown parameters here (400). fields is refused whatever it names (400): a count has no fields to choose.
// @Description Read-only.
// @Tags Issues
// @Produce json
// @Security SkeinApiKey[read]
// @Param project query string false "Project handle: UUID, prefix, alias or name. Omitted: every project within reach"
// @Param space query string false "Short id of a space (without project only)"
// @Param type query string false "Issue type (without project only)"
// @Param statuses query string false "Comma-separated statuses: open, in_progress, deferred, closed, standing; at most one without project"
// @Param priority query int false "Exact priority 0..4"
// @Param assignee query string false "Assignee username, or me"
// @Param createdBy query string false "me, not-me or a username (case-insensitive): the issues that user created; an unknown username counts 0"
// @Param acceptedAt query string false "null or not-null"
// @Param origin query string false "human-driven, agent-autonomous or all"
// @Param parentId query string false "Exact parent id: the children of that issue"
// @Param pinned query bool false "The pinned flag"
// @Param source query string false "Exact source: human, agent_directed, agent_autonomous or api; intersects origin"
// @Param text query string false "Title substring (with project only)"
// @Param labels query string false "Comma-separated labels, any of them (exact spelling)"
// @Param isBlocked query string false "true or false"
// @Param updatedSince query string false "Issues updated at or after this moment (RFC 3339, inclusive)" format(date-time)
// @Param updatedBefore query string false "Issues updated before this moment (RFC 3339, exclusive); later than updatedSince" format(date-time)
// @Param createdSince query string false "Issues created at or after this moment (RFC 3339, inclusive)" format(date-time)
// @Param createdBefore query string false "Issues created before this moment (RFC 3339, exclusive); later than createdSince" format(date-time)
// @Param ids query []string false "Comma-separated full issue ids, 1..100" collectionFormat(csv) extensions(x-max-items=100,x-explode=false)
// @Success 200 {object} IssueCount "The number of issues"
// @Failure 400 {object} ProblemDocument "Unknown or repeated parameter (cursor, limit, sortBy, order and q among them), fields of any value, a value outside its set, a filter of the other mode, a bound that is not RFC 3339 or a Since not before its Before (field names the parameter), more than 100 ids or one that is not a full issue id (field ids), a createdBy that is not me, not-me or a username, or me or not-me in another case (field createdBy) (code validation_error)"
// @Failure 401 {object} ProblemDocument "No key, or the key is invalid, expired or revoked (code unauthenticated)"
// @Failure 403 {object} ProblemDocument "The key lacks the read right (code insufficient_scope)"
// @Failure 422 {object} ProblemDocument "The project of the filter is not within reach (code project_not_found) or ambiguous (code ambiguous_project)"
// @Failure 429 {object} ProblemDocument "Rate limited (code rate_limited, Retry-After)"
// @Failure 500 {object} ProblemDocument "Internal error (code internal_error)"
// @Failure 503 {object} ProblemDocument "The database is unavailable (code database_unavailable)"
// @Router /api/v1/issues/count [get]
// @ID countIssues
func (a *issuesAPI) countIssues(w http.ResponseWriter, r *http.Request) {
	// CheckQuery lets fields through on every read, and the projection of
	// WriteJSON would keep only id of a count: refuse it first, whatever it
	// names.
	if _, sent := r.URL.Query()[fieldsParam]; sent {
		WriteProblem(w, Problem{Code: errcode.ValidationError, Origin: OriginParse,
			Detail: "fields does not apply to a count", Extensions: map[string]any{"field": fieldsParam}})
		return
	}
	if !CheckQuery(w, r, countIssuesParams...) {
		return
	}
	req, ok := a.parseIssueList(w, r, false)
	if !ok {
		return
	}
	if req.noAuthor {
		WriteJSON(w, r, http.StatusOK, IssueCount{})
		return
	}
	var n int
	var err error
	if req.inProject {
		n, err = a.issues.CountIssues(r.Context(), req.project)
	} else {
		n, err = a.issues.CountAllIssues(r.Context(), req.all)
	}
	if err != nil {
		WriteInternalError(w, r, "counting issues", err)
		return
	}
	WriteJSON(w, r, http.StatusOK, IssueCount{Count: n})
}

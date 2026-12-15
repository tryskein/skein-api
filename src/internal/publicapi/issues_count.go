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
// listIssues reads and refuses them (parseIssueList). It is not in
// ProductRoutes and carries no annotations: whether it is published is
// decided by the measurement of the count.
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
	req, ok := a.parseIssueList(w, r)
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

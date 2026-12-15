package publicapi

// references.go — the reference reads: the labels of a project's issues
// (listProjectLabels). They read the stores the web UI reads, through the
// list envelopes of cursor.go.

import (
	"net/http"

	"skein-api/internal/issues"
)

// The operationIds of the reference reads.
const (
	OperationListProjectLabels = "listProjectLabels"
)

// referencesAPI serves the reference reads.
type referencesAPI struct {
	projects *projectsAPI
	issues   *issues.Store
}

// listProjectLabels lists the labels of the issues of a project.
//
// @Summary List the labels of a project
// @Description Returns the labels set on the issues of the project named by the path, each with the number of the project's issues that carry it, most used first and then by label — the set the web UI suggests labels from. At most 500 labels: hasMore is true when the project has more, and the labels past the 500th are not returned by any request. The list is not paged and has no cursor. fields projects the items. Read-only.
// @Tags Projects
// @Produce json
// @Security SkeinApiKey[read]
// @Param project path string true "The project's UUID, prefix or alias (URL-encoded)"
// @Param fields query string false "Comma-separated fields of each item to return"
// @Success 200 {object} Bounded[issues.LabelStat] "The labels"
// @Failure 400 {object} ProblemDocument "Unknown parameter or field, fields given more than once (code validation_error)"
// @Failure 401 {object} ProblemDocument "No key, or the key is invalid, expired or revoked (code unauthenticated)"
// @Failure 403 {object} ProblemDocument "The key lacks the read right (code insufficient_scope)"
// @Failure 404 {object} ProblemDocument "No such project within reach (code project_not_found)"
// @Failure 429 {object} ProblemDocument "Rate limited (code rate_limited, Retry-After)"
// @Failure 500 {object} ProblemDocument "Internal error (code internal_error)"
// @Failure 503 {object} ProblemDocument "The database is unavailable (code database_unavailable)"
// @Router /api/v1/projects/{project}/labels [get]
// @ID listProjectLabels
func (a *referencesAPI) listProjectLabels(w http.ResponseWriter, r *http.Request) {
	if !CheckQuery(w, r) {
		return
	}
	projectID, ok := a.projects.pathProject(w, r)
	if !ok || !a.projects.requireVisible(w, r, projectID) {
		return
	}
	// One row past the bound tells whether the project has more.
	items, err := a.issues.ListLabelsInProject(r.Context(), projectID, issues.ProjectLabelsLimit+1)
	if err != nil {
		WriteInternalError(w, r, "listing project labels", err)
		return
	}
	more := len(items) > issues.ProjectLabelsLimit
	if more {
		items = items[:issues.ProjectLabelsLimit]
	}
	WriteJSON(w, r, http.StatusOK, Bounded[issues.LabelStat]{Items: items, HasMore: more})
}

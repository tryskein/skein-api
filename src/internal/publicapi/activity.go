package publicapi

// activity.go — the history operations: the event feed of an issue, of a
// project and of the key's owner (listIssueActivity, listProjectActivity,
// listMyActivity). Each reads issues.Store.ListPublicActivity, which masks
// every record for the reader of the request; the handlers repeat none of
// it. A page's cursor belongs to its feed: the cursor of another feed is
// refused, never read as a position of this one.

import (
	"net/http"

	"skein-api/internal/issues"
)

// The operationIds of the history operations.
const (
	OperationListIssueActivity   = "listIssueActivity"
	OperationListProjectActivity = "listProjectActivity"
	OperationListMyActivity      = "listMyActivity"
)

// activityLimit is the range of limit= of the history operations.
var activityLimit = Limit{Min: 1, Max: 100, Default: 50}

// activityCursor is the position of a history cursor: the next page is the
// events with an id below Before.
type activityCursor struct {
	Before int64 `json:"before"`
}

// activityAPI serves the history operations.
type activityAPI struct {
	issues   *issuesAPI
	projects *projectsAPI
}

// listIssueActivity lists the history of an issue.
//
// @Summary List the history of an issue
// @Description Returns the history of the issue named by the path, newest first by the order the events were written (event id), not by their time: the events of the issue itself, the comments created on it, and the events of every link the issue is either end of, in whatever project the event was written. Each record carries the event id, its time and type, the actor, the entity, the project and space of the event, the field, a summary, the old and new values and, for an ordinary change of the issue (issue.updated), the list of changes instead of a top-level field and values. The event types are those of the history of the web UI: creation, acceptance, change, status and outcome change, archiving, closing, claim and release, re-parenting, comment creation, link creation and removal. A comment's body is its current text: the edited text, or the deletion marker.
// @Description Masking, for the key's owner within the key's scope: an issue out of reach is the literal <hidden>, also inside a link's composite id, and the project of such an issue is null; lists keep their length. Every reference to a person — the actor, an assignee, acceptedBy, a comment's author, a link's creator — is null unless the person is visible to the caller now, and a summary built from a hidden actor's name is null. An event written in a project out of reach (a link into this issue from such a project) keeps only: id, occurredAt, type, actor (without departed), entity (type and id; projectIdPrefix null), projectId, spaceId and summary null, and the link's ends and type in newValue (creation) or oldValue (removal); field, changes and the other value are absent. A null member is there with its value hidden; an absent one is not part of the record's form. An assignee of an old event that does not resolve to a user is null.
// @Description fields projects the records after masking; id is always kept. Keyset paging: pass nextCursor back as cursor while hasMore is true; a cursor of another feed is refused. Read-only.
// @Tags History
// @Produce json
// @Security SkeinApiKey[read]
// @Param issue path string true "The issue's hierarchical id"
// @Param limit query int false "Page size, 1..100 (default 50); a value outside the range is refused, never clamped" minimum(1) maximum(100) default(50)
// @Param cursor query string false "The nextCursor of the previous page of this feed"
// @Param fields query string false "Comma-separated fields of each record to return (plus id)"
// @Success 200 {object} List[issues.PublicActivityEntry] "A page of the history"
// @Failure 400 {object} ProblemDocument "Unknown parameter or field, limit out of range, a malformed cursor or a cursor of another feed (code validation_error)"
// @Failure 401 {object} ProblemDocument "No key, or the key is invalid, expired or revoked (code unauthenticated)"
// @Failure 403 {object} ProblemDocument "The key lacks the read right (code insufficient_scope)"
// @Failure 404 {object} ProblemDocument "No such issue within reach (code issue_not_found)"
// @Failure 429 {object} ProblemDocument "Rate limited (code rate_limited, Retry-After)"
// @Failure 500 {object} ProblemDocument "Internal error (code internal_error)"
// @Failure 503 {object} ProblemDocument "The database is unavailable (code database_unavailable)"
// @Router /api/v1/issues/{issue}/activity [get]
// @ID listIssueActivity
func (a *activityAPI) listIssueActivity(w http.ResponseWriter, r *http.Request) {
	limit, ok := activityQuery(w, r)
	if !ok {
		return
	}
	issue, ok := a.issues.visibleIssue(w, r)
	if !ok {
		return
	}
	a.page(w, r, "issue:"+issue.ID, issues.PublicFeed{Kind: issues.PublicFeedIssue, IssueID: issue.ID, ProjectID: issue.ProjectID}, limit)
}

// listProjectActivity lists the history of a project.
//
// @Summary List the history of a project
// @Description Returns the events written in the project named by the path, newest first by event id, in the record form and with the masking of listIssueActivity: an issue out of reach is <hidden>, its project null; every reference to a person the caller cannot see now is null, and so is a summary built from a hidden actor's name. fields projects the records after masking; id is always kept. Keyset paging: pass nextCursor back as cursor while hasMore is true; a cursor of another feed is refused. Read-only.
// @Tags History
// @Produce json
// @Security SkeinApiKey[read]
// @Param project path string true "The project's UUID, id prefix or name"
// @Param limit query int false "Page size, 1..100 (default 50); a value outside the range is refused, never clamped" minimum(1) maximum(100) default(50)
// @Param cursor query string false "The nextCursor of the previous page of this feed"
// @Param fields query string false "Comma-separated fields of each record to return (plus id)"
// @Success 200 {object} List[issues.PublicActivityEntry] "A page of the history"
// @Failure 400 {object} ProblemDocument "Unknown parameter or field, limit out of range, a malformed cursor or a cursor of another feed (code validation_error)"
// @Failure 401 {object} ProblemDocument "No key, or the key is invalid, expired or revoked (code unauthenticated)"
// @Failure 403 {object} ProblemDocument "The key lacks the read right (code insufficient_scope)"
// @Failure 404 {object} ProblemDocument "No such project within reach (code project_not_found)"
// @Failure 429 {object} ProblemDocument "Rate limited (code rate_limited, Retry-After)"
// @Failure 500 {object} ProblemDocument "Internal error (code internal_error)"
// @Failure 503 {object} ProblemDocument "The database is unavailable (code database_unavailable)"
// @Router /api/v1/projects/{project}/activity [get]
// @ID listProjectActivity
func (a *activityAPI) listProjectActivity(w http.ResponseWriter, r *http.Request) {
	limit, ok := activityQuery(w, r)
	if !ok {
		return
	}
	projectID, ok := a.projects.pathProject(w, r)
	if !ok || !a.projects.requireVisible(w, r, projectID) {
		return
	}
	a.page(w, r, "project:"+projectID.String(), issues.PublicFeed{Kind: issues.PublicFeedProject, ProjectID: projectID}, limit)
}

// listMyActivity lists the history of every project within reach.
//
// @Summary List the history of my projects
// @Description Returns the events of every project the key's owner sees within the key's scope, newest first by event id, in the record form and with the masking of listIssueActivity. A project out of the key's scope contributes no event. fields projects the records after masking; id is always kept. Keyset paging: pass nextCursor back as cursor while hasMore is true; a cursor of another feed is refused. Read-only.
// @Tags History
// @Produce json
// @Security SkeinApiKey[read]
// @Param limit query int false "Page size, 1..100 (default 50); a value outside the range is refused, never clamped" minimum(1) maximum(100) default(50)
// @Param cursor query string false "The nextCursor of the previous page of this feed"
// @Param fields query string false "Comma-separated fields of each record to return (plus id)"
// @Success 200 {object} List[issues.PublicActivityEntry] "A page of the history"
// @Failure 400 {object} ProblemDocument "Unknown parameter or field, limit out of range, a malformed cursor or a cursor of another feed (code validation_error)"
// @Failure 401 {object} ProblemDocument "No key, or the key is invalid, expired or revoked (code unauthenticated)"
// @Failure 403 {object} ProblemDocument "The key lacks the read right (code insufficient_scope)"
// @Failure 429 {object} ProblemDocument "Rate limited (code rate_limited, Retry-After)"
// @Failure 500 {object} ProblemDocument "Internal error (code internal_error)"
// @Failure 503 {object} ProblemDocument "The database is unavailable (code database_unavailable)"
// @Router /api/v1/me/activity [get]
// @ID listMyActivity
func (a *activityAPI) listMyActivity(w http.ResponseWriter, r *http.Request) {
	limit, ok := activityQuery(w, r)
	if !ok {
		return
	}
	a.page(w, r, "me", issues.PublicFeed{Kind: issues.PublicFeedMe}, limit)
}

// activityQuery checks the query of a history operation and reads its
// limit.
func activityQuery(w http.ResponseWriter, r *http.Request) (int, bool) {
	if !CheckQuery(w, r, "limit", "cursor") {
		return 0, false
	}
	limit, err := ParseLimit(r, activityLimit)
	if err != nil {
		WriteParseError(w, err)
		return 0, false
	}
	return limit, true
}

// page answers one page of feed, whose cursors belong to owner.
func (a *activityAPI) page(w http.ResponseWriter, r *http.Request, owner string, feed issues.PublicFeed, limit int) {
	var before *int64
	if vals, present := r.URL.Query()["cursor"]; present {
		if len(vals) != 1 || vals[0] == "" {
			WriteParseError(w, ErrBadCursor)
			return
		}
		var cur activityCursor
		if err := DecodeOwnedCursor(vals[0], owner, &cur); err != nil {
			WriteParseError(w, err)
			return
		}
		// An issued cursor names the event the page stopped at, whose id
		// is positive: a missing, null, zero or negative before was not
		// issued here.
		if cur.Before <= 0 {
			WriteParseError(w, ErrBadCursor)
			return
		}
		before = &cur.Before
	}
	items, next, err := a.issues.issues.ListPublicActivity(r.Context(), feed, before, limit)
	if err != nil {
		WriteInternalError(w, r, "listing the history", err)
		return
	}
	out := List[issues.PublicActivityEntry]{Items: items}
	if next != nil {
		c, err := EncodeOwnedCursor(owner, activityCursor{Before: *next})
		if err != nil {
			WriteInternalError(w, r, "encoding a cursor", err)
			return
		}
		out.NextCursor, out.HasMore = &c, true
	}
	WriteJSON(w, r, http.StatusOK, out)
}

package publicapi

// references.go — the reference reads: the labels of a project's issues
// (listProjectLabels) and the watchers of an issue or a project
// (listIssueWatchers, listProjectWatchers), and the directory of people
// (listPeople). They read the stores the web UI reads, through the list
// envelopes of cursor.go.

import (
	"fmt"
	"net/http"
	"time"

	"github.com/google/uuid"

	"skein-api/internal/issues"
	"skein-api/internal/notifications"
	"skein-api/internal/users"
)

// The operationIds of the reference reads.
const (
	OperationListProjectLabels   = "listProjectLabels"
	OperationListIssueWatchers   = "listIssueWatchers"
	OperationListProjectWatchers = "listProjectWatchers"
	OperationListPeople          = "listPeople"
)

// watchersLimit is the range of limit= of the watcher lists.
var watchersLimit = Limit{Min: 1, Max: 100, Default: 50}

// watcherCursor is the position of a watcher cursor: the watcher the page
// stopped at, by the order of the list (since, then user id).
type watcherCursor struct {
	Since  time.Time `json:"since"`
	UserID uuid.UUID `json:"userId"`
}

// referencesAPI serves the reference reads.
type referencesAPI struct {
	projects      *projectsAPI
	issues        *issuesAPI
	notifications *notifications.Store
	users         *users.Store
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
	items, err := a.issues.issues.ListLabelsInProject(r.Context(), projectID, issues.ProjectLabelsLimit+1)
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

// listIssueWatchers lists the watchers of an issue.
//
// @Summary List the watchers of an issue
// @Description Returns who watches the issue named by the path — the set the web UI shows for it: every subscription to the issue. Each watcher carries the user id, username and name, the reasons of the subscription (such as manual, assignee, creator, commenter, mention) and since, the time the subscription started, and the person marks in the issue's project: departed (left the project's space), deleted, and pseudonym (the stable alias of a deleted account). The key's scope does not narrow the watchers of an issue within reach. Ordered by since, then by user id; keyset paging: pass nextCursor back as cursor while hasMore is true; a cursor of another issue's list is refused. fields projects the items. Read-only.
// @Tags Issues
// @Produce json
// @Security SkeinApiKey[read]
// @Param issue path string true "The issue's hierarchical id"
// @Param limit query int false "Page size, 1..100 (default 50); a value outside the range is refused, never clamped" minimum(1) maximum(100) default(50)
// @Param cursor query string false "The nextCursor of the previous page of this list"
// @Param fields query string false "Comma-separated fields of each item to return"
// @Success 200 {object} List[notifications.WatcherDTO] "A page of the watchers"
// @Failure 400 {object} ProblemDocument "Unknown parameter or field, limit out of range or given twice, cursor given twice (field cursor), a malformed cursor or a cursor of another list (code validation_error)"
// @Failure 401 {object} ProblemDocument "No key, or the key is invalid, expired or revoked (code unauthenticated)"
// @Failure 403 {object} ProblemDocument "The key lacks the read right (code insufficient_scope)"
// @Failure 404 {object} ProblemDocument "No such issue within reach (code issue_not_found)"
// @Failure 429 {object} ProblemDocument "Rate limited (code rate_limited, Retry-After)"
// @Failure 500 {object} ProblemDocument "Internal error (code internal_error)"
// @Failure 503 {object} ProblemDocument "The database is unavailable (code database_unavailable)"
// @Router /api/v1/issues/{issue}/watchers [get]
// @ID listIssueWatchers
func (a *referencesAPI) listIssueWatchers(w http.ResponseWriter, r *http.Request) {
	limit, ok := watchersQuery(w, r)
	if !ok {
		return
	}
	issue, ok := a.issues.visibleIssue(w, r)
	if !ok {
		return
	}
	watchersPage(w, r, "issue:"+issue.ID, func(after *notifications.WatcherPosition) ([]notifications.WatcherDTO, bool, error) {
		return a.notifications.IssueWatchersPage(r.Context(), issue.ID, after, limit)
	})
}

// listProjectWatchers lists the watchers of a project.
//
// @Summary List the watchers of a project
// @Description Returns who watches the project named by the path — the set the web UI shows for it: the project's subscriptions, without the people who stopped watching it. Each watcher carries the user id, username and name, the reasons of the subscription and since, the time the subscription started, and the person marks in the project: departed (left the project's space), deleted, and pseudonym (the stable alias of a deleted account). The key's scope does not narrow the watchers of a project within reach. Ordered by since, then by user id; keyset paging: pass nextCursor back as cursor while hasMore is true; a cursor of another project's list is refused. fields projects the items. Read-only.
// @Tags Projects
// @Produce json
// @Security SkeinApiKey[read]
// @Param project path string true "The project's UUID, prefix or alias (URL-encoded)"
// @Param limit query int false "Page size, 1..100 (default 50); a value outside the range is refused, never clamped" minimum(1) maximum(100) default(50)
// @Param cursor query string false "The nextCursor of the previous page of this list"
// @Param fields query string false "Comma-separated fields of each item to return"
// @Success 200 {object} List[notifications.WatcherDTO] "A page of the watchers"
// @Failure 400 {object} ProblemDocument "Unknown parameter or field, limit out of range or given twice, cursor given twice (field cursor), a malformed cursor or a cursor of another list (code validation_error)"
// @Failure 401 {object} ProblemDocument "No key, or the key is invalid, expired or revoked (code unauthenticated)"
// @Failure 403 {object} ProblemDocument "The key lacks the read right (code insufficient_scope)"
// @Failure 404 {object} ProblemDocument "No such project within reach (code project_not_found)"
// @Failure 429 {object} ProblemDocument "Rate limited (code rate_limited, Retry-After)"
// @Failure 500 {object} ProblemDocument "Internal error (code internal_error)"
// @Failure 503 {object} ProblemDocument "The database is unavailable (code database_unavailable)"
// @Router /api/v1/projects/{project}/watchers [get]
// @ID listProjectWatchers
func (a *referencesAPI) listProjectWatchers(w http.ResponseWriter, r *http.Request) {
	limit, ok := watchersQuery(w, r)
	if !ok {
		return
	}
	projectID, ok := a.projects.pathProject(w, r)
	if !ok || !a.projects.requireVisible(w, r, projectID) {
		return
	}
	watchersPage(w, r, "project:"+projectID.String(), func(after *notifications.WatcherPosition) ([]notifications.WatcherDTO, bool, error) {
		return a.notifications.ProjectWatchersPage(r.Context(), projectID, after, limit)
	})
}

// watchersQuery checks the query of a watcher list and reads its limit.
func watchersQuery(w http.ResponseWriter, r *http.Request) (int, bool) {
	if !CheckQuery(w, r, "limit", "cursor") {
		return 0, false
	}
	limit, err := ParseLimit(r, watchersLimit)
	if err != nil {
		WriteParseError(w, err)
		return 0, false
	}
	return limit, true
}

// watchersPage answers one page of a watcher list whose cursors belong to
// owner: the page after the position of cursor= (the first page without
// one), read by list.
func watchersPage(w http.ResponseWriter, r *http.Request, owner string,
	list func(after *notifications.WatcherPosition) ([]notifications.WatcherDTO, bool, error)) {
	var after *notifications.WatcherPosition
	if vals, present := r.URL.Query()["cursor"]; present {
		if len(vals) != 1 {
			WriteParseError(w, &fieldError{field: "cursor", msg: "cursor must be given once"})
			return
		}
		if vals[0] == "" {
			WriteParseError(w, ErrBadCursor)
			return
		}
		var cur watcherCursor
		if err := DecodeOwnedCursor(vals[0], owner, &cur); err != nil {
			WriteParseError(w, err)
			return
		}
		// An issued cursor names a watcher: both members are set.
		if cur.Since.IsZero() || cur.UserID == uuid.Nil {
			WriteParseError(w, ErrBadCursor)
			return
		}
		after = &notifications.WatcherPosition{Since: cur.Since, UserID: cur.UserID}
	}
	items, more, err := list(after)
	if err != nil {
		WriteInternalError(w, r, "listing watchers", err)
		return
	}
	out := List[notifications.WatcherDTO]{Items: items}
	if more {
		last := items[len(items)-1]
		c, err := EncodeOwnedCursor(owner, watcherCursor{Since: last.Since, UserID: last.UserID})
		if err != nil {
			WriteInternalError(w, r, "encoding a cursor", err)
			return
		}
		out.NextCursor, out.HasMore = &c, true
	}
	WriteJSON(w, r, http.StatusOK, out)
}

// peopleLimit is the range of limit= of the directory of people.
var peopleLimit = Limit{Min: 1, Max: users.DirectoryMaxLimit, Default: users.DirectoryDefaultLimit}

// listPeople lists the people the caller sees.
//
// @Summary List the people the caller sees
// @Description Returns the active people the caller sees by the people visibility rule: the participants of the caller's spaces and the external members of the projects the caller can access (an external caller sees the co-members of their projects) — the directory the web UI offers when picking a person. Each person carries the id, username and display name, and deleted with pseudonym for a deleted account; never an email or a role. The key's scope does not narrow the people. Without q the people are ordered by username. q (case-insensitive, at most 128 characters after trimming) searches username and display name: shorter than 3 characters by prefix, username matches first, then display-name matches; from 3 characters by substring, ordered exact username, username prefix, display-name prefix, other matches. Within each group the order is by username. The list is bounded, not paged: at most limit people, and hasMore says that more people match — narrow q to reach them. fields projects the items. Read-only.
// @Tags Users
// @Produce json
// @Security SkeinApiKey[read]
// @Param q query string false "Search term over username and display name, case-insensitive; at most 128 characters after trimming surrounding whitespace" maxLength(128)
// @Param limit query int false "The most people to return, 1..100 (default 50); a value outside the range is refused, never clamped" minimum(1) maximum(100) default(50)
// @Param fields query string false "Comma-separated fields of each item to return"
// @Success 200 {object} Bounded[users.UserDirectoryEntry] "The people"
// @Failure 400 {object} ProblemDocument "Unknown parameter or field, q longer than 128 characters or given twice (field q), limit out of range (code validation_error)"
// @Failure 401 {object} ProblemDocument "No key, or the key is invalid, expired or revoked (code unauthenticated)"
// @Failure 403 {object} ProblemDocument "The key lacks the read right (code insufficient_scope)"
// @Failure 429 {object} ProblemDocument "Rate limited (code rate_limited, Retry-After)"
// @Failure 500 {object} ProblemDocument "Internal error (code internal_error)"
// @Failure 503 {object} ProblemDocument "The database is unavailable (code database_unavailable)"
// @Router /api/v1/people [get]
// @ID listPeople
func (a *referencesAPI) listPeople(w http.ResponseWriter, r *http.Request) {
	if !CheckQuery(w, r, "q", "limit") {
		return
	}
	var search string
	if vals, present := r.URL.Query()["q"]; present {
		if len(vals) != 1 {
			WriteParseError(w, &fieldError{field: "q", msg: "q must be given once"})
			return
		}
		if users.DirectorySearchTooLong(vals[0]) {
			WriteParseError(w, &fieldError{field: "q", msg: fmt.Sprintf("q must be at most %d characters", users.DirectorySearchMaxRunes)})
			return
		}
		search = vals[0]
	}
	limit, err := ParseLimit(r, peopleLimit)
	if err != nil {
		WriteParseError(w, err)
		return
	}
	res, err := a.users.ListDirectory(r.Context(), callerOf(r), users.DirectoryInput{Search: search, Limit: limit})
	if err != nil {
		WriteInternalError(w, r, "listing people", err)
		return
	}
	WriteJSON(w, r, http.StatusOK, Bounded[users.UserDirectoryEntry]{Items: res.Items, HasMore: res.HasMore})
}

package issues

// activity_public.go — the event feed of the public API: the activity feed
// of the web UI (activityListSQL, scanActivityRows) as values, masked for
// the reader of the request — the key's owner narrowed to the key's scope.
//
// Three rules run on every page, each with a fixed number of reads per
// page (no read per row):
//
//   - references (sk-1007): an issue out of reach, also an end inside a
//     link's composite id, is the marker HiddenMarker; the project of such
//     an issue is null. scanActivityRows does it through
//     notifications.RedactEventRefs with authz.FromContext, so the key's
//     scope counts as invisibility.
//   - the event of a project out of reach (only the issue feed meets one:
//     an incoming link from another project) keeps a closed list of members
//     (publicHiddenProjectEntry): no field and no changes, null project,
//     space, prefix and summary, a link's value reduced to its ends and
//     type, an actor without the departed mark.
//   - people: every structured reference to a person — the actor and the
//     person fields of publicPersonKeys and publicPersonChangeFields — is
//     shown only when the person is visible to the reader now
//     (authz.PersonVisibleExpr); otherwise, and when the reference does not
//     resolve to a user, it is null. A summary built from a hidden actor's
//     name is null. Text a user wrote (titles, descriptions, comment
//     bodies) is not a reference and is not masked.
//
// The masking runs on the finished entries, so a projection of fields
// works on masked data only.

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"skein-api/internal/authz"
	"skein-api/internal/person"
)

// PublicFeedKind names the three event feeds of the public API.
type PublicFeedKind int

const (
	// PublicFeedIssue — the events of one issue, the comments created on
	// it and the links it is either end of, in any project.
	PublicFeedIssue PublicFeedKind = iota + 1
	// PublicFeedProject — the events written in one project.
	PublicFeedProject
	// PublicFeedMe — the events of every project the reader sees within
	// the key's scope.
	PublicFeedMe
)

// PublicFeed selects one feed. IssueID is the issue of PublicFeedIssue;
// ProjectID is the project of PublicFeedProject and the issue's own
// project for PublicFeedIssue.
type PublicFeed struct {
	Kind      PublicFeedKind
	IssueID   string
	ProjectID uuid.UUID
}

// PublicActivityActor is the author of an event as the public feed shows
// it. The person marks are those of the web UI's feed, in the event's
// project; an event of a project out of reach carries no departed mark.
type PublicActivityActor struct {
	// UserID is the actor's user id; null for an actor recorded by name
	// only.
	UserID *uuid.UUID `json:"userId" extensions:"x-nullable"`
	// Username is the actor's name as the event recorded it.
	Username string `json:"username"`
	// Type is human, agent or system.
	Type string `json:"type"`
	person.Status
}

// PublicActivityEntity is the object of an event: an issue (a comment's
// event names its issue), a link (its composite id "from::to::type") or a
// project. ProjectIDPrefix is null for an event of a project out of reach.
type PublicActivityEntity struct {
	// Type is issue, comment, dep or project.
	Type string `json:"type"`
	// ID is the entity's id: an issue id, a comment id, the composite
	// "from::to::type" of a link (an end out of reach is <hidden>) or a
	// project id.
	ID string `json:"id"`
	// ProjectIDPrefix is the id prefix of the event's project; null when
	// that project is out of reach.
	ProjectIDPrefix *string `json:"projectIdPrefix" extensions:"x-nullable"`
}

// PublicActivityEntry is one record of a public event feed. A null member
// is there with its value hidden; an absent one (field, oldValue, newValue,
// changes) is not part of the event's form.
type PublicActivityEntry struct {
	// ID is the event id: the order of the feed and of its cursor.
	ID int64 `json:"id"`
	// OccurredAt is the time of the event.
	OccurredAt time.Time `json:"occurredAt"`
	// Type is the event type, such as issue.created or dependency.deleted.
	Type string `json:"type"`
	// Actor is the author of the event; null when the caller cannot see
	// that person now.
	Actor *PublicActivityActor `json:"actor" extensions:"x-nullable"`
	// Entity is the object of the event.
	Entity PublicActivityEntity `json:"entity"`
	// ProjectID is the project the event was written in; null when it is
	// out of reach.
	ProjectID *uuid.UUID `json:"projectId" extensions:"x-nullable"`
	// SpaceID is the short id of the space of that project; null when the
	// project is out of reach.
	SpaceID *string `json:"spaceId" extensions:"x-nullable"`
	// Field is the field an event of one field changed; absent otherwise.
	Field *string `json:"field,omitempty"`
	// Summary is a one-line text of the event; null when the event's
	// project is out of reach or the text would name a hidden actor.
	Summary *string `json:"summary" extensions:"x-nullable"`
	// OldValue is the value before the event; absent when the event has
	// none.
	OldValue any `json:"oldValue,omitempty"`
	// NewValue is the value after the event (the snapshot of a creation);
	// absent when the event has none.
	NewValue any `json:"newValue,omitempty"`
	// Changes are the changed fields of issue.updated, each with its old
	// and new value; absent on other events.
	Changes []ActivityChange `json:"changes,omitempty"`
}

// publicPersonKeys are the members of an event's old and new values that
// name a person, by event type — derived from the writers of the feed's
// types (DefaultActivityEventTypes):
//
//   - issue.created — the snapshot of Store.CreateIssue: assignee (a
//     handle), and acceptedBy (a user id) when an import created the issue
//     accepted;
//   - issue.claimed — assignee before and after (Store claim);
//   - issue.accepted — acceptedBy (a user id);
//   - comment.created — author (a handle) of the comment;
//   - dependency.created / dependency.deleted — createdBy (a user id) of
//     the link (dependencies/events.go#WriteDependencyEvent).
//
// The other types name no person in their values: status_changed, closed,
// outcome_changed and archived carry strings of the issue's state,
// reparented carries issue ids, unclaimed carries a session id.
var publicPersonKeys = map[string][]string{
	EventIssueCreated:    {"assignee", "acceptedBy"},
	EventIssueClaimed:    {"assignee"},
	EventIssueAccepted:   {"acceptedBy"},
	EventCommentCreated:  {"author"},
	"dependency.created": {"createdBy"},
	"dependency.deleted": {"createdBy"},
}

// publicPersonChangeFields are the fields of issue.updated's changes[]
// whose values name a person (issues/fields.go#IssuePatchFields: only the
// assignee).
var publicPersonChangeFields = map[string]bool{"assignee": true}

// publicLinkValueKeys are the members a link's value keeps in an event of
// a project out of reach.
var publicLinkValueKeys = []string{"fromId", "toId", "type"}

// ListPublicActivity returns one page of a public event feed, newest first
// by event id, and the cursor of the next page (nil on the last one): the
// next page is the events with an id below it. limit is clamped to 1..100
// (default 50); the operation refuses a limit outside that range before it
// calls this.
//
// The reader is authz.FromContext(ctx). The caller has checked that the
// issue or project of the feed is within the reader's reach.
func (s *Store) ListPublicActivity(ctx context.Context, feed PublicFeed, cursor *int64, limit int) ([]PublicActivityEntry, *int64, error) {
	limit = clampActivityLimit(limit)
	scope := authz.FromContext(ctx)
	args := []any{DefaultActivityEventTypes}
	clauses := []string{"e.type = ANY($1)"}
	arg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}
	describe := false
	switch feed.Kind {
	case PublicFeedIssue:
		project, id := arg(feed.ProjectID), arg(feed.IssueID)
		// The issue's own events and the comments created on it, in its
		// project; the links it is either end of, in any project (an
		// incoming link is written in the project of its other end). An
		// issue id holds no ':', so the parts of "from::to::type" are
		// exact.
		clauses = append(clauses, "("+
			"(e.project_id = "+project+" AND ((e.entity_type = 'issue' AND e.entity_id = "+id+") OR "+
			"(e.entity_type = 'comment' AND c.issue_id = "+id+"))) OR "+
			"(e.entity_type = 'dep' AND (split_part(e.entity_id, '::', 1) = "+id+
			" OR split_part(e.entity_id, '::', 2) = "+id+"))"+
			")")
	case PublicFeedProject:
		clauses = append(clauses, "e.project_id = "+arg(feed.ProjectID))
	case PublicFeedMe:
		visible, all, err := authz.VisibleProjectIDs(ctx, s.pool, scope)
		if err != nil {
			return nil, nil, fmt.Errorf("reading the projects of the feed: %w", err)
		}
		clauses = append(clauses, "e.project_id IS NOT NULL")
		if !all {
			if len(visible) == 0 {
				return []PublicActivityEntry{}, nil, nil
			}
			ids := make([]uuid.UUID, 0, len(visible))
			for id := range visible {
				ids = append(ids, id)
			}
			clauses = append(clauses, "e.project_id = ANY("+arg(ids)+")")
			// The project array is planned with its values, never as a
			// cached generic plan blind to its size (ListUserActivity).
			describe = true
		}
	default:
		return nil, nil, fmt.Errorf("unknown public feed kind %d", feed.Kind)
	}
	if cursor != nil {
		clauses = append(clauses, "e.id < "+arg(*cursor))
	}
	limitParam := arg(limit + 1)
	sql := fmt.Sprintf(activityListSQL, strings.Join(clauses, " AND "), limitParam)
	queryArgs := args
	if describe {
		queryArgs = append([]any{pgx.QueryExecModeDescribeExec}, args...)
	}
	rows, err := s.pool.Query(ctx, sql, queryArgs...)
	if err != nil {
		return nil, nil, fmt.Errorf("listing public activity: %w", err)
	}
	defer rows.Close()
	items, next, err := scanActivityRows(ctx, s.pool, rows, limit)
	if err != nil {
		return nil, nil, err
	}
	out, err := s.publicEntries(ctx, scope, items)
	if err != nil {
		return nil, nil, err
	}
	return out, next, nil
}

// publicEntries masks a page of the web UI's entries for the public feed:
// one read of the projects of the events and one of the people they name.
func (s *Store) publicEntries(ctx context.Context, scope authz.Scope, items []ActivityEntry) ([]PublicActivityEntry, error) {
	out := make([]PublicActivityEntry, 0, len(items))
	if len(items) == 0 {
		return out, nil
	}
	projectSet := map[uuid.UUID]struct{}{}
	people := map[string]struct{}{}
	for i := range items {
		if p := items[i].ProjectID; p != nil {
			projectSet[*p] = struct{}{}
		}
		if h, ok := actorHandle(items[i].Actor); ok {
			people[h] = struct{}{}
		}
		eachPersonRef(&items[i], func(v any) any {
			if h, ok := v.(string); ok && h != "" {
				people[h] = struct{}{}
			}
			return v
		})
	}
	projectIDs := make([]uuid.UUID, 0, len(projectSet))
	for id := range projectSet {
		projectIDs = append(projectIDs, id)
	}
	visibleProjects, err := authz.VisibleAmong(ctx, s.pool, scope, projectIDs)
	if err != nil {
		return nil, fmt.Errorf("reading the visibility of the feed's projects: %w", err)
	}
	visiblePeople, err := s.visiblePeople(ctx, scope.CallerID(), people)
	if err != nil {
		return nil, err
	}
	for i := range items {
		e := &items[i]
		visibleProject := false
		if e.ProjectID != nil {
			_, visibleProject = visibleProjects[*e.ProjectID]
		}
		// People in the values: a hidden or unresolved reference is null.
		eachPersonRef(e, func(v any) any {
			h, ok := v.(string)
			if !ok || h == "" {
				// No person (null) stays null; a value of another shape is
				// not a known person: null (fail-closed).
				return nil
			}
			if _, seen := visiblePeople[h]; seen {
				return v
			}
			return nil
		})
		var actor *PublicActivityActor
		if h, ok := actorHandle(e.Actor); !ok || hasKey(visiblePeople, h) {
			actor = &PublicActivityActor{UserID: e.Actor.UserID, Username: e.Actor.Username, Type: e.Actor.Type, Status: e.Actor.Status}
		}
		if visibleProject {
			out = append(out, publicVisibleEntry(e, actor))
		} else {
			out = append(out, publicHiddenProjectEntry(e, actor))
		}
	}
	return out, nil
}

// publicVisibleEntry is the record of an event of a project within reach.
func publicVisibleEntry(e *ActivityEntry, actor *PublicActivityActor) PublicActivityEntry {
	r := PublicActivityEntry{
		ID: e.ID, OccurredAt: e.OccurredAt, Type: e.Type, Actor: actor,
		Entity:    PublicActivityEntity{Type: e.Entity.Type, ID: e.Entity.ID, ProjectIDPrefix: nonEmpty(e.Entity.ProjectIDPrefix)},
		ProjectID: e.ProjectID, SpaceID: nonEmpty(e.SpaceID),
		Field: e.Field, OldValue: e.OldValue, NewValue: e.NewValue, Changes: e.Changes,
	}
	if e.Type == EventIssueUpdated {
		// An ordinary change of an issue is its list of changes alone.
		r.Field, r.OldValue, r.NewValue = nil, nil, nil
	} else {
		r.Changes = nil
	}
	// The summary names the actor: hidden with him. The system actor is no
	// person, its summary stays.
	if actor != nil && e.Summary != "" {
		summary := e.Summary
		r.Summary = &summary
	}
	return r
}

// publicHiddenProjectEntry is the record of an event of a project out of
// reach: the closed list of members of its form.
func publicHiddenProjectEntry(e *ActivityEntry, actor *PublicActivityActor) PublicActivityEntry {
	if actor != nil {
		// Departure is read from the membership of the hidden project.
		actor.Departed = false
	}
	r := PublicActivityEntry{
		ID: e.ID, OccurredAt: e.OccurredAt, Type: e.Type, Actor: actor,
		Entity: PublicActivityEntity{Type: e.Entity.Type, ID: e.Entity.ID},
	}
	switch e.Type {
	case "dependency.created":
		r.NewValue = linkValue(e.NewValue)
	case "dependency.deleted":
		r.OldValue = linkValue(e.OldValue)
	}
	return r
}

// linkValue keeps only the ends and the type of a link's value (their
// references already masked); nil when v is not a link object.
func linkValue(v any) any {
	obj, ok := v.(map[string]any)
	if !ok {
		return nil
	}
	out := make(map[string]any, len(publicLinkValueKeys))
	for _, k := range publicLinkValueKeys {
		out[k] = obj[k]
	}
	return out
}

// eachPersonRef calls f on every person reference in e's values and
// changes and stores what f returns in its place.
func eachPersonRef(e *ActivityEntry, f func(any) any) {
	if keys := publicPersonKeys[e.Type]; len(keys) > 0 {
		for _, v := range []any{e.OldValue, e.NewValue} {
			obj, ok := v.(map[string]any)
			if !ok {
				continue
			}
			for _, k := range keys {
				if ref, has := obj[k]; has {
					obj[k] = f(ref)
				}
			}
		}
	}
	if e.Type == EventIssueUpdated {
		for i := range e.Changes {
			if publicPersonChangeFields[e.Changes[i].Field] {
				e.Changes[i].OldValue = f(e.Changes[i].OldValue)
				e.Changes[i].NewValue = f(e.Changes[i].NewValue)
			}
		}
	}
}

// actorHandle is the handle the people rule checks for an event's actor:
// its user id, or its name when the row carries no id. ok is false for the
// system actor, which is no person.
func actorHandle(a ActivityActor) (string, bool) {
	if a.UserID != nil {
		return a.UserID.String(), true
	}
	if a.Type == "system" {
		return "", false
	}
	return a.Username, true
}

// visiblePeopleSQL is the subset of handles ($2) that resolve to a user
// (resolve_assignee_user_id: a canonical id, a username or an email,
// case-insensitively) whom the reader ($1) sees now by the rule of people.
var visiblePeopleSQL = `
SELECT h.handle
  FROM unnest($2::text[]) AS h(handle)
 CROSS JOIN LATERAL (SELECT resolve_assignee_user_id(h.handle) AS uid) r
 WHERE r.uid IS NOT NULL
   AND ` + authz.PersonVisibleExpr("$1::uuid", "r.uid")

// visiblePeople returns which of the handles name a person visible to the
// reader. A reader without an id sees nobody.
func (s *Store) visiblePeople(ctx context.Context, reader uuid.UUID, handles map[string]struct{}) (map[string]struct{}, error) {
	out := map[string]struct{}{}
	if len(handles) == 0 || reader == uuid.Nil {
		return out, nil
	}
	list := make([]string, 0, len(handles))
	for h := range handles {
		list = append(list, h)
	}
	rows, err := s.pool.Query(ctx, visiblePeopleSQL, reader, list)
	if err != nil {
		return nil, fmt.Errorf("reading the visibility of the feed's people: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var h string
		if err := rows.Scan(&h); err != nil {
			return nil, fmt.Errorf("scanning a visible person: %w", err)
		}
		out[h] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading the visible people: %w", err)
	}
	return out, nil
}

func hasKey(m map[string]struct{}, k string) bool {
	_, ok := m[k]
	return ok
}

// nonEmpty is s as a nullable member: nil when empty.
func nonEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

package issues

// The public event feed (ListPublicActivity): the bounds of the three
// feeds, the forms of the records, the masking of references by the
// reader's visibility and the key's scope, the closed form of an event of a
// project out of reach, the people rule, and a statement count that does
// not grow with the page.
//
// The world: projects A and X the reader is a member of, project H he is
// not; the reader's key reaches A only (X is out of the key's scope). The
// people: the owner (visible to the reader through the shared space), Y
// (visible through a space of the reader's own, outside the space of H, so
// the web UI's feed marks him departed there) and ghost (sharing no space
// with the reader: invisible). The events are written as the product's
// writers shape them (seedRefEvent), their times running against their ids.

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"skein-api/internal/apikeys"
	"skein-api/internal/auth"
	"skein-api/internal/authz"
	"skein-api/internal/testsupport"
)

// commentDeletedText is the contract text of a deleted comment's body in a
// feed (the web UI's feed shows the same).
const commentDeletedText = "comment deleted"

type publicWorld struct {
	pool                    *pgxpool.Pool
	store                   *Store
	owner, reader, y, ghost uuid.UUID
	ownerName, yName        string
	ghostName               string
	a, x, h                 uuid.UUID
	aPre, xPre, hPre        string
	a1, a2, x1, h1          string
	// events by name
	ev map[string]int64
	// the order the events were written in, oldest first
	order []string
}

// readerCtx is the reader's request with a read key of scope projects
// (none: every project).
func (w *publicWorld) readerCtx(projects ...uuid.UUID) context.Context {
	ctx := auth.WithUserRole(auth.WithUserID(context.Background(), w.reader), "user")
	ctx = auth.WithAPIKeyID(ctx, uuid.New())
	scope := apikeys.Scope{Mode: apikeys.ScopeAll}
	if len(projects) > 0 {
		scope = apikeys.Scope{Mode: apikeys.ScopeProjects, Projects: projects}
	}
	ctx = auth.WithKeyGrant(ctx, apikeys.Grant{Level: apikeys.LevelRead, Scope: scope})
	return authz.WithRequestCache(ctx)
}

// seed writes ev by actor under name; each later event is an hour EARLIER
// than the one before, so the order of ids and the order of times diverge.
func (w *publicWorld) seed(t *testing.T, name string, actor uuid.UUID, actorName string, ev refEvent) {
	t.Helper()
	id := seedRefEvent(t, w.pool, actor, actorName, ev)
	at := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC).Add(-time.Duration(len(w.order)) * time.Hour)
	if _, err := w.pool.Exec(context.Background(), `UPDATE events SET occurred_at = $2 WHERE id = $1`, id, at); err != nil {
		t.Fatalf("set the time of %s: %v", name, err)
	}
	w.ev[name] = id
	w.order = append(w.order, name)
}

func newPublicWorld(t *testing.T) *publicWorld {
	t.Helper()
	pool := testsupport.NewTestPool(t)
	w := &publicWorld{pool: pool, store: NewStore(pool), ev: map[string]int64{}}
	w.owner, w.ownerName = testsupport.SeedUser(t, pool, "user")
	w.reader, _ = testsupport.SeedUser(t, pool, "user")
	w.y, w.yName = testsupport.SeedUser(t, pool, "user")
	w.ghost, w.ghostName = testsupport.SeedUser(t, pool, "user")
	w.a, w.aPre = testsupport.SeedProject(t, pool, w.owner, "pba")
	w.x, w.xPre = testsupport.SeedProject(t, pool, w.owner, "pbx")
	w.h, w.hPre = testsupport.SeedProject(t, pool, w.owner, "pbh")
	testsupport.AddProjectMember(t, pool, w.a, w.reader, "member")
	testsupport.AddProjectMember(t, pool, w.x, w.reader, "member")
	own := testsupport.SeedSpace(t, pool, w.reader)
	testsupport.AddSpaceMember(t, pool, own, w.y)

	w.a1 = testsupport.SeedIssue(t, pool, w.a, w.owner, w.aPre+"-1", "public feed issue", "open", 2)
	w.a2 = testsupport.SeedIssue(t, pool, w.a, w.owner, w.aPre+"-2", "a sibling", "open", 2)
	w.x1 = testsupport.SeedIssue(t, pool, w.x, w.owner, w.xPre+"-1", "out of the key's scope", "open", 2)
	w.h1 = testsupport.SeedIssue(t, pool, w.h, w.owner, w.hPre+"-1", "in a hidden project", "open", 2)
	edited := testsupport.SeedComment(t, pool, w.a1, w.owner, "the first text")
	deleted := testsupport.SeedComment(t, pool, w.a1, w.owner, "a removed text")
	if _, err := pool.Exec(context.Background(), `UPDATE comments SET body = 'the edited text' WHERE id = $1`, edited); err != nil {
		t.Fatalf("edit the comment: %v", err)
	}
	if _, err := pool.Exec(context.Background(), `UPDATE comments SET deleted_at = now() WHERE id = $1`, deleted); err != nil {
		t.Fatalf("delete the comment: %v", err)
	}

	owner, ghost := w.owner.String(), w.ghost.String()
	link := func(from, to string, project, fromP, toP uuid.UUID, typ, by string) refEvent {
		data := map[string]any{"fromId": from, "toId": to, "type": "blocks", "metadata": map[string]any{"note": "kept"},
			"createdBy": by, "version": 1, "createdAt": "2030-01-01T00:00:00Z",
			"fromProjectId": fromP.String(), "toProjectId": toP.String()}
		ev := refEvent{typ: typ, entityType: "dep", entityID: from + "::" + to + "::blocks", projectID: project}
		if typ == "dependency.created" {
			ev.newData = data
		} else {
			ev.oldData = data
		}
		return ev
	}
	w.seed(t, "created", w.owner, w.ownerName, refEvent{typ: "issue.created", entityType: "issue", entityID: w.a1, projectID: w.a,
		newData: map[string]any{"id": w.a1, "projectId": w.a.String(), "parentId": nil, "title": "public feed issue",
			"assignee": w.ghostName, "acceptedBy": ghost, "acceptedAt": "2030-01-01T00:00:00Z"}})
	w.seed(t, "claimed", w.owner, w.ownerName, refEvent{typ: "issue.claimed", entityType: "issue", entityID: w.a1, projectID: w.a,
		oldData: map[string]any{"assignee": w.ghostName, "lockedBy": nil},
		newData: map[string]any{"assignee": w.ownerName, "lockedBy": "session-1"}})
	w.seed(t, "updated", w.owner, w.ownerName, refEvent{typ: "issue.updated", entityType: "issue", entityID: w.a1, projectID: w.a,
		payload: map[string]any{"changes": []map[string]any{
			{"field": "assignee", "oldValue": w.ownerName, "newValue": w.ghostName},
			{"field": "title", "oldValue": "see " + w.x1, "newValue": "public feed issue"},
		}}})
	w.seed(t, "unresolved", w.owner, w.ownerName, refEvent{typ: "issue.updated", entityType: "issue", entityID: w.a1, projectID: w.a,
		payload: map[string]any{"changes": []map[string]any{
			{"field": "assignee", "oldValue": nil, "newValue": "nobody-" + uuid.NewString()[:8]},
		}}})
	w.seed(t, "commentEdited", w.owner, w.ownerName, refEvent{typ: "comment.created", entityType: "comment", entityID: edited.String(), projectID: w.a,
		newData: map[string]any{"id": edited.String(), "issueId": w.a1, "author": w.ownerName, "body": "the first text"}})
	w.seed(t, "commentDeleted", w.ghost, w.ghostName, refEvent{typ: "comment.created", entityType: "comment", entityID: deleted.String(), projectID: w.a,
		newData: map[string]any{"id": deleted.String(), "issueId": w.a1, "author": w.ghostName, "body": "a removed text"}})
	w.seed(t, "linkOut", w.owner, w.ownerName, link(w.a1, w.x1, w.a, w.a, w.x, "dependency.created", owner))
	w.seed(t, "linkHiddenPeople", w.ghost, w.ghostName, link(w.a1, w.a2, w.a, w.a, w.a, "dependency.created", ghost))
	w.seed(t, "linkInCreated", w.ghost, w.ghostName, link(w.h1, w.a1, w.h, w.h, w.a, "dependency.created", ghost))
	w.seed(t, "linkInDeleted", w.y, w.yName, link(w.h1, w.a1, w.h, w.h, w.a, "dependency.deleted", ghost))
	w.seed(t, "reparented", w.owner, w.ownerName, refEvent{typ: "issue.reparented", entityType: "issue", entityID: w.a1, projectID: w.a,
		oldData: map[string]any{"parentIds": []string{w.a2, w.x1}}, newData: map[string]any{"parentId": w.a2},
		payload: map[string]any{"oldParentIds": []string{w.a2, w.x1}, "newParentId": w.a2}})
	w.seed(t, "auditOnly", w.owner, w.ownerName, refEvent{typ: "issue.field_changed.title", entityType: "issue", entityID: w.a1, projectID: w.a,
		oldData: "a", newData: "b"})
	w.seed(t, "sibling", w.owner, w.ownerName, refEvent{typ: "issue.updated", entityType: "issue", entityID: w.a2, projectID: w.a,
		payload: map[string]any{"changes": []map[string]any{{"field": "title", "oldValue": "x", "newValue": "a sibling"}}}})
	w.seed(t, "inX", w.owner, w.ownerName, refEvent{typ: "issue.updated", entityType: "issue", entityID: w.x1, projectID: w.x,
		payload: map[string]any{"changes": []map[string]any{{"field": "title", "oldValue": "x", "newValue": "y"}}}})
	return w
}

// ids is the event names of the world, newest event id first.
func (w *publicWorld) ids(names ...string) []int64 {
	var out []int64
	for _, n := range names {
		out = append(out, w.ev[n])
	}
	slices.Sort(out)
	slices.Reverse(out)
	return out
}

// list reads a whole feed page by page (limit 2), failing on a repeated
// event.
func (w *publicWorld) list(t *testing.T, ctx context.Context, feed PublicFeed) []PublicActivityEntry {
	t.Helper()
	var all []PublicActivityEntry
	seen := map[int64]bool{}
	var cursor *int64
	for page := 0; page < 100; page++ {
		items, next, err := w.store.ListPublicActivity(ctx, feed, cursor, 2)
		if err != nil {
			t.Fatalf("ListPublicActivity: %v", err)
		}
		for _, e := range items {
			if seen[e.ID] {
				t.Fatalf("event %d is on two pages", e.ID)
			}
			seen[e.ID] = true
		}
		all = append(all, items...)
		if next == nil {
			return all
		}
		cursor = next
	}
	t.Fatal("the feed did not end")
	return nil
}

func publicEntryIDs(items []PublicActivityEntry) []int64 {
	out := []int64{}
	for _, e := range items {
		out = append(out, e.ID)
	}
	return out
}

// wire is the record as it goes on the wire, decoded as an object.
func wire(t *testing.T, e PublicActivityEntry) map[string]any {
	t.Helper()
	b, err := json.Marshal(e)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	return m
}

func (w *publicWorld) byName(t *testing.T, items []PublicActivityEntry, name string) PublicActivityEntry {
	t.Helper()
	for _, e := range items {
		if e.ID == w.ev[name] {
			return e
		}
	}
	t.Fatalf("event %s (%d) is not in the feed", name, w.ev[name])
	return PublicActivityEntry{}
}

// TestPublicActivity_FeedBounds — row 74: the issue feed holds its own
// events, the comments created on it and the links it is either end of,
// the incoming link from a project the reader is not a member of included;
// the project feed holds the events written in the project; the reader's
// feed the projects he sees within the key's scope. Newest first by event
// id, against the times; only the web UI's types. The cursor walks the
// whole feed without a loss or a repeat. A page with no event is an empty
// array: past the end of a feed, and the reader's feed when the key's scope
// holds no project he sees.
func TestPublicActivity_FeedBounds(t *testing.T) {
	w := newPublicWorld(t)
	ctxA := w.readerCtx(w.a)

	issueFeed := w.list(t, ctxA, PublicFeed{Kind: PublicFeedIssue, IssueID: w.a1, ProjectID: w.a})
	want := w.ids("created", "claimed", "updated", "unresolved", "commentEdited", "commentDeleted", "linkOut",
		"linkHiddenPeople", "linkInCreated", "linkInDeleted", "reparented")
	if got := publicEntryIDs(issueFeed); !slices.Equal(got, want) {
		t.Errorf("issue feed %v, want %v (newest id first)", got, want)
	}
	if slices.Contains(publicEntryIDs(issueFeed), w.ev["linkInCreated"]) == false {
		t.Error("the issue feed lost the incoming link from the hidden project")
	}
	// The times run against the ids: the newest id is the oldest time.
	if len(issueFeed) > 1 && !issueFeed[0].OccurredAt.Before(issueFeed[len(issueFeed)-1].OccurredAt) {
		t.Fatal("the world's times do not diverge from its ids")
	}

	projectFeed := w.list(t, ctxA, PublicFeed{Kind: PublicFeedProject, ProjectID: w.a})
	wantProject := w.ids("created", "claimed", "updated", "unresolved", "commentEdited", "commentDeleted", "linkOut",
		"linkHiddenPeople", "reparented", "sibling")
	if got := publicEntryIDs(projectFeed); !slices.Equal(got, wantProject) {
		t.Errorf("project feed %v, want %v", got, wantProject)
	}

	if got := publicEntryIDs(w.list(t, ctxA, PublicFeed{Kind: PublicFeedMe})); !slices.Equal(got, wantProject) {
		t.Errorf("my feed with a key of A %v, want the events of A only %v", got, wantProject)
	}
	all := publicEntryIDs(w.list(t, w.readerCtx(), PublicFeed{Kind: PublicFeedMe}))
	if !slices.Contains(all, w.ev["inX"]) || slices.Contains(all, w.ev["linkInCreated"]) {
		t.Errorf("my feed with a key of every project %v: want the event of X, not the event of H", all)
	}
	for _, e := range issueFeed {
		if e.ID == w.ev["auditOnly"] {
			t.Error("the feed shows an audit-only type")
		}
	}

	// An empty page goes on the wire as [], never null (the List
	// envelope), and ends the feed.
	oldest := w.ev[w.order[0]]
	for _, c := range []struct {
		name   string
		ctx    context.Context
		feed   PublicFeed
		cursor *int64
	}{
		{"past the end of the project feed", ctxA, PublicFeed{Kind: PublicFeedProject, ProjectID: w.a}, &oldest},
		{"my feed with a key of a project the reader is not a member of", w.readerCtx(w.h), PublicFeed{Kind: PublicFeedMe}, nil},
	} {
		items, next, err := w.store.ListPublicActivity(c.ctx, c.feed, c.cursor, 10)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if b, err := json.Marshal(items); err != nil || string(b) != "[]" || next != nil {
			t.Errorf("%s: items %s (%v), next %v; want [] and no cursor", c.name, b, err, next)
		}
	}
}

// TestPublicActivity_Forms — row 75: creation is a snapshot in newValue;
// a claim has oldValue and newValue; issue.updated is its changes alone; a
// comment's body is its current text, a deleted one the marker; user text
// is not masked.
func TestPublicActivity_Forms(t *testing.T) {
	w := newPublicWorld(t)
	feed := w.list(t, w.readerCtx(w.a), PublicFeed{Kind: PublicFeedIssue, IssueID: w.a1, ProjectID: w.a})

	created := wire(t, w.byName(t, feed, "created"))
	if _, ok := created["newValue"].(map[string]any); !ok {
		t.Errorf("creation: newValue %v, want the snapshot", created["newValue"])
	}
	for _, k := range []string{"oldValue", "changes"} {
		if _, has := created[k]; has {
			t.Errorf("creation carries %s", k)
		}
	}
	claimed := wire(t, w.byName(t, feed, "claimed"))
	for _, k := range []string{"oldValue", "newValue"} {
		if _, ok := claimed[k].(map[string]any); !ok {
			t.Errorf("claim: %s = %v, want an object", k, claimed[k])
		}
	}
	updated := wire(t, w.byName(t, feed, "updated"))
	for _, k := range []string{"field", "oldValue", "newValue"} {
		if _, has := updated[k]; has {
			t.Errorf("issue.updated carries a top-level %s", k)
		}
	}
	changes, _ := updated["changes"].([]any)
	if len(changes) != 2 {
		t.Fatalf("issue.updated changes %v, want two", updated["changes"])
	}
	// User text naming an issue out of the key's scope is user text.
	if title := changes[1].(map[string]any); title["oldValue"] != "see "+w.x1 {
		t.Errorf("the title change %v was edited", title)
	}
	if body := w.byName(t, feed, "commentEdited").NewValue.(map[string]any)["body"]; body != "the edited text" {
		t.Errorf("an edited comment's body %v, want the current text", body)
	}
	if body := w.byName(t, feed, "commentDeleted").NewValue.(map[string]any)["body"]; body != commentDeletedText {
		t.Errorf("a deleted comment's body %v, want %q", body, commentDeletedText)
	}
}

// TestPublicActivity_ScopeMasking — row 76: an issue out of the key's
// scope is the marker, also inside a link's composite id; its project is
// null; lists keep their length. With a key of every project it is shown.
func TestPublicActivity_ScopeMasking(t *testing.T) {
	w := newPublicWorld(t)
	feed := w.list(t, w.readerCtx(w.a), PublicFeed{Kind: PublicFeedIssue, IssueID: w.a1, ProjectID: w.a})

	out := w.byName(t, feed, "linkOut")
	if want := w.a1 + "::" + hiddenMarker + "::blocks"; out.Entity.ID != want {
		t.Errorf("link out of scope: entity %q, want %q", out.Entity.ID, want)
	}
	nv := out.NewValue.(map[string]any)
	if nv["toId"] != hiddenMarker {
		t.Errorf("toId %v, want the marker", nv["toId"])
	}
	assertNullKey(t, "toProjectId", nv, "toProjectId")
	parents := w.byName(t, feed, "reparented").OldValue.(map[string]any)["parentIds"].([]any)
	if len(parents) != 2 || parents[0] != w.a2 || parents[1] != hiddenMarker {
		t.Errorf("parentIds %v, want [%s %s]", parents, w.a2, hiddenMarker)
	}
	b, _ := json.Marshal(feed)
	if strings.Contains(strings.ReplaceAll(string(b), "see "+w.x1, ""), w.x1) || strings.Contains(string(b), w.x.String()) {
		t.Errorf("the page names the issue or project out of the key's scope: %s", b)
	}

	wide := w.list(t, w.readerCtx(), PublicFeed{Kind: PublicFeedIssue, IssueID: w.a1, ProjectID: w.a})
	if id := w.byName(t, wide, "linkOut").Entity.ID; id != w.a1+"::"+w.x1+"::blocks" {
		t.Errorf("with a key of every project the link is %q, want it whole", id)
	}
}

// TestPublicActivity_HiddenProjectEvent — row 77: the incoming link of a
// project out of reach keeps exactly its closed list of members.
func TestPublicActivity_HiddenProjectEvent(t *testing.T) {
	w := newPublicWorld(t)
	var departedInH bool
	if err := w.pool.QueryRow(context.Background(), `SELECT NOT `+authz.PersonInProjectExpr("$1::uuid", "$2::uuid"), w.y, w.h).Scan(&departedInH); err != nil {
		t.Fatal(err)
	}
	if !departedInH {
		t.Fatal("Y is in the context of H: the world does not exercise the departed mark")
	}
	link := hiddenMarker + "::" + w.a1 + "::blocks"
	wantValue := map[string]any{"fromId": hiddenMarker, "toId": w.a1, "type": "blocks"}
	for _, c := range []struct {
		name, has, hasNot string
		actorShown        bool
	}{
		{"linkInCreated", "newValue", "oldValue", false},
		{"linkInDeleted", "oldValue", "newValue", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			feed := w.list(t, w.readerCtx(w.a), PublicFeed{Kind: PublicFeedIssue, IssueID: w.a1, ProjectID: w.a})
			m := wire(t, w.byName(t, feed, c.name))
			keys := keysOfMap(m)
			want := []string{"actor", "entity", "id", c.has, "occurredAt", "projectId", "spaceId", "summary", "type"}
			slices.Sort(want)
			if !slices.Equal(keys, want) {
				t.Errorf("members %v, want %v", keys, want)
			}
			for _, k := range []string{"projectId", "spaceId", "summary"} {
				assertNullKey(t, k, m, k)
			}
			entity := m["entity"].(map[string]any)
			if entity["type"] != "dep" || entity["id"] != link {
				t.Errorf("entity %v, want dep %s", entity, link)
			}
			assertNullKey(t, "projectIdPrefix", entity, "projectIdPrefix")
			if v := m[c.has].(map[string]any); fmt.Sprint(v) != fmt.Sprint(wantValue) {
				t.Errorf("%s %v, want %v", c.has, v, wantValue)
			}
			if c.actorShown {
				actor, _ := m["actor"].(map[string]any)
				if actor == nil || actor["username"] != w.yName {
					t.Errorf("actor %v, want Y", m["actor"])
				}
				if _, has := actor["departed"]; has {
					t.Errorf("the actor carries departed: %v", actor)
				}
			} else {
				assertNullKey(t, "actor", m, "actor")
			}
			b, _ := json.Marshal(m)
			for _, leak := range []string{w.h.String(), w.hPre, w.ghost.String(), w.ghostName, "kept"} {
				if strings.Contains(string(b), leak) {
					t.Errorf("the record names %q: %s", leak, b)
				}
			}
		})
	}
}

func keysOfMap(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// seedUnclaimBy writes, under name, an issue.unclaimed of a1 whose actor
// the row names without a user id: the system actor (the stale-lock
// reaper's form), or a person recorded by name only.
func (w *publicWorld) seedUnclaimBy(t *testing.T, name, actorName, actorType string) {
	t.Helper()
	var id int64
	if err := w.pool.QueryRow(context.Background(), `
INSERT INTO events (occurred_at, type, actor, actor_user_id, actor_type,
                    entity_type, entity_id, project_id, field, old_data, new_data, payload)
VALUES (now(), 'issue.unclaimed', $1, NULL, $2, 'issue', $3, $4, 'lockedBy',
        '{"lockedBy": "session-1", "lockedAt": null}'::jsonb,
        '{"lockedBy": null, "lockedAt": null}'::jsonb, '{}'::jsonb)
RETURNING id`, actorName, actorType, w.a1, w.a).Scan(&id); err != nil {
		t.Fatalf("seed %s: %v", name, err)
	}
	t.Cleanup(func() {
		_, _ = w.pool.Exec(context.Background(), `DELETE FROM events WHERE id = $1`, id)
	})
	w.ev[name] = id
}

// TestPublicActivity_People — row 78: each reference to a person is
// checked on its own; a hidden or unresolved one is null; a summary built
// from a hidden actor is null; neither the name nor the id of the hidden
// person is anywhere in the page. An actor recorded without a user id: the
// system actor is no person and is shown with its summary; a person
// recorded by name only passes the rule of people by that name.
func TestPublicActivity_People(t *testing.T) {
	w := newPublicWorld(t)
	w.seedUnclaimBy(t, "bySystem", "system", "system")
	w.seedUnclaimBy(t, "byVisibleName", w.ownerName, "human")
	w.seedUnclaimBy(t, "byHiddenName", w.ghostName, "human")
	feed := w.list(t, w.readerCtx(w.a), PublicFeed{Kind: PublicFeedIssue, IssueID: w.a1, ProjectID: w.a})

	created := w.byName(t, feed, "created")
	if created.Actor == nil || created.Actor.Username != w.ownerName || created.Summary == nil {
		t.Errorf("creation: actor %v, summary %v; want the visible owner and a summary", created.Actor, created.Summary)
	}
	snap := created.NewValue.(map[string]any)
	assertNullKey(t, "created assignee", snap, "assignee")
	assertNullKey(t, "created acceptedBy", snap, "acceptedBy")

	claimed := w.byName(t, feed, "claimed")
	assertNullKey(t, "claim old assignee", claimed.OldValue.(map[string]any), "assignee")
	if a := claimed.NewValue.(map[string]any)["assignee"]; a != w.ownerName {
		t.Errorf("claim new assignee %v, want the visible %s", a, w.ownerName)
	}
	updated := w.byName(t, feed, "updated")
	if c := updated.Changes[0]; c.OldValue != w.ownerName || c.NewValue != nil {
		t.Errorf("assignee change %v → %v, want %s → null", c.OldValue, c.NewValue, w.ownerName)
	}
	if c := w.byName(t, feed, "unresolved").Changes[0]; c.NewValue != nil {
		t.Errorf("an assignee that names no user: %v, want null", c.NewValue)
	}
	if a := w.byName(t, feed, "commentEdited").NewValue.(map[string]any)["author"]; a != w.ownerName {
		t.Errorf("visible comment author %v", a)
	}
	deleted := w.byName(t, feed, "commentDeleted")
	if deleted.Actor != nil || deleted.Summary != nil {
		t.Errorf("hidden comment author: actor %v summary %v, want null", deleted.Actor, deleted.Summary)
	}
	assertNullKey(t, "hidden comment author", deleted.NewValue.(map[string]any), "author")

	hp := w.byName(t, feed, "linkHiddenPeople")
	if hp.Actor != nil || hp.Summary != nil {
		t.Errorf("link by a hidden person: actor %v, summary %v, want null", hp.Actor, hp.Summary)
	}
	assertNullKey(t, "link creator", hp.NewValue.(map[string]any), "createdBy")
	if out := w.byName(t, feed, "linkOut").NewValue.(map[string]any)["createdBy"]; out != w.owner.String() {
		t.Errorf("a visible link creator %v, want %s", out, w.owner)
	}

	if sys := w.byName(t, feed, "bySystem"); sys.Actor == nil || sys.Actor.Type != "system" || sys.Actor.UserID != nil || sys.Summary == nil {
		t.Errorf("system actor: actor %+v, summary %v; want the system actor without a user id and a summary", sys.Actor, sys.Summary)
	}
	if v := w.byName(t, feed, "byVisibleName"); v.Actor == nil || v.Actor.Username != w.ownerName || v.Actor.UserID != nil || v.Summary == nil {
		t.Errorf("a visible person by name only: actor %+v, summary %v; want %s without a user id and a summary", v.Actor, v.Summary, w.ownerName)
	}
	if h := w.byName(t, feed, "byHiddenName"); h.Actor != nil || h.Summary != nil {
		t.Errorf("a hidden person by name only: actor %+v, summary %v; want null", h.Actor, h.Summary)
	}

	b, _ := json.Marshal(feed)
	for _, leak := range []string{w.ghost.String(), w.ghostName} {
		if strings.Contains(string(b), leak) {
			t.Errorf("the page names the hidden person %q", leak)
		}
	}
}

// TestPublicActivity_StatementsDoNotGrow — row 79: a page of 5 records and
// a page of 50, with people and masked references, send the same number of
// statements.
func TestPublicActivity_StatementsDoNotGrow(t *testing.T) {
	pool, tracer := newTracedProgressPool(t)
	owner, ownerName := testsupport.SeedUser(t, pool, "user")
	reader, _ := testsupport.SeedUser(t, pool, "user")
	ghost, ghostName := testsupport.SeedUser(t, pool, "user")
	h, hPre := testsupport.SeedProject(t, pool, owner, "pch")
	hEnd := testsupport.SeedIssue(t, pool, h, owner, hPre+"-1", "hidden", "open", 2)
	store := NewStore(pool)
	ctx := func(p uuid.UUID) context.Context {
		c := auth.WithUserRole(auth.WithUserID(context.Background(), reader), "user")
		c = auth.WithAPIKeyID(c, uuid.New())
		c = auth.WithKeyGrant(c, apikeys.Grant{Level: apikeys.LevelRead, Scope: apikeys.Scope{Mode: apikeys.ScopeProjects, Projects: []uuid.UUID{p}}})
		return authz.WithRequestCache(c)
	}
	seedPage := func(n int) uuid.UUID {
		p, pre := testsupport.SeedProject(t, pool, owner, fmt.Sprintf("pc%d", n))
		testsupport.AddProjectMember(t, pool, p, reader, "member")
		for i := 1; i <= n; i++ {
			id := testsupport.SeedIssue(t, pool, p, owner, fmt.Sprintf("%s-%d", pre, i), "row", "open", 2)
			actor, name := owner, ownerName
			if i%2 == 0 {
				actor, name = ghost, ghostName
			}
			seedRefEvent(t, pool, actor, name, refEvent{typ: "dependency.created", entityType: "dep",
				entityID: id + "::" + hEnd + "::blocks", projectID: p,
				newData: map[string]any{"fromId": id, "toId": hEnd, "type": "blocks", "createdBy": ghost.String(),
					"fromProjectId": p.String(), "toProjectId": h.String()}})
		}
		return p
	}
	p5, p50 := seedPage(5), seedPage(50)
	measure := func(p uuid.UUID, want int) int {
		var items []PublicActivityEntry
		var err error
		c := ctx(p)
		queries := tracer.record(func() {
			items, _, err = store.ListPublicActivity(c, PublicFeed{Kind: PublicFeedProject, ProjectID: p}, nil, 100)
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(items) != want {
			t.Fatalf("a page of %d records, want %d", len(items), want)
		}
		for _, e := range items {
			if !strings.Contains(e.Entity.ID, hiddenMarker) {
				t.Fatalf("record %d is not masked: the page does not exercise the masking", e.ID)
			}
		}
		return len(queries)
	}
	if five, fifty := measure(p5, 5), measure(p50, 50); five != fifty {
		t.Errorf("a page of 5 records sent %d statements, a page of 50 %d", five, fifty)
	}
}

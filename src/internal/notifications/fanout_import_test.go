package notifications_test

// fanout_import_test.go — matrix row 22 (INV-26, SC-007): what an issue the
// issue-tree import creates delivers, by target status and recipient role.
//
// External test package for the reason outcome_fanout_test.go gives: the
// rows must come from the real create path (issues.Store.CreateIssue with
// CreateIssueInput.Import), and internal/issues imports this package.
//
// Pushes are read where the sender takes them from: a notification row owes
// a device a push exactly when its push_state is 'pending'; the outbox
// delivers those rows and no others.

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"skein-api/internal/issues"
	"skein-api/internal/notifications"
	"skein-api/internal/testsupport"
)

type importFanEnv struct {
	pool      *pgxpool.Pool
	store     *issues.Store
	projectID uuid.UUID
	prefix    string
	component uuid.UUID
	caller    uuid.UUID
	actor     issues.Actor
	// roles
	assignee     uuid.UUID
	assigneeName string
	mentioned    uuid.UUID
	mentionName  string
	projWatcher  uuid.UUID
	compWatcher  uuid.UUID
}

func newImportFanEnv(t *testing.T) *importFanEnv {
	t.Helper()
	ctx := context.Background()
	pool := testsupport.NewTestPool(t)
	e := &importFanEnv{pool: pool, store: issues.NewStore(pool)}
	var callerName string
	e.caller, callerName = testsupport.SeedUser(t, pool, "user")
	e.assignee, e.assigneeName = testsupport.SeedUser(t, pool, "user")
	e.mentioned, e.mentionName = testsupport.SeedUser(t, pool, "user")
	e.projWatcher, _ = testsupport.SeedUser(t, pool, "user")
	e.compWatcher, _ = testsupport.SeedUser(t, pool, "user")
	e.actor = issues.HumanActor(e.caller, callerName)
	e.projectID, e.prefix = testsupport.SeedProject(t, pool, e.caller, "ifn")
	for _, u := range []uuid.UUID{e.assignee, e.mentioned, e.projWatcher, e.compWatcher} {
		testsupport.AddProjectMember(t, pool, e.projectID, u, "member")
	}

	e.component = uuid.Must(uuid.NewRandom())
	if _, err := pool.Exec(ctx, `
INSERT INTO components (id, project_id, name, description, paths, archived_at, created_by, created_at, updated_at)
VALUES ($1, $2, 'imports', '', '[]'::jsonb, NULL, $3, now(), now())`, e.component, e.projectID, e.caller); err != nil {
		t.Fatalf("seed component: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO project_watchers (project_id, user_id) VALUES ($1, $2)`,
		e.projectID, e.projWatcher); err != nil {
		t.Fatalf("seed project watcher: %v", err)
	}
	filter, _ := json.Marshal(map[string]any{"components": []string{e.component.String()}})
	if _, err := pool.Exec(ctx, `
INSERT INTO custom_watchers (id, user_id, name, filter, created_at)
VALUES ($1, $2, 'component', $3::jsonb, now())`, uuid.Must(uuid.NewRandom()), e.compWatcher, filter); err != nil {
		t.Fatalf("seed component watcher: %v", err)
	}
	// "New issue" reaches watchers only with its feed switched on (it is
	// off by default and has no push), so both watchers switch it on: a
	// watcher row is then what an ordinary create writes, and what the
	// import must write or withhold.
	on := true
	notifs := notifications.NewStore(pool)
	for _, u := range []uuid.UUID{e.projWatcher, e.compWatcher} {
		if _, err := notifs.UpdateReasonPrefs(t.Context(), u, notifications.UpdateReasonPrefsInput{
			Reasons: []notifications.ReasonChannelUpdate{{Reason: string(notifications.ReasonKeyIssueCreated), Feed: &on}},
		}); err != nil {
			t.Fatalf("switch on the new-issue feed: %v", err)
		}
	}
	return e
}

// create creates an issue by the caller, assigned to the assignee, in the
// component, mentioning the mentioned user; imported when imp is not nil.
func (e *importFanEnv) create(t *testing.T, imp *issues.ImportCreate) string {
	t.Helper()
	assignee := e.assigneeName
	dto, err := e.store.CreateIssue(t.Context(), e.projectID, e.prefix, "counter", issues.CreateIssueInput{
		Title: "fan-out", Type: "task", Priority: 2,
		Description:          "for @" + e.mentionName,
		Assignee:             &assignee,
		ComponentIDs:         []uuid.UUID{e.component},
		ComponentIDsExplicit: true,
		Import:               imp,
	}, e.caller, e.actor)
	if err != nil {
		t.Fatalf("CreateIssue: %v", err)
	}
	return dto.ID
}

// delivery is what one recipient got for one issue: notification rows and
// the pushes those rows owe.
type delivery struct{ Rows, Pushes int }

func (e *importFanEnv) deliveries(t *testing.T, issueID string) map[string]delivery {
	t.Helper()
	roles := map[uuid.UUID]string{
		e.caller: "caller", e.assignee: "assignee", e.mentioned: "mentioned",
		e.projWatcher: "project watcher", e.compWatcher: "component watcher",
	}
	out := map[string]delivery{}
	for u, role := range roles {
		var d delivery
		if err := e.pool.QueryRow(context.Background(), `
SELECT count(*), count(*) FILTER (WHERE n.push_state = 'pending')
  FROM notifications n JOIN events ev ON ev.id = n.event_id
 WHERE n.user_id = $1 AND ev.entity_type = 'issue' AND ev.entity_id = $2`, u, issueID).Scan(&d.Rows, &d.Pushes); err != nil {
			t.Fatalf("read deliveries: %v", err)
		}
		out[role] = d
	}
	return out
}

// TestFanOut_ImportStatusByRole — row 22. An imported open or in_progress
// issue delivers what an ordinary create delivers, except the assignment
// push (the import's summary push replaces it); an imported closed,
// deferred or standing issue delivers nothing to anybody.
func TestFanOut_ImportStatusByRole(t *testing.T) {
	e := newImportFanEnv(t)

	ordinary := map[string]delivery{
		"caller":            {0, 0},
		"assignee":          {1, 1},
		"mentioned":         {1, 1},
		"project watcher":   {1, 0},
		"component watcher": {1, 0},
	}
	if got := e.deliveries(t, e.create(t, nil)); fmt.Sprint(got) != fmt.Sprint(ordinary) {
		t.Fatalf("precondition: an ordinary create delivers %v, want %v", got, ordinary)
	}

	live := map[string]delivery{
		"caller":            {0, 0},
		"assignee":          {1, 0},
		"mentioned":         {1, 1},
		"project watcher":   {1, 0},
		"component watcher": {1, 0},
	}
	silent := map[string]delivery{
		"caller":            {0, 0},
		"assignee":          {0, 0},
		"mentioned":         {0, 0},
		"project watcher":   {0, 0},
		"component watcher": {0, 0},
	}
	for _, tc := range []struct {
		imp  issues.ImportCreate
		want map[string]delivery
	}{
		{issues.ImportCreate{Status: issues.StatusOpen}, live},
		{issues.ImportCreate{Status: issues.StatusInProgress}, live},
		{issues.ImportCreate{Status: issues.StatusClosed, CloseOutcome: issues.CloseOutcomeDone}, silent},
		{issues.ImportCreate{Status: issues.StatusDeferred}, silent},
		{issues.ImportCreate{Status: issues.StatusStanding}, silent},
	} {
		t.Run(tc.imp.Status, func(t *testing.T) {
			imp := tc.imp
			imp.ImportID = "imp-fan-" + tc.imp.Status
			if got := e.deliveries(t, e.create(t, &imp)); fmt.Sprint(got) != fmt.Sprint(tc.want) {
				t.Errorf("imported %s delivers %v, want %v", tc.imp.Status, got, tc.want)
			}
		})
	}
}

package issues

// create_target_status_test.go — the create of an issue of the issue-tree
// import (CreateIssueInput.Import), matrix rows 18, 19 and 20: the target
// status in one insert (R-8, INV-24, SC-007), the reminder sets (INV-24),
// the id issued in advance and the closed parent of the import (R-8).

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"skein-api/internal/review"
)

// tsEnv: alice creates in her project; bob, a member, is the assignee.
// alice's preferences switch the review mechanic on with the flag on by
// default, so an ordinary close of an issue she delegated is in her
// unreviewed set — the comparison the import must differ from — and
// switch on the unsubscription at close; bob has no preferences, which
// counts as on.
type tsEnv struct {
	t      *testing.T
	pool   *pgxpool.Pool
	store  *Store
	alice  uuid.UUID
	aName  string
	bob    uuid.UUID
	bName  string
	pid    uuid.UUID
	prefix string
}

func newTSEnv(t *testing.T) *tsEnv {
	t.Helper()
	pool := newTestPool(t)
	e := &tsEnv{t: t, pool: pool, store: NewStore(pool)}
	e.alice = seedUser(t, pool)
	e.bob = seedUser(t, pool)
	e.aName = readUsername(t, pool, e.alice)
	e.bName = readUsername(t, pool, e.bob)
	e.pid, e.prefix = seedProject(t, pool, e.alice)
	addMember(t, pool, e.pid, e.bob, e.alice)
	if _, err := pool.Exec(context.Background(), `
INSERT INTO user_notification_prefs (user_id, review_required_default, review_mechanic_enabled, unwatch_on_close, updated_at)
VALUES ($1, true, true, true, now())
ON CONFLICT (user_id) DO UPDATE SET review_required_default = true, review_mechanic_enabled = true, unwatch_on_close = true`, e.alice); err != nil {
		t.Fatalf("set alice's review preferences: %v", err)
	}
	return e
}

func (e *tsEnv) actor() Actor { return HumanActor(e.alice, e.aName) }

// create creates an issue assigned to bob, imported when imp is not nil.
func (e *tsEnv) create(title string, imp *ImportCreate, mutate func(*CreateIssueInput)) (string, error) {
	e.t.Helper()
	assignee := e.bName
	in := CreateIssueInput{Title: title, Type: "task", Priority: 2, Assignee: &assignee, Import: imp}
	if mutate != nil {
		mutate(&in)
	}
	dto, err := e.store.CreateIssue(e.t.Context(), e.pid, e.prefix, "counter", in, e.alice, e.actor())
	if err != nil {
		return "", err
	}
	return dto.ID, nil
}

func (e *tsEnv) mustCreate(title string, imp *ImportCreate, mutate func(*CreateIssueInput)) string {
	e.t.Helper()
	id, err := e.create(title, imp, mutate)
	if err != nil {
		e.t.Fatalf("create %q: %v", title, err)
	}
	return id
}

func (e *tsEnv) version(id string) int {
	e.t.Helper()
	var v int
	if err := e.pool.QueryRow(context.Background(), `SELECT version FROM issues WHERE id = $1`, id).Scan(&v); err != nil {
		e.t.Fatalf("read version of %s: %v", id, err)
	}
	return v
}

// importedRow is the part of an issue the comparison of R-8 reads.
type importedRow struct {
	Status         string
	CloseOutcome   *string
	ClosedReason   *string
	ClosedAt       bool
	StartedAt      bool
	LockedBy       *string
	AcceptedAt     bool
	AcceptedBy     *uuid.UUID
	ReviewRequired bool
	Watchers       int
}

func (e *tsEnv) row(id string) importedRow {
	e.t.Helper()
	var r importedRow
	err := e.pool.QueryRow(context.Background(), `
SELECT status, close_outcome, closed_reason, closed_at IS NOT NULL, started_at IS NOT NULL, locked_by,
       accepted_at IS NOT NULL, accepted_by, review_required,
       (SELECT count(*) FROM issue_watchers w WHERE w.issue_id = i.id)
  FROM issues i WHERE i.id = $1`, id).Scan(&r.Status, &r.CloseOutcome, &r.ClosedReason, &r.ClosedAt,
		&r.StartedAt, &r.LockedBy, &r.AcceptedAt, &r.AcceptedBy, &r.ReviewRequired, &r.Watchers)
	if err != nil {
		e.t.Fatalf("read row %s: %v", id, err)
	}
	return r
}

// eventsOf lists the issue events of id: type, reason and the importId of
// the payload.
func (e *tsEnv) eventsOf(id string) [][3]string {
	e.t.Helper()
	rows, err := e.pool.Query(context.Background(), `
SELECT type, coalesce(reason, ''), coalesce(payload->>'importId', '')
  FROM events WHERE entity_type = 'issue' AND entity_id = $1 ORDER BY id`, id)
	if err != nil {
		e.t.Fatalf("read events of %s: %v", id, err)
	}
	defer rows.Close()
	var out [][3]string
	for rows.Next() {
		var ev [3]string
		if err := rows.Scan(&ev[0], &ev[1], &ev[2]); err != nil {
			e.t.Fatal(err)
		}
		out = append(out, ev)
	}
	return out
}

func strp(s string) *string { return &s }

// TestCreate_ImportTargetStatus — matrix row 18 (R-8, INV-24, SC-007): for
// each target status the imported row equals the row of an ordinary
// create followed by the ordinary transition, except what INV-24 names:
// an issue imported closed, deferred or standing is accepted by its
// assignee and does not require review unless the manifest asks. No lock
// is taken; the issue has exactly one event, issue.created, with the mark
// of the import.
func TestCreate_ImportTargetStatus(t *testing.T) {
	e := newTSEnv(t)
	ctx := context.Background()
	target := e.mustCreate("the original", nil, nil)

	cases := []struct {
		name       string
		imp        ImportCreate
		ordinary   func(id string) // the transition after an ordinary create
		standing   bool            // the ordinary path creates it standing
		terminalis bool
	}{
		{name: "in_progress", imp: ImportCreate{Status: StatusInProgress},
			ordinary: func(id string) {
				if _, err := e.store.UpdateStatus(ctx, id, UpdateStatusInput{ExpectedVersion: e.version(id), Status: StatusInProgress}, e.actor()); err != nil {
					t.Fatalf("ordinary in_progress: %v", err)
				}
			}},
		{name: "deferred", imp: ImportCreate{Status: StatusDeferred}, terminalis: true,
			ordinary: func(id string) {
				if _, err := e.store.UpdateStatus(ctx, id, UpdateStatusInput{ExpectedVersion: e.version(id), Status: StatusDeferred}, e.actor()); err != nil {
					t.Fatalf("ordinary deferred: %v", err)
				}
			}},
		{name: "closed done", imp: ImportCreate{Status: StatusClosed, CloseOutcome: CloseOutcomeDone, ClosedReason: "finished"}, terminalis: true,
			ordinary: func(id string) {
				if _, err := e.store.Close(ctx, CloseInput{ID: id, ExpectedVersion: e.version(id), Reason: "finished",
					CloseOutcome: strp(CloseOutcomeDone), Actor: e.actor()}); err != nil {
					t.Fatalf("ordinary close: %v", err)
				}
			}},
		{name: "closed without a reason", imp: ImportCreate{Status: StatusClosed, CloseOutcome: CloseOutcomeDone}, terminalis: true,
			ordinary: func(id string) {
				if _, err := e.store.Close(ctx, CloseInput{ID: id, ExpectedVersion: e.version(id),
					CloseOutcome: strp(CloseOutcomeDone), Actor: e.actor()}); err != nil {
					t.Fatalf("ordinary close without a reason: %v", err)
				}
			}},
		{name: "closed duplicate", imp: ImportCreate{Status: StatusClosed, CloseOutcome: CloseOutcomeDuplicate, ClosedReason: "same as the original"}, terminalis: true,
			ordinary: func(id string) {
				if _, err := e.store.Close(ctx, CloseInput{ID: id, ExpectedVersion: e.version(id), Reason: "same as the original",
					CloseOutcome: strp(CloseOutcomeDuplicate), CloseTarget: target,
					DependenciesCaller: &DependenciesCaller{UserID: e.alice, Role: "user"}, Actor: e.actor()}); err != nil {
					t.Fatalf("ordinary close as duplicate: %v", err)
				}
			}},
		{name: "standing", imp: ImportCreate{Status: StatusStanding}, standing: true, terminalis: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ordinary := e.mustCreate("ordinary "+tc.name, nil, func(in *CreateIssueInput) { in.Standing = tc.standing })
			if tc.ordinary != nil {
				tc.ordinary(ordinary)
			}
			imp := tc.imp
			imp.ImportID = "imp-" + tc.name
			imported := e.mustCreate("imported "+tc.name, &imp, nil)

			want, got := e.row(ordinary), e.row(imported)
			if tc.terminalis {
				// INV-24: accepted by the assignee, no review by default.
				if !got.AcceptedAt || got.AcceptedBy == nil || *got.AcceptedBy != e.bob {
					t.Errorf("imported %s: accepted %v by %v, want accepted by the assignee", tc.name, got.AcceptedAt, got.AcceptedBy)
				}
				if got.ReviewRequired {
					t.Errorf("imported %s: review_required is on, want off without an explicit flag", tc.name)
				}
				want.AcceptedAt, want.AcceptedBy, want.ReviewRequired = got.AcceptedAt, got.AcceptedBy, got.ReviewRequired
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("imported row %+v\nordinary row %+v", got, want)
			}
			if got.ClosedAt && got.Watchers != 0 {
				t.Errorf("imported %s keeps %d automatic subscriptions, want none", tc.name, got.Watchers)
			}
			if got.LockedBy != nil {
				t.Errorf("imported %s holds a lock %q", tc.name, *got.LockedBy)
			}

			evs := e.eventsOf(imported)
			wantEv := [][3]string{{EventIssueCreated, "import " + imp.ImportID, imp.ImportID}}
			if fmt.Sprint(evs) != fmt.Sprint(wantEv) {
				t.Errorf("events of the imported issue %v, want exactly %v", evs, wantEv)
			}
		})
	}

	t.Run("explicit reviewRequired is kept", func(t *testing.T) {
		on := true
		id := e.mustCreate("imported closed for review",
			&ImportCreate{ImportID: "imp-review", Status: StatusClosed, CloseOutcome: CloseOutcomeDone},
			func(in *CreateIssueInput) { in.ReviewRequired = &on })
		if !e.row(id).ReviewRequired {
			t.Error("review_required off despite the explicit flag of the manifest")
		}
	})
}

// unreviewedMember runs the unreviewed fragment for the author against one
// issue, as unacceptedMember does for the assignee.
func unreviewedMember(t *testing.T, pool *pgxpool.Pool, issueID string, author uuid.UUID) bool {
	t.Helper()
	params := []any{}
	bind := func(v any) string {
		params = append(params, v)
		return fmt.Sprintf("$%d", len(params))
	}
	pred := review.UnreviewedPredicate(bind, review.UnreviewedArgs{Alias: "i", CallerID: author})
	idPh := bind(issueID)
	var member bool
	sql := "SELECT EXISTS (SELECT 1 FROM issues i WHERE i.id = " + idPh + " AND " + pred + ")"
	if err := pool.QueryRow(context.Background(), sql, params...).Scan(&member); err != nil {
		t.Fatalf("running the unreviewed fragment: %v\nSQL: %s", err, sql)
	}
	return member
}

// TestCreate_ImportOutOfReminderSets — matrix row 19 (INV-24): issues
// imported closed, deferred or standing are in neither the author's
// unreviewed set nor the assignee's unaccepted set, read through the
// fragments the reminders select by; the ordinary counterparts are.
func TestCreate_ImportOutOfReminderSets(t *testing.T) {
	e := newTSEnv(t)
	ctx := context.Background()

	openOrdinary := e.mustCreate("ordinary open", nil, nil)
	if !unacceptedMember(t, e.pool, openOrdinary, e.bob) {
		t.Fatal("precondition: an ordinary delegated open issue is not in the unaccepted set")
	}
	closedOrdinary := e.mustCreate("ordinary closed", nil, nil)
	if _, err := e.store.Close(ctx, CloseInput{ID: closedOrdinary, ExpectedVersion: e.version(closedOrdinary),
		Reason: "done", CloseOutcome: strp(CloseOutcomeDone), Actor: e.actor()}); err != nil {
		t.Fatalf("ordinary close: %v", err)
	}
	if !unreviewedMember(t, e.pool, closedOrdinary, e.alice) {
		t.Fatal("precondition: an ordinary delegated closed issue is not in the unreviewed set")
	}

	for _, imp := range []ImportCreate{
		{ImportID: "imp-sets", Status: StatusClosed, CloseOutcome: CloseOutcomeDone},
		{ImportID: "imp-sets", Status: StatusDeferred},
		{ImportID: "imp-sets", Status: StatusStanding},
	} {
		id := e.mustCreate("imported "+imp.Status, &imp, nil)
		if unacceptedMember(t, e.pool, id, e.bob) {
			t.Errorf("imported %s is in the assignee's unaccepted set", imp.Status)
		}
		if unreviewedMember(t, e.pool, id, e.alice) {
			t.Errorf("imported %s is in the author's unreviewed set", imp.Status)
		}
	}
}

func (e *tsEnv) counters(parent string) (project int, child *int) {
	e.t.Helper()
	ctx := context.Background()
	if err := e.pool.QueryRow(ctx, `SELECT counter FROM project_counters WHERE project_id = $1`, e.pid).Scan(&project); err != nil {
		e.t.Fatalf("read project counter: %v", err)
	}
	var c int
	err := e.pool.QueryRow(ctx, `SELECT last_child FROM child_counters WHERE parent_id = $1`, parent).Scan(&c)
	if err == nil {
		child = &c
	}
	return project, child
}

// TestCreate_ImportPresetIDAndClosedParent — matrix row 20 (R-8): an id
// issued in advance moves neither the project counter nor the child counter;
// a child may go under a parent the import created closed, and under no
// other closed parent.
func TestCreate_ImportPresetIDAndClosedParent(t *testing.T) {
	e := newTSEnv(t)
	parent := e.mustCreate("parent", nil, nil)
	project0, child0 := e.counters(parent)

	top := e.mustCreate("preset top", &ImportCreate{ImportID: "imp-ids", Status: StatusOpen,
		PresetID: e.prefix + "-500"}, nil)
	child := e.mustCreate("preset child", &ImportCreate{ImportID: "imp-ids", Status: StatusOpen,
		PresetID: parent + ".7"}, func(in *CreateIssueInput) { in.ParentID = &parent })
	if top != e.prefix+"-500" || child != parent+".7" {
		t.Fatalf("ids %s and %s, want the preset %s-500 and %s.7", top, child, e.prefix, parent)
	}
	project1, child1 := e.counters(parent)
	if project1 != project0 || fmt.Sprint(child1) != fmt.Sprint(child0) {
		t.Errorf("counters moved: project %d → %d, child %v → %v", project0, project1, child0, child1)
	}

	closedByImport := e.mustCreate("closed by the import", &ImportCreate{ImportID: "imp-ids", Status: StatusClosed,
		CloseOutcome: CloseOutcomeDone, PresetID: e.prefix + "-501"}, nil)
	if _, err := e.create("under the closed parent of the import", &ImportCreate{ImportID: "imp-ids", Status: StatusOpen,
		PresetID: closedByImport + ".1", ClosedParentFromImport: closedByImport},
		func(in *CreateIssueInput) { in.ParentID = &closedByImport }); err != nil {
		t.Errorf("a child under the parent the import closed: %v", err)
	}

	existing := e.mustCreate("existing closed", nil, nil)
	if _, err := e.store.Close(context.Background(), CloseInput{ID: existing, ExpectedVersion: e.version(existing),
		Reason: "done", CloseOutcome: strp(CloseOutcomeDone), Actor: e.actor()}); err != nil {
		t.Fatalf("close the existing parent: %v", err)
	}
	for _, claimed := range []string{"", closedByImport} {
		_, err := e.create("under an existing closed parent", &ImportCreate{ImportID: "imp-ids", Status: StatusOpen,
			PresetID: existing + ".1", ClosedParentFromImport: claimed},
			func(in *CreateIssueInput) { in.ParentID = &existing })
		var pe *ErrParentNotEligible
		if !errors.As(err, &pe) || pe.Code != "parent_closed" {
			t.Errorf("closed parent named %q: got %v, want parent_closed", claimed, err)
		}
	}
}

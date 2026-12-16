package agenda_test

// agenda_test.go — the sections of the agenda (US-1): which tasks each
// section holds, which rows come first under the limit, how the explicit
// project and the component narrow them, what the activity is, how a failed
// source stays inside its own section (R-3), and that the walk over the
// candidate projects costs the same number of statements however many
// projects there are (FOR-PLAN A1). Without a database: the name of a
// section outside the list, Err of no section, and the caller without a
// username, who holds no task. The candidate projects of the pool return
// the first read error.
//
// The references are id literals written from the rules of US-1 against the
// fixture below, never the output of Compute.

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"skein-api/internal/agenda"
	"skein-api/internal/apikeys"
	"skein-api/internal/auth"
	"skein-api/internal/authz"
	"skein-api/internal/dependencies"
	"skein-api/internal/issues"
	"skein-api/internal/testsupport"
)

// t0 is the clock of the fixture: every change and event time is t0 plus
// minutes, so the order by time is known in advance.
var t0 = time.Date(2024, 3, 1, 0, 0, 0, 0, time.UTC)

func at(minute int) time.Time { return t0.Add(time.Duration(minute) * time.Minute) }

// callerCtx is the context of a request of user with an API key of the
// given scope, as the key middleware leaves it.
func callerCtx(user uuid.UUID, scope apikeys.Scope) context.Context {
	ctx := auth.WithUserID(context.Background(), user)
	ctx = auth.WithUserRole(ctx, "user")
	ctx = auth.WithAPIKeyID(ctx, uuid.New())
	return auth.WithKeyGrant(ctx, apikeys.Grant{Level: apikeys.LevelRead, Scope: scope})
}

var allProjects = apikeys.Scope{Mode: apikeys.ScopeAll}

// seedTask inserts a task of project with the given status, priority,
// change time (minutes after t0) and assignee ("" — none).
func seedTask(t *testing.T, pool *pgxpool.Pool, project, creator uuid.UUID, id, status string, priority, minute int, assignee string) string {
	t.Helper()
	testsupport.SeedIssue(t, pool, project, creator, id, "agenda "+id, status, priority)
	var a any
	if assignee != "" {
		a = assignee
	}
	if _, err := pool.Exec(context.Background(),
		`UPDATE issues SET assignee = $2, updated_at = $3 WHERE id = $1`, id, a, at(minute)); err != nil {
		t.Fatalf("set the assignee and the change time of %s: %v", id, err)
	}
	return id
}

// seedEvent appends an event of the entity, done by actor at the minute, and
// removes it when the test ends: the row is unpublished, and the outbox
// dispatcher of a later package in the same database would claim it.
func seedEvent(t *testing.T, pool *pgxpool.Pool, entityType, entityID string, project, actor uuid.UUID, actorName string, minute int) {
	t.Helper()
	var id int64
	if err := pool.QueryRow(context.Background(), `
INSERT INTO events (occurred_at, type, actor, actor_user_id, actor_type, entity_type, entity_id, project_id, payload)
VALUES ($1, 'issue.updated', $2, $3, 'human', $4, $5, $6, '{}'::jsonb)
RETURNING id`,
		at(minute), actorName, actor, entityType, entityID, project).Scan(&id); err != nil {
		t.Fatalf("seed a %s event on %s: %v", entityType, entityID, err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM events WHERE id = $1`, id)
	})
}

// world is the fixture of the agenda tests. The caller (me) has tasks in
// two visible projects, p1 and p2; p2 holds the most recently changed task,
// so p2 is the first candidate project. h is a project of another user's
// space, outside me's horizon.
//
//	p1  n1  in_progress  prio 2  min 10   component
//	    n2  open         prio 3  min 5    component
//	    n3  open         prio 1  min 4
//	    n4  open         prio 2  min 9    blocked by h1 (in_progress, hidden)
//	    n5  open         prio 2  min 6    blocked by n6 (in_progress)  component
//	    n7  deferred     prio 2  min 7    blocked by n8 (deferred)
//	    n9  open         prio 2  min 3    blocked by n10 (standing)
//	    n11 closed       prio 2  min 12   blocked by n12 (open)
//	    n13 standing     prio 2  min 13   blocked by n14 (open)
//	    n15 in_progress  prio 2  min 11   blocked by n16 (open)
//	    c1  open, created by me, assigned to the other user
//	    o1  open, created by and assigned to the other user
//	p2  m1  in_progress  prio 2  min 20
//	    m2  open         prio 4  min 1
//	h   h1  in_progress
//
// Blockers n6, n8, n10, n12, n14, n16 have no assignee.
//
// Events, in the order of their ids (time in minutes):
//
//	n1 by me (100), m1 by me (90), n2 by the other (80; me holds n2),
//	a comment event in p1 by me (200; the entity id of a comment event is
//	the comment's UUID), a project event of p1 by me (210),
//	o1 by the other (300), c1 by the other (1; me created c1),
//	h1 by me (400, project outside the horizon).
type world struct {
	pool              *pgxpool.Pool
	me, other         uuid.UUID
	meName, otherName string
	p1, p2, h         uuid.UUID
	comp              uuid.UUID
	n, m              func(int) string
	c1, h1            string
}

func newWorld(t *testing.T, pool *pgxpool.Pool) *world {
	t.Helper()
	w := &world{pool: pool}
	w.me, w.meName = testsupport.SeedUser(t, pool, "user")
	w.other, w.otherName = testsupport.SeedUser(t, pool, "user")
	var p1x, p2x, hx string
	w.p1, p1x = testsupport.SeedProject(t, pool, w.me, "agp1")
	w.p2, p2x = testsupport.SeedProject(t, pool, w.me, "agp2")
	w.h, hx = testsupport.SeedProjectInSpace(t, pool, w.other, testsupport.SeedSpace(t, pool, w.other), "agh")
	w.n = func(k int) string { return fmt.Sprintf("%s-%d", p1x, k) }
	w.m = func(k int) string { return fmt.Sprintf("%s-%d", p2x, k) }
	n, m, me := w.n, w.m, w.meName

	w.h1 = seedTask(t, pool, w.h, w.other, hx+"-1", issues.StatusInProgress, 2, 0, "")

	seedTask(t, pool, w.p1, w.me, n(1), issues.StatusInProgress, 2, 10, me)
	seedTask(t, pool, w.p1, w.me, n(2), issues.StatusOpen, 3, 5, me)
	seedTask(t, pool, w.p1, w.me, n(3), issues.StatusOpen, 1, 4, me)
	seedTask(t, pool, w.p1, w.me, n(4), issues.StatusOpen, 2, 9, me)
	testsupport.SeedDep(t, pool, n(4), w.h1, dependencies.DepBlocks, w.me)
	for _, c := range []struct {
		subject, blocker      int
		status, blockerStatus string
		subjectMin            int
	}{
		{5, 6, issues.StatusOpen, issues.StatusInProgress, 6},
		{7, 8, issues.StatusDeferred, issues.StatusDeferred, 7},
		{9, 10, issues.StatusOpen, issues.StatusStanding, 3},
		{11, 12, issues.StatusClosed, issues.StatusOpen, 12},
		{13, 14, issues.StatusStanding, issues.StatusOpen, 13},
		{15, 16, issues.StatusInProgress, issues.StatusOpen, 11},
	} {
		seedTask(t, pool, w.p1, w.me, n(c.subject), c.status, 2, c.subjectMin, me)
		seedTask(t, pool, w.p1, w.me, n(c.blocker), c.blockerStatus, 2, 0, "")
		testsupport.SeedDep(t, pool, n(c.subject), n(c.blocker), dependencies.DepBlocks, w.me)
	}
	w.c1 = seedTask(t, pool, w.p1, w.me, n(17), issues.StatusOpen, 2, 0, w.otherName)
	o1 := seedTask(t, pool, w.p1, w.other, n(18), issues.StatusOpen, 2, 0, w.otherName)

	seedTask(t, pool, w.p2, w.me, m(1), issues.StatusInProgress, 2, 20, me)
	seedTask(t, pool, w.p2, w.me, m(2), issues.StatusOpen, 4, 1, me)

	w.comp = testsupport.SeedComponent(t, pool, w.p1, w.me, "agcomp", "")
	for _, id := range []string{n(1), n(2), n(5)} {
		if _, err := pool.Exec(context.Background(),
			`INSERT INTO issue_components (issue_id, component_id) VALUES ($1, $2)`, id, w.comp); err != nil {
			t.Fatalf("attach the component to %s: %v", id, err)
		}
	}

	seedEvent(t, pool, "issue", n(1), w.p1, w.me, w.meName, 100)
	seedEvent(t, pool, "issue", m(1), w.p2, w.me, w.meName, 90)
	seedEvent(t, pool, "issue", n(2), w.p1, w.other, w.otherName, 80)
	seedEvent(t, pool, "comment", uuid.NewString(), w.p1, w.me, w.meName, 200)
	seedEvent(t, pool, "project", w.p1.String(), w.p1, w.me, w.meName, 210)
	seedEvent(t, pool, "issue", o1, w.p1, w.other, w.otherName, 300)
	seedEvent(t, pool, "issue", w.c1, w.p1, w.other, w.otherName, 1)
	seedEvent(t, pool, "issue", w.h1, w.h, w.me, w.meName, 400)
	return w
}

func (w *world) deps() agenda.Deps {
	return agenda.NewDeps(w.pool, issues.NewStore(w.pool), dependencies.NewStore(w.pool))
}

func (w *world) input(limit int) agenda.Input {
	return agenda.Input{UserID: w.me, Username: w.meName, Limit: limit}
}

// ids is the id of every row of a section, in order.
type ids struct{ inProgress, ready, blocked, activity []string }

func idsOf(r agenda.Result) ids {
	var out ids
	for _, it := range r.InProgress {
		out.inProgress = append(out.inProgress, it.ID)
	}
	for _, it := range r.Ready {
		out.ready = append(out.ready, it.ID)
	}
	for _, it := range r.Blocked {
		out.blocked = append(out.blocked, it.ID)
	}
	for _, e := range r.Activity {
		out.activity = append(out.activity, e.IssueID)
	}
	return out
}

func wantIDs(t *testing.T, section string, got, want []string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("%s = %v, want %v", section, got, want)
	}
}

func wantNoErr(t *testing.T, r agenda.Result) {
	t.Helper()
	for _, s := range []agenda.Section{agenda.InProgress, agenda.Ready, agenda.Blocked, agenda.Activity} {
		if err := r.Err(s); err != nil {
			t.Fatalf("section %s failed: %v", s, err)
		}
	}
}

// TestCompute_SectionsAndFirstRows — row 23 of the matrix (US-1).
// in progress: status in_progress; ready: open, no blocker that still
// blocks, a hidden one included (n4 is not ready); blocked: open, in
// progress or deferred with a VISIBLE blocker (n4 is not blocked either),
// closed (n11) and standing (n13) never; a blocker in progress (n6) or
// deferred (n8) blocks, a standing one (n10) does not. The candidate
// projects come by the latest change of the caller's tasks (p2, min 20,
// before p1), and each section is filled project by project, a project's
// rows in the order of the section's list — so with limit 1 the ready
// section is m2 (priority 4, the fresher project), not n3 (priority 1):
// red under a global re-sort by priority or another order of projects.
func TestCompute_SectionsAndFirstRows(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	w := newWorld(t, pool)
	n, m := w.n, w.m
	ctx := callerCtx(w.me, allProjects)

	for _, c := range []struct {
		limit                      int
		inProgress, ready, blocked []string
	}{
		{10,
			[]string{m(1), n(15), n(1)},
			[]string{m(2), n(3), n(9), n(2)},
			[]string{n(15), n(7), n(5)}},
		{2,
			[]string{m(1), n(15)},
			[]string{m(2), n(3)},
			[]string{n(15), n(7)}},
		{1,
			[]string{m(1)},
			[]string{m(2)},
			[]string{n(15)}},
	} {
		t.Run(fmt.Sprintf("limit %d", c.limit), func(t *testing.T) {
			r := agenda.Compute(ctx, w.deps(), w.input(c.limit))
			wantNoErr(t, r)
			got := idsOf(r)
			wantIDs(t, "inProgress", got.inProgress, c.inProgress)
			wantIDs(t, "ready", got.ready, c.ready)
			wantIDs(t, "blocked", got.blocked, c.blocked)
		})
	}
}

// TestCompute_CandidateProjectsTieOnProjectID — row 23 of the matrix: two
// candidate projects whose latest task change is the same moment come in
// the order of their ids.
func TestCompute_CandidateProjectsTieOnProjectID(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	me, meName := testsupport.SeedUser(t, pool, "user")
	type proj struct {
		id   uuid.UUID
		task string
	}
	var ps []proj
	for k := 0; k < 2; k++ {
		pid, px := testsupport.SeedProject(t, pool, me, fmt.Sprintf("agt%d", k))
		ps = append(ps, proj{pid, seedTask(t, pool, pid, me, px+"-1", issues.StatusInProgress, 2, 30, meName)})
	}
	sort.Slice(ps, func(i, j int) bool { return ps[i].id.String() < ps[j].id.String() })

	r := agenda.Compute(callerCtx(me, allProjects),
		agenda.NewDeps(pool, issues.NewStore(pool), dependencies.NewStore(pool)),
		agenda.Input{UserID: me, Username: meName, Limit: 10})
	wantNoErr(t, r)
	wantIDs(t, "inProgress", idsOf(r).inProgress, []string{ps[0].task, ps[1].task})
}

// TestCompute_ExplicitProjectAndComponent — row 24 of the matrix (US-1).
// The explicit project narrows all four sections; the component narrows
// the three task sections and not the activity (the event of m1, in p2,
// stays), and its project is not taken for an explicit one. Red when the
// component narrows the history.
func TestCompute_ExplicitProjectAndComponent(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	w := newWorld(t, pool)
	n, m := w.n, w.m
	ctx := callerCtx(w.me, allProjects)

	t.Run("explicit project", func(t *testing.T) {
		in := w.input(10)
		in.ExplicitProjectID = &w.p1
		r := agenda.Compute(ctx, w.deps(), in)
		wantNoErr(t, r)
		got := idsOf(r)
		wantIDs(t, "inProgress", got.inProgress, []string{n(15), n(1)})
		wantIDs(t, "ready", got.ready, []string{n(3), n(9), n(2)})
		wantIDs(t, "blocked", got.blocked, []string{n(15), n(7), n(5)})
		wantIDs(t, "activity", got.activity, []string{w.c1, n(2), n(1)})
	})
	t.Run("component", func(t *testing.T) {
		in := w.input(10)
		in.ComponentID = &w.comp
		r := agenda.Compute(ctx, w.deps(), in)
		wantNoErr(t, r)
		got := idsOf(r)
		wantIDs(t, "inProgress", got.inProgress, []string{n(1)})
		wantIDs(t, "ready", got.ready, []string{n(2)})
		wantIDs(t, "blocked", got.blocked, []string{n(5)})
		wantIDs(t, "activity", got.activity, []string{w.c1, n(2), m(1), n(1)})
	})
}

// TestCompute_RecentActivity — row 25 of the matrix (US-1). Only events of
// tasks (the comment and the project event are out), where the caller is
// the actor (n1, m1), the current assignee (n2) or the creator (c1) — not
// o1; newest id first, though the times run the other way (sorting by
// time would reverse the list); the first limit; the horizon is the
// visible set within the key's scope (h1 is out, and a key of p2 alone
// keeps only m1).
func TestCompute_RecentActivity(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	w := newWorld(t, pool)
	n, m := w.n, w.m

	for _, c := range []struct {
		name  string
		scope apikeys.Scope
		limit int
		want  []string
	}{
		{"every project", allProjects, 10, []string{w.c1, n(2), m(1), n(1)}},
		{"limit", allProjects, 2, []string{w.c1, n(2)}},
		{"key of p2", apikeys.Scope{Mode: apikeys.ScopeProjects, Projects: []uuid.UUID{w.p2}}, 10, []string{m(1)}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := agenda.Compute(callerCtx(w.me, c.scope), w.deps(), w.input(c.limit))
			wantNoErr(t, r)
			wantIDs(t, "activity", idsOf(r).activity, c.want)
		})
	}

	t.Run("key of p2 narrows the task sections too", func(t *testing.T) {
		scope := apikeys.Scope{Mode: apikeys.ScopeProjects, Projects: []uuid.UUID{w.p2}}
		r := agenda.Compute(callerCtx(w.me, scope), w.deps(), w.input(10))
		wantNoErr(t, r)
		got := idsOf(r)
		wantIDs(t, "inProgress", got.inProgress, []string{m(1)})
		wantIDs(t, "ready", got.ready, []string{m(2)})
		wantIDs(t, "blocked", got.blocked, nil)
	})
}

var errInjected = errors.New("injected failure")

// failAssigned fails the in-progress list (blocked false) or the blocked
// list (blocked true) of a real store, and passes the other through.
type failAssigned struct {
	agenda.AssignedLister
	blocked bool
}

func (f failAssigned) ListIssues(ctx context.Context, args issues.ListIssuesArgs) (*issues.ListResult, error) {
	if (args.IsBlocked != nil) == f.blocked {
		return nil, errInjected
	}
	return f.AssignedLister.ListIssues(ctx, args)
}

type failReady struct{ agenda.ReadyLister }

func (failReady) ListReadyRanked(context.Context, []uuid.UUID, dependencies.ReadyFilters, int) ([]dependencies.IssueSummary, error) {
	return nil, errInjected
}

type failEvents struct{ agenda.EventReader }

func (failEvents) RecentEventsForUser(context.Context, uuid.UUID, authz.Scope, *uuid.UUID, int) ([]issues.UserEventDTO, error) {
	return nil, errInjected
}

// TestCompute_FailedSectionStaysInIt — row 26 of the matrix (R-3). A source
// that fails one section, the others real: the error is in that section's
// Err and nowhere else, the section is empty, every other section holds the
// rows it holds without the failure, and the summary counts the rows given
// out. Red when a failure is lost or takes the other sections down.
func TestCompute_FailedSectionStaysInIt(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	w := newWorld(t, pool)
	n, m := w.n, w.m
	ctx := callerCtx(w.me, allProjects)

	full := ids{
		inProgress: []string{m(1), n(15), n(1)},
		ready:      []string{m(2), n(3), n(9), n(2)},
		blocked:    []string{n(15), n(7), n(5)},
		activity:   []string{w.c1, n(2), m(1), n(1)},
	}
	for _, c := range []struct {
		section agenda.Section
		wrap    func(agenda.Deps) agenda.Deps
	}{
		{agenda.InProgress, func(d agenda.Deps) agenda.Deps {
			d.Assigned = failAssigned{d.Assigned, false}
			return d
		}},
		{agenda.Ready, func(d agenda.Deps) agenda.Deps {
			d.Ready = failReady{d.Ready}
			return d
		}},
		{agenda.Blocked, func(d agenda.Deps) agenda.Deps {
			d.Assigned = failAssigned{d.Assigned, true}
			return d
		}},
		{agenda.Activity, func(d agenda.Deps) agenda.Deps {
			d.Events = failEvents{d.Events}
			return d
		}},
	} {
		t.Run(c.section.String(), func(t *testing.T) {
			r := agenda.Compute(ctx, c.wrap(w.deps()), w.input(10))
			for _, s := range []agenda.Section{agenda.InProgress, agenda.Ready, agenda.Blocked, agenda.Activity} {
				err := r.Err(s)
				if s == c.section && !errors.Is(err, errInjected) {
					t.Errorf("Err(%s) = %v, want the injected failure", s, err)
				}
				if s != c.section && err != nil {
					t.Errorf("Err(%s) = %v, want nil: only %s failed", s, err, c.section)
				}
			}
			want := full
			switch c.section {
			case agenda.InProgress:
				want.inProgress = nil
			case agenda.Ready:
				want.ready = nil
			case agenda.Blocked:
				want.blocked = nil
			case agenda.Activity:
				want.activity = nil
			}
			got := idsOf(r)
			wantIDs(t, "inProgress", got.inProgress, want.inProgress)
			wantIDs(t, "ready", got.ready, want.ready)
			wantIDs(t, "blocked", got.blocked, want.blocked)
			wantIDs(t, "activity", got.activity, want.activity)
			// The summary counts the rows given out — the failed section
			// as 0 — and names the latest activity left: it is the one
			// Summarize makes of the sections compared above, not of the
			// rows a failure would have hidden.
			if want := agenda.Summarize(len(want.inProgress), len(want.ready), len(want.blocked), r.Activity); r.Summary != want {
				t.Errorf("summary = %q, want the summary of the sections given out %q", r.Summary, want)
			}
		})
	}
}

// countedCompute marks the context whose statements count; its value is
// the label they are counted under.
type countedCompute struct{}

// outsideSources labels the statements of Compute run outside a source.
const outsideSources = "outside the sources"

// statements counts the statements of marked contexts by their label:
// queries, and the queries of a batch (the sample: cmd/api
// key_scope_cost_test.go).
type statements struct {
	mu sync.Mutex
	n  map[string]int
}

func (c *statements) add(ctx context.Context, k int) {
	if label, _ := ctx.Value(countedCompute{}).(string); label != "" {
		c.mu.Lock()
		c.n[label] += k
		c.mu.Unlock()
	}
}

// reset forgets what was counted.
func (c *statements) reset() {
	c.mu.Lock()
	c.n = map[string]int{}
	c.mu.Unlock()
}

// counted is what was counted, by label.
func (c *statements) counted() map[string]int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return maps.Clone(c.n)
}

// label marks ctx so its statements count under the label.
func label(ctx context.Context, l string) context.Context {
	return context.WithValue(ctx, countedCompute{}, l)
}

// The sources below run the product's sources with the statements counted
// under their section.
type labelCandidates struct{ agenda.Candidates }

func (l labelCandidates) CandidateProjects(ctx context.Context, horizon authz.Scope, assignee string) ([]uuid.UUID, error) {
	return l.Candidates.CandidateProjects(label(ctx, "candidates"), horizon, assignee)
}

type labelAssigned struct{ agenda.AssignedLister }

func (l labelAssigned) ListIssues(ctx context.Context, args issues.ListIssuesArgs) (*issues.ListResult, error) {
	section := agenda.InProgress
	if args.IsBlocked != nil && *args.IsBlocked {
		section = agenda.Blocked
	}
	return l.AssignedLister.ListIssues(label(ctx, section.String()), args)
}

type labelReady struct{ agenda.ReadyLister }

func (l labelReady) ListReadyRanked(ctx context.Context, projectIDs []uuid.UUID, filters dependencies.ReadyFilters, limit int) ([]dependencies.IssueSummary, error) {
	return l.ReadyLister.ListReadyRanked(label(ctx, agenda.Ready.String()), projectIDs, filters, limit)
}

type labelEvents struct{ agenda.EventReader }

func (l labelEvents) RecentEventsForUser(ctx context.Context, userID uuid.UUID, scope authz.Scope, projectID *uuid.UUID, limit int) ([]issues.UserEventDTO, error) {
	return l.EventReader.RecentEventsForUser(label(ctx, agenda.Activity.String()), userID, scope, projectID, limit)
}

func (c *statements) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	c.add(ctx, 1)
	return ctx
}

func (c *statements) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (c *statements) TraceBatchStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceBatchStartData) context.Context {
	if d.Batch != nil {
		c.add(ctx, d.Batch.Len())
	}
	return ctx
}

func (c *statements) TraceBatchQuery(context.Context, *pgx.Conn, pgx.TraceBatchQueryData) {}

func (c *statements) TraceBatchEnd(context.Context, *pgx.Conn, pgx.TraceBatchEndData) {}

// TestCompute_StatementsDoNotGrowWithProjects — row 27 of the matrix
// (FOR-PLAN A1, "Limits": no N+1). Two callers, one with 2 candidate
// projects and one with 30, each with one task in progress per project and
// a narrow component that only the tasks of the last project carry, so a
// section that walked the projects one by one would visit every one of
// them. Every section holds a row there: a task in progress, a ready task,
// a blocked task and an event. Each section runs the fixed number of SQL
// statements of statementBudget for both callers, and Compute runs none
// outside its sources. Red when the walk is a loop over the projects or a
// section gains a statement.
func TestCompute_StatementsDoNotGrowWithProjects(t *testing.T) {
	url := os.Getenv(testsupport.TestDatabaseURL)
	if url == "" {
		t.Skipf("set %s to run DB-backed tests", testsupport.TestDatabaseURL)
	}
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		t.Fatalf("parse config: %v", err)
	}
	counter := &statements{n: map[string]int{}}
	cfg.ConnConfig.Tracer = counter
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(pool.Close)

	// statementBudget is the statements of each section without a request
	// cache of the visible set (the context of callerCtx has none): every
	// bind of the horizon reads it.
	//   - candidates: the visible set, the projects;
	//   - in-progress and blocked (issues.Store.ListIssues): the visible
	//     set, the reader's spaces, the list;
	//   - ready (dependencies.Store.ListReadyRanked): the visible set, the
	//     list;
	//   - recent events (issues.Store.RecentEventsForUser): the visible
	//     set, the list.
	statementBudget := map[string]int{
		"candidates":               2,
		agenda.InProgress.String(): 3,
		agenda.Ready.String():      2,
		agenda.Blocked.String():    3,
		agenda.Activity.String():   2,
	}

	count := func(projects int) map[string]int {
		me, meName := testsupport.SeedUser(t, pool, "user")
		var (
			comp                           uuid.UUID
			inProgress, readyID, blockedID string
		)
		attach := func(task string) {
			t.Helper()
			if _, err := pool.Exec(context.Background(),
				`INSERT INTO issue_components (issue_id, component_id) VALUES ($1, $2)`, task, comp); err != nil {
				t.Fatalf("attach the component: %v", err)
			}
		}
		for k := 0; k < projects; k++ {
			pid, px := testsupport.SeedProject(t, pool, me, "agn")
			task := seedTask(t, pool, pid, me, px+"-1", issues.StatusInProgress, 2, k, meName)
			if k == projects-1 {
				comp = testsupport.SeedComponent(t, pool, pid, me, "agnarrow", "")
				inProgress = task
				attach(inProgress)
				readyID = seedTask(t, pool, pid, me, px+"-2", issues.StatusOpen, 2, k, meName)
				attach(readyID)
				blockedID = seedTask(t, pool, pid, me, px+"-3", issues.StatusOpen, 2, k, meName)
				attach(blockedID)
				blocker := seedTask(t, pool, pid, me, px+"-4", issues.StatusOpen, 2, k, "")
				testsupport.SeedDep(t, pool, blockedID, blocker, dependencies.DepBlocks, me)
				seedEvent(t, pool, "issue", inProgress, pid, me, meName, 100+k)
			}
		}
		deps := agenda.NewDeps(pool, issues.NewStore(pool), dependencies.NewStore(pool))
		deps.Projects = labelCandidates{deps.Projects}
		deps.Assigned = labelAssigned{deps.Assigned}
		deps.Ready = labelReady{deps.Ready}
		deps.Events = labelEvents{deps.Events}
		counter.reset()
		r := agenda.Compute(label(callerCtx(me, allProjects), outsideSources), deps,
			agenda.Input{UserID: me, Username: meName, ComponentID: &comp, Limit: 10})
		got := counter.counted()
		wantNoErr(t, r)
		sections := idsOf(r)
		wantIDs(t, fmt.Sprintf("%d projects: inProgress", projects), sections.inProgress, []string{inProgress})
		wantIDs(t, fmt.Sprintf("%d projects: ready", projects), sections.ready, []string{readyID})
		wantIDs(t, fmt.Sprintf("%d projects: blocked", projects), sections.blocked, []string{blockedID})
		if len(sections.activity) == 0 || sections.activity[0] != inProgress {
			t.Fatalf("%d projects: activity %v, want the event of %s first", projects, sections.activity, inProgress)
		}
		return got
	}

	for _, projects := range []int{2, 30} {
		if got := count(projects); !maps.Equal(got, statementBudget) {
			t.Errorf("%d candidate projects: statements by section %v, want %v", projects, got, statementBudget)
		}
	}
}

// TestSection_NameOutsideTheList — a section number outside the list is
// named section(N): the name the error texts and the logs show for it.
func TestSection_NameOutsideTheList(t *testing.T) {
	for _, c := range []struct {
		s    agenda.Section
		want string
	}{
		{agenda.Section(99), "section(99)"},
		{agenda.Section(-1), "section(-1)"},
	} {
		if got := c.s.String(); got != c.want {
			t.Errorf("Section(%d).String() = %q, want %q", int(c.s), got, c.want)
		}
	}
}

// TestResult_ErrOfNoSection — a section number outside the list has no
// result: Err answers with an error, below the first section and from the
// number of sections on.
func TestResult_ErrOfNoSection(t *testing.T) {
	var r agenda.Result
	for _, s := range []agenda.Section{agenda.Section(-1), agenda.Activity + 1, agenda.Section(99)} {
		if err := r.Err(s); err == nil {
			t.Errorf("Err(%d) = nil, want an error: there is no such section", int(s))
		}
	}
}

// countingSources are sources without a database that count their calls
// and hold nothing.
type countingSources struct {
	candidates, assigned, ready, events atomic.Int32
}

func (c *countingSources) CandidateProjects(context.Context, authz.Scope, string) ([]uuid.UUID, error) {
	c.candidates.Add(1)
	return []uuid.UUID{uuid.New()}, nil
}

func (c *countingSources) ListIssues(context.Context, issues.ListIssuesArgs) (*issues.ListResult, error) {
	c.assigned.Add(1)
	return &issues.ListResult{}, nil
}

func (c *countingSources) ListReadyRanked(context.Context, []uuid.UUID, dependencies.ReadyFilters, int) ([]dependencies.IssueSummary, error) {
	c.ready.Add(1)
	return nil, nil
}

func (c *countingSources) RecentEventsForUser(context.Context, uuid.UUID, authz.Scope, *uuid.UUID, int) ([]issues.UserEventDTO, error) {
	c.events.Add(1)
	return nil, nil
}

// TestCompute_CallerWithoutUsernameHoldsNoTask — a caller without a
// username and without an explicit project holds no task: the three task
// sections are empty lists, not nil, and the candidate projects are not
// listed at all (nor the task lists read).
func TestCompute_CallerWithoutUsernameHoldsNoTask(t *testing.T) {
	src := &countingSources{}
	deps := agenda.Deps{Projects: src, Assigned: src, Ready: src, Events: src}
	r := agenda.Compute(context.Background(), deps, agenda.Input{UserID: uuid.New(), Limit: 10})

	wantNoErr(t, r)
	if r.InProgress == nil || len(r.InProgress) != 0 {
		t.Errorf("inProgress = %#v, want an empty list", r.InProgress)
	}
	if r.Ready == nil || len(r.Ready) != 0 {
		t.Errorf("ready = %#v, want an empty list", r.Ready)
	}
	if r.Blocked == nil || len(r.Blocked) != 0 {
		t.Errorf("blocked = %#v, want an empty list", r.Blocked)
	}
	if n := src.candidates.Load(); n != 0 {
		t.Errorf("the candidate projects were listed %d times, want never", n)
	}
	if a, rd := src.assigned.Load(), src.ready.Load(); a != 0 || rd != 0 {
		t.Errorf("the task lists were read (assigned %d, ready %d), want never", a, rd)
	}
}

// TestPoolCandidates_ReturnsTheFirstReadError — a read of the candidate
// projects that fails returns its error and no projects. The context is
// cancelled before the call: for a user's scope without a request cache
// the first statement to fail is the bind of the visible set; for the
// unrestricted scope the bind reads nothing, so it is the list of the
// projects.
func TestPoolCandidates_ReturnsTheFirstReadError(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	ctx, cancel := context.WithCancel(callerCtx(uuid.New(), allProjects))
	cancel()
	if user := authz.FromContext(ctx); user.IsUnrestricted() || user.CallerID() == uuid.Nil {
		t.Fatal("the fixture's scope is not a user's: its bind would read nothing")
	}

	for _, c := range []struct {
		name    string
		horizon authz.Scope
	}{
		{"user scope: binding the visible set", authz.FromContext(ctx)},
		{"unrestricted scope: listing the projects", authz.Unrestricted()},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, err := agenda.PoolCandidates{Pool: pool}.CandidateProjects(ctx, c.horizon, "someone")
			if !errors.Is(err, context.Canceled) {
				t.Errorf("err = %v, want the cancellation of the read", err)
			}
			if got != nil {
				t.Errorf("projects = %v, want nil", got)
			}
		})
	}
}

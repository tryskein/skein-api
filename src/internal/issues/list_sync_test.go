package issues_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"skein-api/internal/apikeys"
	"skein-api/internal/auth"
	"skein-api/internal/authz"
	"skein-api/internal/issues"
	"skein-api/internal/testsupport"
)

// syncWorld is a caller who sees two projects, P and Q, and nothing else.
// The rows carry chosen times: several share one updated_at to the
// microsecond, so a page boundary falls inside a tie.
type syncWorld struct {
	pool          *pgxpool.Pool
	store         *issues.Store
	ctx           context.Context
	owner, other  uuid.UUID
	ownerName     string
	p, q          uuid.UUID
	t0            time.Time
	created       map[string]time.Time
	updated       map[string]time.Time
	author        map[string]uuid.UUID
	pIDs, allIDs  []string
	unassignedOwn string // created by the owner, no assignee
}

func seedSyncWorld(t *testing.T) *syncWorld {
	t.Helper()
	pool := testsupport.NewTestPool(t)
	owner, ownerName := testsupport.SeedUser(t, pool, "user")
	other, otherName := testsupport.SeedUser(t, pool, "user")
	p, pp := testsupport.SeedProject(t, pool, owner, "lsyncp")
	q, qp := testsupport.SeedProject(t, pool, owner, "lsyncq")
	w := &syncWorld{
		pool: pool, store: issues.NewStore(pool),
		ctx:   auth.WithUserRole(auth.WithUserID(context.Background(), owner), "user"),
		owner: owner, other: other, ownerName: ownerName, p: p, q: q,
		// A time with a full microsecond part, so a bound equal to it is exact.
		t0:      time.Date(2025, 3, 1, 12, 0, 0, 123456000, time.UTC),
		created: map[string]time.Time{}, updated: map[string]time.Time{}, author: map[string]uuid.UUID{},
	}
	seed := func(project uuid.UUID, id string, author uuid.UUID, created, updated time.Duration) {
		testsupport.SeedIssue(t, pool, project, author, id, "sync "+id, "open", 2)
		c, u := w.t0.Add(created), w.t0.Add(updated)
		if _, err := pool.Exec(context.Background(),
			`UPDATE issues SET created_at = $2, updated_at = $3 WHERE id = $1`, id, c, u); err != nil {
			t.Fatalf("set the times of %s: %v", id, err)
		}
		w.created[id], w.updated[id], w.author[id] = c, u, author
		w.allIDs = append(w.allIDs, id)
		if project == p {
			w.pIDs = append(w.pIDs, id)
		}
	}
	// Four rows of P and one of Q share updated_at t0; created_at is tied
	// for two rows of P as well.
	seed(p, pp+"-1", owner, -5*time.Hour, 0)
	seed(p, pp+"-2", owner, -4*time.Hour, 0)
	seed(p, pp+"-3", owner, -4*time.Hour, 0)
	seed(p, pp+"-4", owner, -2*time.Hour, time.Second)
	seed(p, pp+"-5", other, -time.Hour, -time.Second)
	seed(p, pp+"-6", owner, -30*time.Minute, 0)
	seed(q, qp+"-1", owner, -6*time.Hour, 0)
	seed(q, qp+"-2", other, -10*time.Minute, 2*time.Second)
	// pp-4 is delegated to the other user: in the delegated lens and by
	// author. pp-1 has no assignee: by author only.
	testsupport.SetAssignee(t, pool, pp+"-4", otherName)
	w.unassignedOwn = pp + "-1"
	return w
}

// reference is the order of ids by column and direction, ties by id in the
// same direction, as the database collates them: the expected order of a
// walk, read independently of the list.
func (w *syncWorld) reference(t *testing.T, ids []string, column, dir string) []string {
	t.Helper()
	rows, err := w.pool.Query(context.Background(), fmt.Sprintf(
		`SELECT id FROM issues WHERE id = ANY($1) ORDER BY %s %s, id %s`, column, dir, dir), ids)
	if err != nil {
		t.Fatalf("reference order: %v", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatalf("reference order: %v", err)
		}
		out = append(out, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("reference order: %v", err)
	}
	return out
}

// walkProject reads every page of ListIssues for args, the position of
// each next page taken from the decoded cursor; it checks that every page
// has the same Total and returns the ids in walk order and the Total.
func (w *syncWorld) walkProject(t *testing.T, args issues.ListIssuesArgs, limit int) ([]string, int) {
	t.Helper()
	args.ProjectID, args.Caller, args.Limit = w.p, &w.owner, limit
	var out []string
	total := -1
	for page := 0; page < 50; page++ {
		res, err := w.store.ListIssues(w.ctx, args)
		if err != nil {
			t.Fatalf("ListIssues page %d: %v", page+1, err)
		}
		if total >= 0 && res.Total != total {
			t.Errorf("page %d: total %d, the first page said %d", page+1, res.Total, total)
		}
		total = res.Total
		for _, it := range res.Items {
			out = append(out, it.ID)
		}
		if res.NextCursor == nil {
			return out, total
		}
		pos, err := issues.DecodeCursorPosition(*res.NextCursor)
		if err != nil {
			t.Fatalf("cursor of page %d: %v", page+1, err)
		}
		args.CursorTime, args.CursorID = &pos.Time, &pos.ID
	}
	t.Fatalf("the walk did not end")
	return nil, 0
}

// walkAll is walkProject for ListAllIssues under scope.
func (w *syncWorld) walkAll(t *testing.T, ctx context.Context, scope authz.Scope, args issues.ListAllIssuesArgs, limit int) ([]string, int) {
	t.Helper()
	args.Scope, args.Caller, args.CallerUsername, args.Limit = scope, w.owner, w.ownerName, limit
	var out []string
	total := -1
	for page := 0; page < 50; page++ {
		res, err := w.store.ListAllIssues(ctx, args)
		if err != nil {
			t.Fatalf("ListAllIssues page %d: %v", page+1, err)
		}
		if total >= 0 && res.Total != total {
			t.Errorf("page %d: total %d, the first page said %d", page+1, res.Total, total)
		}
		total = res.Total
		for _, it := range res.Items {
			out = append(out, it.ID)
		}
		if res.NextCursor == nil {
			return out, total
		}
		pos, err := issues.DecodeCursorPosition(*res.NextCursor)
		if err != nil {
			t.Fatalf("cursor of page %d: %v", page+1, err)
		}
		args.CursorTime, args.CursorID = &pos.Time, &pos.ID
	}
	t.Fatalf("the walk did not end")
	return nil, 0
}

// matching is the ids of from for which keep holds, sorted.
func matching(from []string, keep func(id string) bool) []string {
	var out []string
	for _, id := range from {
		if keep(id) {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return out
}

func sorted(ids []string) []string {
	out := slices.Clone(ids)
	slices.Sort(out)
	return out
}

// TestListSync_OrderAndWalk: both lists, by either column, in either
// direction, walked one and two rows a page by the decoded position, list
// every row exactly once in the order of the column with ties broken by id
// in the same direction — a page boundary inside a tie loses nothing. The
// default ("" order) is the descending walk the lists always had, with the
// same rows and Total as an explicit desc.
func TestListSync_OrderAndWalk(t *testing.T) {
	w := seedSyncWorld(t)
	for _, sortBy := range []string{"", issues.SortUpdated, issues.SortCreated} {
		column := "updated_at"
		if sortBy == issues.SortCreated {
			column = "created_at"
		}
		for _, order := range []string{"", issues.OrderDesc, issues.OrderAsc} {
			dir := "DESC"
			if order == issues.OrderAsc {
				dir = "ASC"
			}
			for _, limit := range []int{1, 2} {
				name := fmt.Sprintf("sort %q order %q limit %d", sortBy, order, limit)
				t.Run(name, func(t *testing.T) {
					gotP, totalP := w.walkProject(t, issues.ListIssuesArgs{SortBy: sortBy, Order: order}, limit)
					if want := w.reference(t, w.pIDs, column, dir); !slices.Equal(gotP, want) {
						t.Errorf("project walk %v, want %v", gotP, want)
					}
					if totalP != len(w.pIDs) {
						t.Errorf("project total %d, want %d", totalP, len(w.pIDs))
					}
					gotAll, totalAll := w.walkAll(t, w.ctx, authz.ForUser(w.owner),
						issues.ListAllIssuesArgs{SortBy: sortBy, Order: order}, limit)
					if want := w.reference(t, w.allIDs, column, dir); !slices.Equal(gotAll, want) {
						t.Errorf("cross-project walk %v, want %v", gotAll, want)
					}
					if totalAll != len(w.allIDs) {
						t.Errorf("cross-project total %d, want %d", totalAll, len(w.allIDs))
					}
				})
			}
		}
	}
}

// TestListSync_Filters: the time bounds are inclusive at …Since and
// exclusive at …Before (a row whose time equals the bound to the
// microsecond is in Since and not in Before); IDs lists the named ids that
// exist and are in reach, once each; CreatedByUser is the exact author,
// not the delegated lens of CreatedBy. Each filter is checked on both lists.
func TestListSync_Filters(t *testing.T) {
	w := seedSyncWorld(t)
	t0, ghost := w.t0, "nosuchprefix-1"
	before := w.t0.Add(-time.Hour)
	all, own := w.allIDs, w.pIDs
	for _, tc := range []struct {
		name string
		set  func(p *issues.ListIssuesArgs, a *issues.ListAllIssuesArgs)
		keep func(id string) bool
	}{
		{"updated since t0", func(p *issues.ListIssuesArgs, a *issues.ListAllIssuesArgs) { p.UpdatedSince, a.UpdatedSince = &t0, &t0 },
			func(id string) bool { return !w.updated[id].Before(t0) }},
		{"updated before t0", func(p *issues.ListIssuesArgs, a *issues.ListAllIssuesArgs) {
			p.UpdatedBefore, a.UpdatedBefore = &t0, &t0
		},
			func(id string) bool { return w.updated[id].Before(t0) }},
		{"created since t0-1h", func(p *issues.ListIssuesArgs, a *issues.ListAllIssuesArgs) {
			p.CreatedSince, a.CreatedSince = &before, &before
		},
			func(id string) bool { return !w.created[id].Before(before) }},
		{"created before t0-1h", func(p *issues.ListIssuesArgs, a *issues.ListAllIssuesArgs) {
			p.CreatedBefore, a.CreatedBefore = &before, &before
		},
			func(id string) bool { return w.created[id].Before(before) }},
		{"window", func(p *issues.ListIssuesArgs, a *issues.ListAllIssuesArgs) {
			p.CreatedSince, p.UpdatedBefore = &before, &t0
			a.CreatedSince, a.UpdatedBefore = &before, &t0
		}, func(id string) bool { return !w.created[id].Before(before) && w.updated[id].Before(t0) }},
		{"ids", func(p *issues.ListIssuesArgs, a *issues.ListAllIssuesArgs) {
			ids := []string{own[0], all[len(all)-1], own[0], ghost}
			p.IDs, a.IDs = ids, ids
		}, func(id string) bool { return id == own[0] || id == all[len(all)-1] }},
		{"exact author", func(p *issues.ListIssuesArgs, a *issues.ListAllIssuesArgs) {
			p.CreatedByUser, a.CreatedByUser = &w.owner, &w.owner
		},
			func(id string) bool { return w.author[id] == w.owner }},
		{"exact author, the other", func(p *issues.ListIssuesArgs, a *issues.ListAllIssuesArgs) {
			p.CreatedByUser, a.CreatedByUser = &w.other, &w.other
		},
			func(id string) bool { return w.author[id] == w.other }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var pa issues.ListIssuesArgs
			var aa issues.ListAllIssuesArgs
			tc.set(&pa, &aa)
			gotP, totalP := w.walkProject(t, pa, 2)
			if want := matching(own, tc.keep); !slices.Equal(sorted(gotP), want) || totalP != len(want) {
				t.Errorf("project list %v (total %d), want %v", gotP, totalP, want)
			}
			gotAll, totalAll := w.walkAll(t, w.ctx, authz.ForUser(w.owner), aa, 2)
			if want := matching(all, tc.keep); !slices.Equal(sorted(gotAll), want) || totalAll != len(want) {
				t.Errorf("cross-project list %v (total %d), want %v", gotAll, totalAll, want)
			}
		})
	}

	// The delegated lens is not the author filter: the unassigned issue the
	// owner created is in the author filter and out of the lens.
	lens, _ := w.walkAll(t, w.ctx, authz.ForUser(w.owner), issues.ListAllIssuesArgs{CreatedBy: &w.owner}, 50)
	byAuthor, _ := w.walkAll(t, w.ctx, authz.ForUser(w.owner), issues.ListAllIssuesArgs{CreatedByUser: &w.owner}, 50)
	if slices.Contains(lens, w.unassignedOwn) || !slices.Contains(byAuthor, w.unassignedOwn) {
		t.Errorf("%s: in the lens %v, by author %v; want out of the lens and in by author", w.unassignedOwn, lens, byAuthor)
	}
}

// TestListSync_Count: CountIssues and CountAllIssues are the number of rows
// a walk of the list with the same arguments yields — the reference is the
// walk, not the count's builder — under the caller's own scope and under a
// key limited to one project.
func TestListSync_Count(t *testing.T) {
	w := seedSyncWorld(t)
	t0, ghost := w.t0, "nosuchprefix-1"
	keyCtx := auth.WithAPIKeyID(w.ctx, uuid.New())
	keyCtx = auth.WithKeyGrant(keyCtx, apikeys.Grant{Level: apikeys.LevelRead,
		Scope: apikeys.Scope{Mode: apikeys.ScopeProjects, Projects: []uuid.UUID{w.q}}})
	cases := []struct {
		name string
		p    issues.ListIssuesArgs
		a    issues.ListAllIssuesArgs
	}{
		{"no filter", issues.ListIssuesArgs{}, issues.ListAllIssuesArgs{}},
		{"updated since", issues.ListIssuesArgs{UpdatedSince: &t0}, issues.ListAllIssuesArgs{UpdatedSince: &t0}},
		{"updated before", issues.ListIssuesArgs{UpdatedBefore: &t0}, issues.ListAllIssuesArgs{UpdatedBefore: &t0}},
		{"created window", issues.ListIssuesArgs{CreatedSince: &t0, CreatedBefore: &t0}, issues.ListAllIssuesArgs{CreatedSince: &t0, CreatedBefore: &t0}},
		{"ids", issues.ListIssuesArgs{IDs: []string{w.pIDs[0], w.allIDs[len(w.allIDs)-1], ghost}},
			issues.ListAllIssuesArgs{IDs: []string{w.pIDs[0], w.allIDs[len(w.allIDs)-1], ghost}}},
		{"author", issues.ListIssuesArgs{CreatedByUser: &w.other}, issues.ListAllIssuesArgs{CreatedByUser: &w.other}},
		{"author and order asc", issues.ListIssuesArgs{CreatedByUser: &w.owner, Order: issues.OrderAsc},
			issues.ListAllIssuesArgs{CreatedByUser: &w.owner, Order: issues.OrderAsc}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			walked, _ := w.walkProject(t, tc.p, 1)
			args := tc.p
			args.ProjectID, args.Caller = w.p, &w.owner
			if n, err := w.store.CountIssues(w.ctx, args); err != nil || n != len(walked) {
				t.Errorf("CountIssues = %d, %v; the walk yields %d", n, err, len(walked))
			}
			for _, sc := range []struct {
				name  string
				ctx   context.Context
				scope authz.Scope
			}{
				{"caller", w.ctx, authz.ForUser(w.owner)},
				{"key of Q", keyCtx, authz.FromContext(keyCtx)},
			} {
				walkedAll, _ := w.walkAll(t, sc.ctx, sc.scope, tc.a, 1)
				a := tc.a
				a.Scope, a.Caller, a.CallerUsername = sc.scope, w.owner, w.ownerName
				if n, err := w.store.CountAllIssues(sc.ctx, a); err != nil || n != len(walkedAll) {
					t.Errorf("%s: CountAllIssues = %d, %v; the walk yields %d", sc.name, n, err, len(walkedAll))
				}
				if sc.name == "key of Q" {
					for _, id := range walkedAll {
						if slices.Contains(w.pIDs, id) {
							t.Errorf("key of Q: the walk lists %s of P", id)
						}
					}
				}
			}
		})
	}
	if _, err := w.store.CountAllIssues(w.ctx, issues.ListAllIssuesArgs{Scope: authz.ForUser(w.owner), Caller: w.owner, Q: "sync"}); err == nil {
		t.Errorf("CountAllIssues with a search: no error, want one")
	}
}

// TestListSync_FreshWrite: a confirmed write is in the next list with an
// updated-since bound not later than its updatedAt, with no delay. The
// row's updatedAt keeps the database's microseconds. Adding a label moves
// updatedAt and rowSeq forward and leaves version as it was.
func TestListSync_FreshWrite(t *testing.T) {
	w := seedSyncWorld(t)
	id := w.pIDs[0]
	scope := authz.ForUser(w.owner)

	row := func(t *testing.T, since *time.Time) *issues.IssueSummary {
		t.Helper()
		res, err := w.store.ListAllIssues(w.ctx, issues.ListAllIssuesArgs{
			Scope: scope, Caller: w.owner, UpdatedSince: since, IDs: []string{id}, Limit: 10})
		if err != nil {
			t.Fatalf("ListAllIssues: %v", err)
		}
		if len(res.Items) != 1 {
			return nil
		}
		return &res.Items[0]
	}
	// The seeded time has a full microsecond part; the row carries it as is.
	if r := row(t, &w.t0); r == nil || !r.UpdatedAt.Equal(w.t0) {
		t.Fatalf("the row updated at %v: %+v, want it with updatedAt %v", w.t0, r, w.t0)
	}

	before, err := w.store.GetIssue(w.ctx, id)
	if err != nil {
		t.Fatalf("GetIssue: %v", err)
	}
	after, err := w.store.AddLabel(w.ctx, id, "sync-label", issues.HumanActor(w.owner, w.ownerName), issues.LockOpts{})
	if err != nil {
		t.Fatalf("AddLabel: %v", err)
	}
	if !after.UpdatedAt.After(before.UpdatedAt) || after.RowSeq <= before.RowSeq || after.Version != before.Version {
		t.Errorf("after a label: updatedAt %v → %v, rowSeq %d → %d, version %d → %d; want later, greater, the same",
			before.UpdatedAt, after.UpdatedAt, before.RowSeq, after.RowSeq, before.Version, after.Version)
	}
	r := row(t, &after.UpdatedAt)
	if r == nil {
		t.Fatalf("the written row is not listed updated since its own updatedAt %v", after.UpdatedAt)
	}
	var stored time.Time
	if err := w.pool.QueryRow(context.Background(), `SELECT updated_at FROM issues WHERE id = $1`, id).Scan(&stored); err != nil {
		t.Fatalf("read updated_at: %v", err)
	}
	if !r.UpdatedAt.Equal(stored) || r.UpdatedAt.Nanosecond()%1000 != 0 {
		t.Errorf("listed updatedAt %v, stored %v; want the database value to the microsecond", r.UpdatedAt, stored)
	}
	later := after.UpdatedAt.Add(time.Microsecond)
	if r := row(t, &later); r != nil {
		t.Errorf("listed updated since a microsecond after its updatedAt: %+v", r)
	}
}

// TestListReads_RefuseBadArguments: the arguments a list or a count of
// issues, or the public event feed, refuses before it reads anything. The
// refusal is an error with no result; none of them reaches the pool, so the
// store has none.
func TestListReads_RefuseBadArguments(t *testing.T) {
	store := issues.NewStore(nil)
	ctx := context.Background()
	at, id, raw := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), "x-1", "raw"
	ranked := []uuid.UUID{uuid.New()}
	for _, c := range []struct {
		name string
		call func() (empty bool, err error)
	}{
		{"ListAllIssues: a raw cursor and a position", func() (bool, error) {
			r, err := store.ListAllIssues(ctx, issues.ListAllIssuesArgs{Cursor: &raw, CursorTime: &at, CursorID: &id})
			return r == nil, err
		}},
		{"ListAllIssues: a search in ascending order", func() (bool, error) {
			r, err := store.ListAllIssues(ctx, issues.ListAllIssuesArgs{Q: "word", Order: issues.OrderAsc})
			return r == nil, err
		}},
		{"ListAllIssues: a search continued by a position", func() (bool, error) {
			r, err := store.ListAllIssues(ctx, issues.ListAllIssuesArgs{Q: "word", CursorTime: &at, CursorID: &id})
			return r == nil, err
		}},
		{"CountIssues: the ranked mode", func() (bool, error) {
			n, err := store.CountIssues(ctx, issues.ListIssuesArgs{ProjectIDs: ranked})
			return n == 0, err
		}},
		{"ListIssues: the ranked mode with a position", func() (bool, error) {
			r, err := store.ListIssues(ctx, issues.ListIssuesArgs{ProjectIDs: ranked, CursorTime: &at, CursorID: &id})
			return r == nil, err
		}},
		{"ListPublicActivity: an unknown feed", func() (bool, error) {
			items, next, err := store.ListPublicActivity(ctx, issues.PublicFeed{}, nil, 10)
			return items == nil && next == nil, err
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			empty, err := c.call()
			if err == nil || !empty {
				t.Errorf("error %v, empty result %v; want an error and no result", err, empty)
			}
		})
	}
}

// TestListReads_KeepTheFirstReadError: when the first read of a list or a
// count fails — here the request is cancelled before the call — the
// failure is returned, not an empty success. The caller is a user, so the
// reader's horizon is read from the database.
func TestListReads_KeepTheFirstReadError(t *testing.T) {
	store := issues.NewStore(testsupport.NewTestPool(t))
	ctx, cancel := context.WithCancel(auth.WithUserRole(auth.WithUserID(context.Background(), uuid.New()), "user"))
	cancel()
	project := uuid.New()
	for _, c := range []struct {
		name string
		call func() (empty bool, err error)
	}{
		{"ListPublicActivity: my feed (the reader's projects)", func() (bool, error) {
			items, _, err := store.ListPublicActivity(ctx, issues.PublicFeed{Kind: issues.PublicFeedMe}, nil, 10)
			return items == nil, err
		}},
		{"ListPublicActivity: a project's feed (the page)", func() (bool, error) {
			items, _, err := store.ListPublicActivity(ctx, issues.PublicFeed{Kind: issues.PublicFeedProject, ProjectID: project}, nil, 10)
			return items == nil, err
		}},
		{"CountIssues: a project (the reader's horizon)", func() (bool, error) {
			_, err := store.CountIssues(ctx, issues.ListIssuesArgs{ProjectID: project})
			return true, err
		}},
		{"CountAllIssues: no search (the reader's horizon)", func() (bool, error) {
			_, err := store.CountAllIssues(ctx, issues.ListAllIssuesArgs{})
			return true, err
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			empty, err := c.call()
			if !errors.Is(err, context.Canceled) || !empty {
				t.Errorf("error %v, empty result %v; want the cancellation and no result", err, empty)
			}
		})
	}
}

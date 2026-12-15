package issues_test

// list_ranked_test.go — the ranked mode of ListIssues (US-1, FOR-PLAN A1):
// the issues of several projects in one statement, ordered by the place of
// the project in the list and then by the usual order of the list, cut at
// the limit, without a count; the other conditions act as in the single
// project mode, and that mode keeps its rows, order and Total.
//
// The references are id literals written from that rule against the
// fixture, never the output of ListIssues.

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"skein-api/internal/auth"
	"skein-api/internal/dependencies"
	"skein-api/internal/issues"
	"skein-api/internal/testsupport"
)

var rankedT0 = time.Date(2024, 4, 1, 0, 0, 0, 0, time.UTC)

// rankedTask inserts a task with the given status, assignee ("" — none)
// and change time (minutes after rankedT0).
func rankedTask(t *testing.T, pool *pgxpool.Pool, project, creator uuid.UUID, id, status string, minute int, assignee string) string {
	t.Helper()
	testsupport.SeedIssue(t, pool, project, creator, id, "ranked "+id, status, 2)
	var a any
	if assignee != "" {
		a = assignee
	}
	if _, err := pool.Exec(context.Background(),
		`UPDATE issues SET assignee = $2, updated_at = $3 WHERE id = $1`,
		id, a, rankedT0.Add(time.Duration(minute)*time.Minute)); err != nil {
		t.Fatalf("set the assignee and the change time of %s: %v", id, err)
	}
	return id
}

func listedIDs(res *issues.ListResult) []string {
	out := []string{}
	for _, it := range res.Items {
		out = append(out, it.ID)
	}
	return out
}

// TestListIssues_RankedMode — row 28 of the matrix.
//
//	A  a1 open me min 5 (component)   a2 in_progress me min 8
//	   a3 open other min 9            a4 open me min 7, blocked by a5
//	   a5 open, no assignee, min 1
//	B  b1 open me min 3               b2 open me min 6
//	C  c1 open me min 10 (not listed)
//
// Listed as [B, A]: B's rows first, newest first, then A's — a plain sort
// by change time would interleave them. Red when the project's rank is
// ignored.
func TestListIssues_RankedMode(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	me, meName := testsupport.SeedUser(t, pool, "user")
	_, otherName := testsupport.SeedUser(t, pool, "user")
	a, ax := testsupport.SeedProject(t, pool, me, "rka")
	b, bx := testsupport.SeedProject(t, pool, me, "rkb")
	c, cx := testsupport.SeedProject(t, pool, me, "rkc")
	id := func(prefix string, k int) string { return fmt.Sprintf("%s-%d", prefix, k) }

	a1 := rankedTask(t, pool, a, me, id(ax, 1), issues.StatusOpen, 5, meName)
	a2 := rankedTask(t, pool, a, me, id(ax, 2), issues.StatusInProgress, 8, meName)
	a3 := rankedTask(t, pool, a, me, id(ax, 3), issues.StatusOpen, 9, otherName)
	a4 := rankedTask(t, pool, a, me, id(ax, 4), issues.StatusOpen, 7, meName)
	a5 := rankedTask(t, pool, a, me, id(ax, 5), issues.StatusOpen, 1, "")
	testsupport.SeedDep(t, pool, a4, a5, dependencies.DepBlocks, me)
	b1 := rankedTask(t, pool, b, me, id(bx, 1), issues.StatusOpen, 3, meName)
	b2 := rankedTask(t, pool, b, me, id(bx, 2), issues.StatusOpen, 6, meName)
	rankedTask(t, pool, c, me, id(cx, 1), issues.StatusOpen, 10, meName)
	comp := testsupport.SeedComponent(t, pool, a, me, "rkcomp", "")
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO issue_components (issue_id, component_id) VALUES ($1, $2)`, a1, comp); err != nil {
		t.Fatalf("attach the component: %v", err)
	}

	ctx := auth.WithUserRole(auth.WithUserID(context.Background(), me), "user")
	store := issues.NewStore(pool)
	yes, no := true, false

	for _, tc := range []struct {
		name string
		args issues.ListIssuesArgs
		want []string
	}{
		{"rank of the project first", issues.ListIssuesArgs{Statuses: []string{issues.StatusOpen}, Assignee: &meName, Limit: 10},
			[]string{b2, b1, a4, a1}},
		{"cut at the limit", issues.ListIssuesArgs{Statuses: []string{issues.StatusOpen}, Assignee: &meName, Limit: 3},
			[]string{b2, b1, a4}},
		{"statuses", issues.ListIssuesArgs{Statuses: []string{issues.StatusInProgress}, Assignee: &meName, Limit: 10},
			[]string{a2}},
		{"assignee", issues.ListIssuesArgs{Statuses: []string{issues.StatusOpen}, Assignee: &otherName, Limit: 10},
			[]string{a3}},
		{"component", issues.ListIssuesArgs{Assignee: &meName, ComponentID: &comp, Limit: 10},
			[]string{a1}},
		{"blocked", issues.ListIssuesArgs{Assignee: &meName, IsBlocked: &yes, Limit: 10},
			[]string{a4}},
		{"not blocked", issues.ListIssuesArgs{Statuses: []string{issues.StatusOpen}, Assignee: &meName, IsBlocked: &no, Limit: 10},
			[]string{b2, b1, a1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := tc.args
			args.ProjectIDs = []uuid.UUID{b, a}
			res, err := store.ListIssues(ctx, args)
			if err != nil {
				t.Fatalf("ListIssues: %v", err)
			}
			if got := listedIDs(res); !slices.Equal(got, tc.want) {
				t.Errorf("rows = %v, want %v", got, tc.want)
			}
			if res.Total != 0 || res.HasMore || res.NextCursor != nil {
				t.Errorf("ranked mode: Total %d, HasMore %v, NextCursor %v; want no count and no next page",
					res.Total, res.HasMore, res.NextCursor)
			}
		})
	}

	t.Run("single project mode unchanged", func(t *testing.T) {
		res, err := store.ListIssues(ctx, issues.ListIssuesArgs{ProjectID: a, Limit: 10})
		if err != nil {
			t.Fatalf("ListIssues: %v", err)
		}
		if got, want := listedIDs(res), []string{a3, a2, a4, a1, a5}; !slices.Equal(got, want) {
			t.Errorf("rows = %v, want %v", got, want)
		}
		if res.Total != 5 {
			t.Errorf("Total = %d, want 5", res.Total)
		}
		res, err = store.ListIssues(ctx, issues.ListIssuesArgs{ProjectID: a, Assignee: &meName, Limit: 2})
		if err != nil {
			t.Fatalf("ListIssues: %v", err)
		}
		if got, want := listedIDs(res), []string{a2, a4}; !slices.Equal(got, want) {
			t.Errorf("first page = %v, want %v", got, want)
		}
		if res.Total != 3 || !res.HasMore || res.NextCursor == nil {
			t.Errorf("first page: Total %d, HasMore %v, NextCursor %v; want 3, a next page",
				res.Total, res.HasMore, res.NextCursor)
		}
	})

	t.Run("one mode at a time", func(t *testing.T) {
		if _, err := store.ListIssues(ctx, issues.ListIssuesArgs{ProjectID: a, ProjectIDs: []uuid.UUID{b}}); err == nil {
			t.Error("ProjectID with ProjectIDs: no error, want a refusal")
		}
	})
}

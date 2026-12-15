package dependencies_test

// ready_ranked_test.go — the ranked mode of the ready list (US-1): the
// readiness predicate of the single project mode (status.GatesReadiness:
// a standing blocker does not hold, an in-progress or deferred one does, a
// hidden one does), the rows ordered by the place of the project in the
// list, then priority, freshness and id, cut at the limit.
//
// The references are id literals written from that rule against the
// fixture, never the output of the list.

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
	"skein-api/internal/testsupport"
)

var readyT0 = time.Date(2024, 5, 1, 0, 0, 0, 0, time.UTC)

// readyTask inserts a task with the given status, priority, change time
// (minutes after readyT0) and assignee ("" — none).
func readyTask(t *testing.T, pool *pgxpool.Pool, project, creator uuid.UUID, id, status string, priority, minute int, assignee string) string {
	t.Helper()
	testsupport.SeedIssue(t, pool, project, creator, id, "ready "+id, status, priority)
	var a any
	if assignee != "" {
		a = assignee
	}
	if _, err := pool.Exec(context.Background(),
		`UPDATE issues SET assignee = $2, updated_at = $3 WHERE id = $1`,
		id, a, readyT0.Add(time.Duration(minute)*time.Minute)); err != nil {
		t.Fatalf("set the assignee and the change time of %s: %v", id, err)
	}
	return id
}

func readyIDs(items []dependencies.IssueSummary) []string {
	out := []string{}
	for _, it := range items {
		out = append(out, it.ID)
	}
	return out
}

// TestListReadyRanked — row 29 of the matrix.
//
//	A  a1 open prio 2 min 5                 a2 open prio 1 min 3, blocked by a3 (standing)
//	   a4 open prio 0, blocked by a5 (in_progress)
//	   a6 open prio 0, blocked by a7 (deferred)
//	   a8 open prio 0, blocked by h1 (open, in a project the reader does not see)
//	   a9 open prio 2 min 5 (ties a1 on priority and time: id decides)
//	B  b1 open prio 4 min 1
//
// Listed as [B, A]: b1 first though its priority is the lowest, then A's
// ready rows by priority, freshness, id. Red when the ranked mode decides
// readiness otherwise than the single mode, or ignores the rank.
func TestListReadyRanked(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	me, meName := testsupport.SeedUser(t, pool, "user")
	other, _ := testsupport.SeedUser(t, pool, "user")
	a, ax := testsupport.SeedProject(t, pool, me, "rda")
	b, bx := testsupport.SeedProject(t, pool, me, "rdb")
	h, hx := testsupport.SeedProjectInSpace(t, pool, other, testsupport.SeedSpace(t, pool, other), "rdh")
	id := func(prefix string, k int) string { return fmt.Sprintf("%s-%d", prefix, k) }

	h1 := readyTask(t, pool, h, other, id(hx, 1), "open", 2, 0, "")
	a1 := readyTask(t, pool, a, me, id(ax, 1), "open", 2, 5, meName)
	a2 := readyTask(t, pool, a, me, id(ax, 2), "open", 1, 3, meName)
	for _, c := range []struct {
		subject, blocker int
		blockerStatus    string
	}{{2, 3, "standing"}, {4, 5, "in_progress"}, {6, 7, "deferred"}} {
		if c.subject != 2 {
			readyTask(t, pool, a, me, id(ax, c.subject), "open", 0, 4, meName)
		}
		readyTask(t, pool, a, me, id(ax, c.blocker), c.blockerStatus, 2, 0, "")
		testsupport.SeedDep(t, pool, id(ax, c.subject), id(ax, c.blocker), dependencies.DepBlocks, me)
	}
	a8 := readyTask(t, pool, a, me, id(ax, 8), "open", 0, 4, meName)
	testsupport.SeedDep(t, pool, a8, h1, dependencies.DepBlocks, me)
	a9 := readyTask(t, pool, a, me, id(ax, 9), "open", 2, 5, meName)
	b1 := readyTask(t, pool, b, me, id(bx, 1), "open", 4, 1, meName)

	ctx := auth.WithUserRole(auth.WithUserID(context.Background(), me), "user")
	store := dependencies.NewStore(pool)
	filters := dependencies.ReadyFilters{Assignee: &meName}

	single, err := store.ListReady(ctx, a, filters, 10)
	if err != nil {
		t.Fatalf("ListReady: %v", err)
	}
	if got, want := readyIDs(single), []string{a2, a1, a9}; !slices.Equal(got, want) {
		t.Errorf("single mode = %v, want %v", got, want)
	}

	for _, c := range []struct {
		name     string
		projects []uuid.UUID
		limit    int
		want     []string
	}{
		{"rank of the project first", []uuid.UUID{b, a}, 10, []string{b1, a2, a1, a9}},
		{"cut at the limit", []uuid.UUID{b, a}, 2, []string{b1, a2}},
		{"one project reads as the single mode", []uuid.UUID{a}, 10, readyIDs(single)},
		{"no project", []uuid.UUID{}, 10, []string{}},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, err := store.ListReadyRanked(ctx, c.projects, filters, c.limit)
			if err != nil {
				t.Fatalf("ListReadyRanked: %v", err)
			}
			if ids := readyIDs(got); !slices.Equal(ids, c.want) {
				t.Errorf("rows = %v, want %v", ids, c.want)
			}
		})
	}
}

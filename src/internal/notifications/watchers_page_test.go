package notifications_test

// watchers_page_test.go — row 97 (US-10, INV-5): the keyset pages of the
// watchers of an issue and of a project. Reference, from the spec: the
// pages are ordered by (since, user id), cross no watcher twice and lose
// none — watchers who started watching at the same moment on a page
// boundary included; the set is the one the web UI lists
// (ListIssueWatchers, ListProjectWatchers: a sticky-unwatched project
// subscription is not a watcher); hasMore is whether a row follows the
// page; each watcher carries the person marks the web UI list carries. A
// read whose statement fails returns that error and no watchers.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"skein-api/internal/notifications"
	"skein-api/internal/testsupport"
)

// watcherSeed is one subscription: its user and its start.
type watcherSeed struct {
	user  uuid.UUID
	since time.Time
}

// seedWatchers makes users watch the issue and the project: three at t0
// (ties), two at t1, one at t2, and the last of them a deleted account. A
// project subscription that was sticky-unwatched is added at t0 as well.
// Every subscription has the reason manual, except the issue subscription
// of the first user (known), which has creator and manual.
func seedWatchers(t *testing.T, pool *pgxpool.Pool, issueID string, projectID uuid.UUID) (known, unwatched uuid.UUID) {
	t.Helper()
	ctx := context.Background()
	t0 := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	var seeds []watcherSeed
	for i, at := range []time.Time{t0, t0, t0, t0.Add(time.Minute), t0.Add(time.Minute), t0.Add(2 * time.Minute)} {
		u, _ := testsupport.SeedUser(t, pool, "user")
		if i == 5 {
			if _, err := pool.Exec(ctx, `UPDATE users SET deleted_at = now(), pseudonym = 'deleted-' || substr(md5(id::text), 1, 8) WHERE id = $1`, u); err != nil {
				t.Fatalf("delete a watcher's account: %v", err)
			}
		}
		seeds = append(seeds, watcherSeed{u, at})
	}
	known = seeds[0].user
	for _, s := range seeds {
		reasons := []string{"manual"}
		if s.user == known {
			reasons = []string{"creator", "manual"}
		}
		if _, err := pool.Exec(ctx, `INSERT INTO issue_watchers (issue_id, user_id, reasons, since) VALUES ($1, $2, $4::text[], $3)`,
			issueID, s.user, s.since, reasons); err != nil {
			t.Fatalf("seed an issue watcher: %v", err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO project_watchers (project_id, user_id, reasons, since) VALUES ($1, $2, ARRAY['manual']::text[], $3)`,
			projectID, s.user, s.since); err != nil {
			t.Fatalf("seed a project watcher: %v", err)
		}
	}
	unwatched, _ = testsupport.SeedUser(t, pool, "user")
	if _, err := pool.Exec(ctx, `INSERT INTO project_watchers (project_id, user_id, reasons, since) VALUES ($1, $2, ARRAY['unwatched']::text[], $3)`,
		projectID, unwatched, t0); err != nil {
		t.Fatalf("seed an unwatched subscription: %v", err)
	}
	return known, unwatched
}

// watcherReasons returns the sorted reasons of user in list, and whether user is
// there.
func watcherReasons(list []notifications.WatcherDTO, user uuid.UUID) ([]string, bool) {
	for _, w := range list {
		if w.UserID == user {
			return slices.Sorted(slices.Values(w.Reasons)), true
		}
	}
	return nil, false
}

// pager reads one page of a watcher list.
type pager func(after *notifications.WatcherPosition, limit int) ([]notifications.WatcherDTO, bool, error)

// walk reads every page of p at limit and returns the watchers in page
// order, checking that every page but the last says hasMore.
func walk(t *testing.T, p pager, limit int) []notifications.WatcherDTO {
	t.Helper()
	var out []notifications.WatcherDTO
	var after *notifications.WatcherPosition
	for pages := 0; ; pages++ {
		if pages > 100 {
			t.Fatal("the pages do not end")
		}
		page, more, err := p(after, limit)
		if err != nil {
			t.Fatalf("page %d: %v", pages, err)
		}
		if len(page) > limit {
			t.Fatalf("page %d holds %d watchers, limit %d", pages, len(page), limit)
		}
		out = append(out, page...)
		if !more {
			return out
		}
		if len(page) != limit {
			t.Fatalf("page %d holds %d watchers and says hasMore", pages, len(page))
		}
		last := page[len(page)-1]
		after = &notifications.WatcherPosition{Since: last.Since, UserID: last.UserID}
	}
}

// inKeyOrder is the web UI list ordered by the contract of the pages:
// since, then user id (byte order, as PostgreSQL orders uuid).
func inKeyOrder(list []notifications.WatcherDTO) []notifications.WatcherDTO {
	out := slices.Clone(list)
	slices.SortFunc(out, func(a, b notifications.WatcherDTO) int {
		if c := a.Since.Compare(b.Since); c != 0 {
			return c
		}
		return bytes.Compare(a.UserID[:], b.UserID[:])
	})
	return out
}

// sameWatcher compares two watchers member by member.
func sameWatcher(a, b notifications.WatcherDTO) bool {
	return a.UserID == b.UserID && a.Username == b.Username && a.Name == b.Name &&
		slices.Equal(a.Reasons, b.Reasons) && a.Since.Equal(b.Since) &&
		a.Departed == b.Departed && a.Deleted == b.Deleted &&
		(a.Pseudonym == nil) == (b.Pseudonym == nil) && (a.Pseudonym == nil || *a.Pseudonym == *b.Pseudonym)
}

func TestWatchersPage_MatchesTheUIList(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	ctx := context.Background()
	store := notifications.NewStore(pool)
	owner, _ := testsupport.SeedUser(t, pool, "user")
	projectID, prefix := testsupport.SeedProject(t, pool, owner, "wpg")
	issueID := testsupport.SeedIssue(t, pool, projectID, owner, prefix+"-1", "watched", "open", 2)
	known, unwatched := seedWatchers(t, pool, issueID, projectID)

	issueUI, err := store.ListIssueWatchers(ctx, issueID)
	if err != nil {
		t.Fatalf("ListIssueWatchers: %v", err)
	}
	projectUI, err := store.ListProjectWatchers(ctx, projectID)
	if err != nil {
		t.Fatalf("ListProjectWatchers: %v", err)
	}
	if len(issueUI) != 6 || len(projectUI) != 6 {
		t.Fatalf("the UI lists hold %d and %d watchers, want 6 and 6", len(issueUI), len(projectUI))
	}
	if !slices.ContainsFunc(issueUI, func(w notifications.WatcherDTO) bool { return w.Deleted && w.Pseudonym != nil }) {
		t.Fatal("the fixture has no deleted watcher with a pseudonym")
	}

	for _, c := range []struct {
		name        string
		ui          []notifications.WatcherDTO
		page        pager
		knownReason []string
	}{
		{"issue", issueUI, func(after *notifications.WatcherPosition, limit int) ([]notifications.WatcherDTO, bool, error) {
			return store.IssueWatchersPage(ctx, issueID, after, limit)
		}, []string{"creator", "manual"}},
		{"project", projectUI, func(after *notifications.WatcherPosition, limit int) ([]notifications.WatcherDTO, bool, error) {
			return store.ProjectWatchersPage(ctx, projectID, after, limit)
		}, []string{"manual"}},
	} {
		want := inKeyOrder(c.ui)
		// The reasons against the seeded ones, not only against the web UI
		// list, which reads the same statement.
		if got, ok := watcherReasons(walk(t, c.page, 2), known); !ok || !slices.Equal(got, c.knownReason) {
			t.Errorf("%s: the reasons of the seeded subscription %v (listed %v), want %v", c.name, got, ok, c.knownReason)
		}
		// Limits 2 and 4 put a page boundary among the three watchers of t0
		// (after the second) and between the two of t1.
		for _, limit := range []int{1, 2, 4, 5, 6, 7} {
			t.Run(fmt.Sprintf("%s/limit=%d", c.name, limit), func(t *testing.T) {
				got := walk(t, c.page, limit)
				if len(got) != len(want) {
					t.Fatalf("%d watchers over the pages, want %d", len(got), len(want))
				}
				for i := range want {
					if !sameWatcher(got[i], want[i]) {
						t.Errorf("watcher %d: %+v, want %+v", i, got[i], want[i])
					}
				}
			})
		}
		// hasMore is whether a row follows: a limit of exactly the set says
		// no, one less says yes.
		if _, more, err := c.page(nil, len(want)); err != nil || more {
			t.Errorf("%s: limit %d of %d watchers says hasMore %v (%v)", c.name, len(want), len(want), more, err)
		}
		if _, more, err := c.page(nil, len(want)-1); err != nil || !more {
			t.Errorf("%s: limit %d of %d watchers says hasMore %v (%v)", c.name, len(want)-1, len(want), more, err)
		}
	}

	// The sticky-unwatched subscription is no watcher of the project.
	all, _, err := store.ProjectWatchersPage(ctx, projectID, nil, 100)
	if err != nil {
		t.Fatalf("ProjectWatchersPage: %v", err)
	}
	if slices.ContainsFunc(all, func(w notifications.WatcherDTO) bool { return w.UserID == unwatched }) {
		t.Error("a sticky-unwatched subscription is listed as a watcher of the project")
	}

	// A read that fails returns its error, wrapped, and no watchers: the
	// context is cancelled before the call, so the statement itself fails.
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	for _, c := range []struct {
		name string
		read func() ([]notifications.WatcherDTO, bool, error)
	}{
		{"IssueWatchersPage", func() ([]notifications.WatcherDTO, bool, error) {
			return store.IssueWatchersPage(cancelled, issueID, nil, 2)
		}},
		{"ProjectWatchersPage", func() ([]notifications.WatcherDTO, bool, error) {
			return store.ProjectWatchersPage(cancelled, projectID, nil, 2)
		}},
		{"ListIssueWatchers", func() ([]notifications.WatcherDTO, bool, error) {
			list, err := store.ListIssueWatchers(cancelled, issueID)
			return list, false, err
		}},
	} {
		t.Run("failed read/"+c.name, func(t *testing.T) {
			list, more, err := c.read()
			if !errors.Is(err, context.Canceled) {
				t.Errorf("err = %v, want the cancellation of the read", err)
			}
			if len(list) != 0 || more {
				t.Errorf("a failed read gave %d watchers, hasMore %v; want none", len(list), more)
			}
		})
	}
}

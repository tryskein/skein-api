package issues

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"skein-api/internal/authz"
)

// sk-721 — the tree walk is cut at MaxNodes+1 rows, not after enumerating
// every path.
//
// A walk row is one path to an issue. On the full transitive DAG of blocks
// edges over 22 issues (issue i blocks every issue j > i, 231 edges) there
// are 2^21 paths from the first issue and only 22 issues. The tree query used
// to sort the whole walk before its LIMIT, so Postgres enumerated all paths
// and spilled them to pgsql_tmp — the sk-647 disk-exhaustion pattern, reached
// here by a user switching on the "blocks" lens in the tree view.
//
// Resource criterion, deterministic and not a clock: the store runs on a pool
// whose sessions start with work_mem = 1MB and temp_file_limit = 1MB (the test
// role is a superuser, so the startup packet may set both). 1001 rows fit in
// memory far below that; two million cannot, and Postgres cancels the query
// with 53400. The settings are read back before the run, so the verdict never
// depends on server defaults.

// newResourceCappedPool opens a pool on TEST_DATABASE_URL whose every session
// starts with work_mem and temp_file_limit at 1MB.
func newResourceCappedPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	cfg, err := pgxpool.ParseConfig(os.Getenv(testDatabaseURL))
	if err != nil {
		t.Fatalf("parse %s: %v", testDatabaseURL, err)
	}
	cfg.ConnConfig.RuntimeParams["work_mem"] = "1MB"
	cfg.ConnConfig.RuntimeParams["temp_file_limit"] = "1MB"
	cfg.MaxConns = 2
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatalf("open resource-capped pool: %v", err)
	}
	t.Cleanup(pool.Close)
	for _, name := range []string{"work_mem", "temp_file_limit"} {
		var got string
		if err := pool.QueryRow(context.Background(), "SELECT current_setting($1)", name).Scan(&got); err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		if got != "1MB" {
			t.Fatalf("%s = %q on the capped pool, want 1MB", name, got)
		}
	}
	return pool
}

// seedTransitiveBlocksDAG creates n issues and a blocks edge from every
// issue to every later one, returning the ids in creation order.
func seedTransitiveBlocksDAG(t *testing.T, pool *pgxpool.Pool, pid, owner uuid.UUID, prefix string, n int) []string {
	t.Helper()
	ids := make([]string, n)
	for i := range n {
		ids[i] = fmt.Sprintf("%s-%d", prefix, i+1)
		seedIssue(t, pool, pid, owner, ids[i], ids[i])
	}
	var froms, tos []string
	for i := range n {
		for j := i + 1; j < n; j++ {
			froms = append(froms, ids[i])
			tos = append(tos, ids[j])
		}
	}
	if _, err := pool.Exec(context.Background(), `
INSERT INTO dependencies (from_id, to_id, type, metadata, version, created_by, created_at)
SELECT f, t, 'blocks', '{}'::jsonb, 1, $3, now()
  FROM unnest($1::text[], $2::text[]) AS e(f, t)`, froms, tos, owner); err != nil {
		t.Fatalf("seed %d blocks edges: %v", len(froms), err)
	}
	return ids
}

// The walk across blocks happens in the project forest (no RootID): since
// sk-966 a walk anchored at one issue recurses across parent-child only, so
// the forest is where a dense blocks DAG still multiplies paths. Each subtest
// seeds its own project, because the forest of a project is all of it.
func TestIssueTree_DenseBlocksDAG_BoundedResources(t *testing.T) {
	seedPool := newTestPool(t)
	owner := seedUser(t, seedPool)
	store := NewStore(newResourceCappedPool(t))

	forestOf := func(pid uuid.UUID) (*IssueTreeResult, error) {
		return store.IssueTree(storeFixtureCtx(), IssueTreeArgs{
			Caller:    owner,
			Scope:     authz.ForUser(owner),
			ProjectID: &pid,
			Types:     []string{"parent-child", "blocks"},
		})
	}

	t.Run("over the node limit answers tree_too_large", func(t *testing.T) {
		const n = 22 // 2^21 paths from the first issue
		pid, prefix := seedProject(t, seedPool, owner)
		seedTransitiveBlocksDAG(t, seedPool, pid, owner, prefix, n)

		_, err := forestOf(pid)
		var tooLarge *ErrTreeTooLarge
		if !errors.As(err, &tooLarge) {
			t.Fatalf("IssueTree over the forest of the %d-issue transitive blocks DAG = %v, want ErrTreeTooLarge within work_mem/temp_file_limit 1MB",
				n, err)
		}
		if tooLarge.Limit != IssueTreeDefaultMaxNodes {
			t.Fatalf("ErrTreeTooLarge.Limit = %d, want %d", tooLarge.Limit, IssueTreeDefaultMaxNodes)
		}
		if tooLarge.Exceeded != "" {
			t.Fatalf("ErrTreeTooLarge.Exceeded = %q, want empty: the forest walk itself is over", tooLarge.Exceeded)
		}
	})

	// Under the limit the whole walk still comes back, deduplicated by the
	// sk-36 rule: the first (shallowest) occurrence is canonical, a later one
	// is a reference row with no subtree. No issue of the DAG has a
	// parent-child parent, so each is a root of the forest and canonical
	// there; every blocks edge i → j gives one reference row of j under the
	// root i (its own subtree is not expanded) = C(6,2) = 15, each pointing
	// at j itself, whose canonical row is a root.
	t.Run("under the node limit returns the deduplicated walk", func(t *testing.T) {
		const n = 6
		pid, prefix := seedProject(t, seedPool, owner)
		ids := seedTransitiveBlocksDAG(t, seedPool, pid, owner, prefix, n)

		res, err := forestOf(pid)
		if err != nil {
			t.Fatalf("IssueTree over the forest of the %d-issue transitive blocks DAG: %v", n, err)
		}
		canonical := map[string]int{}
		references := 0
		for _, row := range res.Items {
			if !row.IsReference {
				canonical[row.Item.ID]++
				if row.Depth != 0 {
					t.Errorf("canonical row %s at depth %d, want 0 (a root of the forest)", row.Item.ID, row.Depth)
				}
				continue
			}
			references++
			if row.FirstSeenAt == nil || *row.FirstSeenAt != row.Item.ID {
				t.Errorf("reference row %s (depth %d) FirstSeenAt = %v, want %s", row.Item.ID, row.Depth, row.FirstSeenAt, row.Item.ID)
			}
		}
		for _, id := range ids {
			if canonical[id] != 1 {
				t.Errorf("canonical rows for %s = %d, want 1", id, canonical[id])
			}
		}
		if references != 15 {
			t.Errorf("reference rows = %d, want 15", references)
		}
	})
}

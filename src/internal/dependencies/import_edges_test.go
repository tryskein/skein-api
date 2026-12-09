package dependencies

// import_edges_test.go — matrix row 24 (INV-6, INV-24): an edge written
// without the cycle walk (CreateDepInput.AcyclicProven, the issue-tree
// import's path) is still one row and one dependency.created event, and
// the shared rules still refuse what they refuse on every other path.

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"skein-api/internal/testsupport"
)

func seedIssueWithStatus(t *testing.T, pool *pgxpool.Pool, projectID, creator uuid.UUID, idStr, status string) {
	t.Helper()
	seedOpenIssue(t, pool, projectID, creator, idStr, idStr)
	if status == "open" {
		return
	}
	if _, err := pool.Exec(context.Background(), `UPDATE issues SET status = $2 WHERE id = $1`, idStr, status); err != nil {
		t.Fatalf("set status of %s: %v", idStr, err)
	}
}

// createProven runs CreateInTx with AcyclicProven in a serializable
// transaction of its own, as the import's unit transaction does.
func createProven(t *testing.T, pool *pgxpool.Pool, fromID string, in CreateDepInput, user uuid.UUID) error {
	t.Helper()
	in.AcyclicProven = true
	return pgx.BeginTxFunc(context.Background(), pool, pgx.TxOptions{IsoLevel: pgx.Serializable}, func(tx pgx.Tx) error {
		_, err := CreateInTx(context.Background(), tx, fromID, in,
			CallerAccess{UserID: user, Role: "user"}, HumanActor(user, "importer"))
		return err
	})
}

func countEdge(t *testing.T, pool *pgxpool.Pool, fromID, toID, depType string) (rows, events int) {
	t.Helper()
	ctx := context.Background()
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM dependencies WHERE from_id = $1 AND to_id = $2 AND type = $3`,
		fromID, toID, depType).Scan(&rows); err != nil {
		t.Fatalf("count edges: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM events WHERE event_type = $1 AND entity_id = $2`,
		EventDependencyCreated, dependencyEntityID(fromID, toID, depType)).Scan(&events); err != nil {
		t.Fatalf("count events: %v", err)
	}
	return rows, events
}

// TestCreateInTx_AcyclicProven_OneEdgeOneEvent — row 24.
func TestCreateInTx_AcyclicProven_OneEdgeOneEvent(t *testing.T) {
	pool := newTestPool(t)
	user := seedUser(t, pool)
	pid, prefix := seedProject(t, pool, user)

	gate := "all-children"
	for i, tc := range []struct {
		depType string
		gate    *string
	}{
		{DepBlocks, nil},
		{DepWaitsFor, &gate},
		{DepRelated, nil},
		{DepDiscoveredFrom, nil},
		{DepSupersedes, nil},
		{DepDuplicates, nil},
	} {
		t.Run(tc.depType, func(t *testing.T) {
			from, to := prefix+"-"+itoa(100+2*i), prefix+"-"+itoa(101+2*i)
			seedOpenIssue(t, pool, pid, user, from, from)
			seedOpenIssue(t, pool, pid, user, to, to)
			if err := createProven(t, pool, from, CreateDepInput{ToID: to, Type: tc.depType, Gate: tc.gate}, user); err != nil {
				t.Fatalf("CreateInTx without the walk: %v", err)
			}
			if rows, events := countEdge(t, pool, from, to, tc.depType); rows != 1 || events != 1 {
				t.Errorf("%s: %d rows and %d dependency.created events, want 1 and 1", tc.depType, rows, events)
			}
			if tc.gate != nil {
				var got string
				if err := pool.QueryRow(context.Background(),
					`SELECT metadata->>'gate' FROM dependencies WHERE from_id = $1 AND to_id = $2`, from, to).Scan(&got); err != nil || got != gate {
					t.Errorf("gate = %q (%v), want %q", got, err, gate)
				}
			}
		})
	}

	t.Run("shared rules still refuse", func(t *testing.T) {
		from := prefix + "-200"
		seedOpenIssue(t, pool, pid, user, from, from)

		standing := prefix + "-201"
		seedIssueWithStatus(t, pool, pid, user, standing, "standing")
		if err := createProven(t, pool, from, CreateDepInput{ToID: standing, Type: DepBlocks}, user); !errors.Is(err, ErrBlockerTargetStanding) {
			t.Errorf("blocks on a standing issue: %v, want blocker_target_standing", err)
		}

		otherSpace := testsupport.SeedSpace(t, pool, user)
		otherPid, otherPrefix := testsupport.SeedProjectInSpace(t, pool, user, otherSpace, "ide")
		foreign := otherPrefix + "-1"
		seedOpenIssue(t, pool, otherPid, user, foreign, foreign)
		t.Cleanup(func() {
			_, _ = pool.Exec(context.Background(), `DELETE FROM issues WHERE id = $1`, foreign)
		})
		if err := createProven(t, pool, from, CreateDepInput{ToID: foreign, Type: DepRelated}, user); !errors.Is(err, ErrTargetNotFound) {
			t.Errorf("an edge into another space: %v, want the target-not-found answer", err)
		}

		if err := createProven(t, pool, from, CreateDepInput{ToID: prefix + "-202", Type: "nonsense"}, user); err == nil {
			t.Error("an unknown edge type passed the path without the walk")
		}
		if err := createProven(t, pool, from, CreateDepInput{ToID: standing, Type: DepRelated, Gate: &gate}, user); err == nil {
			t.Error("a gate on a related edge passed the path without the walk")
		}
		for _, target := range []string{standing, foreign} {
			if rows, events := countEdge(t, pool, from, target, DepBlocks); rows != 0 || events != 0 {
				t.Errorf("a refused edge to %s left %d rows and %d events", target, rows, events)
			}
		}
	})
}

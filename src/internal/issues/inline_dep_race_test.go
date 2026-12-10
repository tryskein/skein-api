package issues

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"

	"skein-api/internal/dependencies"
)

// TestCreateIssue_InlineEdgeLostRace — an inline edge whose insert loses a
// serialization race (the abort the dependency store now keeps in its
// error) replays the create; when every replay loses, the failure stays
// the failure of that edge, with its index, target and type, and the
// sentinel of a retryable race.
func TestCreateIssue_InlineEdgeLostRace(t *testing.T) {
	pool := newTestPool(t)
	ctx := context.Background()
	owner := seedUser(t, pool)
	ownerName := readUsername(t, pool, owner)
	pid, prefix := seedProject(t, pool, owner)
	store := NewStore(pool)
	agent := agentActor(owner, ownerName)

	target, err := store.CreateIssue(ctx, pid, prefix, "counter",
		CreateIssueInput{Title: "target", Type: "task", Priority: 2, Source: SourceAgentDirected}, owner, agent)
	if err != nil {
		t.Fatalf("CreateIssue(target): %v", err)
	}
	stage := func(t *testing.T, bound int) {
		t.Helper()
		tag := "inline_edge_race_" + strings.ReplaceAll(uuid.NewString()[:8], "-", "")
		for _, ddl := range []string{
			`CREATE SEQUENCE ` + tag,
			fmt.Sprintf(`CREATE FUNCTION %s() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF nextval('%s') <= %d THEN
    RAISE EXCEPTION 'injected serialization failure' USING ERRCODE = '40001';
  END IF;
  RETURN NEW;
END $$`, tag, tag, bound),
			fmt.Sprintf(`CREATE TRIGGER %s BEFORE INSERT ON dependencies FOR EACH ROW
WHEN (NEW.type = 'related' AND NEW.from_id LIKE '%s-%%')
EXECUTE FUNCTION %s()`, tag, prefix, tag),
		} {
			if _, err := pool.Exec(ctx, ddl); err != nil {
				t.Fatalf("staging the race: %v", err)
			}
		}
		t.Cleanup(func() {
			c := context.Background()
			_, _ = pool.Exec(c, `DROP TRIGGER IF EXISTS `+tag+` ON dependencies`)
			_, _ = pool.Exec(c, `DROP FUNCTION IF EXISTS `+tag+`()`)
			_, _ = pool.Exec(c, `DROP SEQUENCE IF EXISTS `+tag)
		})
	}
	input := func(title string) CreateIssueInput {
		return CreateIssueInput{Title: title, Type: "task", Priority: 2, Source: SourceAgentDirected,
			Dependencies: []DependencyEdgeInput{
				{ToID: target.ID, Type: dependencies.DepBlocks},
				{ToID: target.ID, Type: dependencies.DepRelated},
			},
			DependenciesCaller: &DependenciesCaller{UserID: owner, Role: "user"}}
	}

	t.Run("one lost race is replayed", func(t *testing.T) {
		stage(t, 1)
		got, err := store.CreateIssue(ctx, pid, prefix, "counter", input("replayed"), owner, agent)
		if err != nil {
			t.Fatalf("the create with one lost race: %v, want it replayed", err)
		}
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM dependencies WHERE from_id = $1 AND to_id = $2`,
			got.ID, target.ID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 2 {
			t.Errorf("the replayed create wrote %d edges, want 2", n)
		}
	})

	t.Run("every race lost: the failure of the edge", func(t *testing.T) {
		stage(t, 1<<30)
		var before int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM issues WHERE project_id = $1`, pid).Scan(&before); err != nil {
			t.Fatal(err)
		}
		_, err := store.CreateIssue(ctx, pid, prefix, "counter", input("lost"), owner, agent)
		var depFail *ErrInlineDepFailed
		if !errors.As(err, &depFail) || depFail.Index != 1 || depFail.ToID != target.ID || depFail.Type != dependencies.DepRelated {
			t.Fatalf("the create that lost every race: %v, want the failure of dependencies[1]", err)
		}
		if !errors.Is(err, dependencies.ErrSerializationRetry) {
			t.Errorf("the failure of the edge %v does not carry the retryable race", err)
		}
		var after int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM issues WHERE project_id = $1`, pid).Scan(&after); err != nil {
			t.Fatal(err)
		}
		if after != before {
			t.Errorf("the failed create left %d issues, want none", after-before)
		}
	})
}

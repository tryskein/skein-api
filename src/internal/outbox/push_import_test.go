package outbox

// push_import_test.go — matrix row 63 (R-11, INV-26): the summary push of an
// import pass goes through the tract's own gate and sends. A recipient who
// lost the project gets nothing (access_revoked) and no part of the summary
// is built for him; a recipient with two devices gets two sends.
//
// The rows are what the imports package writes as a direct writer
// (imports/effects.go): the pass's import.completed event, a push-only
// notification row of reason import_summary with its project, and what the
// push says in import_summaries. They are seeded here as the fixture; the
// subject is the runner.

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"skein-api/internal/testsupport"
)

// importSummaryPush seeds the event of a pass in project and the summary
// row of recipient: issues in nodes, node when there is one.
func importSummaryPush(t *testing.T, pool *pgxpool.Pool, project, recipient uuid.UUID, issues, nodes int, node string) int64 {
	t.Helper()
	ctx := context.Background()
	eventID := seedEvent(t, pool, "import.completed", "project", project.String(), project)
	var id int64
	if err := pool.QueryRow(ctx, `
INSERT INTO notifications (user_id, event_id, type, project_id, reason, feed_channel,
                           push_state, push_next_attempt_at, push_deadline_at, card_resolved)
VALUES ($1, $2, 'import.completed', $3, 'import_summary', false, 'pending', now(), now() + interval '1 hour', true)
RETURNING id`, recipient, eventID, project).Scan(&id); err != nil {
		t.Fatalf("seeding the summary row: %v", err)
	}
	var nodeArg any
	if node != "" {
		nodeArg = node
	}
	if _, err := pool.Exec(ctx, `
INSERT INTO import_summaries (notification_id, issue_count, node_count, node_issue_id) VALUES ($1, $2, $3, $4)`,
		id, issues, nodes, nodeArg); err != nil {
		t.Fatalf("seeding the summary: %v", err)
	}
	return id
}

func TestPushRunner_ImportSummary(t *testing.T) {
	pool := newTestPool(t)
	ctx := context.Background()
	owner := seedUser(t, pool)
	project, _ := testsupport.SeedProject(t, pool, owner, "imsum")
	var projectName string
	if err := pool.QueryRow(ctx, `SELECT name FROM projects WHERE id = $1`, project).Scan(&projectName); err != nil {
		t.Fatal(err)
	}
	resetNotifications(t, pool, project)
	node := "imsum-" + uuid.NewString()[:6]
	seedIssue(t, pool, project, owner, node, "Release plan")

	t.Run("two devices — two sends of one summary", func(t *testing.T) {
		recipient := seedUser(t, pool)
		addProjectMember(t, pool, project, recipient)
		first := "https://push.example.com/imsum-a-" + uuid.NewString()[:8]
		second := "https://push.example.com/imsum-b-" + uuid.NewString()[:8]
		seedPushSubscription(t, pool, recipient, first)
		seedPushSubscription(t, pool, recipient, second)
		id := importSummaryPush(t, pool, project, recipient, 3, 1, node)

		s := &fakePushSender{enabled: true}
		if _, err := newRunner(pool, s).Tick(ctx); err != nil {
			t.Fatal(err)
		}
		for _, endpoint := range []string{first, second} {
			got := callsTo(s, endpoint)
			if len(got) != 1 {
				t.Fatalf("sends to %s: %d, want 1", endpoint, len(got))
			}
			p := got[0].payload
			if want := "📦 3 issues in " + projectName + ": Release plan"; p.Title != want {
				t.Errorf("title %q, want %q", p.Title, want)
			}
			if p.Category != "import_summary" || p.IssueID != node || !strings.HasSuffix(p.URL, "/issues/"+node) {
				t.Errorf("payload %+v: want category import_summary and the node %s", p, node)
			}
		}
		if state, outcome, _ := pushStateOf(t, pool, id); state != "final" || outcome == nil || *outcome != outcomeSuccess {
			t.Errorf("row %s/%v, want final/success", state, outcome)
		}
	})

	t.Run("the project lost before the send — access_revoked, nothing built", func(t *testing.T) {
		recipient := seedUser(t, pool)
		addProjectMember(t, pool, project, recipient)
		endpoint := "https://push.example.com/imsum-r-" + uuid.NewString()[:8]
		seedPushSubscription(t, pool, recipient, endpoint)
		id := importSummaryPush(t, pool, project, recipient, 2, 2, "")
		if _, err := pool.Exec(ctx, `DELETE FROM project_members WHERE project_id = $1 AND user_id = $2`, project, recipient); err != nil {
			t.Fatalf("revoke access: %v", err)
		}

		s := &fakePushSender{enabled: true}
		if _, err := newRunner(pool, s).Tick(ctx); err != nil {
			t.Fatal(err)
		}
		if got := callsTo(s, endpoint); len(got) != 0 {
			t.Fatalf("%d sends to a recipient without the project, want 0", len(got))
		}
		for _, c := range s.calls() {
			if strings.Contains(c.payload.Title, projectName) && c.payload.Category == "import_summary" && c.endpoint == endpoint {
				t.Errorf("a summary was built for the revoked recipient: %+v", c.payload)
			}
		}
		if state, outcome, _ := pushStateOf(t, pool, id); state != "final" || outcome == nil || *outcome != outcomeAccessRevoked {
			t.Errorf("row %s/%v, want final/%s", state, outcome, outcomeAccessRevoked)
		}
	})
}

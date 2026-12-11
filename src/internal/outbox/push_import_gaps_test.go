package outbox

// push_import_gaps_test.go — the summary push of an import pass when its
// summary cannot be read: a row whose summary is gone ends at once, a read
// that fails leaves the row leased for a retry, and nothing is sent in
// either case. The text of a summary whose actor has no name.

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"skein-api/internal/testsupport"
)

// importSummaryRowOnly seeds the event of a pass in project and the summary
// row of recipient without its import_summaries line.
func importSummaryRowOnly(t *testing.T, pool *pgxpool.Pool, project, recipient uuid.UUID) int64 {
	t.Helper()
	eventID := seedEvent(t, pool, "import.completed", "project", project.String(), project)
	var id int64
	if err := pool.QueryRow(context.Background(), `
INSERT INTO notifications (user_id, event_id, type, project_id, reason, feed_channel,
                           push_state, push_next_attempt_at, push_deadline_at, card_resolved)
VALUES ($1, $2, 'import.completed', $3, 'import_summary', false, 'pending', now(), now() + interval '1 hour', true)
RETURNING id`, recipient, eventID, project).Scan(&id); err != nil {
		t.Fatalf("seeding the summary row: %v", err)
	}
	return id
}

func TestPushRunner_ImportSummaryUnreadable(t *testing.T) {
	pool := newTestPool(t)
	ctx := context.Background()
	owner := seedUser(t, pool)
	project, _ := testsupport.SeedProject(t, pool, owner, "imgap")
	resetNotifications(t, pool, project)

	t.Run("no summary — final event_unresolvable, nothing sent", func(t *testing.T) {
		recipient := seedUser(t, pool)
		addProjectMember(t, pool, project, recipient)
		endpoint := "https://push.example.com/imgap-n-" + uuid.NewString()[:8]
		seedPushSubscription(t, pool, recipient, endpoint)
		id := importSummaryRowOnly(t, pool, project, recipient)
		before := testutil.ToFloat64(pushOutcomesTotal.WithLabelValues(
			"import_summary", outcomeConfigurationNoSend, causeEventUnresolvable))

		s := &fakePushSender{enabled: true}
		if _, err := newRunner(pool, s).Tick(ctx); err != nil {
			t.Fatal(err)
		}
		if got := callsTo(s, endpoint); len(got) != 0 {
			t.Fatalf("%d sends of a summary that is gone, want 0", len(got))
		}
		assertFinal(t, pool, id, outcomeConfigurationNoSend)
		if got := testutil.ToFloat64(pushOutcomesTotal.WithLabelValues(
			"import_summary", outcomeConfigurationNoSend, causeEventUnresolvable)) - before; got != 1 {
			t.Errorf("event_unresolvable outcomes of import_summary = %v, want 1", got)
		}
	})

	t.Run("a failed read — leased, nothing sent, sent on the retry", func(t *testing.T) {
		recipient := seedUser(t, pool)
		addProjectMember(t, pool, project, recipient)
		endpoint := "https://push.example.com/imgap-f-" + uuid.NewString()[:8]
		seedPushSubscription(t, pool, recipient, endpoint)
		id := importSummaryPush(t, pool, project, recipient, 2, 2, "")

		// The runner reads on its own connection: the failure is staged by
		// renaming the table, as push_outcomes_test.go does.
		if _, err := pool.Exec(ctx, `ALTER TABLE import_summaries RENAME TO isum_hidden_gaps_test`); err != nil {
			t.Fatalf("hide import_summaries: %v", err)
		}
		restore := func() {
			_, _ = pool.Exec(ctx, `ALTER TABLE IF EXISTS isum_hidden_gaps_test RENAME TO import_summaries`)
		}
		t.Cleanup(restore)

		s := &fakePushSender{enabled: true}
		if _, err := newRunner(pool, s).Tick(ctx); err != nil {
			t.Fatal(err)
		}
		if got := callsTo(s, endpoint); len(got) != 0 {
			t.Fatalf("%d sends on an unread summary, want 0", len(got))
		}
		if state, outcome := outcomeOf(t, pool, id); state != "leased" || outcome != "" {
			t.Errorf("row %s/%q after a failed read, want leased without an outcome", state, outcome)
		}

		restore()
		if _, err := pool.Exec(ctx,
			`UPDATE notifications SET push_leased_until = now() - interval '1 minute' WHERE id = $1`, id); err != nil {
			t.Fatalf("expire lease: %v", err)
		}
		s2 := &fakePushSender{enabled: true}
		if _, err := newRunner(pool, s2).Tick(ctx); err != nil {
			t.Fatal(err)
		}
		if got := callsTo(s2, endpoint); len(got) != 1 {
			t.Fatalf("%d sends after the read recovered, want 1", len(got))
		}
		if state, outcome := outcomeOf(t, pool, id); state != "final" || outcome != outcomeSuccess {
			t.Errorf("row %s/%s after the retry, want final/%s", state, outcome, outcomeSuccess)
		}
	})
}

// TestImportSummaryPayload_NoActorNoByline: a summary whose actor has no
// name, imported by a person, has no byline.
func TestImportSummaryPayload_NoActorNoByline(t *testing.T) {
	p := buildImportSummaryPayload(importSummaryFacts{issues: 2, nodes: 2, project: "Plan", actorType: "human"},
		"https://app.example.com")
	if p.Body != "" {
		t.Errorf("body %q, want empty for an actor without a name", p.Body)
	}
}

package imports

// effects_test.go — matrix rows 61 and 62 (R-11, R-12, INV-26, INV-31): the
// event import.completed of a pass and the summary intents of its
// recipients.

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	natsserver "github.com/nats-io/nats-server/v2/test"
	"github.com/nats-io/nats.go"
	"github.com/prometheus/client_golang/prometheus"

	"skein-api/internal/notifications"
	"skein-api/internal/outbox"
	"skein-api/internal/projects"
	"skein-api/internal/testsupport"
)

func (e *tEnv) actorOf(user uuid.UUID) projects.Actor {
	e.t.Helper()
	var name string
	if err := e.pool.QueryRow(context.Background(), `SELECT username FROM users WHERE id = $1`, user).Scan(&name); err != nil {
		e.t.Fatal(err)
	}
	return projects.HumanActor(user, name)
}

func (e *tEnv) passEffects(in PassEffects) (int64, bool) {
	e.t.Helper()
	var id int64
	var written bool
	err := pgx.BeginTxFunc(context.Background(), e.pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		var err error
		id, written, err = WritePassEffects(context.Background(), tx, in)
		return err
	})
	if err != nil {
		e.t.Fatalf("WritePassEffects: %v", err)
	}
	return id, written
}

// unmappedEvents reads the counter of event types the classifier does not
// know.
func unmappedEvents(t *testing.T) float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range families {
		if f.GetName() == "skein_notifications_fanout_unmapped_events_total" {
			total := 0.0
			for _, m := range f.GetMetric() {
				total += m.GetCounter().GetValue()
			}
			return total
		}
	}
	return 0
}

func ptr(u uuid.UUID) *uuid.UUID { return &u }

// TestEffects_ImportCompleted — matrix row 61: the event of a pass that
// created issues, its passage through the dispatcher, its journal-only
// classification in Go and in SQL; a pass without issues writes none.
func TestEffects_ImportCompleted(t *testing.T) {
	e := newTEnv(t)
	ctx := context.Background()
	record := e.seedRecord(e.p, "t61", RecordSucceeded, e.docP("t61", "a", "b"))
	node := e.issue(e.p, e.pPrefix, "61", "open")
	child := e.issue(e.p, e.pPrefix, "611", "open")
	unmappedBefore := unmappedEvents(t)

	opts := natsserver.DefaultTestOptions
	opts.Port = -1
	opts.NoLog = true
	srv := natsserver.RunServer(&opts)
	t.Cleanup(srv.Shutdown)
	nc, err := nats.Connect(srv.ClientURL())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)
	sub, err := nc.SubscribeSync(fmt.Sprintf("skein.events.project.%s.>", e.p))
	if err != nil {
		t.Fatal(err)
	}
	if err := nc.Flush(); err != nil {
		t.Fatal(err)
	}

	counters := CompletedCounters{Created: 2, Edges: map[string]int{"blocks": 1}}
	eventID, written := e.passEffects(PassEffects{RecordID: record, PassNo: 1, Project: e.p, ImportID: "t61",
		State: RecordSucceeded, Counters: counters, Caller: e.alice, Actor: e.actorOf(e.alice),
		Created: []CreatedIssue{{IssueID: node, Status: "open", Node: node}, {IssueID: child, Status: "open", Node: node}}})
	if !written || eventID == 0 {
		t.Fatalf("the pass wrote no event (id %d, written %v)", eventID, written)
	}
	var typ, entityType, entityID string
	var raw []byte
	if err := e.pool.QueryRow(ctx, `SELECT type, entity_type, entity_id, new_data, payload::text FROM events WHERE id = $1`, eventID).
		Scan(&typ, &entityType, &entityID, &raw, new(string)); err != nil {
		t.Fatal(err)
	}
	var data map[string]any
	if err := json.Unmarshal(raw, &data); err != nil {
		t.Fatal(err)
	}
	if typ != "import.completed" || entityType != "project" || entityID != e.p.String() {
		t.Errorf("event %s on %s %s, want import.completed on the project", typ, entityType, entityID)
	}
	want := map[string]any{"project": e.p.String(), "root": node, "importId": "t61", "recordId": record.String(),
		"passNo": float64(1), "state": RecordSucceeded}
	for k, v := range want {
		if data[k] != v {
			t.Errorf("new_data.%s = %v, want %v (%s)", k, data[k], v, raw)
		}
	}
	c, _ := data["counters"].(map[string]any)
	if c == nil || c["created"] != float64(2) {
		t.Errorf("new_data.counters = %v, want created 2", data["counters"])
	}
	if edges, _ := c["edges"].(map[string]any); len(edges) != 1 || edges["blocks"] != float64(1) {
		t.Errorf("new_data.counters.edges = %v, want one blocks edge", c["edges"])
	}

	t.Run("the dispatcher publishes it on the project's subject", func(t *testing.T) {
		runCtx, cancel := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() {
			done <- outbox.New(e.pool, nc, outbox.Options{BatchSize: 500, PollInterval: 20 * time.Millisecond}).Run(runCtx)
		}()
		defer func() {
			cancel()
			<-done
		}()
		deadline := time.Now().Add(60 * time.Second)
		for {
			msg, err := sub.NextMsg(time.Until(deadline))
			if err != nil {
				t.Fatalf("no envelope of import.completed on the project's subject: %v", err)
			}
			var env outbox.Envelope
			if err := json.Unmarshal(msg.Data, &env); err != nil {
				t.Fatalf("the envelope does not parse: %v: %s", err, msg.Data)
			}
			if env.ID != eventID {
				continue
			}
			if env.EventType != "import.completed" || env.EntityType != "project" || env.ProjectID == nil || *env.ProjectID != e.p {
				t.Errorf("envelope %+v", env)
			}
			break
		}
	})

	t.Run("journal-only in Go and in SQL", func(t *testing.T) {
		if got := notifications.EventDeliveryOutcome(notifications.EventFacts{Type: "import.completed"}); got != notifications.OutcomeAuditOnly {
			t.Errorf("Go classifier: %s, want audit_only", got)
		}
		var outcome string
		if err := e.pool.QueryRow(ctx, `SELECT (notif_classify('import.completed', NULL, false, false, true, true, true, true, false, true, true, true, false)).outcome`).
			Scan(&outcome); err != nil {
			t.Fatal(err)
		}
		if outcome != "audit_only" {
			t.Errorf("notif_classify: %s, want audit_only", outcome)
		}
		if after := unmappedEvents(t); after != unmappedBefore {
			t.Errorf("unmapped event types counted %v more", after-unmappedBefore)
		}
	})

	t.Run("a failed pass without issues writes no event", func(t *testing.T) {
		failed := e.seedRecord(e.p, "t61-failed", RecordFailed, e.docP("t61-failed", "a"))
		id, written := e.passEffects(PassEffects{RecordID: failed, PassNo: 1, Project: e.p, ImportID: "t61-failed",
			State: RecordFailed, Caller: e.alice, Actor: e.actorOf(e.alice)})
		if id != 0 || written {
			t.Errorf("a pass without issues wrote event %d", id)
		}
		if n := countOf(t, e.pool, `SELECT count(*) FROM events WHERE type = 'import.completed' AND new_data->>'recordId' = $1`, failed.String()); n != 0 {
			t.Errorf("%d events of the failed pass", n)
		}
	})
}

type summaryRow struct {
	issues, nodes int
	node          *string
}

func (e *tEnv) summaries(eventID int64) map[uuid.UUID]summaryRow {
	e.t.Helper()
	rows, err := e.pool.Query(context.Background(), `
SELECT n.user_id, s.issue_count, s.node_count, s.node_issue_id
  FROM notifications n JOIN import_summaries s ON s.notification_id = n.id
 WHERE n.event_id = $1 AND n.reason = 'import_summary' AND NOT n.feed_channel AND n.push_state = 'pending'`, eventID)
	if err != nil {
		e.t.Fatal(err)
	}
	defer rows.Close()
	out := map[uuid.UUID]summaryRow{}
	for rows.Next() {
		var u uuid.UUID
		var r summaryRow
		if err := rows.Scan(&u, &r.issues, &r.nodes, &r.node); err != nil {
			e.t.Fatal(err)
		}
		out[u] = r
	}
	return out
}

// TestEffects_SummaryIntents — matrix row 62: one summary per recipient and
// pass, none to the caller, only open and in_progress issues counted, the
// node or the number of nodes; a second terminalization writes nothing.
func TestEffects_SummaryIntents(t *testing.T) {
	e := newTEnv(t)
	ctx := context.Background()
	dave, _ := testsupport.SeedUser(t, e.pool, "user")
	record := e.seedRecord(e.p, "t62", RecordSucceeded, e.docP("t62", "a"))
	a := e.issue(e.p, e.pPrefix, "62a", "open")
	b := e.issue(e.p, e.pPrefix, "62b", "open")
	created := []CreatedIssue{
		{IssueID: b, Status: "open", Assignee: ptr(e.carol), Node: b},
		{IssueID: a, Status: "open", Assignee: ptr(e.bob), Node: a},
		{IssueID: e.pPrefix + "-62a1", Status: "in_progress", Assignee: ptr(e.bob), Node: a},
		{IssueID: e.pPrefix + "-62a2", Status: "closed", Assignee: ptr(e.bob), Node: a},
		{IssueID: e.pPrefix + "-62a3", Status: "open", Assignee: ptr(e.carol), Node: a},
		{IssueID: e.pPrefix + "-62a4", Status: "open", Assignee: ptr(e.alice), Node: a},
		{IssueID: e.pPrefix + "-62a5", Status: "deferred", Assignee: ptr(dave), Node: a},
		{IssueID: e.pPrefix + "-62a6", Status: "standing", Assignee: ptr(dave), Node: a},
		{IssueID: e.pPrefix + "-62a7", Status: "open", Node: a},
	}
	in := PassEffects{RecordID: record, PassNo: 1, Project: e.p, ImportID: "t62", State: RecordSucceeded,
		Created: created, Caller: e.alice, Actor: e.actorOf(e.alice)}
	eventID, written := e.passEffects(in)
	if !written {
		t.Fatal("the first terminalization wrote nothing")
	}
	var hasRoot, emptyEdges bool
	if err := e.pool.QueryRow(ctx, `
SELECT new_data ? 'root', COALESCE(new_data->'counters'->'edges' = '{}'::jsonb, false)
  FROM events WHERE id = $1`, eventID).Scan(&hasRoot, &emptyEdges); err != nil {
		t.Fatalf("read completed event: %v", err)
	}
	if hasRoot || !emptyEdges {
		t.Errorf("completed event has root=%v, empty edges=%v, want no common root and an empty edge object", hasRoot, emptyEdges)
	}
	got := e.summaries(eventID)
	if len(got) != 2 {
		t.Fatalf("summaries to %d recipients (%v), want bob and carol", len(got), got)
	}
	if r, ok := got[e.bob]; !ok || r.issues != 2 || r.nodes != 1 || r.node == nil || *r.node != a {
		t.Errorf("bob's summary %+v, want 2 issues in node %s", r, a)
	}
	if r, ok := got[e.carol]; !ok || r.issues != 2 || r.nodes != 2 || r.node != nil {
		t.Errorf("carol's summary %+v, want 2 issues in 2 nodes", r)
	}
	for _, u := range []uuid.UUID{e.alice, dave} {
		if _, ok := got[u]; ok {
			t.Errorf("a summary to %s (the caller or the assignee of closed issues only)", u)
		}
	}

	again, written := e.passEffects(in)
	if written || again != eventID {
		t.Errorf("the second terminalization: event %d, written %v; want the first %d, nothing written", again, written, eventID)
	}
	if n := countOf(t, e.pool, `SELECT count(*) FROM events WHERE type = 'import.completed' AND new_data->>'recordId' = $1`, record.String()); n != 1 {
		t.Errorf("%d events of the pass, want 1", n)
	}
	if n := countOf(t, e.pool, `SELECT count(*) FROM notifications WHERE event_id = $1`, eventID); n != 2 {
		t.Errorf("%d summary rows after the second terminalization, want 2", n)
	}

	t.Run("the next pass has its own summary", func(t *testing.T) {
		next := in
		next.PassNo = 2
		next.Created = created[1:2]
		id, written := e.passEffects(next)
		if !written || id == eventID {
			t.Fatalf("pass 2: event %d, written %v", id, written)
		}
		if got := e.summaries(id); len(got) != 1 || got[e.bob].issues != 1 {
			t.Errorf("pass 2 summaries %v, want one issue to bob", got)
		}
	})

	t.Run("a recipient with the push off gets no intent", func(t *testing.T) {
		e.exec(`INSERT INTO user_notification_reason_prefs (user_id, reason, feed_enabled, push_enabled)
VALUES ($1, 'import_summary', false, false), ($2, 'import_summary', false, true)`, e.carol, e.bob)
		t.Cleanup(func() {
			_, _ = e.pool.Exec(ctx, `DELETE FROM user_notification_reason_prefs
 WHERE user_id IN ($1, $2) AND reason = 'import_summary'`, e.carol, e.bob)
		})
		next := in
		next.PassNo = 3
		id, _ := e.passEffects(next)
		got := e.summaries(id)
		if len(got) != 1 || got[e.bob].issues != 2 {
			t.Errorf("summaries with per-recipient preferences = %v, want only bob with 2 issues", got)
		}
	})
}

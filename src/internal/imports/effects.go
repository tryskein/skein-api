package imports

// effects.go — what the end of an import pass tells others (R-11, R-12,
// INV-26, INV-31). The terminalization of a pass calls WritePassEffects in
// its own transaction, after the snapshot of the pass:
//
//   - the event import.completed, written through projects.WriteProjectEvent
//     when the pass created at least one issue; its new_data carries the
//     project, the root node when the created issues hang under one, the
//     importId, the record and the pass, the state and the counters. The
//     fan-out reads it as journal-only (notifications.EventTypeImportCompleted);
//     the dispatcher publishes it on the project's subject like any project
//     event;
//   - one summary intent per recipient: a push-only notification row of the
//     reason import_summary for each assignee of the issues the pass created
//     in open or in_progress, except the caller, with what the push says in
//     import_summaries. The import sends no push per assigned issue. The
//     push tract renders the summary only after re-checking that the
//     recipient still sees the project (outbox/push_import.go).
//
// A pass has one event and one intent per recipient: the effects of a pass
// already written are not written again (the record row is locked first, so
// two terminalizations of one pass are serialized).

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"skein-api/internal/notifications"
	"skein-api/internal/projects"
)

// CreatedIssue is an issue a pass created, as the pass left it.
type CreatedIssue struct {
	IssueID string
	Status  string
	// Assignee is the user the issue is assigned to; nil when it has none
	// or its assignee is not a user of the instance.
	Assignee *uuid.UUID
	// Node is the id of the node the issue belongs to: the issue created by
	// the pass that heads its subtree (the issue itself for a top issue of
	// the pass).
	Node string
}

// CompletedCounters are the counters of import.completed.
type CompletedCounters struct {
	// Created is the number of issues the pass created.
	Created int `json:"created"`
	// Edges counts the edges the pass wrote by their type (blocks, related,
	// duplicates, supersedes, …), the close links among them: the same keys
	// as summary.edges of the result file.
	Edges map[string]int `json:"edges"`
	// Errors is the number of errors of the pass.
	Errors int `json:"errors"`
}

// PassEffects is what the end of a pass reports.
type PassEffects struct {
	RecordID uuid.UUID
	PassNo   int
	Project  uuid.UUID
	ImportID string
	// State is the state the record ends the pass in.
	State    string
	Created  []CreatedIssue
	Counters CompletedCounters
	// Caller is the user who called the import: no summary is addressed to
	// them.
	Caller uuid.UUID
	Actor  projects.Actor
}

// completedData is the new_data of import.completed.
type completedData struct {
	Project  string            `json:"project"`
	Root     string            `json:"root,omitempty"`
	ImportID string            `json:"importId"`
	RecordID string            `json:"recordId"`
	PassNo   int               `json:"passNo"`
	State    string            `json:"state"`
	Counters CompletedCounters `json:"counters"`
}

// Summary is what the summary push of one recipient says.
type Summary struct {
	Recipient uuid.UUID
	// Issues is the number of issues the pass created in open or
	// in_progress and assigned to the recipient.
	Issues int
	// Nodes is the number of nodes those issues are in; Node is that node
	// when there is exactly one.
	Nodes int
	Node  string
}

// summaryStatuses are the statuses whose issues reach their assignee
// (INV-26): closed, deferred and standing issues notify nobody.
var summaryStatuses = map[string]bool{"open": true, "in_progress": true}

// Summaries groups the issues of a pass by recipient: the assignees of the
// issues in open or in_progress, except the caller, ordered by user id.
func Summaries(created []CreatedIssue, caller uuid.UUID) []Summary {
	type acc struct {
		issues int
		nodes  map[string]bool
	}
	by := map[uuid.UUID]*acc{}
	for _, c := range created {
		if c.Assignee == nil || *c.Assignee == caller || !summaryStatuses[c.Status] {
			continue
		}
		a := by[*c.Assignee]
		if a == nil {
			a = &acc{nodes: map[string]bool{}}
			by[*c.Assignee] = a
		}
		a.issues++
		a.nodes[c.Node] = true
	}
	out := make([]Summary, 0, len(by))
	for user, a := range by {
		s := Summary{Recipient: user, Issues: a.issues, Nodes: len(a.nodes)}
		if s.Nodes == 1 {
			for n := range a.nodes {
				s.Node = n
			}
		}
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Recipient.String() < out[j].Recipient.String() })
	return out
}

// rootNode is the node all created issues share, or "".
func rootNode(created []CreatedIssue) string {
	root := ""
	for i, c := range created {
		if i > 0 && c.Node != root {
			return ""
		}
		root = c.Node
	}
	return root
}

// WritePassEffects writes the event and the summary intents of a pass in
// tx. A pass that created no issue writes nothing. eventID is the id of the
// pass's import.completed (0 when the pass has none); written is false when
// the effects of the pass were already written.
func WritePassEffects(ctx context.Context, tx pgx.Tx, e PassEffects) (eventID int64, written bool, err error) {
	if len(e.Created) == 0 {
		return 0, false, nil
	}
	var locked uuid.UUID
	if err := tx.QueryRow(ctx, `SELECT id FROM imports WHERE id = $1 FOR UPDATE`, e.RecordID).Scan(&locked); err != nil {
		return 0, false, fmt.Errorf("locking the import record: %w", err)
	}
	err = tx.QueryRow(ctx, `
SELECT id FROM events
 WHERE entity_type = 'project' AND entity_id = $1 AND type = $2
   AND new_data->>'recordId' = $3 AND (new_data->>'passNo')::int = $4`,
		e.Project.String(), notifications.EventTypeImportCompleted, e.RecordID.String(), e.PassNo).Scan(&eventID)
	if err == nil {
		return eventID, false, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return 0, false, fmt.Errorf("reading the effects of the pass: %w", err)
	}

	data := completedData{Project: e.Project.String(), Root: rootNode(e.Created), ImportID: e.ImportID,
		RecordID: e.RecordID.String(), PassNo: e.PassNo, State: e.State, Counters: e.Counters}
	if data.Counters.Edges == nil {
		data.Counters.Edges = map[string]int{}
	}
	eventID, err = projects.WriteProjectEvent(ctx, tx, notifications.EventTypeImportCompleted, e.Project, e.Actor, nil, data)
	if err != nil {
		return 0, false, fmt.Errorf("writing import.completed: %w", err)
	}
	for _, s := range Summaries(e.Created, e.Caller) {
		if err := writeSummary(ctx, tx, eventID, e.Project, s); err != nil {
			return 0, false, err
		}
	}
	return eventID, true, nil
}

// writeSummary writes the summary intent of one recipient: its push-only
// notification row and what the push says, unless the recipient turned
// the push of the reason off.
func writeSummary(ctx context.Context, tx pgx.Tx, eventID int64, project uuid.UUID, s Summary) error {
	on, err := summaryPushOn(ctx, tx, s.Recipient)
	if err != nil || !on {
		return err
	}
	var notificationID int64
	err = tx.QueryRow(ctx, `
INSERT INTO notifications (
    user_id, event_id, type, project_id,
    reason, feed_channel,
    push_state, push_next_attempt_at, push_deadline_at,
    card_resolved)
VALUES ($1, $2, $3, $4,
        $5, false,
        'pending', now(), now() + ($6::bigint * interval '1 second'),
        true)
ON CONFLICT (user_id, event_id) DO NOTHING
RETURNING id`,
		s.Recipient, eventID, notifications.EventTypeImportCompleted, project,
		string(notifications.ReasonKeyImportSummary),
		int64(notifications.PushDeliveryDeadline/time.Second)).Scan(&notificationID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("writing the import summary: %w", err)
	}
	var node any
	if s.Node != "" {
		node = s.Node
	}
	if _, err := tx.Exec(ctx, `
INSERT INTO import_summaries (notification_id, issue_count, node_count, node_issue_id)
VALUES ($1, $2, $3, $4)`, notificationID, s.Issues, s.Nodes, node); err != nil {
		return fmt.Errorf("writing the content of the import summary: %w", err)
	}
	return nil
}

// summaryPushOn reads whether the recipient's push of import summaries is
// on: their stored choice, or the registry's default.
func summaryPushOn(ctx context.Context, tx pgx.Tx, recipient uuid.UUID) (bool, error) {
	spec, ok := notifications.LookupReason(notifications.ReasonKeyImportSummary)
	if !ok || !spec.Push.Applicable {
		return false, nil
	}
	var on bool
	err := tx.QueryRow(ctx, `
SELECT push_enabled FROM user_notification_reason_prefs WHERE user_id = $1 AND reason = $2`,
		recipient, string(notifications.ReasonKeyImportSummary)).Scan(&on)
	if errors.Is(err, pgx.ErrNoRows) {
		return spec.Push.DefaultOn, nil
	}
	if err != nil {
		return false, fmt.Errorf("reading the push preference: %w", err)
	}
	return on, nil
}

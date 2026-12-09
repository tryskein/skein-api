package outbox

// push_import.go — the fourth payload kind of the push tract: the summary
// of an import pass (sk-720, R-11, INV-26: "N issues in <project>: <node>",
// "in K nodes" when the issues are in several).
//
// The row is written by the imports package in the transaction that ends
// the pass (notifications.Reason.DirectWriter), beside the pass's
// import.completed event; what the push says is in import_summaries. The
// row has a project, so it passes the row-level access gate of deliver
// first: nothing — not the project's name, not a node's title — is read
// for a recipient who no longer sees the project (access_revoked). The
// sends, retries and devices are the tract's own (sendPayload).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/jackc/pgx/v5"

	"skein-api/internal/notifications"
)

// importSummaryFacts is what the summary push of one row says.
type importSummaryFacts struct {
	issues    int
	nodes     int
	project   string
	nodeID    string
	nodeTitle string
	actor     string
	actorType string
}

// buildImportSummary reads the summary of the row and renders its payload.
// ok=false means the row is already finalised, or deliberately left leased
// after a failed read (the lease expiry retries it).
func (r *PushRunner) buildImportSummary(ctx, work context.Context, c pushClaim) ([]byte, bool) {
	var f importSummaryFacts
	var nodeID, nodeTitle *string
	err := r.pool.QueryRow(work, `
SELECT s.issue_count, s.node_count, p.name, i.id, i.title, e.actor, e.actor_type
  FROM import_summaries s
  JOIN notifications n ON n.id = s.notification_id
  JOIN events e ON e.id = n.event_id
  JOIN projects p ON p.id = n.project_id
  LEFT JOIN issues i ON i.id = s.node_issue_id AND i.project_id = n.project_id
 WHERE s.notification_id = $1`, c.id).Scan(&f.issues, &f.nodes, &f.project, &nodeID, &nodeTitle, &f.actor, &f.actorType)
	if errors.Is(err, pgx.ErrNoRows) {
		slog.WarnContext(ctx, "push not sent: the row resolves to no import summary",
			"notificationId", c.id, "eventId", c.eventID, "userId", c.userID.String())
		r.finalise(ctx, c, outcomeConfigurationNoSend, causeEventUnresolvable)
		return nil, false
	}
	if err != nil {
		slog.WarnContext(ctx, "push deferred: import summary lookup failed",
			"notificationId", c.id, "eventId", c.eventID, "error", err.Error())
		return nil, false
	}
	if nodeID != nil && nodeTitle != nil {
		f.nodeID, f.nodeTitle = *nodeID, *nodeTitle
	}
	payload, err := json.Marshal(buildImportSummaryPayload(f, r.appBaseURL))
	if err != nil {
		slog.ErrorContext(ctx, "push not sent: payload marshal failed",
			"notificationId", c.id, "error", err.Error())
		r.retryOrExhaust(ctx, c)
		return nil, false
	}
	return payload, true
}

// buildImportSummaryPayload renders a summary push. The bold line says how
// many issues the import assigned in which project and where: the node's
// title when they are in one node, "in K nodes" otherwise; a node deleted
// since is not named. The body names who imported. The URL is the node's
// card when there is one node, the web UI's root otherwise.
func buildImportSummaryPayload(f importSummaryFacts, appBaseURL string) pushPayload {
	noun := "issues"
	if f.issues == 1 {
		noun = "issue"
	}
	title := fmt.Sprintf("📦 %d %s in %s", f.issues, noun, plainText(f.project))
	switch {
	case f.nodes > 1:
		title += fmt.Sprintf(" in %d nodes", f.nodes)
	case f.nodeID != "":
		title += ": " + plainText(f.nodeTitle)
	}
	body := ""
	if f.actor != "" && f.actorType != "system" {
		body = "Imported by " + plainText(f.actor)
	}
	path := "/"
	issueID := ""
	if f.nodes == 1 && f.nodeID != "" {
		path = "/issues/" + f.nodeID
		issueID = f.nodeID
	}
	url := path
	if base := strings.TrimRight(appBaseURL, "/"); base != "" {
		url = base + path
	}
	return pushPayload{
		Title:    title,
		Body:     body,
		URL:      url,
		Category: string(notifications.ReasonKeyImportSummary),
		IssueID:  issueID,
	}
}

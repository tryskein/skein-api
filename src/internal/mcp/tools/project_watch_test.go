package tools

import (
	"testing"

	mcpgo "github.com/mark3labs/mcp-go/mcp"

	"skein-api/internal/notifications"
	"skein-api/internal/projects"
)

// TestProjectWatch_ClosedPointsAtStatusChanged replays the call of sk-809:
// project_watch with ["issue.created","comment.created","issue.closed"]. A
// close reaches a project subscriber as issue.status_changed, so the filter
// stays refused, but the refusal names the type to subscribe to instead
// (deliveredAs), and the corrected call — the one the reporter found by
// trial — subscribes.
func TestProjectWatch_ClosedPointsAtStatusChanged(t *testing.T) {
	pool := newTestPool(t)
	userID, _ := seedUser(t, pool, "user")
	pid, _ := seedProject(t, pool, userID, "pwclosed")
	handler := handleProjectWatch(pool, projects.NewStore(pool), notifications.NewStore(pool), false)
	ctx := withCtx(t, userID, "user")

	call := func(eventTypes ...any) *mcpgo.CallToolResult {
		t.Helper()
		req := mcpgo.CallToolRequest{}
		req.Params.Arguments = map[string]any{
			"action": "project_watch", "project": pid.String(), "eventTypes": eventTypes,
		}
		res, err := handler(ctx, req)
		if err != nil {
			t.Fatalf("handler: transport error %v", err)
		}
		return res
	}

	res := call("issue.created", "comment.created", "issue.closed")
	if !res.IsError {
		t.Fatalf("issue.closed was accepted as a subscription filter: %+v", res)
	}
	body := envelope(t, res)
	if body["error"] != ErrCodeValidationError {
		t.Errorf("error = %v, want %q", body["error"], ErrCodeValidationError)
	}
	if body["eventType"] != "issue.closed" {
		t.Errorf("eventType = %v, want issue.closed", body["eventType"])
	}
	if body["deliveredAs"] != "issue.status_changed" {
		t.Errorf("deliveredAs = %v, want issue.status_changed", body["deliveredAs"])
	}

	res = call("issue.created", "comment.created", "issue.status_changed")
	if res.IsError {
		t.Fatalf("the type named by deliveredAs was refused: %v", envelope(t, res))
	}
	got := extractToolJSON(t, res)
	if got["watching"] != true {
		t.Errorf("watching = %v, want true", got["watching"])
	}
}

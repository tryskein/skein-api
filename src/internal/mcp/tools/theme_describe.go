package tools

import (
	"context"
	"errors"
	"log/slog"
	"time"

	mcpgo "github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	skmcp "skein-api/internal/mcp"
	"skein-api/internal/themes"
)

// handleThemeDescribe answers skein_theme(action="describe") — the
// agent's one-call view of "what can I change, and what is the user
// looking at right now?": themes.Describe, the description the public API
// serves as well. Stable contract; additive changes only.
func handleThemeDescribe(store *themes.Store, inspectCache *themes.InspectCache) server.ToolHandlerFunc {
	return func(ctx context.Context, _ mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
		start := time.Now()
		userID, errResp := skmcp.RequireUser(ctx)
		if errResp != nil {
			return errResp, nil
		}
		d, err := themes.Describe(ctx, store, inspectCache, userID)
		if err != nil {
			var opErr *themes.OpError
			switch {
			case errors.Is(err, themes.ErrUserNotFound):
				// The user row vanished mid-request — extremely unlikely
				// (the api-key middleware lookup just succeeded).
				return skmcp.ToolError(ErrCodeUserNotFound,
					"user resolved from the API key no longer exists", nil), nil
			case errors.As(err, &opErr):
				slog.ErrorContext(ctx, "mcp tool error",
					"tool", "skein_theme", "action", "describe",
					"reason", opErr.Public,
					"userId", userID.String(), "error", opErr.Err.Error())
				return skmcp.ToolError(ErrCodeInternalError, opErr.Public, nil), nil
			}
			slog.ErrorContext(ctx, "mcp tool error",
				"tool", "skein_theme", "action", "describe",
				"reason", "describe failed",
				"userId", userID.String(), "error", err.Error())
			return skmcp.ToolError(ErrCodeInternalError,
				"failed to describe themes", nil), nil
		}

		slog.InfoContext(ctx, "mcp tool ok",
			"tool", "skein_theme", "action", "describe",
			"userId", userID.String(),
			"themesCount", len(d.Themes),
			"selectionCount", len(d.SelectedTargets),
			"latencyMs", time.Since(start).Milliseconds())
		return skmcp.ToolJSON(d)
	}
}

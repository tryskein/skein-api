package tools

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	mcpgo "github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	skmcp "skein-api/internal/mcp"
	"skein-api/internal/themes"
)

// themeSetVariablesResponse is the wire shape returned by
// skein_theme(action="set_variables") — merge a partial variables map
// into an existing theme, persist it, publish
// `skein.user.{authorId}.theme.updated` with the full merged map so the
// author's connected frontends refresh — nobody else's (sk-674.18 T035,
// K-31).
type themeSetVariablesResponse struct {
	Theme *themes.ThemeDTO `json:"theme"`
}

func handleThemeSetVariables(store *themes.Store, publisher themes.Publisher) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
		start := time.Now()
		userID, errResp := skmcp.RequireUser(ctx)
		if errResp != nil {
			return errResp, nil
		}

		rawID, err := req.RequireString("themeId")
		if err != nil {
			return skmcp.ToolError(ErrCodeValidationError,
				"themeId is required", nil), nil
		}
		themeID, err := uuid.Parse(strings.TrimSpace(rawID))
		if err != nil {
			return skmcp.ToolError(ErrCodeValidationError,
				"themeId must be a UUID",
				map[string]any{"themeId": rawID}), nil
		}

		// The input check shared with the public API
		// (themes.CheckVariablesInput): a non-empty object of string
		// values that pass ValidateVariables.
		args := req.GetArguments()
		patch, issues, inErr := themes.CheckVariablesInput(args["variables"])
		if inErr != nil {
			var details map[string]any
			if inErr.Code != "" {
				details = map[string]any{"code": inErr.Code}
			}
			return skmcp.ToolError(ErrCodeValidationError, inErr.Message, details), nil
		}

		// ── Refuse a key the dictionary does not declare (sk-285.7.5) ──
		//
		// This writer MERGES, while the frontend's one-time migration
		// write-back REPLACES the map wholesale. A dead key written here
		// would sit in the row painting nothing (the read-path migration
		// builds its output from the current dictionary) AND re-arm the
		// frontend's `needsMigration`, whose next write-back would delete
		// it again: the agent would lose silently every time. Refusing at
		// the boundary makes the loss impossible: nothing is written,
		// `updated_at` does not move, no `theme.updated` goes out, and the
		// caller is told which names it used and what replaced them.
		//
		// This does NOT touch the keys already in the row. A theme that
		// still holds pre-redesign names is migrated by the frontend on
		// read; refusing to merge into it would strand it.
		if len(issues) > 0 {
			return skmcp.ToolError(ErrCodeUnknownThemeRole,
				fmt.Sprintf(
					"nothing was written: %d of %d keys are not roles of the current "+
						"dictionary and would paint nothing — %s. "+
						"skein_theme(action=\"describe\") lists every live role.",
					len(issues), len(patch), themes.FormatRoleIssues(issues)),
				map[string]any{"roles": issues}), nil
		}

		// One statement merges the patch over the stored map
		// (themes.Store.MergeThemeVariables): concurrent merges into one
		// theme, through any channel, keep each other's roles. A
		// wholesale replacement through the web UI stays last-writer-wins.
		// Only the author edits a theme; another user's answers as a
		// nonexistent one (sk-674.18 T035, INV-3).
		updated, err := store.MergeThemeVariables(ctx, themeID, userID, userID, patch)
		if err != nil {
			if errors.Is(err, themes.ErrNotFound) {
				return skmcp.ToolError(ErrCodeValidationError,
					"theme_not_found",
					map[string]any{"themeId": themeID.String()}), nil
			}
			slog.ErrorContext(ctx, "mcp tool error",
				"tool", "skein_theme", "action", "set_variables",
				"reason", "update theme failed",
				"userId", userID.String(), "themeId", themeID.String(), "error", err.Error())
			return skmcp.ToolError(ErrCodeInternalError,
				"failed to update theme", nil), nil
		}

		// Publish the full merged map. Log-on-error: the DB update
		// already succeeded, so we must NOT fail the call just because
		// NATS is down — the next deploy reconciles via /me/theme on
		// the frontend's natural refresh.
		//
		// Branch on the publish error so the three failure modes land at
		// distinct log levels:
		//   - ErrInvalidPublishTarget → Error (we passed a zero uuid;
		//     programmer error, would never recover on retry)
		//   - ErrNATSDisabled         → silent (operator already knows;
		//     repeatedly warning would spam logs)
		//   - any other               → Warn (transient NATS issue)
		if pErr := publisher.PublishThemeUpdated(ctx, userID, themeID, updated.Variables); pErr != nil {
			switch {
			case errors.Is(pErr, themes.ErrInvalidPublishTarget):
				slog.ErrorContext(ctx, "skein_theme(action=set_variables): invalid publish target",
					"userId", userID.String(),
					"themeId", themeID.String(), "error", pErr.Error())
			case errors.Is(pErr, themes.ErrNATSDisabled):
				// NATS down — frontend won't get live update, but DB is fine
			default:
				slog.WarnContext(ctx, "skein_theme(action=set_variables): publish failed",
					"userId", userID.String(),
					"themeId", themeID.String(), "error", pErr.Error())
			}
		}

		slog.InfoContext(ctx, "mcp tool ok",
			"tool", "skein_theme", "action", "set_variables",
			"userId", userID.String(),
			"themeId", themeID.String(),
			"patchSize", len(patch),
			"mergedSize", len(updated.Variables),
			"latencyMs", time.Since(start).Milliseconds())
		return skmcp.ToolJSON(themeSetVariablesResponse{Theme: updated})
	}
}

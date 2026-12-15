package tools

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	mcpgo "github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	skmcp "skein-api/internal/mcp"
	"skein-api/internal/themes"
)

// themeForkResponse echoes the new ThemeDTO returned by
// skein_theme(action="fork") — copy an existing theme (or a builtin
// defaults map) into a brand-new theme row and activate it as the
// caller's preference. The agent already knows the user-pref flip
// happened, since the same call did it.
//
// Publishes `skein.user.{uid}.theme.user-pref.updated` so the originating
// frontend refetches /me/theme.
type themeForkResponse struct {
	Theme *themes.ThemeDTO `json:"theme"`
}

func handleThemeFork(store *themes.Store, publisher themes.Publisher) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
		start := time.Now()
		userID, errResp := skmcp.RequireUser(ctx)
		if errResp != nil {
			return errResp, nil
		}

		rawSource, err := req.RequireString("source")
		if err != nil {
			return skmcp.ToolError(ErrCodeValidationError,
				"source is required", nil), nil
		}
		source := strings.TrimSpace(rawSource)
		if source == "" {
			return skmcp.ToolError(ErrCodeValidationError,
				"source must be non-empty", nil), nil
		}

		rawName, err := req.RequireString("name")
		if err != nil {
			return skmcp.ToolError(ErrCodeValidationError,
				"name is required", nil), nil
		}
		name, vErr := themes.ValidateName(rawName)
		if vErr != nil {
			if ve, ok := themes.IsValidationError(vErr); ok {
				return skmcp.ToolError(ErrCodeValidationError,
					ve.Message, map[string]any{"code": ve.Code}), nil
			}
			return skmcp.ToolError(ErrCodeValidationError,
				vErr.Error(), nil), nil
		}

		// Resolve source → (variables, base, built-in choice):
		// themes.ResolveForkSource. "active" keeps the user's built-in
		// choice as the row holds it at the write; the other sources set
		// it to the copy's base. The theme and the choice are written in
		// one transaction (themes.Store.ForkTheme): a refusal leaves
		// neither.
		seed, err := themes.ResolveForkSource(ctx, store, userID, source)
		if err != nil {
			var opErr *themes.OpError
			switch {
			case errors.Is(err, themes.ErrUserNotFound):
				return skmcp.ToolError(ErrCodeUserNotFound,
					"user no longer exists", nil), nil
			case errors.Is(err, themes.ErrNotFound):
				return skmcp.ToolError(ErrCodeValidationError,
					"theme_not_found: source theme does not exist",
					map[string]any{"source": source}), nil
			case errors.Is(err, themes.ErrInvalidSnapshot):
				slog.ErrorContext(ctx, "mcp tool error",
					"tool", "skein_theme", "action", "fork",
					"reason", "seed variables invalid",
					"userId", userID.String(), "error", err.Error())
				return skmcp.ToolError(ErrCodeInternalError,
					"seed theme has invalid variables", nil), nil
			case errors.As(err, &opErr):
				slog.ErrorContext(ctx, "mcp tool error",
					"tool", "skein_theme", "action", "fork",
					"reason", opErr.Public,
					"userId", userID.String(), "source", source, "error", opErr.Err.Error())
				return skmcp.ToolError(ErrCodeInternalError, opErr.Public, nil), nil
			}
			if ve, ok := themes.IsValidationError(err); ok {
				return skmcp.ToolError(ErrCodeValidationError,
					ve.Message, map[string]any{"source": source}), nil
			}
			slog.ErrorContext(ctx, "mcp tool error",
				"tool", "skein_theme", "action", "fork",
				"reason", "resolve source failed",
				"userId", userID.String(), "source", source, "error", err.Error())
			return skmcp.ToolError(ErrCodeInternalError,
				"failed to load source theme", nil), nil
		}

		dto, err := store.ForkTheme(ctx, themes.ForkInput{
			Owner:     userID,
			Name:      name,
			Base:      seed.Base,
			Variables: seed.Variables,
			Builtin:   seed.Builtin,
		}, nil)
		if err != nil {
			if errors.Is(err, themes.ErrNameTaken) {
				return skmcp.ToolError(ErrCodeValidationError,
					"name_taken: theme name already in use",
					map[string]any{"name": name}), nil
			}
			if errors.Is(err, themes.ErrUserNotFound) {
				return skmcp.ToolError(ErrCodeUserNotFound,
					"user no longer exists", nil), nil
			}
			if ve, ok := themes.IsValidationError(err); ok {
				return skmcp.ToolError(ErrCodeValidationError,
					ve.Message, map[string]any{"code": ve.Code}), nil
			}
			slog.ErrorContext(ctx, "mcp tool error",
				"tool", "skein_theme", "action", "fork",
				"reason", "create theme failed",
				"userId", userID.String(), "error", err.Error())
			return skmcp.ToolError(ErrCodeInternalError,
				"failed to create theme", nil), nil
		}
		newID := dto.ID

		// Fire-and-forget pref poke for the originating frontend. We
		// log but don't fail the call — the theme + pref are already
		// persisted, the message is just for the live-update flow.
		// See theme_set_variables for the three-way error split.
		if pErr := publisher.PublishThemeUserPrefUpdated(ctx, userID); pErr != nil {
			switch {
			case errors.Is(pErr, themes.ErrInvalidPublishTarget):
				slog.ErrorContext(ctx, "skein_theme(action=fork): invalid publish target",
					"userId", userID.String(), "error", pErr.Error())
			case errors.Is(pErr, themes.ErrNATSDisabled):
				// NATS down — frontend won't get live update, but DB is fine
			default:
				slog.WarnContext(ctx, "skein_theme(action=fork): user-pref publish failed",
					"userId", userID.String(), "error", pErr.Error())
			}
		}

		slog.InfoContext(ctx, "mcp tool ok",
			"tool", "skein_theme", "action", "fork",
			"userId", userID.String(),
			"source", source,
			"themeId", newID.String(),
			"name", name,
			"latencyMs", time.Since(start).Milliseconds())
		return skmcp.ToolJSON(themeForkResponse{Theme: dto})
	}
}

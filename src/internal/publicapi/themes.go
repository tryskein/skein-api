package publicapi

// themes.go — the caller's own themes: the guide, the description, a fork,
// a merge of variables, a live preview and the reset of the inspector
// selections — the same operations as the MCP tool skein_theme, on the
// same functions of the themes domain (themes.ResolveForkSource,
// Store.ForkTheme, Store.MergeThemeVariables, CheckVariablesInput,
// Describe). A theme is the caller's own state: another user's theme is
// neither seen nor addressed, and answers as a missing one.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"skein-api/internal/errcode"
	"skein-api/internal/mcp/tools"
	"skein-api/internal/themes"
)

// The operations of the caller's themes.
const (
	OperationGetThemeGuide          = "getThemeGuide"
	OperationDescribeThemes         = "describeThemes"
	OperationForkTheme              = "forkTheme"
	OperationUpdateThemeVariables   = "updateThemeVariables"
	OperationPreviewThemeVariables  = "previewThemeVariables"
	OperationClearInspectSelections = "clearInspectSelections"
)

// MarkdownContentType is the media type of getThemeGuide.
const MarkdownContentType = "text/markdown; charset=utf-8"

// ThemeLocation is the Location of a created theme.
func ThemeLocation(id string) string { return PathPrefix + "me/themes/" + id }

// themesAPI serves the caller's themes.
type themesAPI struct {
	store     *themes.Store
	publisher themes.Publisher
	// cache is the inspector selections of this replica; nil — none.
	cache    *themes.InspectCache
	outcomes Outcomes
}

// forkThemeBody is the body of forkTheme.
type forkThemeBody struct {
	// Source is what to copy: "active" (the caller's active theme, or the
	// built-in theme of the chosen base when none is active),
	// "builtin-light", "builtin-dark", or the UUID of one of the caller's
	// themes. Required. The body has these two members only.
	Source string `json:"source" binding:"required" example:"builtin-dark" extensions:"x-closed-body"`
	// Name is the name of the copy: not empty and at most 100 bytes
	// (UTF-8) after trimming, unique among the caller's themes regardless
	// of case. Required.
	Name string `json:"name" binding:"required" example:"Night shift"`
}

// forkThemeRaw is forkThemeBody as read: each member is checked in the
// order the operation states, so a member of the wrong type is refused in
// that order and not by the parser.
type forkThemeRaw struct {
	Source json.RawMessage `json:"source"`
	Name   json.RawMessage `json:"name"`
}

// themeVariablesBody is the body of updateThemeVariables and
// previewThemeVariables.
type themeVariablesBody struct {
	// Variables maps role names of the current dictionary (describeThemes)
	// to CSS values; at least one. Required. The body has this member only.
	Variables map[string]string `json:"variables" binding:"required" extensions:"x-min-properties=1,x-closed-body"`
}

// themeVariablesRaw is themeVariablesBody as read: the shape of the map is
// checked by themes.CheckVariablesInput, as MCP checks it.
type themeVariablesRaw struct {
	Variables any `json:"variables"`
}

// ThemePreviewResult is the answer of previewThemeVariables: ok, and, when
// a previewed key is not a role of the current dictionary, a warning and
// the same facts per key.
type ThemePreviewResult struct {
	// OK is true: the preview was sent to the caller's open tabs.
	OK bool `json:"ok"`
	// Warning names the keys that paint nothing; absent when none.
	Warning string `json:"warning,omitempty"`
	// Roles are the keys that paint nothing, each with why and its
	// successor; absent when none.
	Roles []themes.RoleIssue `json:"roles,omitempty"`
}

// getThemeGuide answers the guide of theme editing.
//
// @Summary Get the guide of theme editing
// @Description Returns the guide of theme editing as Markdown — the same text as the MCP tool skein_theme, action instructions: the fork → preview → save workflow, the roles of the dictionary in summary, the anti-patterns. fields is refused: a Markdown document has no fields. Read-only.
// @Tags Themes
// @Produce text/markdown
// @Security SkeinApiKey[read]
// @Success 200 {string} string "The guide, Markdown"
// @Failure 400 {object} ProblemDocument "Unknown parameter, or fields (code validation_error)"
// @Failure 401 {object} ProblemDocument "No key, or the key is invalid, expired or revoked (code unauthenticated)"
// @Failure 403 {object} ProblemDocument "The key lacks the read right (code insufficient_scope)"
// @Failure 429 {object} ProblemDocument "Rate limited (code rate_limited, Retry-After)"
// @Failure 500 {object} ProblemDocument "Internal error (code internal_error)"
// @Router /api/v1/me/themes/guide [get]
// @ID getThemeGuide
func (a *themesAPI) getThemeGuide(w http.ResponseWriter, r *http.Request) {
	if !CheckQuery(w, r) {
		return
	}
	if r.URL.Query().Has(fieldsParam) {
		WriteProblem(w, Problem{Code: errcode.ValidationError, Origin: OriginParse,
			Detail: "fields is not accepted: the guide is a Markdown document", Extensions: map[string]any{"field": fieldsParam}})
		return
	}
	body := []byte(tools.ThemeInstructions)
	w.Header().Set("Content-Type", MarkdownContentType)
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	if _, err := w.Write(body); err != nil {
		slog.DebugContext(r.Context(), "public API: writing the theme guide failed", "error", err.Error())
	}
}

// describeThemes describes the caller's themes.
//
// @Summary Describe the caller's themes
// @Description Returns what the caller can change and what the caller is looking at — the same view as the MCP tool skein_theme, action describe: the schema of the roles, the active theme (null when a built-in theme is chosen or the active one was deleted), the chosen built-in base, the caller's own themes (latest change first) and the inspector selections. Themes of other users are not listed.
// @Description
// @Description The inspector selections are kept in the memory of the replica that served the selection: the description answers the selections of the replica that serves the request, at most a fixed number of entries and bytes (the freshest ones, oldest first), and selectedTargetsOmitted counts the older live ones that did not fit. fields keeps the named top-level members. Read-only.
// @Tags Themes
// @Produce json
// @Security SkeinApiKey[read]
// @Param fields query string false "Comma-separated top-level members to return"
// @Success 200 {object} themes.Description "The description"
// @Failure 400 {object} ProblemDocument "Unknown parameter or field (code validation_error)"
// @Failure 401 {object} ProblemDocument "No key, or the key is invalid, expired or revoked (code unauthenticated)"
// @Failure 403 {object} ProblemDocument "The key lacks the read right (code insufficient_scope)"
// @Failure 429 {object} ProblemDocument "Rate limited (code rate_limited, Retry-After)"
// @Failure 500 {object} ProblemDocument "Internal error (code internal_error)"
// @Failure 503 {object} ProblemDocument "The database is unavailable (code database_unavailable)"
// @Router /api/v1/me/themes [get]
// @ID describeThemes
func (a *themesAPI) describeThemes(w http.ResponseWriter, r *http.Request) {
	if !CheckQuery(w, r) {
		return
	}
	d, err := themes.Describe(r.Context(), a.store, a.cache, callerOf(r))
	if err != nil {
		WriteInternalError(w, r, "describing the caller's themes", err)
		return
	}
	WriteJSON(w, r, http.StatusOK, d)
}

// forkTheme copies a theme into a new theme of the caller and makes it the
// active one.
//
// @Summary Fork a theme
// @Description Copies the variables and the base of source into a new theme of the caller named name, and makes it the caller's active theme — the same operation as the MCP tool skein_theme, action fork. The body is exactly {source, name}: the copy takes no variables of the client; change them with updateThemeVariables.
// @Description
// @Description source "builtin-light" or "builtin-dark" copies that built-in theme and sets the caller's built-in choice to its base; "active" copies the caller's active theme, or — when a built-in theme is chosen or the active one was deleted — the built-in theme of the chosen base, and leaves the built-in choice as it is; the UUID of one of the caller's themes copies that theme and sets the built-in choice to its base. Built-in themes are named only as a source.
// @Description
// @Description The checks run in this order: the body, name, source, the name taken. The theme is created and made active in one transaction: a refusal leaves neither a theme nor a change of the choice, and 201 means the theme was active when the write committed. Accepts Idempotency-Key: a repeat within 24 h creates no theme and changes no choice; it answers the first answer, or — when the answer was not kept — 201 with the same id and Location and the other members from the theme as it is now; a repeat after the theme was deleted is 404 theme_not_found. Side effects: the theme; a live update of the caller's open tabs; no event.
// @Tags Themes
// @Accept json
// @Produce json
// @Security SkeinApiKey[write]
// @Param Idempotency-Key header string false "A key that makes a repeat of this request answer its first outcome (1..255 visible ASCII)"
// @Param body body forkThemeBody true "What to copy and the name of the copy"
// @Success 201 {object} themes.ThemeDTO "The theme created, now active"
// @Header 201 {string} Location "The path of the theme"
// @Failure 400 {object} ProblemDocument "Malformed body, a member other than source and name, unknown parameter, a malformed Idempotency-Key; name missing, not a string, empty or over 100 bytes (UTF-8) after trimming (field name); source missing, empty, not a string or none of active, builtin-light, builtin-dark or a UUID (field source) (code validation_error)"
// @Failure 401 {object} ProblemDocument "No key, or the key is invalid, expired or revoked (code unauthenticated)"
// @Failure 403 {object} ProblemDocument "The key lacks write (code insufficient_scope)"
// @Failure 404 {object} ProblemDocument "source names no theme of the caller (code theme_not_found, themeId); on a repeat, the theme created was deleted (code theme_not_found)"
// @Failure 409 {object} ProblemDocument "The first request with this Idempotency-Key is still running (code idempotency_in_progress)"
// @Failure 413 {object} ProblemDocument "Body over 1 MiB (code payload_too_large)"
// @Failure 415 {object} ProblemDocument "Body is not application/json (code unsupported_media_type)"
// @Failure 422 {object} ProblemDocument "The name is taken among the caller's themes, case ignored (code validation_error, field name); the Idempotency-Key reused with another request (code idempotency_key_reused)"
// @Failure 429 {object} ProblemDocument "Rate limited (code rate_limited, Retry-After)"
// @Failure 500 {object} ProblemDocument "Internal error, among them a source theme whose stored variables do not pass the check; nothing created (code internal_error)"
// @Failure 503 {object} ProblemDocument "The database is unavailable (code database_unavailable)"
// @Router /api/v1/me/themes [post]
// @ID forkTheme
func (a *themesAPI) forkTheme(w http.ResponseWriter, r *http.Request) {
	if !CheckQuery(w, r) {
		return
	}
	var raw forkThemeRaw
	if !DecodeBody(w, r, &raw) {
		return
	}
	rawName, ok := bodyString(w, raw.Name, "name")
	if !ok {
		return
	}
	name, err := themes.ValidateName(rawName)
	if err != nil {
		writeThemeValidation(w, OriginParse, "name", err)
		return
	}
	rawSource, ok := bodyString(w, raw.Source, "source")
	if !ok {
		return
	}
	source := strings.TrimSpace(rawSource)
	if source == "" {
		writeFieldRefusal(w, OriginParse, "source", "source must not be empty")
		return
	}

	ctx := r.Context()
	caller := callerOf(r)
	seed, err := themes.ResolveForkSource(ctx, a.store, caller, source)
	if err != nil {
		switch {
		case errors.Is(err, themes.ErrNotFound):
			writeNotFoundOfPath(w, errcode.ThemeNotFound, "source names no theme of the caller", "themeId", source)
		case errors.Is(err, themes.ErrInvalidSnapshot):
			WriteInternalError(w, r, "copying the variables of the source theme", err)
		default:
			if _, isVE := themes.IsValidationError(err); isVE {
				writeThemeValidation(w, OriginParse, "source", err)
				return
			}
			WriteInternalError(w, r, "resolving the source of a fork", err)
		}
		return
	}

	var beforeCommit func(context.Context, pgx.Tx, *themes.ThemeDTO) error
	if a.outcomes != nil {
		beforeCommit = a.outcomes.ThemeBeforeCommit(http.StatusCreated)
	}
	dto, err := a.store.ForkTheme(ctx, themes.ForkInput{
		Owner: caller, Name: name, Base: seed.Base, Variables: seed.Variables, Builtin: seed.Builtin,
	}, beforeCommit)
	if err != nil {
		if errors.Is(err, themes.ErrNameTaken) {
			writeFieldRefusal(w, OriginDomain, "name", "the name is taken among your themes")
			return
		}
		WriteInternalError(w, r, "creating the theme", err)
		return
	}

	if pErr := a.publisher.PublishThemeUserPrefUpdated(ctx, caller); pErr != nil {
		logThemePublish(ctx, "forkTheme", caller, pErr)
	}
	w.Header().Set("Location", ThemeLocation(dto.ID.String()))
	WriteJSON(w, r, http.StatusCreated, dto)
}

// hydrateTheme is the Hydrate of forkTheme: the theme as it is now.
func (a *themesAPI) hydrateTheme(ctx context.Context, r *http.Request, objects []ObjectRef) (any, error) {
	for _, o := range objects {
		if o.Kind != ObjectTheme {
			continue
		}
		id, err := uuid.Parse(o.ID)
		if err != nil {
			return nil, err
		}
		return a.store.GetTheme(ctx, id, callerOf(r))
	}
	return nil, errors.New("the outcome names no theme")
}

// updateThemeVariables merges variables into a theme of the caller.
//
// @Summary Merge variables into a theme
// @Description Merges variables into the caller's theme of the path — the same operation as the MCP tool skein_theme, action set_variables: the roles sent are overwritten, the others kept. The merge is one statement, so concurrent merges into one theme through any channel keep each other's roles; a replacement of the whole map through the web interface stays last-writer-wins and may overwrite a merge that runs at the same time.
// @Description
// @Description Every key must be a role of the current dictionary (describeThemes): a key that is not — a retired name among them — refuses the whole request with unknown_theme_role and roles (each key, why, and its successor), and nothing is written. A theme has no version: If-Match is refused. Side effects: the theme; a live update of the caller's open tabs; no event.
// @Tags Themes
// @Accept json
// @Produce json
// @Security SkeinApiKey[write]
// @Param theme path string true "The theme's UUID"
// @Param body body themeVariablesBody true "The roles to set"
// @Success 200 {object} themes.ThemeDTO "The theme after the merge"
// @Failure 400 {object} ProblemDocument "Malformed body, unknown member or parameter, If-Match; variables missing, not an object or empty, a value not a string, a key or a value the theme rules refuse (code validation_error, field)"
// @Failure 401 {object} ProblemDocument "No key, or the key is invalid, expired or revoked (code unauthenticated)"
// @Failure 403 {object} ProblemDocument "The key lacks write (code insufficient_scope)"
// @Failure 404 {object} ProblemDocument "No such theme of the caller, or the id is not a UUID (code theme_not_found)"
// @Failure 413 {object} ProblemDocument "Body over 1 MiB (code payload_too_large)"
// @Failure 415 {object} ProblemDocument "Body is not application/json (code unsupported_media_type)"
// @Failure 422 {object} ProblemDocument "A key is not a role of the current dictionary; nothing written (code unknown_theme_role, roles)"
// @Failure 429 {object} ProblemDocument "Rate limited (code rate_limited, Retry-After)"
// @Failure 500 {object} ProblemDocument "Internal error (code internal_error)"
// @Failure 503 {object} ProblemDocument "The database is unavailable (code database_unavailable)"
// @Router /api/v1/me/themes/{theme} [patch]
// @ID updateThemeVariables
func (a *themesAPI) updateThemeVariables(w http.ResponseWriter, r *http.Request) {
	if !CheckQuery(w, r) {
		return
	}
	raw := strings.TrimSpace(chi.URLParam(r, "theme"))
	id, err := uuid.Parse(raw)
	if err != nil {
		writeNotFoundOfPath(w, errcode.ThemeNotFound, "theme does not exist or is not yours", "themeId", raw)
		return
	}
	// Present at all, even empty: Get reads only the first value, so an
	// empty first of two would let the condition through unread.
	if _, sent := r.Header["If-Match"]; sent {
		WriteProblem(w, Problem{Code: errcode.ValidationError, Origin: OriginParse,
			Detail: "a theme has no version: If-Match is not accepted"})
		return
	}
	patch, issues, ok := readThemeVariables(w, r)
	if !ok {
		return
	}
	if len(issues) > 0 {
		WriteProblem(w, Problem{Code: errcode.UnknownThemeRole, Origin: OriginDomain,
			Detail: fmt.Sprintf("nothing was written: %d of %d keys are not roles of the current dictionary and would paint nothing — %s",
				len(issues), len(patch), themes.FormatRoleIssues(issues)),
			Extensions: map[string]any{"roles": issues}})
		return
	}
	ctx := r.Context()
	caller := callerOf(r)
	dto, err := a.store.MergeThemeVariables(ctx, id, caller, caller, patch)
	if err != nil {
		if errors.Is(err, themes.ErrNotFound) {
			writeNotFoundOfPath(w, errcode.ThemeNotFound, "theme does not exist or is not yours", "themeId", raw)
			return
		}
		WriteInternalError(w, r, "merging the variables of the theme", err)
		return
	}
	if pErr := a.publisher.PublishThemeUpdated(ctx, caller, id, dto.Variables); pErr != nil {
		logThemePublish(ctx, "updateThemeVariables", caller, pErr)
	}
	WriteJSON(w, r, http.StatusOK, dto)
}

// previewThemeVariables sends a live preview to the caller's open tabs.
//
// @Summary Preview variables
// @Description Sends variables to the caller's open tabs as a live preview — the same operation as the MCP tool skein_theme, action preview_variables. Nothing is saved. The values go out exactly as sent: a key that is not a role of the current dictionary paints nothing, and the answer names it in warning and roles. Needs the event bus of the instance: without it the preview is 503 preview_unavailable. Side effects: the preview in the caller's open tabs; no write, no event.
// @Tags Themes
// @Accept json
// @Produce json
// @Security SkeinApiKey[write]
// @Param body body themeVariablesBody true "The variables to preview"
// @Success 200 {object} ThemePreviewResult "Sent"
// @Failure 400 {object} ProblemDocument "Malformed body, unknown member or parameter; variables missing, not an object or empty, a value not a string, a key or a value the theme rules refuse (code validation_error, field)"
// @Failure 401 {object} ProblemDocument "No key, or the key is invalid, expired or revoked (code unauthenticated)"
// @Failure 403 {object} ProblemDocument "The key lacks write (code insufficient_scope)"
// @Failure 413 {object} ProblemDocument "Body over 1 MiB (code payload_too_large)"
// @Failure 415 {object} ProblemDocument "Body is not application/json (code unsupported_media_type)"
// @Failure 429 {object} ProblemDocument "Rate limited (code rate_limited, Retry-After)"
// @Failure 500 {object} ProblemDocument "Internal error, among them a failed publication (code internal_error)"
// @Failure 503 {object} ProblemDocument "The instance has no event bus (code preview_unavailable, retryable)"
// @Router /api/v1/me/themes/preview [post]
// @ID previewThemeVariables
func (a *themesAPI) previewThemeVariables(w http.ResponseWriter, r *http.Request) {
	if !CheckQuery(w, r) {
		return
	}
	patch, issues, ok := readThemeVariables(w, r)
	if !ok {
		return
	}
	if err := a.publisher.PublishThemePreview(r.Context(), callerOf(r), patch); err != nil {
		if errors.Is(err, themes.ErrNATSDisabled) {
			WriteProblem(w, Problem{Code: errcode.PreviewUnavailable, Origin: OriginDomain,
				Detail: "the instance has no event bus; live preview unavailable"})
			return
		}
		WriteInternalError(w, r, "publishing the preview", err)
		return
	}
	res := ThemePreviewResult{OK: true}
	if len(issues) > 0 {
		res.Warning = fmt.Sprintf(
			"%d of %d previewed keys are not roles of the current dictionary and will paint nothing: %s. "+
				"The values were sent exactly as supplied; re-send under a live role name to see a change. "+
				"describeThemes lists the roles.",
			len(issues), len(patch), themes.FormatRoleIssues(issues))
		res.Roles = issues
	}
	WriteJSON(w, r, http.StatusOK, res)
}

// clearInspectSelections clears the caller's inspector selections.
//
// @Summary Clear the inspector selections
// @Description Removes the caller's inspector selections — the same operation as the MCP tool skein_theme, action inspect_clear. The selections are kept in the memory of a replica: the reset removes those of the replica that serves the request. The next describeThemes of that replica lists none. Side effects: no write, no event.
// @Tags Themes
// @Security SkeinApiKey[write]
// @Success 204 "Cleared"
// @Failure 400 {object} ProblemDocument "Malformed body, unknown member or parameter (code validation_error)"
// @Failure 401 {object} ProblemDocument "No key, or the key is invalid, expired or revoked (code unauthenticated)"
// @Failure 403 {object} ProblemDocument "The key lacks write (code insufficient_scope)"
// @Failure 429 {object} ProblemDocument "Rate limited (code rate_limited, Retry-After)"
// @Failure 500 {object} ProblemDocument "Internal error (code internal_error)"
// @Router /api/v1/me/themes/inspect-selections [delete]
// @ID clearInspectSelections
func (a *themesAPI) clearInspectSelections(w http.ResponseWriter, r *http.Request) {
	if !CheckQuery(w, r) {
		return
	}
	var none struct{}
	if !DecodeBody(w, r, &none) {
		return
	}
	if a.cache != nil {
		a.cache.Clear(callerOf(r))
	}
	w.WriteHeader(http.StatusNoContent)
}

// readThemeVariables reads the body {variables} and checks it as MCP does
// (themes.CheckVariablesInput): a refusal is 400 validation_error with the
// field it names.
func readThemeVariables(w http.ResponseWriter, r *http.Request) (map[string]string, []themes.RoleIssue, bool) {
	var raw themeVariablesRaw
	if !DecodeBody(w, r, &raw) {
		return nil, nil, false
	}
	patch, issues, inErr := themes.CheckVariablesInput(raw.Variables)
	if inErr != nil {
		ext := map[string]any{"field": inErr.Field}
		if inErr.Code != "" {
			ext["validation"] = inErr.Code
		}
		WriteProblem(w, Problem{Code: errcode.ValidationError, Origin: OriginParse, Detail: inErr.Message, Extensions: ext})
		return nil, nil, false
	}
	return patch, issues, true
}

// bodyString is the member of the body named field as a string: missing,
// null or another JSON type is 400 validation_error naming field.
func bodyString(w http.ResponseWriter, raw json.RawMessage, field string) (string, bool) {
	if len(raw) == 0 || string(raw) == "null" {
		writeFieldRefusal(w, OriginParse, field, field+" is required")
		return "", false
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		writeFieldRefusal(w, OriginParse, field, field+" must be a string")
		return "", false
	}
	return s, true
}

// writeFieldRefusal answers validation_error naming field.
func writeFieldRefusal(w http.ResponseWriter, origin Origin, field, detail string) {
	WriteProblem(w, Problem{Code: errcode.ValidationError, Origin: origin, Detail: detail,
		Extensions: map[string]any{"field": field}})
}

// writeThemeValidation answers a refusal of the theme rules of field as
// validation_error, with the rule's code in validation.
func writeThemeValidation(w http.ResponseWriter, origin Origin, field string, err error) {
	ext := map[string]any{"field": field}
	detail := err.Error()
	if ve, ok := themes.IsValidationError(err); ok {
		detail = ve.Message
		ext["validation"] = ve.Code
	}
	WriteProblem(w, Problem{Code: errcode.ValidationError, Origin: origin, Detail: detail, Extensions: ext})
}

// logThemePublish logs a failed live update after a theme write: the write
// stands, so the request does not fail (as in MCP). A bus that is not
// configured is not logged.
func logThemePublish(ctx context.Context, op string, caller uuid.UUID, err error) {
	switch {
	case errors.Is(err, themes.ErrNATSDisabled):
	case errors.Is(err, themes.ErrInvalidPublishTarget):
		slog.ErrorContext(ctx, "public API: invalid theme publish target",
			"operationId", op, "userId", caller.String(), "error", err.Error())
	default:
		slog.WarnContext(ctx, "public API: theme publish failed",
			"operationId", op, "userId", caller.String(), "error", err.Error())
	}
}

package themes

// ops.go — the steps of the theme operations shared by every channel that
// offers them (the MCP tool skein_theme and the public API): resolving
// the source of a fork, checking a variables input, describing the
// caller's themes. The channels keep their own answers; the rules live
// here once.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/google/uuid"
)

// The fork sources that are not a theme id.
const (
	SourceActive       = "active"
	SourceBuiltinLight = "builtin-light"
	SourceBuiltinDark  = "builtin-dark"
)

// defaultBuiltin is the built-in base of a user whose choice is empty.
const defaultBuiltin = "light"

// ErrUserNotFound — the caller's user row does not exist.
var ErrUserNotFound = errors.New("user not found")

// ErrInvalidSnapshot — stored variables of a fork's source do not pass
// ValidateVariables: a defect of the data, not of the request.
var ErrInvalidSnapshot = errors.New("source theme has invalid variables")

// OpError is a failure of a step of a theme operation that is not the
// client's: Public is the text the channel answers with, Err the cause
// for the log.
type OpError struct {
	Public string
	Err    error
}

func (e *OpError) Error() string { return e.Public + ": " + e.Err.Error() }

func (e *OpError) Unwrap() error { return e.Err }

// ForkSource is what a fork copies: the variables and base of its source
// and what becomes of the caller's built-in choice.
type ForkSource struct {
	Variables map[string]string
	Base      string
	Builtin   BuiltinChoice
}

// ResolveForkSource resolves source for owner:
//
//   - "active" — owner's active theme; with a built-in theme chosen, or the
//     active theme deleted, the built-in theme of the chosen base (light
//     when none is chosen). The built-in choice is kept.
//   - "builtin-light", "builtin-dark" — that built-in theme; the choice
//     becomes its base.
//   - a UUID of owner's theme — its variables and base; the choice becomes
//     its base. Another user's or a missing theme is ErrNotFound.
//   - anything else — a *ValidationError of code invalid_source.
//
// The snapshot is checked by ValidateVariables: a failing one is
// ErrInvalidSnapshot (an empty map passes). ErrUserNotFound when owner
// has no user row; a failed read is an *OpError.
func ResolveForkSource(ctx context.Context, store *Store, owner uuid.UUID, source string) (ForkSource, error) {
	var out ForkSource
	switch source {
	case SourceActive:
		pref, err := store.GetUserThemePref(ctx, owner)
		if errors.Is(err, ErrNotFound) {
			return out, ErrUserNotFound
		}
		if err != nil {
			return out, &OpError{Public: "failed to load user theme preference", Err: err}
		}
		out.Builtin = KeepBuiltin()
		chosen := pref.BuiltinTheme
		if chosen == "" {
			chosen = defaultBuiltin
		}
		out.Base, out.Variables = chosen, DefaultVariablesForBase(chosen)
		if pref.Mode == "custom" && pref.CustomThemeID != nil && *pref.CustomThemeID != uuid.Nil {
			active, err := store.GetTheme(ctx, *pref.CustomThemeID, owner)
			switch {
			case err == nil:
				out.Base, out.Variables = active.Base, active.Variables
			case errors.Is(err, ErrNotFound):
				// A dangling choice: the built-in theme of the chosen base.
			default:
				return out, &OpError{Public: "failed to load active theme", Err: err}
			}
		}
	case SourceBuiltinLight, SourceBuiltinDark:
		base := strings.TrimPrefix(source, "builtin-")
		out = ForkSource{Variables: DefaultVariablesForBase(base), Base: base, Builtin: SetBuiltin(base)}
	default:
		id, err := uuid.Parse(source)
		if err != nil {
			return out, &ValidationError{Code: "invalid_source",
				Message: `source must be "active", "builtin-light", "builtin-dark", or a theme UUID`}
		}
		src, err := store.GetTheme(ctx, id, owner)
		if errors.Is(err, ErrNotFound) {
			return out, ErrNotFound
		}
		if err != nil {
			return out, &OpError{Public: "failed to load source theme", Err: err}
		}
		out = ForkSource{Variables: src.Variables, Base: src.Base, Builtin: SetBuiltin(src.Base)}
	}
	vars, err := ValidateVariables(out.Variables)
	if err != nil {
		return out, fmt.Errorf("%w: %w", ErrInvalidSnapshot, err)
	}
	out.Variables = vars
	return out, nil
}

// InputError is a refusal of a variables input: Field names the member
// (variables, or variables.<key> for one value), Code the code of a
// theme validation ("" for a refusal of the input's shape), Message the
// text.
type InputError struct {
	Field   string
	Code    string
	Message string
}

func (e *InputError) Error() string { return e.Message }

// CheckVariablesInput checks the variables input of a merge or a preview:
// a non-empty object of string values that pass ValidateVariables. It
// returns the canonical map and the keys that are not roles of the
// current dictionary (ClassifyRoles; empty when every key is a role) —
// the channel decides whether they refuse the call.
func CheckVariablesInput(raw any) (map[string]string, []RoleIssue, *InputError) {
	const field = "variables"
	if raw == nil {
		return nil, nil, &InputError{Field: field, Message: "variables is required"}
	}
	m, ok := raw.(map[string]any)
	if !ok {
		return nil, nil, &InputError{Field: field, Message: "variables must be an object"}
	}
	patch := make(map[string]string, len(m))
	for k, v := range m {
		s, ok := v.(string)
		if !ok {
			return nil, nil, &InputError{Field: field + "." + k, Message: fmt.Sprintf("%s[%q] must be a string", field, k)}
		}
		patch[k] = s
	}
	if len(patch) == 0 {
		return nil, nil, &InputError{Field: field, Message: "variables must contain at least one key"}
	}
	patch, err := ValidateVariables(patch)
	if err != nil {
		ie := &InputError{Field: field, Message: err.Error()}
		if ve, ok := IsValidationError(err); ok {
			ie.Code, ie.Message = ve.Code, ve.Message
		}
		return nil, nil, ie
	}
	return patch, ClassifyRoles(patch), nil
}

// Description is the caller's view of the themes: what can be changed,
// and what the user is looking at now. Its members are those of
// skein_theme(action="describe").
type Description struct {
	// Schema is the static TOKEN_SECTIONS mirror. Same shape every call.
	Schema []SectionDTO `json:"schema"`

	// ActiveTheme is non-nil iff the caller's mode='custom' AND the
	// referenced themeId exists. nil for mode='builtin' OR
	// customThemeId pointing at a deleted row.
	ActiveTheme *ThemeDTO `json:"activeTheme" extensions:"x-nullable"`

	// BuiltinPref is "light" or "dark" — the caller's fallback when
	// no custom theme is active. Mirrors users.builtin_theme.
	BuiltinPref string `json:"builtinPref"`

	// Themes is the caller's own themes (sk-674.18 T035), sorted
	// updated_at DESC.
	Themes []ThemeDTO `json:"themes"`

	// SelectedTargets is the caller's inspect-mode selections from the
	// in-memory cache of the replica that serves the call, oldest first:
	// each {selector, parents, tokens, computedStyle, capturedAt}. Always
	// an array — empty when the user hasn't clicked anything recently OR
	// every entry has expired.
	//
	// sk-977.7.10: at most InspectLimits.DescribeMaxEntries entries and
	// InspectLimits.DescribeMaxBytes of compact JSON for the whole array —
	// the freshest contiguous tail of the live list, still oldest first.
	//
	// sk-10.6 — was singular `selectedTarget` (overwrite-on-write).
	SelectedTargets []InspectSelection `json:"selectedTargets"`

	// SelectedTargetsOmitted is how many older live selections did not fit
	// the describe limits; absent when none. They are still in the cache:
	// clearing the selections removes them along with the shown ones.
	SelectedTargetsOmitted int `json:"selectedTargetsOmitted,omitempty"`
}

// Describe reads owner's Description. cache nil means no selections.
// ErrUserNotFound when owner has no user row; a failed read is an
// *OpError.
func Describe(ctx context.Context, store *Store, cache *InspectCache, owner uuid.UUID) (*Description, error) {
	pref, err := store.GetUserThemePref(ctx, owner)
	if errors.Is(err, ErrNotFound) {
		return nil, ErrUserNotFound
	}
	if err != nil {
		return nil, &OpError{Public: "failed to load user theme preference", Err: err}
	}
	var active *ThemeDTO
	if pref.Mode == "custom" && pref.CustomThemeID != nil && *pref.CustomThemeID != uuid.Nil {
		a, err := store.GetTheme(ctx, *pref.CustomThemeID, owner)
		switch {
		case err == nil:
			active = a
		case errors.Is(err, ErrNotFound):
			// Deleted since it was chosen: the frontend falls back to the
			// built-in theme, and so does the description. Logged so a
			// dangling-reference regression is observable.
			slog.WarnContext(ctx, "theme describe: active theme missing",
				"userId", owner.String(), "customThemeId", pref.CustomThemeID.String())
		default:
			return nil, &OpError{Public: "failed to load active theme", Err: err}
		}
	}
	list, err := store.ListThemes(ctx, owner)
	if err != nil {
		return nil, &OpError{Public: "failed to list themes", Err: err}
	}
	selections := []InspectSelection{}
	omitted := 0
	if cache != nil {
		lim := cache.Limits()
		// The budget is counted on the stored compact copies; each copy is
		// the encoding of an InspectSelection, so decoding it gives back the
		// same object.
		var raw []json.RawMessage
		raw, omitted = describeTargets(cache.Get(owner), lim.DescribeMaxEntries, lim.DescribeMaxBytes)
		for _, r := range raw {
			var sel InspectSelection
			if err := json.Unmarshal(r, &sel); err != nil {
				return nil, &OpError{Public: "failed to read inspect selections", Err: err}
			}
			selections = append(selections, sel)
		}
	}
	return &Description{
		Schema:                 TokenSchema,
		ActiveTheme:            active,
		BuiltinPref:            pref.BuiltinTheme,
		Themes:                 list,
		SelectedTargets:        selections,
		SelectedTargetsOmitted: omitted,
	}, nil
}

// describeTargets is the freshest contiguous tail of entries (oldest
// first) that fits maxEntries and maxBytes of compact JSON array — brackets
// and commas included — and how many older entries it leaves out.
func describeTargets(entries []json.RawMessage, maxEntries, maxBytes int) ([]json.RawMessage, int) {
	size := 2 // []
	start := len(entries)
	for start > 0 && len(entries)-start < maxEntries {
		next := len(entries[start-1])
		if start < len(entries) {
			next++ // the comma before the entry after it
		}
		if size+next > maxBytes {
			break
		}
		size += next
		start--
	}
	return entries[start:], start
}

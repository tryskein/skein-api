package issues

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// CallDefaults are the values the defaults of a create resolve to for one
// call, read once so that every write of the call applies the same ones: the
// issue-tree import fixes them when it accepts an import and applies them on
// every pass (INV-30), whoever calls a later pass and whatever the personal
// settings are by then.
type CallDefaults struct {
	// Assignee is the creator's username when the default assigns the
	// creator — the call asked for it, the personal setting is on and no
	// one else's ancestor stands above the root parent; "" otherwise.
	Assignee string
	// ForeignAncestor — the nearest assigned ancestor of the root parent is
	// someone else, an entry that resolves to no user, or an ancestor the
	// creator cannot see, so the default does not assign (US-6 item 4).
	// Read only when the call asked for the default and the setting is on.
	ForeignAncestor bool
	// ReviewRequired is the creator's personal «review required» default.
	ReviewRequired bool
}

// ResolveCallDefaults resolves, inside tx, the defaults of a create call by
// creatorID in projectID under rootParentID ("" — at the top of the
// project), as the ordinary create resolves them: the personal settings of
// the creator and the rule of someone else's parent, walked from
// rootParentID with the creator's visibility (caller) — the visibility of
// the request in ctx when its principal is the creator, so a request
// authenticated by a key walks inside the key's scope. assignByDefault is
// AssignCreatorByDefault of the call: only the MCP create paths ask for it.
func ResolveCallDefaults(
	ctx context.Context,
	tx pgx.Tx,
	creatorID, projectID uuid.UUID,
	rootParentID string,
	caller DependenciesCaller,
	assignByDefault bool,
) (CallDefaults, error) {
	in := &CreateIssueInput{AssignCreatorByDefault: assignByDefault}
	att := newCreateAttempt(creatorID, in)
	var out CallDefaults
	review, err := att.creator.ReviewRequiredDefault(ctx, tx)
	if err != nil {
		return CallDefaults{}, fmt.Errorf("resolving the review default: %w", err)
	}
	out.ReviewRequired = review
	if !assignByDefault {
		return out, nil
	}
	username, on, err := att.creator.AssignDefault(ctx, tx)
	if err != nil {
		return CallDefaults{}, fmt.Errorf("resolving the assignee default: %w", err)
	}
	if !on {
		return out, nil
	}
	verdict, err := chainVerdict(ctx, tx, att, projectID, rootParentID, &caller, creatorID)
	if err != nil {
		return CallDefaults{}, fmt.Errorf("walking the parents of %q for the assignee default: %w", rootParentID, err)
	}
	if !verdict.allowsDefault() {
		out.ForeignAncestor = true
		return out, nil
	}
	out.Assignee = username
	return out, nil
}

package imports

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"skein-api/internal/apikeys"
	"skein-api/internal/auth"
	"skein-api/internal/authz"
	"skein-api/internal/issues"
)

// ErrGrantRevoked — the write authority of the original call no longer
// covers the write (import_grant_revoked, INV-30): its key was revoked,
// expired or deleted, its owner deactivated, or the key or the user's roles
// no longer reach the target project or an external target with the rights
// the write needs.
var ErrGrantRevoked = errors.New("the key of the original call no longer grants this write")

// ErrNoCallIdentity — the call carries no user, key or session to fix as the
// identity of an import. Every call that accepts an import is authenticated
// by a key (MCP or the public REST API), so this is a defect of the caller.
var ErrNoCallIdentity = errors.New("the call carries no user, api key and session to fix as the import's identity")

// The kinds of a call, the default kind of the items (imports.call_kind).
var callKinds = map[string]bool{
	"human": true, "agent_directed": true, "agent_autonomous": true, "api": true,
}

// Defaults are the defaults resolved when the import is accepted
// (imports.defaults, INV-30). Every pass applies them, whoever calls it and
// however the personal settings change.
type Defaults struct {
	// Kind is the kind of the original call, the default kind of the items.
	Kind string `json:"kind"`
	// AssignByDefault — the original call asked for the creator default of
	// the assignee (an MCP call without unassigned).
	AssignByDefault bool `json:"assignByDefault"`
	// Assignee is the default assignee of an item without one: the
	// creator's username when the default is on, "" when it is off. The
	// rule of someone else's ancestor decides, per item, whether it assigns.
	Assignee string `json:"assignee"`
	// ForeignAncestor — the rule of someone else's ancestor, decided at the
	// root parent of the manifest, keeps the default from assigning an item
	// with no assigned ancestor in the manifest.
	ForeignAncestor bool `json:"foreignAncestor"`
	// Review is the default of the author's review flag.
	Review bool `json:"reviewRequired"`
}

// Authority is the identity and the write authority of the original call of
// an import, fixed when the import is accepted (INV-30): the user, the key
// whose grant bounds the writes, the holder of the call (the MCP session or
// the REST holder) and the resolved defaults. A later call — a repeat, a
// continuation by another user or with a wider key — never changes it.
type Authority struct {
	UserID uuid.UUID
	// APIKeyID is the key of the original call; uuid.Nil once the key was
	// deleted, which leaves no grant to write with.
	APIKeyID  uuid.UUID
	SessionID string
	Defaults  Defaults
}

// CallInput is what CaptureAuthority needs of the call beyond its identity.
type CallInput struct {
	ProjectID uuid.UUID
	// RootParentID is root.parentId of the manifest; "" — at the top of
	// the project.
	RootParentID string
	// Kind is the kind of the call: human, agent_directed,
	// agent_autonomous or api.
	Kind string
	// AssignByDefault — the call asks for the creator default of the
	// assignee, as AssignCreatorByDefault of an ordinary create.
	AssignByDefault bool
}

// CaptureAuthority fixes, inside the accepting transaction tx, the authority
// of the call in ctx: its user, key and session, and the defaults resolved
// as the ordinary create resolves them, within the key's scope.
func CaptureAuthority(ctx context.Context, tx pgx.Tx, in CallInput) (Authority, error) {
	p, okUser := auth.PrincipalFrom(ctx)
	keyID, okKey := auth.APIKeyIDFrom(ctx)
	session := auth.SessionIDFrom(ctx)
	if !okUser || !okKey || keyID == uuid.Nil || session == "" {
		return Authority{}, ErrNoCallIdentity
	}
	if !callKinds[in.Kind] {
		return Authority{}, fmt.Errorf("unknown kind of the import call %q", in.Kind)
	}
	d, err := issues.ResolveCallDefaults(ctx, tx, p.UserID, in.ProjectID, in.RootParentID,
		issues.DependenciesCaller{UserID: p.UserID, Role: p.Role}, in.AssignByDefault)
	if err != nil {
		return Authority{}, fmt.Errorf("resolving the defaults of the import call: %w", err)
	}
	return Authority{
		UserID:    p.UserID,
		APIKeyID:  keyID,
		SessionID: session,
		Defaults: Defaults{
			Kind:            in.Kind,
			AssignByDefault: in.AssignByDefault,
			Assignee:        d.Assignee,
			ForeignAncestor: d.ForeignAncestor,
			Review:          d.Review,
		},
	}, nil
}

// DefaultsJSON is the value of imports.defaults.
func (a Authority) DefaultsJSON() ([]byte, error) {
	b, err := json.Marshal(a.Defaults)
	if err != nil {
		return nil, fmt.Errorf("encoding the import defaults: %w", err)
	}
	return b, nil
}

// LoadAuthority reads the authority fixed on the import record recordID.
func LoadAuthority(ctx context.Context, q authz.Querier, recordID uuid.UUID) (Authority, error) {
	var a Authority
	var key *uuid.UUID
	var raw []byte
	err := q.QueryRow(ctx, `
SELECT created_by, api_key_id, actor_session_id, defaults
  FROM imports
 WHERE id = $1`, recordID).Scan(&a.UserID, &key, &a.SessionID, &raw)
	if err != nil {
		return Authority{}, fmt.Errorf("reading the authority of import %s: %w", recordID, err)
	}
	if key != nil {
		a.APIKeyID = *key
	}
	if err := json.Unmarshal(raw, &a.Defaults); err != nil {
		return Authority{}, fmt.Errorf("decoding the defaults of import %s: %w", recordID, err)
	}
	return a, nil
}

// KeyStatusReader reads the status of a key now; *apikeys.Store is one.
type KeyStatusReader interface {
	Status(ctx context.Context, keyID uuid.UUID) (apikeys.KeyStatus, error)
}

// Recheck checks, before one write transaction, that the authority still
// covers the write, and returns the context to write under.
//
// It reads the key's grant and its owner now (apikeys.Store.Status): a key
// deleted, revoked or expired, an owner deactivated, a key without the write
// right, or a key that is no longer the user's — ErrGrantRevoked. The write
// authority is the user's relation narrowed by that grant: the target
// project must take a write and every external target must be visible
// through it, else ErrGrantRevoked as well.
//
// The returned context carries only the original call's identity — the
// user, the role and the external flag read now, the key, the grant read now
// and the session — over the cancellation of ctx. No value of ctx passes
// into it: a later call of another user or with a wider key neither
// replaces nor widens the authority.
func (a Authority) Recheck(
	ctx context.Context,
	q authz.Querier,
	keys KeyStatusReader,
	now time.Time,
	project uuid.UUID,
	externalProjects []uuid.UUID,
) (context.Context, error) {
	if a.APIKeyID == uuid.Nil {
		return nil, ErrGrantRevoked
	}
	st, err := keys.Status(ctx, a.APIKeyID)
	if errors.Is(err, apikeys.ErrNotFound) {
		return nil, ErrGrantRevoked
	}
	if err != nil {
		return nil, fmt.Errorf("reading the key of the import's original call: %w", err)
	}
	if !st.Usable(now) || st.UserID != a.UserID {
		return nil, ErrGrantRevoked
	}
	grant := auth.RequestGrant(st)
	if !authz.KeyMeets(grant, authz.KeyRequirement{Right: authz.KeyRightWrite}) {
		return nil, ErrGrantRevoked
	}

	wctx := context.Context(identityOnly{parent: ctx})
	wctx = auth.WithUserID(wctx, a.UserID)
	wctx = auth.WithUserRole(wctx, st.UserRole)
	wctx = auth.WithIsExternal(wctx, st.IsExternal)
	wctx = auth.WithAPIKeyID(wctx, a.APIKeyID)
	wctx = auth.WithKeyGrant(wctx, grant)
	wctx = auth.WithSessionID(wctx, a.SessionID)

	scope := authz.FromContext(wctx)
	if _, err := authz.Can(wctx, q, scope, authz.ActionWrite, project); err != nil {
		if errors.Is(err, authz.ErrNotVisible) || errors.Is(err, authz.ErrForbidden) {
			return nil, ErrGrantRevoked
		}
		return nil, fmt.Errorf("checking the write authority on project %s: %w", project, err)
	}
	for _, ext := range externalProjects {
		if ext == project {
			continue
		}
		if _, err := authz.ProjectAccess(wctx, q, scope, ext); err != nil {
			if errors.Is(err, authz.ErrNotVisible) {
				return nil, ErrGrantRevoked
			}
			return nil, fmt.Errorf("checking the reach of external project %s: %w", ext, err)
		}
	}
	return wctx, nil
}

// identityOnly is a context that takes the deadline and the cancellation of
// its parent and none of its values.
type identityOnly struct{ parent context.Context }

func (c identityOnly) Deadline() (time.Time, bool) { return c.parent.Deadline() }
func (c identityOnly) Done() <-chan struct{}       { return c.parent.Done() }
func (c identityOnly) Err() error                  { return c.parent.Err() }
func (c identityOnly) Value(any) any               { return nil }

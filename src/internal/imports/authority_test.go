package imports

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"skein-api/internal/apikeys"
	"skein-api/internal/auth"
	"skein-api/internal/projects"
	"skein-api/internal/testsupport"
)

// seedKey stores a key of userID with the grant g and returns its id.
func seedKey(t *testing.T, pool *pgxpool.Pool, userID uuid.UUID, g apikeys.Grant) uuid.UUID {
	t.Helper()
	_, prefix, hash, err := auth.GenerateAPIKey(4)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	c, err := apikeys.New(pool).Create(context.Background(), apikeys.NewKey{
		UserID: userID, Label: "import authority", Prefix: prefix, Hash: hash, Grant: g,
	}, testsupport.KeyTTLPolicy)
	if err != nil {
		t.Fatalf("create key: %v", err)
	}
	return c.ID
}

func projectsGrant(ids ...uuid.UUID) apikeys.Grant {
	return apikeys.Grant{Level: apikeys.LevelWrite, Scope: apikeys.Scope{Mode: apikeys.ScopeProjects, Projects: ids}}
}

// callCtx is the context of a request authenticated by keyID of userID with
// the grant g, as the MCP and REST middlewares build it.
func callCtx(userID, keyID uuid.UUID, g apikeys.Grant, session string) context.Context {
	ctx := auth.WithUserID(context.Background(), userID)
	ctx = auth.WithUserRole(ctx, "user")
	ctx = auth.WithAPIKeyID(ctx, keyID)
	ctx = auth.WithKeyGrant(ctx, g)
	return auth.WithSessionID(ctx, session)
}

// TestAuthority_Recheck — INV-30: the write authority is the original
// user's relation narrowed by the grant of the original key, read anew
// before each write transaction.
func TestAuthority_Recheck(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	ctx := context.Background()
	keys := apikeys.New(pool)
	now := time.Now().UTC()

	user, _ := testsupport.SeedUser(t, pool, "user")
	target, _ := testsupport.SeedProject(t, pool, user, "authp")
	external, _ := testsupport.SeedProject(t, pool, user, "authx")
	outside, _ := testsupport.SeedProject(t, pool, user, "autho")

	authorityOf := func(key uuid.UUID) Authority {
		return Authority{UserID: user, APIKeyID: key, SessionID: "mcp-session-original"}
	}
	// narrow narrows key to g, keeping the key's expiry: a narrowing may
	// not remove it.
	narrow := func(t *testing.T, key uuid.UUID, g apikeys.Grant) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT expires_at FROM api_keys WHERE id = $1`, key).Scan(&g.ExpiresAt); err != nil {
			t.Fatalf("expiry of the key: %v", err)
		}
		if err := keys.Narrow(ctx, user, key, g); err != nil {
			t.Fatalf("narrow: %v", err)
		}
	}

	t.Run("an intact grant writes under the original identity, narrowed by the key", func(t *testing.T) {
		key := seedKey(t, pool, user, projectsGrant(target, external))
		wctx, err := authorityOf(key).Recheck(ctx, pool, keys, now, target, []uuid.UUID{external})
		if err != nil {
			t.Fatalf("recheck of an intact grant: %v", err)
		}
		if got, _ := auth.UserIDFrom(wctx); got != user {
			t.Errorf("user of the write = %s, want %s", got, user)
		}
		if role, present := auth.UserRoleFrom(wctx); !present || role != "user" {
			t.Errorf("role of the write = %q (present: %v), want user", role, present)
		}
		if got, _ := auth.APIKeyIDFrom(wctx); got != key {
			t.Errorf("key of the write = %s, want %s", got, key)
		}
		if got := auth.SessionIDFrom(wctx); got != "mcp-session-original" {
			t.Errorf("session of the write = %q, want the original one", got)
		}
		// The user owns outside, the key does not reach it: the write
		// context must not see it.
		if _, err := projects.EnsureProjectVisible(wctx, pool, outside, user); !errors.Is(err, projects.ErrProjectNotVisible) {
			t.Errorf("a project outside the key is reachable from the write context: err = %v", err)
		}
	})

	revoked := []struct {
		name  string
		setup func(t *testing.T) (Authority, uuid.UUID, []uuid.UUID)
	}{
		{"the key narrowed to exclude the target project", func(t *testing.T) (Authority, uuid.UUID, []uuid.UUID) {
			key := seedKey(t, pool, user, projectsGrant(target, external))
			narrow(t, key, projectsGrant(external))
			return authorityOf(key), target, nil
		}},
		{"the key narrowed to exclude only an external target", func(t *testing.T) (Authority, uuid.UUID, []uuid.UUID) {
			key := seedKey(t, pool, user, projectsGrant(target, external))
			narrow(t, key, projectsGrant(target))
			return authorityOf(key), target, []uuid.UUID{external}
		}},
		{"the key narrowed to read", func(t *testing.T) (Authority, uuid.UUID, []uuid.UUID) {
			key := seedKey(t, pool, user, projectsGrant(target, external))
			g := projectsGrant(target, external)
			g.Level = apikeys.LevelRead
			narrow(t, key, g)
			return authorityOf(key), target, nil
		}},
		{"the key revoked", func(t *testing.T) (Authority, uuid.UUID, []uuid.UUID) {
			key := seedKey(t, pool, user, projectsGrant(target, external))
			if err := keys.Revoke(ctx, user, key); err != nil {
				t.Fatalf("revoke: %v", err)
			}
			return authorityOf(key), target, nil
		}},
		{"the key deleted", func(t *testing.T) (Authority, uuid.UUID, []uuid.UUID) {
			return Authority{UserID: user, SessionID: "mcp-session-original"}, target, nil
		}},
		{"the user lost the role in the target project", func(t *testing.T) (Authority, uuid.UUID, []uuid.UUID) {
			owner, _ := testsupport.SeedUser(t, pool, "user")
			shared, _ := testsupport.SeedProject(t, pool, owner, "auths")
			testsupport.AddProjectMember(t, pool, shared, user, "member")
			key := seedKey(t, pool, user, apikeys.Grant{Level: apikeys.LevelWrite, Scope: apikeys.Scope{Mode: apikeys.ScopeAll}})
			if _, err := pool.Exec(ctx,
				`DELETE FROM project_members WHERE project_id = $1 AND user_id = $2`, shared, user); err != nil {
				t.Fatalf("remove the membership: %v", err)
			}
			return authorityOf(key), shared, nil
		}},
	}
	for _, tc := range revoked {
		t.Run(tc.name, func(t *testing.T) {
			a, project, ext := tc.setup(t)
			if _, err := a.Recheck(ctx, pool, keys, now, project, ext); !errors.Is(err, ErrGrantRevoked) {
				t.Fatalf("recheck: err = %v, want ErrGrantRevoked (import_grant_revoked)", err)
			}
		})
	}

	t.Run("a continuing call with a wider key does not widen the authority", func(t *testing.T) {
		original := seedKey(t, pool, user, projectsGrant(target))
		other, _ := testsupport.SeedUser(t, pool, "user")
		wide := apikeys.Grant{Level: apikeys.LevelManage, Scope: apikeys.Scope{Mode: apikeys.ScopeAll}}
		wideKey := seedKey(t, pool, user, wide)
		for name, caller := range map[string]context.Context{
			"the same user": callCtx(user, wideKey, wide, "mcp-session-later"),
			"another user":  callCtx(other, wideKey, wide, "mcp-session-other"),
		} {
			t.Run(name, func(t *testing.T) {
				a := authorityOf(original)
				if _, err := a.Recheck(caller, pool, keys, now, target, []uuid.UUID{external}); !errors.Is(err, ErrGrantRevoked) {
					t.Fatalf("recheck with an external target outside the original key: err = %v, want ErrGrantRevoked", err)
				}
				wctx, err := a.Recheck(caller, pool, keys, now, target, nil)
				if err != nil {
					t.Fatalf("recheck within the original key: %v", err)
				}
				if got, _ := auth.UserIDFrom(wctx); got != user {
					t.Errorf("user of the write = %s, want the original %s", got, user)
				}
				if got, _ := auth.APIKeyIDFrom(wctx); got != original {
					t.Errorf("key of the write = %s, want the original %s", got, original)
				}
				if got := auth.SessionIDFrom(wctx); got != "mcp-session-original" {
					t.Errorf("session of the write = %q, want the original one", got)
				}
				if g, _ := auth.KeyGrantFrom(wctx); g.Scope.Mode != apikeys.ScopeProjects || g.Level != apikeys.LevelWrite {
					t.Errorf("grant of the write = %+v, want the original key's", g)
				}
				if _, err := projects.EnsureProjectVisible(wctx, pool, external, user); !errors.Is(err, projects.ErrProjectNotVisible) {
					t.Errorf("the wider key of the continuing call reached %s: err = %v", external, err)
				}
			})
		}
	})
}

// TestAuthority_Capture — INV-30: the acceptance fixes the user, the key,
// the session and the defaults, and the record keeps them as they were.
func TestAuthority_Capture(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	ctx := context.Background()

	user, username := testsupport.SeedUser(t, pool, "user")
	_, otherName := testsupport.SeedUser(t, pool, "user")
	project, prefix := testsupport.SeedProject(t, pool, user, "authc")
	if _, err := pool.Exec(ctx, `
INSERT INTO user_notification_prefs (user_id, assign_agent_issues_to_me, review_required_default, updated_at)
VALUES ($1, true, true, now())`, user); err != nil {
		t.Fatalf("seed the personal settings: %v", err)
	}
	foreignParent := testsupport.SeedIssue(t, pool, project, user, prefix+"-1", "foreign parent", "open", 2)
	testsupport.SetAssignee(t, pool, foreignParent, otherName)
	ownParent := testsupport.SeedIssue(t, pool, project, user, prefix+"-2", "own parent", "open", 2)
	testsupport.SetAssignee(t, pool, ownParent, username)

	g := projectsGrant(project)
	key := seedKey(t, pool, user, g)
	call := callCtx(user, key, g, "mcp-session-accept")

	cases := []struct {
		name string
		in   CallInput
		want Defaults
	}{
		{"at the top of the project", CallInput{ProjectID: project, Kind: "agent_directed", AssignByDefault: true},
			Defaults{Kind: "agent_directed", AssignByDefault: true, Assignee: username, Review: true}},
		{"under the creator's own parent", CallInput{ProjectID: project, RootParentID: ownParent, Kind: "agent_directed", AssignByDefault: true},
			Defaults{Kind: "agent_directed", AssignByDefault: true, Assignee: username, Review: true}},
		{"under someone else's parent", CallInput{ProjectID: project, RootParentID: foreignParent, Kind: "agent_autonomous", AssignByDefault: true},
			Defaults{Kind: "agent_autonomous", AssignByDefault: true, Assignee: username, ForeignAncestor: true, Review: true}},
		{"without the assignee default", CallInput{ProjectID: project, Kind: "api"},
			Defaults{Kind: "api", Review: true}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tx, err := pool.Begin(ctx)
			if err != nil {
				t.Fatalf("begin: %v", err)
			}
			defer tx.Rollback(ctx) //nolint:errcheck // read-only transaction
			a, err := CaptureAuthority(call, tx, tc.in)
			if err != nil {
				t.Fatalf("capture: %v", err)
			}
			if a.UserID != user || a.APIKeyID != key || a.SessionID != "mcp-session-accept" {
				t.Errorf("identity = (%s, %s, %q), want (%s, %s, %q)",
					a.UserID, a.APIKeyID, a.SessionID, user, key, "mcp-session-accept")
			}
			if a.Defaults != tc.want {
				t.Errorf("defaults = %+v, want %+v", a.Defaults, tc.want)
			}
		})
	}

	t.Run("the record keeps the defaults after the settings change", func(t *testing.T) {
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin: %v", err)
		}
		a, err := CaptureAuthority(call, tx, CallInput{ProjectID: project, Kind: "agent_directed", AssignByDefault: true})
		if err != nil {
			t.Fatalf("capture: %v", err)
		}
		raw, err := a.DefaultsJSON()
		if err != nil {
			t.Fatalf("defaults json: %v", err)
		}
		var recordID uuid.UUID
		if err := tx.QueryRow(ctx, `
INSERT INTO imports (project_id, import_id, sha256, atomic, dup_check, call_kind, state,
                     created_by, api_key_id, actor_session_id, defaults, finished_at)
VALUES ($1, 'authority-' || left(gen_random_uuid()::text, 8), decode(repeat('ab', 32), 'hex'), 'all', 'off',
        $2, 'failed', $3, $4, $5, $6, now())
RETURNING id`, project, a.Defaults.Kind, a.UserID, a.APIKeyID, a.SessionID, raw).Scan(&recordID); err != nil {
			_ = tx.Rollback(ctx)
			t.Fatalf("insert the record: %v", err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatalf("commit: %v", err)
		}
		t.Cleanup(func() {
			_, _ = pool.Exec(context.Background(), `DELETE FROM imports WHERE id = $1`, recordID)
		})
		if _, err := pool.Exec(ctx, `
UPDATE user_notification_prefs SET assign_agent_issues_to_me = false, review_required_default = false
 WHERE user_id = $1`, user); err != nil {
			t.Fatalf("change the settings: %v", err)
		}
		got, err := LoadAuthority(ctx, pool, recordID)
		if err != nil {
			t.Fatalf("load: %v", err)
		}
		want := Authority{UserID: user, APIKeyID: key, SessionID: "mcp-session-accept",
			Defaults: Defaults{Kind: "agent_directed", AssignByDefault: true, Assignee: username, Review: true}}
		if got != want {
			t.Errorf("loaded authority = %+v, want %+v", got, want)
		}
	})

	t.Run("a call without a key fixes no identity", func(t *testing.T) {
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin: %v", err)
		}
		defer tx.Rollback(ctx) //nolint:errcheck // read-only transaction
		noKey := auth.WithSessionID(auth.WithUserID(ctx, user), "mcp-session-accept")
		if _, err := CaptureAuthority(noKey, tx, CallInput{ProjectID: project, Kind: "api"}); !errors.Is(err, ErrNoCallIdentity) {
			t.Fatalf("capture without a key: err = %v, want ErrNoCallIdentity", err)
		}
	})
}

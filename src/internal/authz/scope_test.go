package authz

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"skein-api/internal/apikeys"
	"skein-api/internal/auth"
	"skein-api/internal/testsupport"
)

// The scope names WHOSE relation a request reads, never how far it reaches:
// an admin's role on the context is not a grant (D-2), an undeclared
// context reads nobody's relation (deny by default), and only a declared
// internal context is unrestricted.
func TestFromContext(t *testing.T) {
	id := uuid.Must(uuid.NewRandom())
	tests := []struct {
		name             string
		ctx              func() context.Context
		wantUnrestricted bool
		wantCaller       uuid.UUID
	}{
		{
			name: "no principal, not declared",
			ctx:  context.Background,
		},
		{
			name:             "declared internal",
			ctx:              func() context.Context { return WithUnrestricted(context.Background()) },
			wantUnrestricted: true,
		},
		{
			name: "plain user",
			ctx: func() context.Context {
				return auth.WithUserRole(auth.WithUserID(context.Background(), id), "user")
			},
			wantCaller: id,
		},
		{
			// The admin's reach is the relation's 'admin' level; the context
			// role does not short-circuit the predicate.
			name: "admin reads its own relation",
			ctx: func() context.Context {
				return auth.WithUserRole(auth.WithUserID(context.Background(), id), "admin")
			},
			wantCaller: id,
		},
		{
			name: "external admin",
			ctx: func() context.Context {
				return auth.WithIsExternal(auth.WithUserRole(auth.WithUserID(context.Background(), id), "admin"), true)
			},
			wantCaller: id,
		},
		{
			// A marker left on a context that later acquired a user must not
			// promote that user.
			name: "principal wins over the internal marker",
			ctx: func() context.Context {
				return auth.WithUserRole(auth.WithUserID(WithUnrestricted(context.Background()), id), "user")
			},
			wantCaller: id,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := FromContext(tc.ctx())
			if s.IsUnrestricted() != tc.wantUnrestricted {
				t.Errorf("IsUnrestricted = %v, want %v", s.IsUnrestricted(), tc.wantUnrestricted)
			}
			if s.CallerID() != tc.wantCaller {
				t.Errorf("CallerID = %v, want %v", s.CallerID(), tc.wantCaller)
			}
		})
	}
}

func TestUnrestrictedAndForUser(t *testing.T) {
	if s := Unrestricted(); !s.IsUnrestricted() || s.CallerID() != uuid.Nil {
		t.Errorf("Unrestricted() = (%v, %v), want (true, nil uuid)", s.IsUnrestricted(), s.CallerID())
	}
	id := uuid.Must(uuid.NewRandom())
	if s := ForUser(id); s.IsUnrestricted() || s.CallerID() != id {
		t.Errorf("ForUser(id) = (%v, %v), want (false, %v)", s.IsUnrestricted(), s.CallerID(), id)
	}
}

// relationProbe stands in for the database behind Scope.Bind: it records
// whose relation was asked for and answers an empty set. Bind reads the
// relation only for a real caller; every other branch answers on its own.
type relationProbe struct{ asked []uuid.UUID }

func (p *relationProbe) Query(_ context.Context, _ string, args ...any) (pgx.Rows, error) {
	if len(args) == 1 {
		if id, ok := args[0].(uuid.UUID); ok {
			p.asked = append(p.asked, id)
		}
	}
	return nil, errProbeAnswered
}

var errProbeAnswered = errors.New("relation probe: answered")

// TestBind_VisibilityOfEachScope — matrix row 16 (INV-2): a scope with no
// principal sees nothing and an undeclared context is not internal work;
// every project only behind the explicit WithUnrestricted marker; a nil
// principal opens nothing; a caller — an admin included, and a caller whose
// context also carries the marker — reads its own relation and nothing
// wider.
func TestBind_VisibilityOfEachScope(t *testing.T) {
	id := uuid.Must(uuid.NewRandom())
	tests := []struct {
		name             string
		ctx              context.Context
		wantUnrestricted bool
		wantAsked        []uuid.UUID // whose relation Bind reads; nil — none
	}{
		{name: "no principal, not declared", ctx: context.Background()},
		{name: "nil principal", ctx: auth.WithUserRole(auth.WithUserID(context.Background(), uuid.Nil), "admin")},
		{name: "declared internal", ctx: WithUnrestricted(context.Background()), wantUnrestricted: true},
		{name: "plain user", ctx: auth.WithUserRole(auth.WithUserID(context.Background(), id), "user"), wantAsked: []uuid.UUID{id}},
		{name: "admin", ctx: auth.WithUserRole(auth.WithUserID(context.Background(), id), "admin"), wantAsked: []uuid.UUID{id}},
		{
			name:      "principal and marker",
			ctx:       auth.WithUserRole(auth.WithUserID(WithUnrestricted(context.Background()), id), "user"),
			wantAsked: []uuid.UUID{id},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			probe := &relationProbe{}
			unrestricted, visible, err := FromContext(tc.ctx).Bind(tc.ctx, probe)
			if unrestricted != tc.wantUnrestricted {
				t.Errorf("unrestricted = %v, want %v", unrestricted, tc.wantUnrestricted)
			}
			if !slices.Equal(probe.asked, tc.wantAsked) {
				t.Errorf("relation read for %v, want %v", probe.asked, tc.wantAsked)
			}
			if tc.wantAsked != nil {
				// The caller's answer is the relation's: here the probe's
				// refusal, never a set made up without it.
				if !errors.Is(err, errProbeAnswered) {
					t.Errorf("Bind error = %v, want the relation's answer", err)
				}
				return
			}
			if err != nil || visible == nil || len(visible) != 0 {
				t.Errorf("Bind = (%v, %v, %v), want an empty visible set and no error", unrestricted, visible, err)
			}
		})
	}
}

// TestInlineVisibleExpr_SameSetAsTheBoundOne — matrix row 37 (INV-2). The
// fragment computed inside a statement selects, among the projects of the
// tenancy fixture, exactly the set loadVisibleSet reads for the same caller
// and the same key: without a key, with a key of projects, of spaces, of
// "all", and with a key without a grant (nothing). The unrestricted scope
// selects every project, the empty scope none. Red when the limit of the key
// is not applied inside the statement.
func TestInlineVisibleExpr_SameSetAsTheBoundOne(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	f := testsupport.SeedTenancy(t, pool)
	u := f.User(t, testsupport.ActorBoth)
	var fixture []uuid.UUID
	for _, p := range f.Projects() {
		fixture = append(fixture, p.ID)
	}
	slices.SortFunc(fixture, func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) })

	selected := func(t *testing.T, s Scope) []uuid.UUID {
		t.Helper()
		args := []any{fixture}
		sql := `SELECT p.id FROM projects p WHERE p.id = ANY($1::uuid[]) AND ` +
			s.InlineVisibleExpr("p.id", &args) + ` ORDER BY p.id::text`
		rows, err := pool.Query(context.Background(), sql, args...)
		if err != nil {
			t.Fatalf("select through the fragment: %v", err)
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
		if err != nil {
			t.Fatalf("read the selection: %v", err)
		}
		return ids
	}
	// among is the part of a set that lies in the fixture, in its order.
	among := func(set []uuid.UUID) []uuid.UUID {
		out := []uuid.UUID{}
		for _, id := range fixture {
			if slices.Contains(set, id) {
				out = append(out, id)
			}
		}
		return out
	}

	keyCtx := func(g *apikeys.Grant) context.Context {
		ctx := auth.WithUserRole(auth.WithUserID(context.Background(), u.ID), u.Role)
		if g == nil {
			return ctx
		}
		ctx = auth.WithAPIKeyID(ctx, uuid.New())
		if g.Level != "" {
			ctx = auth.WithKeyGrant(ctx, *g)
		}
		return ctx
	}
	grant := func(sc apikeys.Scope) *apikeys.Grant { return &apikeys.Grant{Level: apikeys.LevelRead, Scope: sc} }
	for _, c := range []struct {
		name  string
		grant *apikeys.Grant
	}{
		{"no key", nil},
		{"key of a project", grant(apikeys.Scope{Mode: apikeys.ScopeProjects, Projects: []uuid.UUID{f.AMembers.ID}})},
		{"key of a space", grant(apikeys.Scope{Mode: apikeys.ScopeSpaces, Spaces: []uuid.UUID{f.SpaceB}})},
		{"key of all", grant(apikeys.Scope{Mode: apikeys.ScopeAll})},
		{"key without a grant", &apikeys.Grant{}},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx := keyCtx(c.grant)
			s := FromContext(ctx)
			bound, err := loadVisibleSet(ctx, pool, s.callerID, s.key)
			if err != nil {
				t.Fatalf("loadVisibleSet: %v", err)
			}
			want := among(bound)
			if c.name == "key without a grant" && len(want) != 0 {
				t.Fatalf("the bound set of a key without a grant holds %v: the reference is broken", want)
			}
			if c.name != "key without a grant" && len(want) == 0 {
				t.Fatal("the bound set holds no project of the fixture: the case compares nothing")
			}
			if got := selected(t, s); !slices.Equal(got, want) {
				t.Errorf("the fragment selects %v, the bound set is %v", got, want)
			}
		})
	}
	t.Run("unrestricted", func(t *testing.T) {
		if got := selected(t, Unrestricted()); !slices.Equal(got, fixture) {
			t.Errorf("the fragment selects %v, want every project %v", got, fixture)
		}
	})
	t.Run("empty", func(t *testing.T) {
		if got := selected(t, FromContext(context.Background())); len(got) != 0 {
			t.Errorf("the fragment selects %v, want none", got)
		}
	})
}

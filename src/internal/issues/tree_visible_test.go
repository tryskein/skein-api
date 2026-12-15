package issues_test

// tree_visible_test.go — SummariesForIDsVisible (INV-2): the rows of ids
// whose project the reader sees at the moment of the read, decided in the
// statement that reads them, never by a visible set read earlier in the
// request. The reference is written from that rule against the fixture.

import (
	"context"
	"slices"
	"testing"

	"github.com/google/uuid"

	"skein-api/internal/apikeys"
	"skein-api/internal/auth"
	"skein-api/internal/authz"
	"skein-api/internal/issues"
	"skein-api/internal/testsupport"
)

// TestSummariesForIDsVisible_RevokedAfterTheSetWasRead — matrix row 36.
// The reader is a plain member of P1 and P2, two projects of another user's
// space. The request context carries the memo of the visible set, which is
// read (P1 inside) before the membership of P1 is revoked, and still holds
// P1 after it. The visible read leaves out the issue of P1 and keeps the
// others in the order of the ids given; without the memo the outcome is
// the same; SummariesForIDs, which decides no visibility, still returns
// every row. Red when the visibility comes from the memoised set.
func TestSummariesForIDsVisible_RevokedAfterTheSetWasRead(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	owner, _ := testsupport.SeedUser(t, pool, "user")
	reader, _ := testsupport.SeedUser(t, pool, "user")
	space := testsupport.SeedSpace(t, pool, owner)
	p1, p1x := testsupport.SeedProjectInSpace(t, pool, owner, space, "tvp")
	p2, p2x := testsupport.SeedProjectInSpace(t, pool, owner, space, "tvq")
	testsupport.AddProjectMember(t, pool, p1, reader, "member")
	testsupport.AddProjectMember(t, pool, p2, reader, "member")
	a := testsupport.SeedIssue(t, pool, p2, owner, p2x+"-1", "kept first", "open", 2)
	gone := testsupport.SeedIssue(t, pool, p1, owner, p1x+"-1", "goes out of reach", "open", 2)
	b := testsupport.SeedIssue(t, pool, p2, owner, p2x+"-2", "kept second", "open", 2)
	ids := []string{b, gone, a}

	keyCtx := func(cached bool) context.Context {
		ctx := auth.WithUserRole(auth.WithUserID(context.Background(), reader), "user")
		ctx = auth.WithAPIKeyID(ctx, uuid.New())
		ctx = auth.WithKeyGrant(ctx, apikeys.Grant{Level: apikeys.LevelRead, Scope: apikeys.Scope{Mode: apikeys.ScopeAll}})
		if cached {
			ctx = authz.WithRequestCache(ctx)
		}
		return ctx
	}
	sees := func(ctx context.Context, project uuid.UUID) bool {
		t.Helper()
		_, visible, err := authz.FromContext(ctx).Bind(ctx, pool)
		if err != nil {
			t.Fatalf("Bind: %v", err)
		}
		return slices.Contains(visible, project)
	}
	inOrder := func(rows map[string]issues.IssueSummary) []string {
		out := []string{}
		for _, id := range ids {
			if _, ok := rows[id]; ok {
				out = append(out, id)
			}
		}
		return out
	}
	revoke := func() {
		t.Helper()
		if _, err := pool.Exec(context.Background(),
			`DELETE FROM project_members WHERE project_id = $1 AND user_id = $2`, p1, reader); err != nil {
			t.Fatalf("revoke the membership: %v", err)
		}
	}
	restore := func() { testsupport.AddProjectMember(t, pool, p1, reader, "member") }
	store := issues.NewStore(pool)

	t.Run("memoised set read before the revocation", func(t *testing.T) {
		ctx := keyCtx(true)
		if !sees(ctx, p1) {
			t.Fatal("before the revocation the reader's set does not hold P1: the fixture is broken")
		}
		revoke()
		defer restore()
		if !sees(ctx, p1) {
			t.Fatal("after the revocation the memo no longer holds P1: the case does not exercise a stale set")
		}
		rows, err := store.SummariesForIDsVisible(ctx, ids, reader, authz.FromContext(ctx))
		if err != nil {
			t.Fatalf("SummariesForIDsVisible: %v", err)
		}
		if got, want := inOrder(rows), []string{b, a}; !slices.Equal(got, want) {
			t.Errorf("rows = %v, want %v", got, want)
		}
	})
	t.Run("no memo", func(t *testing.T) {
		ctx := keyCtx(false)
		revoke()
		defer restore()
		rows, err := store.SummariesForIDsVisible(ctx, ids, reader, authz.FromContext(ctx))
		if err != nil {
			t.Fatalf("SummariesForIDsVisible: %v", err)
		}
		if got, want := inOrder(rows), []string{b, a}; !slices.Equal(got, want) {
			t.Errorf("rows = %v, want %v", got, want)
		}
	})
	t.Run("SummariesForIDs unchanged", func(t *testing.T) {
		ctx := keyCtx(true)
		revoke()
		defer restore()
		rows, err := store.SummariesForIDs(ctx, ids, reader)
		if err != nil {
			t.Fatalf("SummariesForIDs: %v", err)
		}
		if got := inOrder(rows); !slices.Equal(got, ids) {
			t.Errorf("rows = %v, want every id %v", got, ids)
		}
	})
}

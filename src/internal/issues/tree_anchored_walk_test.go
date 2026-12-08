package issues

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"skein-api/internal/authz"
)

// sk-966 — a tree anchored at one issue (RootID) is that issue's subtree.
//
// The defect: the anchored walk recursed across every requested type, so an
// epic with no children but with outgoing related / blocks links walked out
// into other trees and counted PATHS there; the store answered
// ErrTreeTooLarge and the Tree view showed «the epic's subtree exceeds 1000
// nodes» for an epic that has none. The contract now (IssueTree, "Anchored
// walk"): recurse across parent-child only; the other requested types give
// each hierarchy node its own outgoing links as leaf rows; the hierarchy and
// the link rows are limited separately, and the error names the part over.

// allTreeTypes is every type the Tree view's lens can switch on.
var allTreeTypes = []string{
	"parent-child", "blocks", "waits-for", "related",
	"discovered-from", "supersedes", "duplicates",
}

// anchoredTree runs the tree rooted at root for the project owner.
func anchoredTree(t *testing.T, store *Store, owner uuid.UUID, root string, maxNodes, maxDepth int) (*IssueTreeResult, error) {
	t.Helper()
	return store.IssueTree(storeFixtureCtx(), IssueTreeArgs{
		Caller:   owner,
		Scope:    authz.ForUser(owner),
		RootID:   &root,
		Types:    allTreeTypes,
		MaxNodes: maxNodes,
		MaxDepth: maxDepth,
	})
}

// anchoredRow is the part of a tree row the tests below assert.
type anchoredRow struct {
	id, parent, edge string
	depth            int
	reference        bool
	firstSeenAt      string
}

func anchoredRows(res *IssueTreeResult) []anchoredRow {
	out := make([]anchoredRow, 0, len(res.Items))
	for _, n := range res.Items {
		r := anchoredRow{id: n.Item.ID, depth: n.Depth, reference: n.IsReference}
		if n.ParentRef != nil {
			r.parent, r.edge = n.ParentRef.ID, n.ParentRef.EdgeType
		}
		if n.FirstSeenAt != nil {
			r.firstSeenAt = *n.FirstSeenAt
		}
		out = append(out, r)
	}
	return out
}

// seedIssues creates one issue per id in the project.
func seedIssues(t *testing.T, pool *pgxpool.Pool, pid, owner uuid.UUID, ids ...string) {
	t.Helper()
	for _, id := range ids {
		seedIssue(t, pool, pid, owner, id, id)
	}
}

// The case of the report: a childless root whose outgoing related and blocks
// links lead into a dense blocks DAG (22 issues, 2^21 paths from its first
// one). On the resource-capped pool of the sk-721 test, so a walk that still
// followed the links would also be stopped by temp_file_limit, not only by
// the row limit.
func TestIssueTree_Anchored_ChildlessRootWithLinksIntoLargeGraph(t *testing.T) {
	seedPool := newTestPool(t)
	owner := seedUser(t, seedPool)
	pid, prefix := seedProject(t, seedPool, owner)
	store := NewStore(newResourceCappedPool(t))

	dag := seedTransitiveBlocksDAG(t, seedPool, pid, owner, prefix+"d", 22)
	root := prefix + "-epic"
	seedIssues(t, seedPool, pid, owner, root)
	seedDep(t, seedPool, root, dag[0], "related", owner)
	seedDep(t, seedPool, root, dag[1], "blocks", owner)

	res, err := anchoredTree(t, store, owner, root, 0, 0)
	if err != nil {
		t.Fatalf("IssueTree anchored at the childless %s with links into the DAG = %v, want its own rows", root, err)
	}
	want := map[anchoredRow]bool{
		{id: root, depth: 0}: true,
		{id: dag[0], parent: root, edge: "related", depth: 1}: true,
		{id: dag[1], parent: root, edge: "blocks", depth: 1}:  true,
	}
	got := anchoredRows(res)
	if len(got) != len(want) {
		t.Fatalf("rows = %+v, want exactly the root and its two links %v", got, want)
	}
	for _, r := range got {
		if !want[r] {
			t.Errorf("unexpected row %+v; want the root and its own links only", r)
		}
	}
}

// The hierarchy and the link rows are limited apart, and the error says which
// part is over.
func TestIssueTree_Anchored_HierarchyAndLinksLimitedApart(t *testing.T) {
	pool := newTestPool(t)
	owner := seedUser(t, pool)
	store := NewStore(pool)

	// epic with `children` children; each child has `linksPerChild` blocks
	// links to issues outside the epic.
	seedEpic := func(t *testing.T, children, linksPerChild int) (string, []string) {
		t.Helper()
		pid, prefix := seedProject(t, pool, owner)
		epic := prefix + "-1"
		seedIssues(t, pool, pid, owner, epic)
		outside := make([]string, linksPerChild)
		for k := range outside {
			outside[k] = fmt.Sprintf("%s-x%d", prefix, k+1)
		}
		seedIssues(t, pool, pid, owner, outside...)
		kids := make([]string, children)
		for c := range kids {
			kids[c] = fmt.Sprintf("%s-1.%d", prefix, c+1)
			seedIssues(t, pool, pid, owner, kids[c])
			seedDep(t, pool, kids[c], epic, "parent-child", owner)
			for _, x := range outside {
				seedDep(t, pool, kids[c], x, "blocks", owner)
			}
		}
		return epic, kids
	}

	const limit = 4

	t.Run("both parts exactly at the limit are whole even when all rows exceed it", func(t *testing.T) {
		// 1 epic + 3 children = 4 hierarchy rows; 3 links from the children
		// and 1 from the epic = 4 link rows: 8 rows, each part at 4.
		epic, kids := seedEpic(t, 3, 1)
		seedDep(t, pool, epic, strings.TrimSuffix(epic, "-1")+"-x1", "blocks", owner)
		res, err := anchoredTree(t, store, owner, epic, limit, 0)
		if err != nil {
			t.Fatalf("IssueTree(%s) with MaxNodes %d = %v, want every child", epic, limit, err)
		}
		children := map[string]bool{}
		links := 0
		for _, r := range anchoredRows(res) {
			switch r.edge {
			case "parent-child":
				children[r.id] = true
			case "blocks":
				links++
			}
		}
		for _, k := range kids {
			if !children[k] {
				t.Errorf("child %s missing; rows=%+v", k, anchoredRows(res))
			}
		}
		if links != limit {
			t.Errorf("link rows = %d, want %d (one per child, one from the epic)", links, limit)
		}
		if got := len(anchoredRows(res)); got != 2*limit {
			t.Errorf("rows = %d, want %d; rows=%+v", got, 2*limit, anchoredRows(res))
		}
	})

	t.Run("link rows over the limit name the links", func(t *testing.T) {
		// 4 hierarchy rows, 3 × 2 = 6 link rows.
		epic, _ := seedEpic(t, 3, 2)
		_, err := anchoredTree(t, store, owner, epic, limit, 0)
		var tooLarge *ErrTreeTooLarge
		if !errors.As(err, &tooLarge) {
			t.Fatalf("IssueTree(%s) with 6 link rows over MaxNodes %d = %v, want ErrTreeTooLarge", epic, limit, err)
		}
		if tooLarge.Exceeded != TreeExceededLinks || tooLarge.Limit != limit {
			t.Fatalf("ErrTreeTooLarge = %+v, want {Limit:%d Exceeded:%q}", *tooLarge, limit, TreeExceededLinks)
		}
	})

	t.Run("hierarchy over the limit names the subtree", func(t *testing.T) {
		// 1 epic + 4 children = 5 hierarchy rows, and 4 × 2 = 8 link rows:
		// both parts are over, the subtree is what is reported.
		epic, _ := seedEpic(t, 4, 2)
		_, err := anchoredTree(t, store, owner, epic, limit, 0)
		var tooLarge *ErrTreeTooLarge
		if !errors.As(err, &tooLarge) {
			t.Fatalf("IssueTree(%s) with 5 hierarchy rows over MaxNodes %d = %v, want ErrTreeTooLarge", epic, limit, err)
		}
		if tooLarge.Exceeded != "" || tooLarge.Limit != limit {
			t.Fatalf("ErrTreeTooLarge = %+v, want {Limit:%d Exceeded:\"\"}", *tooLarge, limit)
		}
	})
}

// Which rows an anchored tree holds: the hierarchy keeps every node on its
// parent-child path, a link to a node of the hierarchy is a reference to it,
// a link row is a leaf, a link back up the path is a reference to the
// ancestor, and the depth ceiling holds for link rows too.
func TestIssueTree_Anchored_LinkRowsAreLeaves(t *testing.T) {
	pool := newTestPool(t)
	owner := seedUser(t, pool)
	pid, prefix := seedProject(t, pool, owner)
	store := NewStore(pool)

	// E ─ A
	//   └ B ─ B1 ─ B2
	// A blocks B1 (a link to a node of the hierarchy, one level shallower
	// than B1 itself), B1 blocks Z (outside), Z blocks Y (outside, a link of
	// a linked issue), B2 related E (back up its own path).
	e, a, b := prefix+"-1", prefix+"-1.1", prefix+"-1.2"
	b1, b2 := prefix+"-1.2.1", prefix+"-1.2.1.1"
	z, y := prefix+"-9", prefix+"-10"
	seedIssues(t, pool, pid, owner, e, a, b, b1, b2, z, y)
	seedDep(t, pool, a, e, "parent-child", owner)
	seedDep(t, pool, b, e, "parent-child", owner)
	seedDep(t, pool, b1, b, "parent-child", owner)
	seedDep(t, pool, b2, b1, "parent-child", owner)
	seedDep(t, pool, a, b1, "blocks", owner)
	seedDep(t, pool, b1, z, "blocks", owner)
	seedDep(t, pool, z, y, "blocks", owner)
	seedDep(t, pool, b2, e, "related", owner)

	t.Run("full depth", func(t *testing.T) {
		res, err := anchoredTree(t, store, owner, e, 0, 0)
		if err != nil {
			t.Fatalf("IssueTree(%s): %v", e, err)
		}
		// In the response's pre-order: a node, then its rows.
		want := []anchoredRow{
			{id: e, depth: 0},
			{id: a, parent: e, edge: "parent-child", depth: 1},
			{id: b1, parent: a, edge: "blocks", depth: 2, reference: true, firstSeenAt: b},
			{id: b, parent: e, edge: "parent-child", depth: 1},
			{id: b1, parent: b, edge: "parent-child", depth: 2},
			{id: b2, parent: b1, edge: "parent-child", depth: 3},
			// B2's own link back up its path: a reference to the root,
			// whose jump target is the root itself.
			{id: e, parent: b2, edge: "related", depth: 4, reference: true, firstSeenAt: e},
			{id: z, parent: b1, edge: "blocks", depth: 3},
		}
		got := anchoredRows(res)
		if len(got) != len(want) {
			t.Fatalf("rows =\n%+v\nwant\n%+v", got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Errorf("row %d = %+v, want %+v", i, got[i], want[i])
			}
		}
	})

	t.Run("depth ceiling", func(t *testing.T) {
		// maxDepth 2: B2 (depth 3) and Z (a link of B1 at depth 2, so at
		// depth 3) are below the ceiling; A's link to B1 is at depth 2.
		res, err := anchoredTree(t, store, owner, e, 0, 2)
		if err != nil {
			t.Fatalf("IssueTree(%s, maxDepth 2): %v", e, err)
		}
		for _, r := range anchoredRows(res) {
			if r.depth > 2 {
				t.Errorf("row %+v below the ceiling 2", r)
			}
			if r.id == z || r.id == b2 {
				t.Errorf("row %+v present, want it cut by the ceiling", r)
			}
		}
		if len(res.Items) != 5 {
			t.Errorf("rows = %+v, want 5: E, A, A→B1 reference, B, B1", anchoredRows(res))
		}
	})
}

// A link that repeats a row's path — the epic's link to its own child, or a
// second link of another type from one node to one issue — is a reference,
// never a second canonical row, and it sits above the canonical row, so the
// canonical row is the one directly above the child's own descendants (the
// frontend takes a row's parent from the rows above it).
func TestIssueTree_Anchored_LinkOnTheSamePathIsAReference(t *testing.T) {
	pool := newTestPool(t)
	owner := seedUser(t, pool)
	pid, prefix := seedProject(t, pool, owner)
	store := NewStore(pool)

	// E ─ A ─ G; E related A (its own child); E blocks X and E related X
	// (X outside the subtree).
	e, a, g, x := prefix+"-1", prefix+"-1.1", prefix+"-1.1.1", prefix+"-9"
	seedIssues(t, pool, pid, owner, e, a, g, x)
	seedDep(t, pool, a, e, "parent-child", owner)
	seedDep(t, pool, g, a, "parent-child", owner)
	seedDep(t, pool, e, a, "related", owner)
	seedDep(t, pool, e, x, "blocks", owner)
	seedDep(t, pool, e, x, "related", owner)

	res, err := anchoredTree(t, store, owner, e, 0, 0)
	if err != nil {
		t.Fatalf("IssueTree(%s): %v", e, err)
	}
	want := []anchoredRow{
		{id: e, depth: 0},
		{id: a, parent: e, edge: "related", depth: 1, reference: true, firstSeenAt: e},
		{id: a, parent: e, edge: "parent-child", depth: 1},
		{id: g, parent: a, edge: "parent-child", depth: 2},
		// blocks sorts before related, so the blocks link keeps the
		// canonical row of X.
		{id: x, parent: e, edge: "related", depth: 1, reference: true, firstSeenAt: e},
		{id: x, parent: e, edge: "blocks", depth: 1},
	}
	got := anchoredRows(res)
	if len(got) != len(want) {
		t.Fatalf("rows =\n%+v\nwant\n%+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("row %d = %+v, want %+v", i, got[i], want[i])
		}
	}
}

// The same-path rows when the repeated node is a stub. On the project route
// every node of another project is a stub, so both occurrences are
// references on the wire: neither may carry a jump target, and the
// structural occurrence (the hierarchy row, or the first link) must still be
// the last of them, directly above the stub's own descendants.
func TestIssueTree_Anchored_SamePathStubs(t *testing.T) {
	pool := newTestPool(t)
	owner := seedUser(t, pool)
	pid, prefix := seedProject(t, pool, owner)
	otherPid, otherPrefix := seedProject(t, pool, owner)
	store := NewStore(pool)

	// R (this project) ─ H ─ G (another project); R related H (its own
	// child); R blocks X and R related X (X in the other project too).
	r := prefix + "-1"
	h, g, x := otherPrefix+"-1", otherPrefix+"-1.1", otherPrefix+"-9"
	seedIssues(t, pool, pid, owner, r)
	seedIssues(t, pool, otherPid, owner, h, g, x)
	seedDep(t, pool, h, r, "parent-child", owner)
	seedDep(t, pool, g, h, "parent-child", owner)
	seedDep(t, pool, r, h, "related", owner)
	seedDep(t, pool, r, x, "blocks", owner)
	seedDep(t, pool, r, x, "related", owner)

	res, err := store.IssueTree(storeFixtureCtx(), IssueTreeArgs{
		Caller:    owner,
		Scope:     authz.ForUser(owner),
		ProjectID: &pid,
		RootID:    &r,
		Types:     allTreeTypes,
	})
	if err != nil {
		t.Fatalf("IssueTree(%s) on the project route: %v", r, err)
	}
	got := anchoredRows(res)
	if len(got) != 6 {
		t.Fatalf("rows = %+v, want 6: R; H by related, H, G; X by related, X", got)
	}
	if got[0].id != r {
		t.Fatalf("row 0 = %+v, want the root %s", got[0], r)
	}
	// Stub ids are synthetic: the shape is asserted by position.
	type shape struct {
		edge  string
		depth int
	}
	wantShape := []shape{
		{"related", 1},      // H, the link beside the child
		{"parent-child", 1}, // H, the hierarchy row — the structural one
		{"parent-child", 2}, // G under H
		{"related", 1},      // X, the second link
		{"blocks", 1},       // X, the first link by edge type
	}
	for i, w := range wantShape {
		row := got[i+1]
		if row.edge != w.edge || row.depth != w.depth {
			t.Errorf("row %d = %+v, want edge %s at depth %d", i+1, row, w.edge, w.depth)
		}
		if !row.reference || row.firstSeenAt != "" {
			t.Errorf("row %d = %+v, want a stub: a reference without firstSeenAt", i+1, row)
		}
	}
	if got[1].id != got[2].id || got[4].id != got[5].id {
		t.Errorf("rows = %+v, want rows 1–2 and 4–5 to be the same stub each", got)
	}
	if got[3].parent != got[2].id {
		t.Errorf("G's parent = %q, want the hierarchy row of H %q", got[3].parent, got[2].id)
	}
}

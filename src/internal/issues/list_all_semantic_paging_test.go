package issues

import (
	"context"
	"fmt"
	"testing"

	"skein-api/internal/authz"
)

// TestListAllIssues_SearchPagingWithSemanticRows walks every page of a
// cross-project search whose full-text layer is thin, so the semantic layer
// adds rows. The paging contract of the list: every row of the result comes
// exactly once over the walk, hasMore promises a page that has rows, and
// total is the number of rows the walk yields. Full-text hits come before
// the rows only the semantic layer found.
//
// Before sk-1087 the semantic rows were merged on the first page only, the
// cursor of a page could carry a semantic row's similarity into the next
// page's full-text query, and total counted only the full-text hits.
func TestListAllIssues_SearchPagingWithSemanticRows(t *testing.T) {
	pool := newTestPool(t)
	store := NewStore(pool)
	ctx := context.Background()
	owner := seedUser(t, pool)
	pid, prefix := seedProject(t, pool, owner)

	const word = "quokkavelvet"
	ftsIDs := map[string]bool{}
	semIDs := map[string]bool{}
	var embedded []string
	for n := 1; n <= 3; n++ {
		id := fmt.Sprintf("%s-%d", prefix, n)
		seedIssue(t, pool, pid, owner, id, word+" task "+fmt.Sprint(n))
		ftsIDs[id] = true
	}
	// One full-text hit is also a semantic hit: it must not come twice.
	embedded = append(embedded, fmt.Sprintf("%s-1", prefix))
	for n := 10; n <= 13; n++ {
		id := fmt.Sprintf("%s-%d", prefix, n)
		seedIssue(t, pool, pid, owner, id, "unrelated wording "+fmt.Sprint(n))
		semIDs[id] = true
		embedded = append(embedded, id)
	}
	if _, err := pool.Exec(ctx,
		`UPDATE issues SET embedding = $1::halfvec WHERE id = ANY($2)`, bhUnitVectorLiteral(), embedded); err != nil {
		t.Fatalf("seed embeddings: %v", err)
	}
	want := len(ftsIDs) + len(semIDs)

	for _, limit := range []int{1, 2, 3, 4, 7, 50} {
		t.Run(fmt.Sprintf("limit %d", limit), func(t *testing.T) {
			seen := map[string]int{}
			var order []string
			var cursor *string
			for page := 1; ; page++ {
				if page > want+2 {
					t.Fatalf("walk did not end after %d pages", page-1)
				}
				res, err := store.ListAllIssues(ctx, ListAllIssuesArgs{
					Scope:    authz.ForUser(owner),
					Caller:   owner,
					Q:        word,
					Limit:    limit,
					Cursor:   cursor,
					Embedder: bhEmbedder{},
				})
				if err != nil {
					t.Fatalf("page %d: %v", page, err)
				}
				if res.Total != want {
					t.Errorf("page %d: total = %d, want %d", page, res.Total, want)
				}
				if len(res.Items) == 0 && page > 1 {
					t.Fatalf("page %d is empty, but the page before it promised more", page)
				}
				for _, it := range res.Items {
					seen[it.ID]++
					order = append(order, it.ID)
				}
				if !res.HasMore {
					break
				}
				if res.NextCursor == nil {
					t.Fatalf("page %d: hasMore without a cursor", page)
				}
				cursor = res.NextCursor
			}
			if len(seen) != want {
				t.Errorf("walk yielded %d distinct rows %v, want %d", len(seen), order, want)
			}
			for id, n := range seen {
				if n != 1 {
					t.Errorf("row %s came %d times over the walk %v", id, n, order)
				}
				if !ftsIDs[id] && !semIDs[id] {
					t.Errorf("row %s is neither a full-text nor a semantic hit", id)
				}
			}
			for i, id := range order {
				if i < len(ftsIDs) && !ftsIDs[id] {
					t.Errorf("position %d is %s, want a full-text hit first: %v", i, id, order)
				}
			}
		})
	}
}

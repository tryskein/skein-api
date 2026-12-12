package issues

import (
	"context"
	"errors"
	"fmt"
	"slices"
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

// failingEmbedder is an embedder whose layer cannot be read: either it
// reports itself unavailable, or it is available and every call fails.
type failingEmbedder struct{ available bool }

func (e failingEmbedder) Available() bool { return e.available }

func (failingEmbedder) EmbedSingle(context.Context, string) ([]float32, error) {
	return nil, errors.New("embedder down")
}

// TestListAllIssues_SemanticLayerLostOnContinuedPage: a search whose
// semantic layer took part on the first page cannot be continued without
// it — the continued page is refused with ErrSemanticSearchUnavailable
// (retryable), not answered from the full-text rows alone, which would end
// the walk early and change total and hasMore. The first page of a search
// still falls back to the full-text rows when the layer cannot be read.
//
// Before the fix the continued page silently dropped the semantic tier.
func TestListAllIssues_SemanticLayerLostOnContinuedPage(t *testing.T) {
	pool := newTestPool(t)
	store := NewStore(pool)
	ctx := context.Background()
	owner := seedUser(t, pool)
	pid, prefix := seedProject(t, pool, owner)

	const word = "wombatlantern"
	ftsIDs := map[string]bool{}
	for n := 1; n <= 3; n++ {
		id := fmt.Sprintf("%s-%d", prefix, n)
		seedIssue(t, pool, pid, owner, id, word+" task "+fmt.Sprint(n))
		ftsIDs[id] = true
	}
	var embedded []string
	for n := 10; n <= 13; n++ {
		id := fmt.Sprintf("%s-%d", prefix, n)
		seedIssue(t, pool, pid, owner, id, "unrelated wording "+fmt.Sprint(n))
		embedded = append(embedded, id)
	}
	if _, err := pool.Exec(ctx,
		`UPDATE issues SET embedding = $1::halfvec WHERE id = ANY($2)`, bhUnitVectorLiteral(), embedded); err != nil {
		t.Fatalf("seed embeddings: %v", err)
	}
	list := func(cursor *string, embedder QueryEmbedder) (*ListResult, error) {
		return store.ListAllIssues(ctx, ListAllIssuesArgs{
			Scope:    authz.ForUser(owner),
			Caller:   owner,
			Q:        word,
			Limit:    2,
			Cursor:   cursor,
			Embedder: embedder,
		})
	}

	first, err := list(nil, bhEmbedder{})
	if err != nil {
		t.Fatalf("first page: %v", err)
	}
	if !first.HasMore || first.NextCursor == nil {
		t.Fatalf("first page: hasMore=%v cursor=%v, want a continued walk", first.HasMore, first.NextCursor)
	}
	if first.Total != 7 {
		t.Fatalf("first page: total = %d, want 7 (3 full-text + 4 semantic)", first.Total)
	}

	for _, tc := range []struct {
		name     string
		embedder QueryEmbedder
	}{
		{"embedder unavailable", failingEmbedder{available: false}},
		{"embedder call fails", failingEmbedder{available: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := list(first.NextCursor, tc.embedder)
			if !errors.Is(err, ErrSemanticSearchUnavailable) {
				t.Fatalf("continued page: err = %v, result = %+v; want ErrSemanticSearchUnavailable", err, res)
			}

			// The first page of the same search falls back to full-text.
			fb, err := store.ListAllIssues(ctx, ListAllIssuesArgs{
				Scope:    authz.ForUser(owner),
				Caller:   owner,
				Q:        word,
				Limit:    50,
				Embedder: tc.embedder,
			})
			if err != nil {
				t.Fatalf("first page without the semantic layer: %v", err)
			}
			if fb.Total != len(ftsIDs) || len(fb.Items) != len(ftsIDs) || fb.HasMore {
				t.Fatalf("first page without the semantic layer: total=%d items=%d hasMore=%v, want the %d full-text rows",
					fb.Total, len(fb.Items), fb.HasMore, len(ftsIDs))
			}
			for _, it := range fb.Items {
				if !ftsIDs[it.ID] {
					t.Errorf("first page without the semantic layer holds %s, not a full-text row", it.ID)
				}
			}
		})
	}
}

// TestListAllIssues_SemanticTopKTiesAreOneSet: more rows than the semantic
// top-K (listAllSemanticTopK = 20) lie at the same distance from the query.
// The tier is the first K rows of the order the list pages by — similarity
// descending, then id descending — so every page of a walk reads the same
// set and the walk yields each of its rows once, in that order.
//
// Before the fix the top-K was cut by distance alone; among tied rows the
// database chose which K, independently of the order the pages walk.
func TestListAllIssues_SemanticTopKTiesAreOneSet(t *testing.T) {
	pool := newTestPool(t)
	store := NewStore(pool)
	ctx := context.Background()
	owner := seedUser(t, pool)
	pid, prefix := seedProject(t, pool, owner)

	var embedded []string
	for n := 1; n <= 25; n++ {
		id := fmt.Sprintf("%s-%d", prefix, n)
		seedIssue(t, pool, pid, owner, id, "plain wording "+fmt.Sprint(n))
		embedded = append(embedded, id)
	}
	if _, err := pool.Exec(ctx,
		`UPDATE issues SET embedding = $1::halfvec WHERE id = ANY($2)`, bhUnitVectorLiteral(), embedded); err != nil {
		t.Fatalf("seed embeddings: %v", err)
	}
	// Ids descending as strings: <prefix>-9 … -3, -25 … -20, -2, -19 … -14.
	// The five smallest (-1, -10 … -13) are past the K-th row.
	var want []string
	for _, n := range []int{9, 8, 7, 6, 5, 4, 3, 25, 24, 23, 22, 21, 20, 2, 19, 18, 17, 16, 15, 14} {
		want = append(want, fmt.Sprintf("%s-%d", prefix, n))
	}

	for _, limit := range []int{1, 3, 7, 50} {
		t.Run(fmt.Sprintf("limit %d", limit), func(t *testing.T) {
			var got []string
			var cursor *string
			for page := 1; ; page++ {
				if page > len(want)+2 {
					t.Fatalf("walk did not end after %d pages", page-1)
				}
				res, err := store.ListAllIssues(ctx, ListAllIssuesArgs{
					Scope:    authz.ForUser(owner),
					Caller:   owner,
					Q:        "zzzunmatchedword",
					Limit:    limit,
					Cursor:   cursor,
					Embedder: bhEmbedder{},
				})
				if err != nil {
					t.Fatalf("page %d: %v", page, err)
				}
				if res.Total != len(want) {
					t.Errorf("page %d: total = %d, want %d", page, res.Total, len(want))
				}
				for _, it := range res.Items {
					got = append(got, it.ID)
				}
				if !res.HasMore {
					break
				}
				cursor = res.NextCursor
			}
			if !slices.Equal(got, want) {
				t.Errorf("walk = %v\nwant   %v", got, want)
			}
		})
	}
}

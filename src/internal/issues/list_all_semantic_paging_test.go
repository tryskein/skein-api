package issues

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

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

// halfvecLiteral is a 1024-dim vector literal with the leading values
// given and zeros after them.
func halfvecLiteral(lead ...float64) string {
	parts := make([]string, 1024)
	for i := range parts {
		parts[i] = "0"
	}
	for i, v := range lead {
		parts[i] = strconv.FormatFloat(v, 'g', -1, 64)
	}
	return "[" + strings.Join(parts, ",") + "]"
}

// wrongDimEmbedder is available and answers, but with a vector the column
// cannot be compared to: the semantic query itself fails.
type wrongDimEmbedder struct{}

func (wrongDimEmbedder) Available() bool { return true }

func (wrongDimEmbedder) EmbedSingle(context.Context, string) ([]float32, error) {
	return []float32{1, 0, 0}, nil
}

// zeroEmbedder answers a vector of zeros, whose cosine distance to any row
// is undefined.
type zeroEmbedder struct{}

func (zeroEmbedder) Available() bool { return true }

func (zeroEmbedder) EmbedSingle(context.Context, string) ([]float32, error) {
	return make([]float32, 1024), nil
}

// semanticWorld is a thin full-text match set (word matches 3 issues) and 4
// issues only the semantic layer finds.
type semanticWorld struct {
	store  *Store
	owner  uuid.UUID
	word   string
	ftsIDs map[string]bool
	semIDs map[string]bool
}

func seedSemanticWorld(t *testing.T, word string) semanticWorld {
	t.Helper()
	pool := newTestPool(t)
	ctx := context.Background()
	owner := seedUser(t, pool)
	pid, prefix := seedProject(t, pool, owner)
	w := semanticWorld{store: NewStore(pool), owner: owner, word: word,
		ftsIDs: map[string]bool{}, semIDs: map[string]bool{}}
	for n := 1; n <= 3; n++ {
		id := fmt.Sprintf("%s-%d", prefix, n)
		seedIssue(t, pool, pid, owner, id, word+" task "+fmt.Sprint(n))
		w.ftsIDs[id] = true
	}
	var embedded []string
	for n := 10; n <= 13; n++ {
		id := fmt.Sprintf("%s-%d", prefix, n)
		seedIssue(t, pool, pid, owner, id, "unrelated wording "+fmt.Sprint(n))
		w.semIDs[id] = true
		embedded = append(embedded, id)
	}
	if _, err := pool.Exec(ctx,
		`UPDATE issues SET embedding = $1::halfvec WHERE id = ANY($2)`, bhUnitVectorLiteral(), embedded); err != nil {
		t.Fatalf("seed embeddings: %v", err)
	}
	return w
}

func (w semanticWorld) list(t *testing.T, limit int, cursor *string, e QueryEmbedder) (*ListResult, error) {
	t.Helper()
	return w.store.ListAllIssues(context.Background(), ListAllIssuesArgs{
		Scope: authz.ForUser(w.owner), Caller: w.owner, Q: w.word,
		Limit: limit, Cursor: cursor, Embedder: e,
	})
}

// TestListAllIssues_FullTextWalkKeepsItsMode: a walk whose first page fell
// back to full text (the semantic layer failed) stays a full-text walk.
// Its continued pages are answered from the remaining full-text rows while
// the embedder is still failing, and do not switch to the merged list when
// it recovers: every page has the same total, and the walk yields each
// full-text row once.
//
// Before the walk mode was carried by the cursor, the continued page was
// refused while the embedder failed, and after recovery it switched to the
// merged list with another total.
func TestListAllIssues_FullTextWalkKeepsItsMode(t *testing.T) {
	w := seedSemanticWorld(t, "pangolinharbor")
	pages := []QueryEmbedder{
		failingEmbedder{available: true}, // first page: falls back
		failingEmbedder{available: true}, // still failing
		bhEmbedder{},                     // recovered
	}
	seen := map[string]int{}
	var cursor *string
	for i, e := range pages {
		res, err := w.list(t, 1, cursor, e)
		if err != nil {
			t.Fatalf("page %d: %v", i+1, err)
		}
		if res.Total != len(w.ftsIDs) {
			t.Errorf("page %d: total = %d, want the %d full-text rows", i+1, res.Total, len(w.ftsIDs))
		}
		if len(res.Items) != 1 {
			t.Fatalf("page %d: %d items, want 1", i+1, len(res.Items))
		}
		seen[res.Items[0].ID]++
		if wantMore := i < len(pages)-1; res.HasMore != wantMore {
			t.Fatalf("page %d: hasMore = %v, want %v", i+1, res.HasMore, wantMore)
		}
		cursor = res.NextCursor
	}
	for id := range w.ftsIDs {
		if seen[id] != 1 {
			t.Errorf("full-text row %s came %d times over the walk %v", id, seen[id], seen)
		}
	}
}

// TestListAllIssues_MixedWalkNeedsItsLayer: a walk whose first page
// included the semantic layer refuses a continued page that cannot read
// it, whatever the reason: no embedder on the instance answering, an
// embedder that reports itself down or fails, a semantic query that fails,
// a query vector of zeros, as float32 or only in half precision. The first
// page of the same search in each of these states is the full-text rows
// alone.
func TestListAllIssues_MixedWalkNeedsItsLayer(t *testing.T) {
	w := seedSemanticWorld(t, "ocelotmeridian")
	first, err := w.list(t, 2, nil, bhEmbedder{})
	if err != nil {
		t.Fatalf("first page: %v", err)
	}
	if first.Total != len(w.ftsIDs)+len(w.semIDs) || first.NextCursor == nil {
		t.Fatalf("first page: total=%d cursor=%v, want a mixed walk of %d rows",
			first.Total, first.NextCursor, len(w.ftsIDs)+len(w.semIDs))
	}
	for _, tc := range []struct {
		name     string
		embedder QueryEmbedder
	}{
		{"no embedder", nil},
		{"embedder unavailable", failingEmbedder{available: false}},
		{"embedder call fails", failingEmbedder{available: true}},
		{"semantic query fails", wrongDimEmbedder{}},
		{"zero query vector", zeroEmbedder{}},
		{"query vector zero in half precision", tinyEmbedder{lead: 0x1p-25}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := w.list(t, 2, first.NextCursor, tc.embedder)
			if !errors.Is(err, ErrSemanticSearchUnavailable) {
				t.Fatalf("continued page: err = %v, result = %+v; want ErrSemanticSearchUnavailable", err, res)
			}
			fb, err := w.list(t, 50, nil, tc.embedder)
			if err != nil {
				t.Fatalf("first page without the semantic layer: %v", err)
			}
			if fb.Total != len(w.ftsIDs) || len(fb.Items) != len(w.ftsIDs) || fb.HasMore {
				t.Fatalf("first page without the semantic layer: total=%d items=%d hasMore=%v, want the %d full-text rows",
					fb.Total, len(fb.Items), fb.HasMore, len(w.ftsIDs))
			}
			for _, it := range fb.Items {
				if !w.ftsIDs[it.ID] {
					t.Errorf("first page without the semantic layer holds %s, not a full-text row", it.ID)
				}
			}
		})
	}
}

// TestListAllIssues_LegacySearchCursor: a cursor written before the walk
// mode (rank key packed into t, no mode) positioned in the full-text rows
// continues as a full-text walk, whatever the embedder does now: the next
// page holds the remaining full-text rows, total counts the full-text
// matches, and a semantic layer that cannot be read does not refuse it.
//
// Before the fix such a cursor took the semantic layer whenever it was
// wanted, and with the embedder down the page was refused with
// ErrSemanticSearchUnavailable (503 at the API boundaries).
func TestListAllIssues_LegacySearchCursor(t *testing.T) {
	w := seedSemanticWorld(t, "tapirlighthouse")
	first, err := w.list(t, 2, nil, bhEmbedder{})
	if err != nil || first.NextCursor == nil {
		t.Fatalf("first page: %v, %+v", err, first)
	}
	for _, it := range first.Items {
		if !w.ftsIDs[it.ID] {
			t.Fatalf("the first page holds %s, not a full-text row", it.ID)
		}
	}
	// The legacy form of the same position: the t and i fields alone.
	raw, err := base64.RawURLEncoding.DecodeString(*first.NextCursor)
	if err != nil {
		t.Fatalf("cursor: %v", err)
	}
	var p cursorPayload
	if err := json.Unmarshal(raw, &p); err != nil {
		t.Fatalf("cursor: %v", err)
	}
	legacy := legacyCursor(p.T, p.I)

	for _, tc := range []struct {
		name     string
		embedder QueryEmbedder
	}{
		{"embedder available", bhEmbedder{}},
		{"no embedder", nil},
		{"embedder unavailable", failingEmbedder{available: false}},
		{"embedder call fails", failingEmbedder{available: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := w.list(t, 50, &legacy, tc.embedder)
			if err != nil {
				t.Fatalf("legacy cursor: %v", err)
			}
			// The first page held two of the three full-text rows.
			if len(res.Items) != 1 || !w.ftsIDs[res.Items[0].ID] || res.Total != len(w.ftsIDs) || res.HasMore {
				t.Errorf("legacy cursor: %+v (total %d, hasMore %v), want the last full-text row (total %d)",
					res.Items, res.Total, res.HasMore, len(w.ftsIDs))
			}
		})
	}
}

// TestListAllIssues_LegacySemanticCursorRefused: a cursor written before the
// walk mode that points into the semantic rows (its key a similarity rounded
// to 1e-9) cannot be continued exactly and is refused with ErrInvalidCursor;
// the client starts the walk again.
func TestListAllIssues_LegacySemanticCursorRefused(t *testing.T) {
	w := seedSemanticWorld(t, "civetlantern")
	// Four rows: the three full-text ones, then the first semantic row.
	first, err := w.list(t, len(w.ftsIDs)+1, nil, bhEmbedder{})
	if err != nil || first.NextCursor == nil {
		t.Fatalf("first page: %v, %+v", err, first)
	}
	if last := first.Items[len(first.Items)-1].ID; !w.semIDs[last] {
		t.Fatalf("the last row of the first page %s is not a semantic row", last)
	}
	raw, err := base64.RawURLEncoding.DecodeString(*first.NextCursor)
	if err != nil {
		t.Fatalf("cursor: %v", err)
	}
	var p cursorPayload
	if err := json.Unmarshal(raw, &p); err != nil {
		t.Fatalf("cursor: %v", err)
	}
	legacy := legacyCursor(p.T, p.I)
	if res, err := w.list(t, 50, &legacy, bhEmbedder{}); !errors.Is(err, ErrInvalidCursor) {
		t.Fatalf("legacy semantic cursor: err = %v, result = %+v; want ErrInvalidCursor", err, res)
	}
}

// TestListAllIssues_MixedCursorForThickMatchSetRefused: the walk mode of a
// cursor is not signed, so a client can write mixed into the cursor of a
// full-text walk. For a search whose full-text match set is not thin — where
// a first page never takes the semantic layer — such a cursor is refused with
// ErrInvalidCursor rather than paid for with an embedder call and a vector
// scan. The genuine full-text cursor of the same walk continues.
func TestListAllIssues_MixedCursorForThickMatchSetRefused(t *testing.T) {
	pool := newTestPool(t)
	store := NewStore(pool)
	owner := seedUser(t, pool)
	pid, prefix := seedProject(t, pool, owner)
	const word = "axolotlfurnace"
	for n := 1; n <= listAllFTSThinThreshold; n++ {
		seedIssue(t, pool, pid, owner, fmt.Sprintf("%s-%d", prefix, n), word+" task "+fmt.Sprint(n))
	}
	list := func(cursor *string) (*ListResult, error) {
		return store.ListAllIssues(context.Background(), ListAllIssuesArgs{
			Scope: authz.ForUser(owner), Caller: owner, Q: word, Limit: 5, Cursor: cursor, Embedder: bhEmbedder{},
		})
	}
	first, err := list(nil)
	if err != nil || first.NextCursor == nil {
		t.Fatalf("first page: %v, %+v", err, first)
	}
	if _, err := list(first.NextCursor); err != nil {
		t.Fatalf("the full-text cursor: %v", err)
	}
	raw, err := base64.RawURLEncoding.DecodeString(*first.NextCursor)
	if err != nil {
		t.Fatalf("cursor: %v", err)
	}
	var p searchCursorPayload
	if err := json.Unmarshal(raw, &p); err != nil {
		t.Fatalf("cursor: %v", err)
	}
	if p.M != searchModeFTS {
		t.Fatalf("first page walk mode %q, want %q", p.M, searchModeFTS)
	}
	p.M = searchModeMixed
	b, _ := json.Marshal(p)
	forged := base64.RawURLEncoding.EncodeToString(b)
	if res, err := list(&forged); !errors.Is(err, ErrInvalidCursor) {
		t.Fatalf("forged mixed cursor: err = %v, result = %+v; want ErrInvalidCursor", err, res)
	}
}

// tinyEmbedder answers a vector whose only non-zero value is lead, in the
// direction of the seeded unit vectors.
type tinyEmbedder struct{ lead float32 }

func (tinyEmbedder) Available() bool { return true }

func (e tinyEmbedder) EmbedSingle(context.Context, string) ([]float32, error) {
	v := make([]float32, 1024)
	v[0] = e.lead
	return v, nil
}

// TestListAllIssues_QueryVectorZeroInHalfPrecision: the distance is computed
// in half precision, whose smallest non-zero value is 2^-24; the database
// rounds to the nearest, ties to even. A query vector whose only value is
// 2^-25 is non-zero as float32 but zero there: a first page takes no
// semantic layer (the full-text rows alone). A value of 1.5 × 2^-25 rounds
// to 2^-24 and keeps its direction: the first page is the mixed walk.
func TestListAllIssues_QueryVectorZeroInHalfPrecision(t *testing.T) {
	w := seedSemanticWorld(t, "quollbeacon")
	for _, tc := range []struct {
		name  string
		lead  float32
		total int
	}{
		{"rounds to zero", 0x1p-25, len(w.ftsIDs)},
		{"rounds to the smallest non-zero", 0x1.8p-25, len(w.ftsIDs) + len(w.semIDs)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := w.list(t, 50, nil, tinyEmbedder{lead: tc.lead})
			if err != nil {
				t.Fatalf("first page: %v", err)
			}
			if res.Total != tc.total || len(res.Items) != tc.total {
				t.Errorf("first page: total=%d items=%d, want %d", res.Total, len(res.Items), tc.total)
			}
		})
	}
}

// TestListAllIssues_SemanticZeroVectorRowLeftOut: a row stored with a
// vector of zeros has no cosine distance to the query (NaN); it is not a
// semantic hit, though NaN compares above the similarity floor.
func TestListAllIssues_SemanticZeroVectorRowLeftOut(t *testing.T) {
	pool := newTestPool(t)
	store := NewStore(pool)
	ctx := context.Background()
	owner := seedUser(t, pool)
	pid, prefix := seedProject(t, pool, owner)
	hit, zero := prefix+"-1", prefix+"-2"
	seedIssue(t, pool, pid, owner, hit, "plain wording one")
	seedIssue(t, pool, pid, owner, zero, "plain wording two")
	if _, err := pool.Exec(ctx, `UPDATE issues SET embedding = $1::halfvec WHERE id = $2`, bhUnitVectorLiteral(), hit); err != nil {
		t.Fatalf("seed embedding: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE issues SET embedding = $1::halfvec WHERE id = $2`, halfvecLiteral(), zero); err != nil {
		t.Fatalf("seed zero embedding: %v", err)
	}
	res, err := store.ListAllIssues(ctx, ListAllIssuesArgs{
		Scope: authz.ForUser(owner), Caller: owner, Q: "zzzunmatchedword", Limit: 50, Embedder: bhEmbedder{},
	})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if res.Total != 1 || len(res.Items) != 1 || res.Items[0].ID != hit {
		var got []string
		for _, it := range res.Items {
			got = append(got, it.ID)
		}
		t.Errorf("semantic rows = %v (total %d), want only %s", got, res.Total, hit)
	}
}

// TestListAllIssues_SemanticTopKBoundary: 24 rows at four distances from
// the query, six at each, so the K-th row (listAllSemanticTopK = 20) lies
// inside the last group. The tier is the first K rows of the walk order —
// distance ascending, then id descending — and a walk of any page size
// yields exactly them, in that order, ending at the K-th row.
func TestListAllIssues_SemanticTopKBoundary(t *testing.T) {
	pool := newTestPool(t)
	store := NewStore(pool)
	ctx := context.Background()
	owner := seedUser(t, pool)
	pid, prefix := seedProject(t, pool, owner)

	// Rows 1–6 at [1, 0], 7–12 at [1, 0.25], 13–18 at [1, 0.5], 19–24 at
	// [1, 0.75]: the distance grows with the second value, every
	// similarity is above 0.6.
	for n := 1; n <= 24; n++ {
		id := fmt.Sprintf("%s-%d", prefix, n)
		seedIssue(t, pool, pid, owner, id, "plain wording "+fmt.Sprint(n))
		second := []float64{0, 0.25, 0.5, 0.75}[(n-1)/6]
		if _, err := pool.Exec(ctx, `UPDATE issues SET embedding = $1::halfvec WHERE id = $2`,
			halfvecLiteral(1, second), id); err != nil {
			t.Fatalf("seed embedding: %v", err)
		}
	}
	var want []string
	for _, n := range []int{6, 5, 4, 3, 2, 1, 9, 8, 7, 12, 11, 10, 18, 17, 16, 15, 14, 13, 24, 23} {
		want = append(want, fmt.Sprintf("%s-%d", prefix, n))
	}

	for _, limit := range []int{1, 3, 7, 19, 50} {
		t.Run(fmt.Sprintf("limit %d", limit), func(t *testing.T) {
			var got []string
			var cursor *string
			for page := 1; ; page++ {
				if page > len(want)+2 {
					t.Fatalf("walk did not end after %d pages", page-1)
				}
				res, err := store.ListAllIssues(ctx, ListAllIssuesArgs{
					Scope: authz.ForUser(owner), Caller: owner, Q: "zzzunmatchedword",
					Limit: limit, Cursor: cursor, Embedder: bhEmbedder{},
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

// TestListAllIssues_SearchCursorFormsAfterSemanticRow: a search cursor
// carries no sort pair, and its fields are read as before. After a
// semantic row (s: true) of a mixed walk, the cursor the walk wrote and the
// same position written as a literal payload of the form search cursors
// had before the pair existed continue with the same rows. The filters of
// the synchronisation pass reach the search path: they narrow the set, and
// the rows keep the relevance order.
func TestListAllIssues_SearchCursorFormsAfterSemanticRow(t *testing.T) {
	w := seedSemanticWorld(t, "tapirlantern")
	first, err := w.list(t, len(w.ftsIDs)+1, nil, bhEmbedder{})
	if err != nil || first.NextCursor == nil {
		t.Fatalf("first page: %v, %+v", err, first)
	}
	if last := first.Items[len(first.Items)-1].ID; !w.semIDs[last] {
		t.Fatalf("the last row of the first page %s is not a semantic row", last)
	}
	cur, err := decodeSearchCursor(*first.NextCursor)
	if err != nil || !cur.pos.semantic || cur.mode != searchModeMixed {
		t.Fatalf("the cursor of the first page: %+v, %v; want a semantic row of a mixed walk", cur, err)
	}
	k := cur.pos.key
	oldRaw, _ := json.Marshal(map[string]any{
		"t": scoreToCursorTime(cur.pos.legacyKey()), "i": cur.pos.id,
		"m": searchModeMixed, "k": k, "s": true,
	})
	old := base64.RawURLEncoding.EncodeToString(oldRaw)

	ids := func(r *ListResult) []string {
		out := make([]string, 0, len(r.Items))
		for _, it := range r.Items {
			out = append(out, it.ID)
		}
		return out
	}
	byNew, err := w.list(t, 50, first.NextCursor, bhEmbedder{})
	if err != nil {
		t.Fatalf("cursor of the walk: %v", err)
	}
	byOld, err := w.list(t, 50, &old, bhEmbedder{})
	if err != nil {
		t.Fatalf("cursor of the old form: %v", err)
	}
	if len(byNew.Items) == 0 || !slices.Equal(ids(byNew), ids(byOld)) || byNew.Total != byOld.Total {
		t.Errorf("after the semantic row: walk cursor %v (total %d), old form %v (total %d); want the same non-empty rows",
			ids(byNew), byNew.Total, ids(byOld), byOld.Total)
	}

	// The filters narrow the search; the order stays the relevance order.
	full, err := w.list(t, 50, nil, bhEmbedder{})
	if err != nil {
		t.Fatalf("whole search: %v", err)
	}
	var keep []string
	for _, id := range ids(full) {
		if w.ftsIDs[id] && len(keep) < 2 {
			keep = append(keep, id)
		}
	}
	search := func(args ListAllIssuesArgs) []string {
		t.Helper()
		args.Scope, args.Caller, args.Q, args.Limit, args.Embedder = authz.ForUser(w.owner), w.owner, w.word, 50, bhEmbedder{}
		res, err := w.store.ListAllIssues(context.Background(), args)
		if err != nil {
			t.Fatalf("search %+v: %v", args, err)
		}
		return ids(res)
	}
	if got := search(ListAllIssuesArgs{IDs: keep}); !slices.Equal(got, keep) {
		t.Errorf("search with ids %v = %v, want them in the relevance order of the whole search", keep, got)
	}
	other := uuid.New()
	if got := search(ListAllIssuesArgs{CreatedByUser: &other}); len(got) != 0 {
		t.Errorf("search by another author = %v, want none", got)
	}
	if got := search(ListAllIssuesArgs{CreatedByUser: &w.owner}); !slices.Equal(got, ids(full)) {
		t.Errorf("search by the author of every row = %v, want the whole search %v", got, ids(full))
	}
	future := full.Items[0].UpdatedAt.Add(time.Hour)
	if got := search(ListAllIssuesArgs{UpdatedSince: &future}); len(got) != 0 {
		t.Errorf("search updated since a later moment = %v, want none", got)
	}
	if got := search(ListAllIssuesArgs{CreatedBefore: &future}); !slices.Equal(got, ids(full)) {
		t.Errorf("search created before a later moment = %v, want the whole search %v", got, ids(full))
	}
}

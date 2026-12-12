package search_test

import (
	"fmt"
	"math"
	"math/rand/v2"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pgvector/pgvector-go"

	"skein-api/internal/search"
	"skein-api/internal/testsupport"
)

// TestSearchIssues_VectorFindsVisibleRowsBehindHiddenNeighbours: the vector
// retriever of the issue search ranks by the HNSW index and keeps only rows
// of the projects the caller sees. When the nearest neighbours of the query
// all belong to projects the caller does not see, the index scan must go
// on until it reaches the caller's rows (sk-674.3, pgvector
// hnsw.iterative_scan); without it the filter is applied to the first
// hnsw.ef_search candidates only, all of them are filtered out, and the
// caller's matching rows are missing from the result.
func TestSearchIssues_VectorFindsVisibleRowsBehindHiddenNeighbours(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	store := search.NewStore(pool)

	caller, _ := testsupport.SeedUser(t, pool, "user")
	callerProject, callerPrefix := testsupport.SeedProjectInSpace(t, pool, caller, testsupport.SeedSpace(t, pool, caller), "vfcall")
	stranger, _ := testsupport.SeedUser(t, pool, "user")
	hiddenProject, hiddenPrefix := testsupport.SeedProjectInSpace(t, pool, stranger, testsupport.SeedSpace(t, pool, stranger), "vfhide")

	rng := rand.New(rand.NewPCG(674, 3))
	query := make([]float32, 1024)
	query[0] = 1

	// The caller's matching rows: cosine similarity about 0.9 to the query.
	var want []string
	var nearIDs, nearVecs []string
	for n := 1; n <= 5; n++ {
		id := fmt.Sprintf("%s-%d", callerPrefix, n)
		want = append(want, id)
		nearIDs = append(nearIDs, id)
		nearVecs = append(nearVecs, noisyVector(rng, query, 0.0151))
	}
	seedEmbeddedIssues(t, pool, callerProject, caller, nearIDs, nearVecs)

	// The caller also sees many rows unrelated to the query (random
	// directions): the visibility filter keeps most of the table, so the
	// planner ranks by the HNSW index.
	var farIDs, farVecs []string
	for n := 1; n <= 3000; n++ {
		farIDs = append(farIDs, fmt.Sprintf("%s-%d", callerPrefix, 1000+n))
		farVecs = append(farVecs, noisyVector(rng, make([]float32, 1024), 1))
	}
	seedEmbeddedIssues(t, pool, callerProject, caller, farIDs, farVecs)

	// Rows the caller does not see, nearer to the query than any of the
	// caller's (similarity about 0.99), more of them than ef_search.
	var hiddenIDs, hiddenVecs []string
	for n := 1; n <= 500; n++ {
		hiddenIDs = append(hiddenIDs, fmt.Sprintf("%s-%d", hiddenPrefix, n))
		hiddenVecs = append(hiddenVecs, noisyVector(rng, query, 0.00445))
	}
	seedEmbeddedIssues(t, pool, hiddenProject, stranger, hiddenIDs, hiddenVecs)

	if _, err := pool.Exec(ctx(), `ANALYZE issues`); err != nil {
		t.Fatalf("analyze issues: %v", err)
	}

	items, err := store.SearchIssues(ctx(), search.SearchInput{
		Query:     "zzqxwvunmatchable", // full text finds nothing; only the vector retriever can
		Vec:       query,
		Embedding: pgvector.NewHalfVector(query),
		CallerID:  caller,
		Limit:     50,
	})
	if err != nil {
		t.Fatalf("SearchIssues: %v", err)
	}
	got := map[string]bool{}
	for _, it := range items {
		if it.ProjectID != nil && *it.ProjectID == hiddenProject.String() {
			t.Fatalf("result holds %s of a project the caller does not see", it.ID)
		}
		got[it.ID] = true
	}
	var missing []string
	for _, id := range want {
		if !got[id] {
			missing = append(missing, id)
		}
	}
	if len(missing) > 0 {
		t.Fatalf("the caller's nearest rows %v are missing from %d results", missing, len(items))
	}
}

// noisyVector is base plus Gaussian noise of deviation sigma on every
// dimension, as a halfvec literal.
func noisyVector(rng *rand.Rand, base []float32, sigma float64) string {
	parts := make([]string, len(base))
	for i, b := range base {
		v := float64(b) + rng.NormFloat64()*sigma
		parts[i] = strconv.FormatFloat(math.Round(v*1e5)/1e5, 'f', -1, 64)
	}
	return "[" + strings.Join(parts, ",") + "]"
}

// seedEmbeddedIssues inserts one open task per id with its embedding in
// one statement, and removes them when the test ends.
func seedEmbeddedIssues(t *testing.T, pool *pgxpool.Pool, project, creator uuid.UUID, ids, vecs []string) {
	t.Helper()
	if _, err := pool.Exec(ctx(), `
INSERT INTO issues (id, project_id, parent_id, version,
                    title, description, type, priority, status, pinned,
                    source, design, acceptance_criteria, notes,
                    created_by, created_at, updated_at, metadata, embedding)
SELECT v.id, $1, NULL, 1,
       'vector row', '', 'task', 2, 'open', false,
       'human', '', '', '',
       $2, now(), now(), '{}'::jsonb, v.vec::halfvec
  FROM unnest($3::text[], $4::text[]) AS v(id, vec)`, project, creator, ids, vecs); err != nil {
		t.Fatalf("seed embedded issues: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx(), `DELETE FROM issues WHERE id = ANY($1)`, ids)
	})
}

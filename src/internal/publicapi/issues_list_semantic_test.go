package publicapi_test

// issues_list_semantic_test.go — sk-1087. A search across projects whose
// first page included the semantic layer cannot be continued while that
// layer is down: the public listIssues answers 503 semantic_search_unavailable
// with retryable true, and the MCP skein_list answers the same code with
// retryable true, instead of a page without the rows the walk counted.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"skein-api/internal/apikeys"
	"skein-api/internal/testsupport"
)

// switchEmbedder answers the unit vector the seeded rows carry, or fails
// every call while down.
type switchEmbedder struct{ down atomic.Bool }

func (*switchEmbedder) Available() bool { return true }

func (e *switchEmbedder) EmbedSingle(context.Context, string) ([]float32, error) {
	if e.down.Load() {
		return nil, errors.New("embedder down")
	}
	v := make([]float32, 1024)
	v[0] = 1
	return v, nil
}

func TestListIssuesAcross_SemanticLayerLostOnContinuedPage(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	embedder := &switchEmbedder{}
	rg := newResourceRigWith(t, pool, rigStorage{}, embedder)
	ctx := context.Background()
	owner, _ := testsupport.SeedUser(t, pool, "")
	space, _ := seedOwnSpace(t, pool, owner)
	p, pp := seedProject(t, pool, owner, space, "sem")

	const word = "marmosetquarry"
	for n := 1; n <= 3; n++ {
		id := fmt.Sprintf("%s-%d", pp, n)
		testsupport.SeedIssue(t, pool, p, owner, id, word+" task "+fmt.Sprint(n), "open", 2)
	}
	unit := "[1" + strings.Repeat(",0", 1023) + "]"
	for n := 10; n <= 12; n++ {
		id := fmt.Sprintf("%s-%d", pp, n)
		testsupport.SeedIssue(t, pool, p, owner, id, "unrelated wording "+fmt.Sprint(n), "open", 2)
		if _, err := pool.Exec(ctx, `UPDATE issues SET embedding = $1::halfvec WHERE id = $2`, unit, id); err != nil {
			t.Fatalf("seed embedding: %v", err)
		}
	}
	key := projectsKey(t, pool, owner, apikeys.LevelRead)

	t.Run("public API", func(t *testing.T) {
		embedder.down.Store(false)
		first := rg.rest(key, http.MethodGet, "/api/v1/issues?limit=2&q="+word, nil, nil)
		if first.status != http.StatusOK {
			t.Fatalf("first page: %d %s", first.status, first.body)
		}
		cursor, _ := first.json(t)["nextCursor"].(string)
		if cursor == "" {
			t.Fatalf("first page has no nextCursor: %s", first.body)
		}
		next := "/api/v1/issues?limit=2&q=" + word + "&cursor=" + url.QueryEscape(cursor)

		embedder.down.Store(true)
		c := rg.rest(key, http.MethodGet, next, nil, nil)
		if c.status != http.StatusServiceUnavailable || c.code() != "semantic_search_unavailable" {
			t.Fatalf("continued page with the layer down: %d %s, want 503 semantic_search_unavailable", c.status, c.body)
		}
		if retryable, _ := c.json(t)["retryable"].(bool); !retryable {
			t.Errorf("continued page with the layer down: retryable is not true: %s", c.body)
		}

		embedder.down.Store(false)
		if c := rg.rest(key, http.MethodGet, next, nil, nil); c.status != http.StatusOK {
			t.Errorf("the same request with the layer back: %d %s, want 200", c.status, c.body)
		}
	})

	t.Run("MCP", func(t *testing.T) {
		embedder.down.Store(false)
		args := map[string]any{"crossProject": true, "q": word, "limit": 2}
		first := rg.tool(key, "skein_list", args)
		if first.code != "" {
			t.Fatalf("first page: %s", first.text)
		}
		cursor, _ := first.json(t)["nextCursor"].(string)
		if cursor == "" {
			t.Fatalf("first page has no nextCursor: %s", first.text)
		}
		args["cursor"] = cursor

		embedder.down.Store(true)
		a := rg.tool(key, "skein_list", args)
		if a.code != "semantic_search_unavailable" {
			t.Fatalf("continued page with the layer down: %q %s, want semantic_search_unavailable", a.code, a.text)
		}
		if retryable, _ := a.json(t)["retryable"].(bool); !retryable {
			t.Errorf("continued page with the layer down: retryable is not true: %s", a.text)
		}

		embedder.down.Store(false)
		if a := rg.tool(key, "skein_list", args); a.code != "" {
			t.Errorf("the same call with the layer back: %s", a.text)
		}
	})
}

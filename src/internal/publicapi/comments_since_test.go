package publicapi_test

// comments_since_test.go — matrix row 48 (US-3, «Edge cases»):
// listComments with since returns only the comments created strictly after
// the moment, in the thread's order and paging, with tombstones in place.
// The expected ids are written from the rule of US-3 over the thread below.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"skein-api/internal/apikeys"
	"skein-api/internal/testsupport"
)

// TestListComments_Since — matrix row 48. Red when the bound is inclusive,
// reads the edit time, drops a tombstone, or a page with the same since
// loses or repeats a comment.
func TestListComments_Since(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	rg := newResourceRig(t, pool)
	ctx := context.Background()
	owner, _ := testsupport.SeedUser(t, pool, "user")
	p, px := testsupport.SeedProject(t, pool, owner, "cms")
	issue := testsupport.SeedIssue(t, pool, p, owner, px+"-1", "comments since", "open", 2)
	key := rigKey(t, pool, owner, apikeys.Grant{Level: apikeys.LevelRead, Scope: apikeys.Scope{Mode: apikeys.ScopeAll}})

	// The moment carries a fraction of a second: the bound is the exact
	// instant, not the second it falls in.
	moment := time.Date(2024, 8, 1, 12, 0, 0, 500000000, time.UTC)
	comment := func(created time.Time) uuid.UUID {
		id := testsupport.SeedComment(t, pool, issue, owner, "comment at "+created.Format(time.RFC3339Nano))
		if _, err := pool.Exec(ctx, `UPDATE comments SET created_at = $2, updated_at = $2 WHERE id = $1`, id, created); err != nil {
			t.Fatalf("date a comment: %v", err)
		}
		return id
	}
	editedLater := comment(moment.Add(-time.Minute))
	if _, err := pool.Exec(ctx, `UPDATE comments SET edited_at = $2, updated_at = $2, body = 'edited' WHERE id = $1`,
		editedLater, moment.Add(time.Minute)); err != nil {
		t.Fatalf("edit a comment: %v", err)
	}
	atMoment := comment(moment)
	after1 := comment(moment.Add(time.Minute))
	deleted := comment(moment.Add(2 * time.Minute))
	if _, err := pool.Exec(ctx, `UPDATE comments SET deleted_at = $2 WHERE id = $1`, deleted, moment.Add(3*time.Minute)); err != nil {
		t.Fatalf("delete a comment: %v", err)
	}
	after3 := comment(moment.Add(3 * time.Minute))

	type page struct {
		Items []struct {
			ID        uuid.UUID  `json:"id"`
			Body      string     `json:"body"`
			DeletedAt *time.Time `json:"deletedAt"`
		} `json:"items"`
		NextCursor *string `json:"nextCursor"`
		HasMore    bool    `json:"hasMore"`
	}
	list := func(query url.Values) (page, restCall) {
		t.Helper()
		c := rg.rest(key, http.MethodGet, "/api/v1/issues/"+issue+"/comments?"+query.Encode(), nil, nil)
		var pg page
		if c.status == http.StatusOK {
			if err := json.Unmarshal(c.body, &pg); err != nil {
				t.Fatalf("decode: %v", err)
			}
		}
		return pg, c
	}
	ids := func(pg page) []uuid.UUID {
		out := []uuid.UUID{}
		for _, it := range pg.Items {
			out = append(out, it.ID)
		}
		return out
	}
	since := moment.Format(time.RFC3339Nano)

	t.Run("exclusive bound on the creation time", func(t *testing.T) {
		pg, c := list(url.Values{"since": {since}})
		if c.status != http.StatusOK {
			t.Fatalf("listComments: %d %.400s", c.status, c.body)
		}
		if got, want := ids(pg), []uuid.UUID{after1, deleted, after3}; !slices.Equal(got, want) {
			t.Errorf("since=%s: %v, want %v (at the moment %s and edited later %s left out)", since, got, want, atMoment, editedLater)
		}
		for _, it := range pg.Items {
			if it.ID == deleted && (it.Body != "" || it.DeletedAt == nil) {
				t.Errorf("the deleted comment is not a tombstone: body %q, deletedAt %v", it.Body, it.DeletedAt)
			}
		}
		if pg.HasMore {
			t.Error("hasMore on the whole thread")
		}
	})
	t.Run("without since", func(t *testing.T) {
		pg, c := list(url.Values{})
		if c.status != http.StatusOK {
			t.Fatalf("listComments: %d %.400s", c.status, c.body)
		}
		if got, want := ids(pg), []uuid.UUID{editedLater, atMoment, after1, deleted, after3}; !slices.Equal(got, want) {
			t.Errorf("without since: %v, want %v", got, want)
		}
	})
	t.Run("pages with the same since", func(t *testing.T) {
		var got []uuid.UUID
		q := url.Values{"since": {since}, "limit": {"1"}}
		for step := 0; step < 10; step++ {
			pg, c := list(q)
			if c.status != http.StatusOK {
				t.Fatalf("page %d: %d %.400s", step, c.status, c.body)
			}
			got = append(got, ids(pg)...)
			if !pg.HasMore {
				break
			}
			if pg.NextCursor == nil {
				t.Fatalf("page %d: hasMore without nextCursor", step)
			}
			q.Set("cursor", *pg.NextCursor)
		}
		if want := []uuid.UUID{after1, deleted, after3}; !slices.Equal(got, want) {
			t.Errorf("pages of one: %v, want %v", got, want)
		}
	})
	t.Run("since in the future", func(t *testing.T) {
		pg, c := list(url.Values{"since": {time.Now().UTC().Add(time.Hour).Format(time.RFC3339)}})
		if c.status != http.StatusOK {
			t.Fatalf("listComments: %d %.400s", c.status, c.body)
		}
		if len(pg.Items) != 0 || pg.HasMore {
			t.Errorf("since in the future: %v hasMore %v, want an empty page", ids(pg), pg.HasMore)
		}
	})
	t.Run("refusals", func(t *testing.T) {
		for _, q := range []url.Values{
			{"since": {"yesterday"}},
			{"since": {"2024-08-01"}},
			{"since": {"2024-08-01 12:00:00"}},
			{"since": {since, since}},
		} {
			_, c := list(q)
			wantProblem(t, q.Encode(), c, http.StatusBadRequest, "validation_error")
			wantField(t, q.Encode(), c, "since")
		}
	})
	t.Run("document", func(t *testing.T) {
		doc := rg.rest("", http.MethodGet, "/api/v1/openapi.json", nil, nil)
		if doc.status != http.StatusOK {
			t.Fatalf("getOpenApi: %d", doc.status)
		}
		var spec struct {
			Paths map[string]map[string]struct {
				Parameters []struct {
					Name   string `json:"name"`
					In     string `json:"in"`
					Schema struct {
						Type   string `json:"type"`
						Format string `json:"format"`
					} `json:"schema"`
				} `json:"parameters"`
			} `json:"paths"`
		}
		if err := json.Unmarshal(doc.body, &spec); err != nil {
			t.Fatalf("the document is not JSON: %v", err)
		}
		declared := false
		for _, p := range spec.Paths["/api/v1/issues/{issue}/comments"]["get"].Parameters {
			if p.Name == "since" && p.In == "query" {
				declared = true
				if p.Schema.Type != "string" || p.Schema.Format != "date-time" {
					t.Errorf("since is declared %s/%s, want string/date-time", p.Schema.Type, p.Schema.Format)
				}
			}
		}
		if !declared {
			t.Error("listComments does not declare the query parameter since")
		}
	})
}

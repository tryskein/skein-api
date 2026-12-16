package publicapi_test

// issue_counts_test.go — getIssue with include=depsCounts (US-2): the
// counters of links and children within the owner's reach narrowed by the
// key's scope, the unavailable bucket only for a hidden side in a space of
// the caller's own (INV-2), and the answer without include unchanged
// (INV-1, R-4).
//
// The expected counters are literals written from the rule of US-2 over
// the world below, never from the output of the operation.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"skein-api/internal/apikeys"
	"skein-api/internal/testsupport"
)

// countsWorld is the issue whose counters are read and the callers that
// read it.
//
//	space S (regular, owned by the owner; the reader is its participant)
//	  P — the reader is a member: the issue i, its link targets and
//	      children
//	  Q — the reader is a member: one link target and one child, outside
//	      the scope of a key of P
//	  R — the reader is not a member: one link target
//	space S2 (regular, the owner's alone)   F: one link target
//	the owner's Personal                    L: one link target
//	the external reader: a member of P only, no space of their own
type countsWorld struct {
	issue                string
	allKey, pKey, extKey string
}

func newCountsWorld(t *testing.T, pool *pgxpool.Pool) countsWorld {
	t.Helper()
	ctx := context.Background()
	owner, _ := testsupport.SeedUser(t, pool, "user")
	reader, _ := testsupport.SeedUser(t, pool, "user")
	external, _ := testsupport.SeedUser(t, pool, "user")
	if _, err := pool.Exec(ctx, `UPDATE users SET is_external = true WHERE id = $1`, external); err != nil {
		t.Fatalf("mark the external user: %v", err)
	}
	s := testsupport.SeedSpace(t, pool, owner)
	s2 := testsupport.SeedSpace(t, pool, owner)
	personal := testsupport.SeedSpaceOfKind(t, pool, owner, "personal")
	p, px := testsupport.SeedProjectInSpace(t, pool, owner, s, "icp")
	q, qx := testsupport.SeedProjectInSpace(t, pool, owner, s, "icq")
	r, rx := testsupport.SeedProjectInSpace(t, pool, owner, s, "icr")
	f, fx := testsupport.SeedProjectInSpace(t, pool, owner, s2, "icf")
	l, lx := testsupport.SeedProjectInSpace(t, pool, owner, personal, "icl")
	testsupport.AddProjectMember(t, pool, p, reader, "member")
	testsupport.AddProjectMember(t, pool, q, reader, "member")
	testsupport.AddProjectMember(t, pool, p, external, "member")

	n := 0
	in := func(project uuid.UUID, prefix, status string) string {
		n++
		return testsupport.SeedIssue(t, pool, project, owner, fmt.Sprintf("%s-%d", prefix, n), "counts "+status, status, 2)
	}
	i := in(p, px, "open")
	link := func(to string) { testsupport.SeedDep(t, pool, i, to, "blocks", owner) }
	child := func(c string) { testsupport.SeedDep(t, pool, c, i, "parent-child", owner) }
	// up/blocks: the issue's outgoing links.
	link(in(p, px, "open"))
	link(in(p, px, "closed"))
	link(in(q, qx, "in_progress"))
	link(in(r, rx, "open"))
	link(in(f, fx, "open"))
	link(in(l, lx, "open"))
	// down/parent-child: the issue's children.
	for _, status := range []string{"open", "in_progress", "deferred", "closed", "standing"} {
		child(in(p, px, status))
	}
	child(in(q, qx, "open"))

	return countsWorld{
		issue:  i,
		allKey: rigKey(t, pool, reader, apikeys.Grant{Level: apikeys.LevelRead, Scope: apikeys.Scope{Mode: apikeys.ScopeAll}}),
		pKey: rigKey(t, pool, reader, apikeys.Grant{Level: apikeys.LevelRead,
			Scope: apikeys.Scope{Mode: apikeys.ScopeProjects, Projects: []uuid.UUID{p}}}),
		extKey: rigKey(t, pool, external, apikeys.Grant{Level: apikeys.LevelRead, Scope: apikeys.Scope{Mode: apikeys.ScopeAll}}),
	}
}

// cell is one direction × type cell of depsCounts.
type cell struct {
	Open        int `json:"open"`
	InProgress  int `json:"in_progress"`
	Deferred    int `json:"deferred"`
	Closed      int `json:"closed"`
	Standing    int `json:"standing"`
	Unavailable int `json:"unavailable"`
}

type issueCounts struct {
	DepsCounts struct {
		Up   map[string]cell `json:"up"`
		Down map[string]cell `json:"down"`
	} `json:"depsCounts"`
	ChildrenCount         *int `json:"childrenCount"`
	UnclosedChildrenCount *int `json:"unclosedChildrenCount"`
}

// TestGetIssueCounts_ByCaller — matrix row 46 (US-2, INV-2). Red when the
// counters are taken without the key's scope (the key of P then sees Q's
// link and child by status), or when a hidden side outside the caller's
// own non-personal spaces lands in unavailable.
func TestGetIssueCounts_ByCaller(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	rg := newResourceRig(t, pool)
	w := newCountsWorld(t, pool)

	for _, c := range []struct {
		name              string
		key               string
		up, down          cell
		children, unclose int
	}{
		// Q's link is seen by status; R's is hidden in the reader's own
		// space — unavailable; F (another's space) and L (another's
		// Personal) are in no bucket. Children: six, one standing.
		{"key of all", w.allKey,
			cell{Open: 1, InProgress: 1, Closed: 1, Unavailable: 1},
			cell{Open: 2, InProgress: 1, Deferred: 1, Closed: 1, Standing: 1},
			5, 4},
		// Q is out of the key's scope: its link and its child are hidden
		// in the reader's own space — unavailable, and the child is not
		// counted among the children.
		{"key of P", w.pKey,
			cell{Open: 1, Closed: 1, Unavailable: 2},
			cell{Open: 1, InProgress: 1, Deferred: 1, Closed: 1, Standing: 1, Unavailable: 1},
			4, 3},
		// The external reader has no space of their own: every hidden side
		// is in no bucket.
		{"external reader", w.extKey,
			cell{Open: 1, Closed: 1},
			cell{Open: 1, InProgress: 1, Deferred: 1, Closed: 1, Standing: 1},
			4, 3},
	} {
		t.Run(c.name, func(t *testing.T) {
			a := rg.rest(c.key, http.MethodGet, "/api/v1/issues/"+w.issue+"?include=depsCounts", nil, nil)
			if a.status != http.StatusOK {
				t.Fatalf("getIssue: %d %.400s", a.status, a.body)
			}
			var got issueCounts
			if err := json.Unmarshal(a.body, &got); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if g := got.DepsCounts.Up["blocks"]; g != c.up {
				t.Errorf("up.blocks = %+v, want %+v", g, c.up)
			}
			if g := got.DepsCounts.Down["parent-child"]; g != c.down {
				t.Errorf("down.parent-child = %+v, want %+v", g, c.down)
			}
			if len(got.DepsCounts.Up) != 1 || len(got.DepsCounts.Down) != 1 {
				t.Errorf("depsCounts holds other cells: %+v", got.DepsCounts)
			}
			if got.ChildrenCount == nil || *got.ChildrenCount != c.children {
				t.Errorf("childrenCount = %v, want %d", got.ChildrenCount, c.children)
			}
			if got.UnclosedChildrenCount == nil || *got.UnclosedChildrenCount != c.unclose {
				t.Errorf("unclosedChildrenCount = %v, want %d", got.UnclosedChildrenCount, c.unclose)
			}
		})
	}
}

var counterMembers = []string{"depsCounts", "childrenCount", "unclosedChildrenCount"}

// TestGetIssueCounts_Contract — matrix row 47 (US-2, INV-1, R-4): without
// include the body carries no counter and the ETag is the version; with it
// the ETag and every other member are the same; an element with spaces
// around it is the same value (the counters are given); the projection keeps the
// counters with id; the refusals of include and of a counter in fields
// without include; the served document declares include and the counter
// schemas. Red when the projection loses the counters or id.
func TestGetIssueCounts_Contract(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	rg := newResourceRig(t, pool)
	w := newCountsWorld(t, pool)
	get := func(query string) restCall {
		return rg.rest(w.allKey, http.MethodGet, "/api/v1/issues/"+w.issue+query, nil, nil)
	}
	object := func(c restCall) map[string]json.RawMessage {
		t.Helper()
		if c.status != http.StatusOK {
			t.Fatalf("getIssue: %d %.400s", c.status, c.body)
		}
		var m map[string]json.RawMessage
		if err := json.Unmarshal(c.body, &m); err != nil {
			t.Fatalf("decode: %v", err)
		}
		return m
	}
	var version int
	if err := pool.QueryRow(context.Background(), `SELECT version FROM issues WHERE id = $1`, w.issue).Scan(&version); err != nil {
		t.Fatal(err)
	}
	wantETag := fmt.Sprintf("%q", fmt.Sprint(version))

	t.Run("without and with include", func(t *testing.T) {
		plainCall, withCall := get(""), get("?include=depsCounts")
		plain, with := object(plainCall), object(withCall)
		for _, m := range counterMembers {
			if _, ok := plain[m]; ok {
				t.Errorf("without include the body carries %s", m)
			}
			if _, ok := with[m]; !ok {
				t.Errorf("with include the body lacks %s", m)
			}
		}
		for _, c := range []restCall{plainCall, withCall} {
			if got := c.header.Get("ETag"); got != wantETag {
				t.Errorf("ETag = %s, want %s", got, wantETag)
			}
		}
		if len(with) != len(plain)+len(counterMembers) {
			t.Errorf("with include %d members, without %d: want only the three counters added", len(with), len(plain))
		}
		for name, v := range plain {
			if string(with[name]) != string(v) {
				t.Errorf("member %s differs with include: %s, without %s", name, with[name], v)
			}
		}
		for _, m := range []string{"blockers", "unavailableBlockingLinks", "isBlocked"} {
			if _, ok := plain[m]; !ok {
				t.Errorf("the issue lacks %s", m)
			}
		}
	})
	t.Run("spaces around an element", func(t *testing.T) {
		with := object(get("?include=depsCounts"))
		for _, q := range []string{"?include=%20depsCounts", "?include=depsCounts%20"} {
			got := object(get(q))
			for _, m := range counterMembers {
				if v, ok := got[m]; !ok || string(v) != string(with[m]) {
					t.Errorf("%s: %s = %s (present %v), want %s as with include=depsCounts", q, m, v, ok, with[m])
				}
			}
		}
	})
	t.Run("projection", func(t *testing.T) {
		got := object(get("?include=depsCounts&fields=depsCounts,childrenCount"))
		names := make([]string, 0, len(got))
		for k := range got {
			names = append(names, k)
		}
		slices.Sort(names)
		if want := []string{"childrenCount", "depsCounts", "id"}; !slices.Equal(names, want) {
			t.Errorf("fields=depsCounts,childrenCount: %v, want %v", names, want)
		}
	})
	t.Run("refusals", func(t *testing.T) {
		for _, q := range []string{"?include=nosuch", "?include=depsCounts,", "?include=", "?include=,depsCounts",
			"?include=depsCounts&include=depsCounts"} {
			c := get(q)
			wantProblem(t, q, c, http.StatusBadRequest, "validation_error")
			wantField(t, q, c, "include")
		}
		for _, q := range []string{"?fields=depsCounts", "?fields=childrenCount", "?fields=title,unclosedChildrenCount"} {
			wantProblem(t, q, get(q), http.StatusBadRequest, "validation_error")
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
					Name string `json:"name"`
					In   string `json:"in"`
				} `json:"parameters"`
				Responses map[string]struct {
					Content map[string]struct {
						Schema struct {
							Ref string `json:"$ref"`
						} `json:"schema"`
					} `json:"content"`
				} `json:"responses"`
			} `json:"paths"`
			Components struct {
				Schemas map[string]struct {
					Properties map[string]json.RawMessage `json:"properties"`
					Required   []string                   `json:"required"`
				} `json:"schemas"`
			} `json:"components"`
		}
		if err := json.Unmarshal(doc.body, &spec); err != nil {
			t.Fatalf("the document is not JSON: %v", err)
		}
		op, ok := spec.Paths["/api/v1/issues/{issue}"]["get"]
		if !ok {
			t.Fatal("the document has no GET /api/v1/issues/{issue}")
		}
		if !slices.ContainsFunc(op.Parameters, func(p struct {
			Name string `json:"name"`
			In   string `json:"in"`
		}) bool {
			return p.Name == "include" && p.In == "query"
		}) {
			t.Error("getIssue does not declare the query parameter include")
		}
		ref := op.Responses["200"].Content["application/json"].Schema.Ref
		const prefix = "#/components/schemas/"
		if len(ref) <= len(prefix) {
			t.Fatalf("the 200 answer of getIssue names no schema: %q", ref)
		}
		schema, ok := spec.Components.Schemas[ref[len(prefix):]]
		if !ok {
			t.Fatalf("the schema %s is not in the document", ref)
		}
		for _, m := range counterMembers {
			if _, ok := schema.Properties[m]; !ok {
				t.Errorf("the 200 schema of getIssue does not declare %s", m)
			}
			if slices.Contains(schema.Required, m) {
				t.Errorf("the 200 schema of getIssue requires %s, absent without include", m)
			}
		}
	})
}

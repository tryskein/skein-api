package publicapi_test

// issues_list_cursor_test.go — sk-1227. A cursor a search across projects
// cannot continue, though it passes the shape check of the cursor, is the
// caller's error: the public listIssues answers 400 validation_error and the
// MCP skein_list answers validation_error, not internal_error.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"testing"

	"skein-api/internal/apikeys"
	"skein-api/internal/testsupport"
)

func TestListIssuesAcross_InvalidCursor(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	rg := newResourceRigWithStorage(t, pool, rigStorage{})
	owner, _ := testsupport.SeedUser(t, pool, "")
	space, _ := seedOwnSpace(t, pool, owner)
	p, pp := seedProject(t, pool, owner, space, "cur")
	const word = "quokkaledger"
	testsupport.SeedIssue(t, pool, p, owner, pp+"-1", word+" task", "open", 2)
	key := projectsKey(t, pool, owner, apikeys.LevelRead)

	b64 := func(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }
	for _, tc := range []struct{ name, cursor string }{
		{"unknown walk mode", b64(`{"t":"1970-01-01T00:00:00.5Z","i":"a-1","m":"bogus","k":0.5}`)},
		{"position of the wrong type", b64(`{"t":"1970-01-01T00:00:00.5Z","i":"a-1","m":"fts","k":"x"}`)},
		{"semantic row in a full-text walk", b64(`{"t":"1970-01-01T00:00:00.5Z","i":"a-1","m":"fts","k":0.5,"s":true}`)},
		// similarity 0.75 − 2: a semantic row of a cursor from before the walk mode.
		{"legacy semantic cursor", b64(`{"t":"1969-12-31T23:59:58.75Z","i":"a-1"}`)},
		// sk-1243: a cursor of the list without q is not a position of a
		// search, with its sort pair or from before the pair.
		{"list cursor", b64(`{"t":"2026-12-16T10:00:00Z","i":"` + pp + `-1","sb":"updated","ob":"desc"}`)},
		{"list cursor from before the pair", b64(`{"t":"2026-12-16T10:00:00Z","i":"` + pp + `-1"}`)},
		{"list cursor at a time of the score range", b64(`{"t":"1970-01-01T00:00:00.5Z","i":"` + pp + `-1","sb":"updated","ob":"desc"}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := rg.rest(key, http.MethodGet, "/api/v1/issues?q="+word+"&cursor="+url.QueryEscape(tc.cursor), nil, nil)
			if c.status != http.StatusBadRequest || c.code() != "validation_error" {
				t.Errorf("public API: %d %s, want 400 validation_error", c.status, c.body)
			}
			a := rg.tool(key, "skein_list", map[string]any{"crossProject": true, "q": word, "cursor": tc.cursor})
			if a.code != "validation_error" {
				t.Errorf("MCP: %q %s, want validation_error", a.code, a.text)
			}
			// An author no user is answers an empty list without the walk;
			// the cursor is still refused first.
			c = rg.rest(key, http.MethodGet, "/api/v1/issues?q="+word+"&createdBy=nosuchauthor42&cursor="+url.QueryEscape(tc.cursor), nil, nil)
			if c.status != http.StatusBadRequest || c.code() != "validation_error" {
				t.Errorf("public API with an unknown author: %d %s, want 400 validation_error", c.status, c.body)
			}
		})
	}
	// Control: a well-formed search cursor with an unknown author is the
	// empty list.
	good := b64(`{"t":"1970-01-01T00:00:00.5Z","i":"a-1","m":"fts","k":0.5}`)
	c := rg.rest(key, http.MethodGet, "/api/v1/issues?q="+word+"&createdBy=nosuchauthor42&cursor="+url.QueryEscape(good), nil, nil)
	if c.status != http.StatusOK {
		t.Fatalf("a well-formed cursor with an unknown author: %d %s, want 200", c.status, c.body)
	}
	if items, _ := c.json(t)["items"].([]any); len(items) != 0 {
		t.Errorf("a well-formed cursor with an unknown author: %v, want no item", items)
	}
}

// TestListIssuesAcross_MixedCursorOfAFullMatchSet: a search cursor naming a
// mixed walk passes the check of the request (an unknown author answers the
// empty list), but the walk refuses it when 20 or more issues match by full
// text; that refusal of the store is 400 validation_error, not 500.
func TestListIssuesAcross_MixedCursorOfAFullMatchSet(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	rg := newResourceRigWithStorage(t, pool, rigStorage{})
	owner, _ := testsupport.SeedUser(t, pool, "")
	space, _ := seedOwnSpace(t, pool, owner)
	p, pp := seedProject(t, pool, owner, space, "curm")
	const word = "wombatledger"
	for n := 1; n <= 20; n++ {
		testsupport.SeedIssue(t, pool, p, owner, fmt.Sprintf("%s-%d", pp, n), word+" task", "open", 2)
	}
	key := projectsKey(t, pool, owner, apikeys.LevelRead)
	mixed := url.QueryEscape(base64.RawURLEncoding.EncodeToString(
		[]byte(`{"t":"1970-01-01T00:00:00.5Z","i":"` + pp + `-20","m":"mixed","k":0.5}`)))

	c := rg.rest(key, http.MethodGet, "/api/v1/issues?q="+word+"&createdBy=nosuchauthor42&cursor="+mixed, nil, nil)
	if c.status != http.StatusOK {
		t.Fatalf("the mixed cursor with an unknown author: %d %s, want 200 (the request accepts the cursor)", c.status, c.body)
	}
	c = rg.rest(key, http.MethodGet, "/api/v1/issues?q="+word+"&cursor="+mixed, nil, nil)
	if c.status != http.StatusBadRequest || c.code() != "validation_error" {
		t.Errorf("the mixed cursor for 20 full-text matches: %d %s, want 400 validation_error", c.status, c.body)
	}
}

// TestListIssues_CursorWithoutTime: a list cursor without its time — t
// missing or null — is malformed on every path that reads it, not a
// position at the zero time that answers an empty page. The MCP refusal
// names the field in both modes of skein_list.
func TestListIssues_CursorWithoutTime(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	rg := newResourceRigWithStorage(t, pool, rigStorage{})
	owner, _ := testsupport.SeedUser(t, pool, "")
	space, _ := seedOwnSpace(t, pool, owner)
	p, pp := seedProject(t, pool, owner, space, "curt")
	testsupport.SeedIssue(t, pool, p, owner, pp+"-1", "numbatcursor task", "open", 2)
	key := projectsKey(t, pool, owner, apikeys.LevelRead)

	b64 := func(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }
	field := func(t *testing.T, a toolAnswer) any {
		t.Helper()
		var m map[string]any
		if err := json.Unmarshal([]byte(a.text), &m); err != nil {
			t.Fatalf("MCP refusal is not JSON: %v (%s)", err, a.text)
		}
		return m["field"]
	}
	for _, tc := range []struct{ name, cursor string }{
		{"time missing", b64(`{"i":"` + pp + `-1"}`)},
		{"time null", b64(`{"t":null,"i":"` + pp + `-1"}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, path := range []string{
				"/api/v1/issues?cursor=" + url.QueryEscape(tc.cursor),
				"/api/v1/issues?project=" + p.String() + "&cursor=" + url.QueryEscape(tc.cursor),
			} {
				c := rg.rest(key, http.MethodGet, path, nil, nil)
				if c.status != http.StatusBadRequest || c.code() != "validation_error" {
					t.Errorf("public API %s: %d %s, want 400 validation_error", path, c.status, c.body)
				}
			}
			for _, args := range []map[string]any{
				{"crossProject": true, "cursor": tc.cursor},
				{"project": p.String(), "cursor": tc.cursor},
			} {
				a := rg.tool(key, "skein_list", args)
				if a.code != "validation_error" || field(t, a) != "cursor" {
					t.Errorf("MCP %v: %q %s, want validation_error with field cursor", args, a.code, a.text)
				}
			}
		})
	}
}

// TestListIssues_CursorBeforeTheEpoch: a list walk pages on past an issue
// changed before 1970. The cursor it hands out holds that time; read as a
// search cursor, whose legacy key is a time since the epoch, it would point
// into the semantic rows and be refused. Without q the cursor is read as a
// list cursor only, in both modes, so the next page is 200 with the next
// issue. Red when the list walk applies the reading of a search cursor.
func TestListIssues_CursorBeforeTheEpoch(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	rg := newResourceRigWithStorage(t, pool, rigStorage{})
	owner, _ := testsupport.SeedUser(t, pool, "")
	space, _ := seedOwnSpace(t, pool, owner)
	p, pp := seedProject(t, pool, owner, space, "epo")
	for i, at := range []string{"1969-06-01T00:00:00Z", "1969-03-01T00:00:00Z"} {
		id := fmt.Sprintf("%s-%d", pp, i+1)
		testsupport.SeedIssue(t, pool, p, owner, id, "an issue of the sixties", "open", 2)
		if _, err := pool.Exec(context.Background(), `UPDATE issues SET updated_at = $2 WHERE id = $1`, id, at); err != nil {
			t.Fatalf("date %s: %v", id, err)
		}
	}
	key := projectsKey(t, pool, owner, apikeys.LevelRead)

	page := func(t *testing.T, path string) ([]string, string) {
		t.Helper()
		c := rg.rest(key, http.MethodGet, path, nil, nil)
		if c.status != http.StatusOK {
			t.Fatalf("%s: %d %s, want 200", path, c.status, c.body)
		}
		var body struct {
			Items []struct {
				ID string `json:"id"`
			} `json:"items"`
			NextCursor string `json:"nextCursor"`
		}
		if err := json.Unmarshal([]byte(c.body), &body); err != nil {
			t.Fatalf("%s: %v (%s)", path, err, c.body)
		}
		var ids []string
		for _, it := range body.Items {
			ids = append(ids, it.ID)
		}
		return ids, body.NextCursor
	}
	for _, base := range []string{"/api/v1/issues?limit=1", "/api/v1/issues?limit=1&project=" + p.String()} {
		first, next := page(t, base)
		if len(first) != 1 || first[0] != pp+"-1" || next == "" {
			t.Fatalf("%s: %v next %q, want %s-1 and a cursor", base, first, next, pp)
		}
		second, _ := page(t, base+"&cursor="+url.QueryEscape(next))
		if len(second) != 1 || second[0] != pp+"-2" {
			t.Errorf("%s, second page: %v, want %s-2", base, second, pp)
		}
	}
}

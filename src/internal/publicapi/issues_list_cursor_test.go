package publicapi_test

// issues_list_cursor_test.go — sk-1227. A cursor a search across projects
// cannot continue, though it passes the shape check of the cursor, is the
// caller's error: the public listIssues answers 400 validation_error and the
// MCP skein_list answers validation_error, not internal_error.

import (
	"encoding/base64"
	"net/http"
	"net/url"
	"testing"
	"time"

	"skein-api/internal/apikeys"
	"skein-api/internal/issues"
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
		{"legacy semantic cursor", issues.EncodeCursor(time.Unix(0, -1_250_000_000).UTC(), "a-1")},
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
		})
	}
}

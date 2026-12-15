package publicapi_test

// people_test.go — listPeople (row 99): the active people the caller sees
// by the people visibility rule (authz/people.go#PersonVisibleExpr), each
// without email or role; a person outside the rule is absent for any q,
// their exact username included; the search of the web UI directory —
// shorter than 3 characters by prefix, username matches first; from 3 by
// substring, exact username, username prefix, name prefix, other matches;
// by username inside each group, case-insensitive; without q by username;
// q of 128 characters after trimming is served, of 129 refused with field
// q, counted in characters; limit 0 and 101 refused; without limit, more
// than 50 people give exactly 50 and hasMore; the key's scope does not
// narrow the people; fields projects the items; the statements do not
// grow with the people.

import (
	"context"
	"encoding/json"
	"maps"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"skein-api/internal/apikeys"
	"skein-api/internal/testsupport"
)

// peopleLetters are the letters of the random parts of the test names: none
// of them is a hex digit, t or s, so no term occurs in a username or name
// testsupport generates ("ts" and hex).
const peopleLetters = "ghjkmnpqrvwxyz"

// peopleTag returns a random lowercase term of n peopleLetters.
func peopleTag(n int) string {
	b := make([]byte, n)
	for i := range b {
		b[i] = peopleLetters[rand.IntN(len(peopleLetters))]
	}
	return string(b)
}

// peopleWorld is a viewer in a space of their own, with a project there, and
// the people the test puts into that space.
type peopleWorld struct {
	t       *testing.T
	pool    *pgxpool.Pool
	viewer  uuid.UUID
	vName   string
	space   uuid.UUID
	project uuid.UUID
	key     string
}

func newPeopleWorld(t *testing.T, pool *pgxpool.Pool) *peopleWorld {
	t.Helper()
	w := &peopleWorld{t: t, pool: pool}
	w.viewer, w.vName = testsupport.SeedUser(t, pool, "user")
	w.space = testsupport.SeedSpace(t, pool, w.viewer)
	w.project, _ = testsupport.SeedProjectInSpace(t, pool, w.viewer, w.space, "ppl")
	w.key = projectsKey(t, pool, w.viewer, apikeys.LevelRead)
	return w
}

// person seeds a user named username / name; in the viewer's space when
// visible, in a space of their own otherwise.
func (w *peopleWorld) person(username, name string, visible bool) uuid.UUID {
	w.t.Helper()
	id, _ := testsupport.SeedUser(w.t, w.pool, "user")
	if _, err := w.pool.Exec(context.Background(), `UPDATE users SET username = $2, name = $3 WHERE id = $1`, id, username, name); err != nil {
		w.t.Fatalf("name a person: %v", err)
	}
	if visible {
		testsupport.AddSpaceMember(w.t, w.pool, w.space, id)
	} else {
		testsupport.SeedSpace(w.t, w.pool, id)
	}
	return id
}

// crowd puts n people into the viewer's space.
func (w *peopleWorld) crowd(n int) {
	w.t.Helper()
	for range n {
		id, _ := testsupport.SeedUser(w.t, w.pool, "user")
		testsupport.AddSpaceMember(w.t, w.pool, w.space, id)
	}
}

// personItem is one item of listPeople.
type personItem struct {
	ID       uuid.UUID `json:"id"`
	Username string    `json:"username"`
	Name     string    `json:"name"`
}

// peoplePage reads a 200 answer of listPeople: its items and hasMore, after
// checking that the envelope is exactly {items, hasMore} and that no item
// carries an email or a role.
func peoplePage(t *testing.T, c restCall) ([]personItem, bool) {
	t.Helper()
	if c.status != http.StatusOK {
		t.Fatalf("people: %d %.400s, want 200", c.status, c.body)
	}
	var raw struct {
		Items []map[string]json.RawMessage `json:"items"`
	}
	var env map[string]json.RawMessage
	if err := json.Unmarshal(c.body, &env); err != nil || json.Unmarshal(c.body, &raw) != nil {
		t.Fatalf("not a list of people: %s", c.body)
	}
	if got := slices.Sorted(maps.Keys(env)); !slices.Equal(got, []string{"hasMore", "items"}) {
		t.Fatalf("envelope members %v, want [hasMore items]", got)
	}
	for _, it := range raw.Items {
		for k := range it {
			if !slices.Contains([]string{"id", "username", "name", "departed", "deleted", "pseudonym"}, k) {
				t.Errorf("a person carries %q: %s", k, c.body)
			}
		}
	}
	var page struct {
		Items   []personItem `json:"items"`
		HasMore bool         `json:"hasMore"`
	}
	if err := json.Unmarshal(c.body, &page); err != nil {
		t.Fatalf("not a list of people: %s", c.body)
	}
	return page.Items, page.HasMore
}

// usernames are the usernames of items, in order.
func usernames(items []personItem) []string {
	out := make([]string, 0, len(items))
	for _, it := range items {
		out = append(out, it.Username)
	}
	return out
}

// people asks listPeople with query (already encoded, may be empty).
func (w *peopleWorld) people(rg *resourceRig, key, query string) restCall {
	path := "/api/v1/people"
	if query != "" {
		path += "?" + query
	}
	return rg.rest(key, http.MethodGet, path, nil, nil)
}

// TestListPeople_SearchOrder — row 99: the visible active people only, in
// the order of the web UI directory, for a long term, a short term and no
// term, case-insensitively; a hidden person is absent even for their exact
// username, a deactivated one is absent.
func TestListPeople_SearchOrder(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	rg := newResourceRig(t, pool)
	w := newPeopleWorld(t, pool)
	// The first letters are fixed, only the suffixes are random (unique
	// usernames): the term starts with g, which starts no other username
	// (a, b, c, d, w and the viewer's t) and no name (E, P, D, O, N), so
	// the short term term[:2] matches exactly the people meant to match.
	// The people the ranking puts after the username matches (c, d: name
	// prefix; aa, b: other matches) sort before g by username, so a lost
	// ranking reorders the answer.
	term, other := "g"+peopleTag(5), "h"+peopleTag(5)

	w.person(term, "Exact", true)
	w.person(term+"b", "Prefix B", true)
	w.person(term+"a", "Prefix A", true)
	w.person("d"+other, strings.ToUpper(term[:1])+term[1:]+" Doe", true)
	w.person("c"+other, strings.ToUpper(term)+"x", true)
	w.person("aa"+term, "Other", true)
	w.person("b"+other, "Dr "+term, true)
	w.person("w"+other, "Nobody", true)
	w.person(term+"h", "Hidden", false)
	off := w.person(term+"off", "Deactivated", true)
	if _, err := pool.Exec(context.Background(), `UPDATE users SET deactivated_at = now() WHERE id = $1`, off); err != nil {
		t.Fatalf("deactivate: %v", err)
	}

	long := []string{term, term + "a", term + "b", "c" + other, "d" + other, "aa" + term, "b" + other}
	short := []string{term, term + "a", term + "b", "c" + other, "d" + other}
	all := []string{term, term + "a", term + "b", "c" + other, "d" + other, w.vName, "w" + other, "aa" + term, "b" + other}
	slices.Sort(all)

	for _, c := range []struct {
		name, q string
		want    []string
	}{
		{"a term of 3 characters and more", term, long},
		{"the same term in upper case", strings.ToUpper(term), long},
		{"a term shorter than 3 characters", term[:2], short},
		{"no term", "", all},
		{"the exact username of a hidden person", term + "h", []string{}},
		{"the exact username of a deactivated person", term + "off", []string{}},
	} {
		t.Run(c.name, func(t *testing.T) {
			query := "limit=100"
			if c.q != "" {
				query += "&q=" + url.QueryEscape(c.q)
			}
			items, more := peoplePage(t, w.people(rg, w.key, query))
			if got := usernames(items); !slices.Equal(got, c.want) || more {
				t.Errorf("q=%q: %v (hasMore %v), want %v", c.q, got, more, c.want)
			}
		})
	}
}

// TestListPeople_Limits — row 99: q of 128 characters is served and of 129
// refused with field q; limit 0 and 101 refused; without limit, 51 and more
// people give exactly 50 and hasMore.
func TestListPeople_Limits(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	rg := newResourceRig(t, pool)
	w := newPeopleWorld(t, pool)
	w.crowd(52)

	// The bound counts characters, not bytes, after trimming the
	// surrounding whitespace (the rule of the web UI directory): "ж" is two
	// bytes in UTF-8.
	for _, c := range []struct {
		name, q string
		ok      bool
	}{
		{"128 ASCII characters", strings.Repeat("g", 128), true},
		{"129 ASCII characters", strings.Repeat("g", 129), false},
		{"128 two-byte characters", strings.Repeat("ж", 128), true},
		{"128 two-byte characters and a surrounding space", " " + strings.Repeat("ж", 128), true},
		{"129 two-byte characters", strings.Repeat("ж", 129), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			a := w.people(rg, w.key, "q="+url.QueryEscape(c.q))
			if c.ok {
				if a.status != http.StatusOK {
					t.Errorf("%d %s, want 200", a.status, a.body)
				}
				return
			}
			wantProblem(t, c.name, a, http.StatusBadRequest, "validation_error")
			if a.status == http.StatusBadRequest {
				if field := a.json(t)["field"]; field != "q" {
					t.Errorf("field %v, want q", field)
				}
			}
		})
	}
	for _, q := range []string{"limit=0", "limit=101"} {
		wantProblem(t, q, w.people(rg, w.key, q), http.StatusBadRequest, "validation_error")
	}
	items, more := peoplePage(t, w.people(rg, w.key, ""))
	if len(items) != 50 || !more {
		t.Errorf("without limit: %d people, hasMore %v; want 50 and true", len(items), more)
	}
}

// TestListPeople_ScopeAndFields — row 99: a key bound to one project lists
// the same people as a key of all projects; fields projects the items.
func TestListPeople_ScopeAndFields(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	rg := newResourceRig(t, pool)
	w := newPeopleWorld(t, pool)
	w.crowd(3)
	// A person of the space who is in no project at all.
	w.person("q"+peopleTag(8), "Outside", true)
	scoped := projectsKey(t, pool, w.viewer, apikeys.LevelRead, w.project)

	all, _ := peoplePage(t, w.people(rg, w.key, "limit=100"))
	narrow, _ := peoplePage(t, w.people(rg, scoped, "limit=100"))
	if !slices.Equal(usernames(all), usernames(narrow)) || len(all) != 5 {
		t.Errorf("the scoped key lists %v, the key of all %v; want the same five", usernames(narrow), usernames(all))
	}

	c := w.people(rg, w.key, "limit=100&fields=username")
	var raw struct {
		Items []map[string]json.RawMessage `json:"items"`
	}
	if c.status != http.StatusOK || json.Unmarshal(c.body, &raw) != nil || len(raw.Items) != 5 {
		t.Fatalf("fields=username: %d %s", c.status, c.body)
	}
	for _, it := range raw.Items {
		if got := slices.Sorted(maps.Keys(it)); !slices.Equal(got, []string{"id", "username"}) {
			t.Errorf("item members %v, want [id username] (fields keeps id)", got)
		}
	}
}

// TestListPeople_StatementsDoNotGrow — row 99: one request runs the same
// number of SQL statements at 5 and at 60 visible people.
func TestListPeople_StatementsDoNotGrow(t *testing.T) {
	dsn := os.Getenv(testsupport.TestDatabaseURL)
	if dsn == "" {
		t.Skipf("set %s to run DB-backed tests", testsupport.TestDatabaseURL)
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse config: %v", err)
	}
	counter := &statementCounter{}
	cfg.ConnConfig.Tracer = counter
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(pool.Close)
	rg := newResourceRig(t, pool)
	inner := rg.restH
	rg.restH = http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		inner.ServeHTTP(rw, r.WithContext(context.WithValue(r.Context(), countedRequest{}, true)))
	})
	count := func(n int) int {
		w := newPeopleWorld(t, pool)
		w.crowd(n - 1) // the viewer is the n-th
		counter.mu.Lock()
		counter.n = 0
		counter.mu.Unlock()
		items, _ := peoplePage(t, w.people(rg, w.key, "limit=100"))
		if len(items) != n {
			t.Fatalf("%d people, want %d", len(items), n)
		}
		counter.mu.Lock()
		defer counter.mu.Unlock()
		return counter.n
	}
	five := count(5)
	if five == 0 {
		t.Fatal("no statement counted: the tracer does not see the request")
	}
	if sixty := count(60); sixty != five {
		t.Errorf("statements: %d at 5 people, %d at 60", five, sixty)
	}
}

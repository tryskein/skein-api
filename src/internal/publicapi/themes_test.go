package publicapi_test

// themes_test.go — the caller's themes over REST (forkTheme,
// updateThemeVariables, previewThemeVariables, describeThemes,
// getThemeGuide, clearInspectSelections) on the functions of the themes
// domain the MCP tool skein_theme runs on.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/mark3labs/mcp-go/server"

	"skein-api/internal/apikeys"
	"skein-api/internal/auth"
	"skein-api/internal/idempotency"
	"skein-api/internal/imports"
	"skein-api/internal/issues"
	mcppkg "skein-api/internal/mcp"
	"skein-api/internal/mcp/tools"
	"skein-api/internal/publicapi"
	"skein-api/internal/testsupport"
	"skein-api/internal/themes"
)

// busPublisher records the live updates as themes.RecordingPublisher does,
// and fails every publication with err while err is set: a bus that is
// down, or not configured (themes.ErrNATSDisabled). attempts counts the
// publications asked, failed ones included.
type busPublisher struct {
	*themes.RecordingPublisher
	mu       sync.Mutex
	err      error
	attempts int
}

func (p *busPublisher) failWith(err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.err = err
}

func (p *busPublisher) attempt() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.attempts++
	return p.err
}

func (p *busPublisher) asked() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.attempts
}

func (p *busPublisher) PublishThemePreview(ctx context.Context, u uuid.UUID, v map[string]string) error {
	if err := p.attempt(); err != nil {
		return err
	}
	return p.RecordingPublisher.PublishThemePreview(ctx, u, v)
}

func (p *busPublisher) PublishThemeUpdated(ctx context.Context, a, id uuid.UUID, v map[string]string) error {
	if err := p.attempt(); err != nil {
		return err
	}
	return p.RecordingPublisher.PublishThemeUpdated(ctx, a, id, v)
}

func (p *busPublisher) PublishThemeUserPrefUpdated(ctx context.Context, u uuid.UUID) error {
	if err := p.attempt(); err != nil {
		return err
	}
	return p.RecordingPublisher.PublishThemeUserPrefUpdated(ctx, u)
}

// records is a copy of the publications recorded so far.
func (p *busPublisher) records() []themes.PublishedRecord {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]themes.PublishedRecord(nil), p.Records...)
}

// themeRig is both channels of the themes over one store, publisher and
// inspector cache, with an owner, another user and a write key of the
// owner.
type themeRig struct {
	*resourceRig
	store *themes.Store
	pub   *busPublisher
	cache *themes.InspectCache
	owner uuid.UUID
	other uuid.UUID
	key   string
}

// newThemeRig builds the rig over pool; limits are those of the inspector
// cache.
func newThemeRig(t *testing.T, pool *pgxpool.Pool, limits themes.InspectLimits) *themeRig {
	t.Helper()
	store := themes.NewStore(pool)
	pub := &busPublisher{RecordingPublisher: themes.NewRecordingPublisher()}
	cache := themes.NewInspectCache(limits)
	doc, err := publicapi.NewOpenAPIDocument("")
	if err != nil {
		t.Fatalf("NewOpenAPIDocument: %v", err)
	}
	rest := publicapi.NewRouter(publicapi.RouterOptions{OperationTimeout: 30 * time.Second, Chain: rigChain(pool),
		ImportReadLimit: imports.MultipartReadLimit, ReadTimeout: publicapi.ReadTimeout,
		Versions:    publicapi.IssueVersions{Pool: pool, Issues: issues.NewStore(pool)},
		Idempotency: idempotency.NewMiddleware(pool, 30*time.Second)},
		publicapi.ProductRoutes(publicapi.Deps{Doc: doc, Pool: pool, Outcomes: idempotency.Hooks{},
			Themes: store, ThemePublisher: pub, InspectCache: cache}))
	mcpHandler, _ := mcppkg.Setup(pool, 0, func(s *server.MCPServer) {
		tools.RegisterTheme(s, store, pub, cache)
	})
	owner, _ := testsupport.SeedUser(t, pool, "user")
	other, _ := testsupport.SeedUser(t, pool, "user")
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = pool.Exec(ctx, `UPDATE users SET custom_theme_id = NULL WHERE id = ANY($1)`, []uuid.UUID{owner, other})
		_, _ = pool.Exec(ctx, `DELETE FROM themes WHERE author_id = ANY($1)`, []uuid.UUID{owner, other})
	})
	return &themeRig{
		resourceRig: &resourceRig{t: t, pool: pool, restH: rest,
			mcpH: auth.RequireMCPKey(pool, auth.MinBcryptCost, "")(mcpHandler), sessions: map[string]string{}},
		store: store, pub: pub, cache: cache, owner: owner, other: other,
		key: rigKey(t, pool, owner, apikeys.Grant{Level: apikeys.LevelWrite, Scope: apikeys.Scope{Mode: apikeys.ScopeAll}}),
	}
}

// themeRoles are the first n roles of the current dictionary.
func themeRoles(n int) []string {
	var out []string
	for _, sec := range themes.TokenSchema {
		for _, tok := range sec.Tokens {
			if len(out) == n {
				return out
			}
			out = append(out, tok.Key)
		}
	}
	return out
}

// theme creates a theme of user.
func (tr *themeRig) theme(user uuid.UUID, name, base string, vars map[string]string) *themes.ThemeDTO {
	tr.t.Helper()
	dto, err := tr.store.CreateTheme(context.Background(), themes.CreateThemeInput{Name: name, Base: base, Variables: vars, CreatedBy: user})
	if err != nil {
		tr.t.Fatalf("create theme %s: %v", name, err)
	}
	return dto
}

// themeChoice is the theme choice of a user row.
type themeChoice struct {
	mode, builtin string
	custom        *uuid.UUID
}

func (tr *themeRig) choice(user uuid.UUID) themeChoice {
	tr.t.Helper()
	var c themeChoice
	if err := tr.pool.QueryRow(context.Background(),
		`SELECT theme_mode, builtin_theme, custom_theme_id FROM users WHERE id = $1`, user).Scan(&c.mode, &c.builtin, &c.custom); err != nil {
		tr.t.Fatalf("read the theme choice: %v", err)
	}
	return c
}

func (tr *themeRig) setChoice(user uuid.UUID, mode, builtin string, custom *uuid.UUID) {
	tr.t.Helper()
	if _, err := tr.pool.Exec(context.Background(),
		`UPDATE users SET theme_mode = $2, builtin_theme = $3, custom_theme_id = $4 WHERE id = $1`, user, mode, builtin, custom); err != nil {
		tr.t.Fatalf("set the theme choice: %v", err)
	}
}

func (tr *themeRig) themeCount(user uuid.UUID) int {
	tr.t.Helper()
	var n int
	if err := tr.pool.QueryRow(context.Background(), `SELECT count(*) FROM themes WHERE author_id = $1`, user).Scan(&n); err != nil {
		tr.t.Fatalf("count themes: %v", err)
	}
	return n
}

func (tr *themeRig) variables(id uuid.UUID) map[string]string {
	tr.t.Helper()
	dto, err := tr.store.GetTheme(context.Background(), id, tr.owner)
	if err != nil {
		tr.t.Fatalf("read theme %s: %v", id, err)
	}
	return dto.Variables
}

// fork posts forkTheme with body and headers.
func (tr *themeRig) fork(body any, header map[string]string) restCall {
	return tr.rest(tr.key, http.MethodPost, "/api/v1/me/themes", body, header)
}

func sameChoice(a, b themeChoice) bool {
	return a.mode == b.mode && a.builtin == b.builtin &&
		(a.custom == nil) == (b.custom == nil) && (a.custom == nil || *a.custom == *b.custom)
}

// wantThemeField checks a 400 validation_error that names field.
func wantThemeField(t *testing.T, name string, c restCall, status int, field string) {
	t.Helper()
	if c.status != status || c.code() != "validation_error" {
		t.Errorf("%s: %d %.300s, want %d validation_error", name, c.status, c.body, status)
		return
	}
	if got := c.json(t)["field"]; got != field {
		t.Errorf("%s: field %v, want %s", name, got, field)
	}
}

// TestThemes_ForkTheme — row 90 (US-4 forkTheme, INV-3, INV-8): the body
// is exactly {source, name}; the checks run body → name → source → name
// taken, each refusal with its field; a name the theme rules refuse
// carries the rule's code in validation and its message in detail, a name
// missing, null or not a string, and a source of spaces, no validation; a UUID of a theme that is not the
// caller's is 404 theme_not_found; a refusal leaves no theme, no change of
// the choice and no publication; 201 makes the copy active, with its
// Location; active and the UUID of one theme differ in the built-in choice
// they leave; a source whose stored variables fail the check is 500.
func TestThemes_ForkTheme(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	tr := newThemeRig(t, pool, themes.DefaultInspectLimits())
	roles := themeRoles(2)
	own := tr.theme(tr.owner, "Dusk"+uuid.NewString()[:6], "light", map[string]string{roles[0]: "#101010"})
	foreign := tr.theme(tr.other, "Foreign"+uuid.NewString()[:6], "dark", map[string]string{roles[0]: "#202020"})
	tr.setChoice(tr.owner, "custom", "dark", &own.ID)

	refusals := []struct {
		name   string
		body   any
		status int
		code   string
		field  string // "" — the problem names no field
	}{
		{"kind", map[string]any{"source": "builtin-light", "name": "a", "kind": "directed"}, 400, "validation_error", ""},
		{"variables", map[string]any{"source": "builtin-light", "name": "a", "variables": map[string]any{}}, 400, "validation_error", ""},
		{"a member other and a bad name", map[string]any{"source": "", "name": "", "extra": 1}, 400, "validation_error", ""},
		{"name missing", map[string]any{"source": "builtin-light"}, 400, "validation_error", "name"},
		{"name not a string", map[string]any{"source": "builtin-light", "name": 7}, 400, "validation_error", "name"},
		{"name empty", map[string]any{"source": "builtin-light", "name": "  "}, 400, "validation_error", "name"},
		{"name too long", map[string]any{"source": "builtin-light", "name": strings.Repeat("n", 101)}, 400, "validation_error", "name"},
		{"name before source", map[string]any{"source": "nope", "name": ""}, 400, "validation_error", "name"},
		{"name before a wrong source type", map[string]any{"source": 5, "name": ""}, 400, "validation_error", "name"},
		{"source missing", map[string]any{"name": "a"}, 400, "validation_error", "source"},
		{"source empty", map[string]any{"source": " ", "name": "a"}, 400, "validation_error", "source"},
		{"source not a string", map[string]any{"source": 5, "name": "a"}, 400, "validation_error", "source"},
		{"source unknown", map[string]any{"source": "builtin-blue", "name": "a"}, 400, "validation_error", "source"},
		{"source before the name taken", map[string]any{"source": "nope", "name": strings.ToUpper(own.Name)}, 400, "validation_error", "source"},
		{"name taken, case ignored", map[string]any{"source": "builtin-light", "name": strings.ToLower(own.Name)}, 422, "validation_error", "name"},
	}
	for _, c := range refusals {
		before, count, asked := tr.choice(tr.owner), tr.themeCount(tr.owner), tr.pub.asked()
		got := tr.fork(c.body, nil)
		if c.field != "" {
			wantThemeField(t, c.name, got, c.status, c.field)
		} else {
			wantProblem(t, c.name, got, c.status, c.code)
			if f, ok := got.json(t)["field"]; ok && (f == "name" || f == "source") {
				t.Errorf("%s: the body refusal names field %v", c.name, f)
			}
		}
		if after := tr.choice(tr.owner); !sameChoice(before, after) || tr.themeCount(tr.owner) != count || tr.pub.asked() != asked {
			t.Errorf("%s: the refusal left a theme, a change of the choice or a publication", c.name)
		}
	}

	// A name the theme rules refuse: validation is the rule's code and
	// detail its message. A name that is missing, null or not a string is
	// refused before the rules: no validation.
	_, nameErr := themes.ValidateName("  ")
	rule, ok := themes.IsValidationError(nameErr)
	if !ok || rule.Code == "" {
		t.Fatalf("the rules accept a blank name or refuse it without a code: %v", nameErr)
	}
	got := tr.fork(map[string]any{"source": "builtin-light", "name": "  "}, nil)
	wantThemeField(t, "blank name", got, http.StatusBadRequest, "name")
	if m := got.json(t); m["validation"] != rule.Code || m["detail"] != rule.Message {
		t.Errorf("blank name: validation %v, detail %v; want %q and the rule's message %q", m["validation"], m["detail"], rule.Code, rule.Message)
	}
	for _, c := range []struct {
		name  string
		body  map[string]any
		field string
	}{
		{"name missing", map[string]any{"source": "builtin-light"}, "name"},
		{"name null", map[string]any{"source": "builtin-light", "name": nil}, "name"},
		{"name not a string", map[string]any{"source": "builtin-light", "name": 7}, "name"},
		// An empty source is refused before it reaches the rules of a
		// source, so it carries no validation either.
		{"source of spaces", map[string]any{"source": "   ", "name": "a"}, "source"},
	} {
		count := tr.themeCount(tr.owner)
		got := tr.fork(c.body, nil)
		wantThemeField(t, c.name, got, http.StatusBadRequest, c.field)
		if v, present := got.json(t)["validation"]; present {
			t.Errorf("%s: validation %v, want none", c.name, v)
		}
		if tr.themeCount(tr.owner) != count {
			t.Errorf("%s: the refusal left a theme", c.name)
		}
	}

	for _, missing := range []uuid.UUID{foreign.ID, uuid.New()} {
		count := tr.themeCount(tr.owner)
		got := tr.fork(map[string]any{"source": missing.String(), "name": "copy" + uuid.NewString()[:6]}, nil)
		wantProblem(t, "a UUID of no theme of the caller", got, http.StatusNotFound, "theme_not_found")
		if got.status == http.StatusNotFound && got.json(t)["themeId"] != missing.String() {
			t.Errorf("theme_not_found names %v, want %s", got.json(t)["themeId"], missing)
		}
		if tr.themeCount(tr.owner) != count {
			t.Error("a refused fork created a theme")
		}
	}

	t.Run("builtin-dark", func(t *testing.T) {
		got := tr.fork(map[string]any{"source": "builtin-dark", "name": "night" + uuid.NewString()[:6]}, nil)
		if got.status != http.StatusCreated {
			t.Fatalf("%d %s", got.status, got.body)
		}
		var dto themes.ThemeDTO
		if err := json.Unmarshal(got.body, &dto); err != nil {
			t.Fatal(err)
		}
		if loc := got.header.Get("Location"); loc != "/api/v1/me/themes/"+dto.ID.String() {
			t.Errorf("Location %q", loc)
		}
		if dto.Base != "dark" || !maps.Equal(dto.Variables, themes.DefaultVariablesForBase("dark")) {
			t.Errorf("copy base %s, variables %v", dto.Base, dto.Variables)
		}
		if c := tr.choice(tr.owner); c.mode != "custom" || c.custom == nil || *c.custom != dto.ID || c.builtin != "dark" {
			t.Errorf("choice after the fork %+v, want custom %s with built-in dark", c, dto.ID)
		}
	})

	// The owner's light theme is active while the built-in choice is dark:
	// active keeps dark, the UUID of the same theme sets light.
	t.Run("active and the UUID of the same theme", func(t *testing.T) {
		tr.setChoice(tr.owner, "custom", "dark", &own.ID)
		got := tr.fork(map[string]any{"source": "active", "name": "act" + uuid.NewString()[:6]}, nil)
		if got.status != http.StatusCreated {
			t.Fatalf("active: %d %s", got.status, got.body)
		}
		if b := got.json(t)["base"]; b != "light" {
			t.Errorf("active: copy base %v, want light", b)
		}
		if c := tr.choice(tr.owner); c.builtin != "dark" {
			t.Errorf("active: built-in choice %s, want dark kept", c.builtin)
		}
		tr.setChoice(tr.owner, "custom", "dark", &own.ID)
		got = tr.fork(map[string]any{"source": own.ID.String(), "name": "uid" + uuid.NewString()[:6]}, nil)
		if got.status != http.StatusCreated {
			t.Fatalf("UUID: %d %s", got.status, got.body)
		}
		if c := tr.choice(tr.owner); c.builtin != "light" {
			t.Errorf("UUID: built-in choice %s, want light, the copy's base", c.builtin)
		}
		if v := got.json(t)["variables"].(map[string]any)[roles[0]]; v != "#101010" {
			t.Errorf("UUID: copy %s = %v, want the source's #101010", roles[0], v)
		}
	})

	t.Run("a source whose stored variables fail the check", func(t *testing.T) {
		broken := tr.theme(tr.owner, "Broken"+uuid.NewString()[:6], "light", map[string]string{roles[1]: "#111111"})
		if _, err := pool.Exec(context.Background(), `UPDATE themes SET variables = '{"a;b": "x"}'::jsonb WHERE id = $1`, broken.ID); err != nil {
			t.Fatal(err)
		}
		before, count, asked := tr.choice(tr.owner), tr.themeCount(tr.owner), tr.pub.asked()
		wantProblem(t, "broken source", tr.fork(map[string]any{"source": broken.ID.String(), "name": "b" + uuid.NewString()[:6]}, nil),
			http.StatusInternalServerError, "internal_error")
		if !sameChoice(before, tr.choice(tr.owner)) || tr.themeCount(tr.owner) != count || tr.pub.asked() != asked {
			t.Error("a 500 fork left a theme, a change of the choice or a publication")
		}
	})
}

// TestThemes_ForkRepeat — row 91 (US-4 «repeat of forkTheme», R-11):
// before each repeat with the same Idempotency-Key the created theme's
// variables and the user's choice change. A kept body is answered as it
// was; an outcome without its body answers the same id and Location with
// the theme as it is now; a deleted theme is 404 theme_not_found; no
// repeat creates or activates a theme. A repeat while the first runs is
// 409 idempotency_in_progress (retryable); another body with the same key
// is 422 idempotency_key_reused.
func TestThemes_ForkRepeat(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	tr := newThemeRig(t, pool, themes.DefaultInspectLimits())
	role := themeRoles(1)[0]
	idem := "fork-" + uuid.NewString()
	h := map[string]string{"Idempotency-Key": idem}
	body := map[string]any{"source": "builtin-light", "name": "rep" + uuid.NewString()[:6]}

	first := tr.fork(body, h)
	if first.status != http.StatusCreated {
		t.Fatalf("first: %d %s", first.status, first.body)
	}
	id := uuid.MustParse(first.json(t)["id"].(string))
	loc := first.header.Get("Location")
	if _, err := tr.store.MergeThemeVariables(context.Background(), id, tr.owner, tr.owner, map[string]string{role: "#abcdef"}); err != nil {
		t.Fatal(err)
	}
	tr.setChoice(tr.owner, "builtin", "dark", nil)
	moved := tr.choice(tr.owner)
	count := tr.themeCount(tr.owner)
	unchanged := func(name string) {
		t.Helper()
		if !sameChoice(moved, tr.choice(tr.owner)) || tr.themeCount(tr.owner) != count {
			t.Errorf("%s: the repeat created or activated a theme", name)
		}
	}

	again := tr.fork(body, h)
	if again.status != http.StatusCreated || again.header.Get("Location") != loc {
		t.Fatalf("kept body: %d %s, Location %q", again.status, again.body, again.header.Get("Location"))
	}
	if v := again.json(t)["variables"].(map[string]any)[role]; v == "#abcdef" {
		t.Error("kept body: the repeat answers the current variables, not the first answer")
	}
	if !maps.EqualFunc(first.json(t), again.json(t), func(a, b any) bool { return fmt.Sprint(a) == fmt.Sprint(b) }) {
		t.Errorf("kept body: repeat %s, first %s", again.body, first.body)
	}
	unchanged("kept body")

	if _, err := pool.Exec(context.Background(), `UPDATE api_idempotency SET response_body = NULL, response_content_type = NULL,
    in_progress_until = now() - interval '1 second' WHERE idempotency_key = $1`, idem); err != nil {
		t.Fatal(err)
	}
	again = tr.fork(body, h)
	if again.status != http.StatusCreated || again.header.Get("Location") != loc || again.json(t)["id"] != id.String() {
		t.Fatalf("without the body: %d %s, Location %q", again.status, again.body, again.header.Get("Location"))
	}
	if v := again.json(t)["variables"].(map[string]any)[role]; v != "#abcdef" {
		t.Errorf("without the body: %s = %v, want the current #abcdef", role, v)
	}
	unchanged("without the body")

	if err := tr.store.DeleteTheme(context.Background(), id, tr.owner); err != nil {
		t.Fatal(err)
	}
	count = tr.themeCount(tr.owner)
	wantProblem(t, "the theme deleted", tr.fork(body, h), http.StatusNotFound, "theme_not_found")
	unchanged("the theme deleted")

	other := map[string]any{"source": "builtin-dark", "name": "rep" + uuid.NewString()[:6]}
	wantProblem(t, "another body", tr.fork(other, h), http.StatusUnprocessableEntity, "idempotency_key_reused")
	unchanged("another body")

	running := map[string]string{"Idempotency-Key": "fork-" + uuid.NewString()}
	if got := tr.fork(other, running); got.status != http.StatusCreated {
		t.Fatalf("second first: %d %s", got.status, got.body)
	}
	moved, count = tr.choice(tr.owner), tr.themeCount(tr.owner)
	if _, err := pool.Exec(context.Background(), `UPDATE api_idempotency SET state = 'in_progress',
    in_progress_until = now() + interval '1 minute' WHERE idempotency_key = $1`, running["Idempotency-Key"]); err != nil {
		t.Fatal(err)
	}
	got := tr.fork(other, running)
	wantProblem(t, "still running", got, http.StatusConflict, "idempotency_in_progress")
	if got.status == http.StatusConflict && got.json(t)["retryable"] != true {
		t.Errorf("still running: %s, want retryable", got.body)
	}
	unchanged("still running")
}

// TestThemes_UpdateThemeVariables — row 92 (US-4 updateThemeVariables and
// the live updates): the roles sent are overwritten, the others kept, and
// theme.updated goes to the author with the theme and its variables after
// the merge; forkTheme sends user-pref to the owner, and the id of the
// active theme is that of the 201; a failed or absent bus keeps the write
// and the success. A {theme} that is not a UUID, another user's, missing
// or deleted is 404, and one that is not a UUID is 404 before If-Match,
// the body and the dictionary are checked; a role outside the dictionary is 422
// unknown_theme_role with roles; a bad map is 400 with field; If-Match is
// 400; a refusal writes and publishes nothing.
func TestThemes_UpdateThemeVariables(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	tr := newThemeRig(t, pool, themes.DefaultInspectLimits())
	roles := themeRoles(3)
	th := tr.theme(tr.owner, "Upd"+uuid.NewString()[:6], "light", map[string]string{roles[0]: "#000001", roles[1]: "#000002"})
	path := "/api/v1/me/themes/" + th.ID.String()
	patch := func(vars any, header map[string]string) restCall {
		return tr.rest(tr.key, http.MethodPatch, path, map[string]any{"variables": vars}, header)
	}

	got := patch(map[string]any{roles[0]: "#0000aa", roles[2]: "#0000cc"}, nil)
	if got.status != http.StatusOK {
		t.Fatalf("merge: %d %s", got.status, got.body)
	}
	want := map[string]string{roles[0]: "#0000aa", roles[1]: "#000002", roles[2]: "#0000cc"}
	if v := tr.variables(th.ID); !maps.Equal(v, want) {
		t.Errorf("after the merge %v, want %v", v, want)
	}
	recs := tr.pub.records()
	if len(recs) != 1 || recs[0].Kind != "updated" || recs[0].UserID != tr.owner || recs[0].ThemeID != th.ID || !maps.Equal(recs[0].Variables, want) {
		t.Errorf("publications %+v, want one theme.updated to the owner with the merged map", recs)
	}

	nothing := func(name string) {
		t.Helper()
		if v := tr.variables(th.ID); !maps.Equal(v, want) {
			t.Errorf("%s: the refusal wrote %v", name, v)
		}
		if n := len(tr.pub.records()); n != 1 {
			t.Errorf("%s: the refusal published (%d records)", name, n)
		}
	}
	foreign := tr.theme(tr.other, "Fgn"+uuid.NewString()[:6], "light", nil)
	gone := tr.theme(tr.owner, "Gone"+uuid.NewString()[:6], "light", nil)
	if err := tr.store.DeleteTheme(context.Background(), gone.ID, tr.owner); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ name, id string }{
		{"not a UUID", "not-a-uuid"}, {"another user's", foreign.ID.String()},
		{"missing", uuid.NewString()}, {"deleted", gone.ID.String()},
	} {
		got := tr.rest(tr.key, http.MethodPatch, "/api/v1/me/themes/"+c.id, map[string]any{"variables": map[string]any{roles[0]: "#ffffff"}}, nil)
		wantProblem(t, c.name, got, http.StatusNotFound, "theme_not_found")
		if got.status == http.StatusNotFound && got.json(t)["themeId"] != c.id {
			t.Errorf("%s: themeId %v", c.name, got.json(t)["themeId"])
		}
	}
	// A {theme} that is not a UUID is 404 before any check that follows the
	// path: the condition, the body and the dictionary are not read.
	for _, c := range []struct {
		name   string
		body   any
		header map[string]string
	}{
		{"with If-Match", map[string]any{"variables": map[string]any{roles[0]: "#ffffff"}}, map[string]string{"If-Match": `"1"`}},
		{"with a body that is not JSON", "{", nil},
		{"with an unknown member", map[string]any{"variables": map[string]any{roles[0]: "#ffffff"}, "x": 1}, nil},
		{"with variables not an object", map[string]any{"variables": "x"}, nil},
		{"with a role outside the dictionary", map[string]any{"variables": map[string]any{"--no-such-role": "#ffffff"}}, nil},
	} {
		got := tr.rest(tr.key, http.MethodPatch, "/api/v1/me/themes/not-a-uuid", c.body, c.header)
		wantProblem(t, "not a UUID "+c.name, got, http.StatusNotFound, "theme_not_found")
	}
	if v, _ := tr.store.GetTheme(context.Background(), foreign.ID, tr.other); v == nil || len(v.Variables) != 0 {
		t.Errorf("another user's theme changed: %+v", v)
	}
	nothing("404")

	got = patch(map[string]any{roles[0]: "#fafafa", "--no-such-role": "#fafafa"}, nil)
	wantProblem(t, "unknown role", got, http.StatusUnprocessableEntity, "unknown_theme_role")
	if r, _ := got.json(t)["roles"].([]any); len(r) != 1 {
		t.Errorf("unknown role: roles %v, want the one key", got.json(t)["roles"])
	}
	nothing("unknown role")

	for _, c := range []struct {
		name  string
		vars  any
		field string
	}{
		{"missing", nil, "variables"},
		{"not an object", "x", "variables"},
		{"empty", map[string]any{}, "variables"},
		{"a value not a string", map[string]any{roles[0]: 5}, "variables." + roles[0]},
		{"a value the rules refuse", map[string]any{roles[0]: "a;b"}, "variables"},
	} {
		wantThemeField(t, c.name, patch(c.vars, nil), http.StatusBadRequest, c.field)
		nothing(c.name)
	}
	wantProblem(t, "If-Match", patch(map[string]any{roles[0]: "#fafafa"}, map[string]string{"If-Match": `"1"`}),
		http.StatusBadRequest, "validation_error")
	nothing("If-Match")
	// The header present without a value is refused as well, alone or as
	// the empty first of two values.
	wantProblem(t, "an empty If-Match", patch(map[string]any{roles[0]: "#fafafa"}, map[string]string{"If-Match": ""}),
		http.StatusBadRequest, "validation_error")
	nothing("an empty If-Match")
	twice := func() restCall {
		t.Helper()
		raw, _ := json.Marshal(map[string]any{"variables": map[string]any{roles[0]: "#fafafa"}})
		req := httptest.NewRequest(http.MethodPatch, path, bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(auth.HeaderAPIKey, tr.key)
		req.Header.Add("If-Match", "")
		req.Header.Add("If-Match", `"1"`)
		rec := httptest.NewRecorder()
		tr.restH.ServeHTTP(rec, req)
		return restCall{status: rec.Code, header: rec.Header(), body: rec.Body.Bytes()}
	}
	wantProblem(t, "If-Match with an empty first value", twice(), http.StatusBadRequest, "validation_error")
	nothing("If-Match with an empty first value")

	for _, bus := range []error{errors.New("bus down"), themes.ErrNATSDisabled} {
		tr.pub.failWith(bus)
		asked := tr.pub.asked()
		if got := patch(map[string]any{roles[1]: "#0000bb"}, nil); got.status != http.StatusOK {
			t.Errorf("merge, bus %v: %d %s", bus, got.status, got.body)
		}
		if v := tr.variables(th.ID)[roles[1]]; v != "#0000bb" {
			t.Errorf("merge, bus %v: %s = %s, not written", bus, roles[1], v)
		}
		got := tr.fork(map[string]any{"source": "builtin-light", "name": "bus" + uuid.NewString()[:6]}, nil)
		if got.status != http.StatusCreated {
			t.Fatalf("fork, bus %v: %d %s", bus, got.status, got.body)
		}
		if c := tr.choice(tr.owner); c.custom == nil || c.custom.String() != got.json(t)["id"] {
			t.Errorf("fork, bus %v: the created theme is not active", bus)
		}
		if tr.pub.asked() != asked+2 {
			t.Errorf("bus %v: %d publications asked, want 2", bus, tr.pub.asked()-asked)
		}
		tr.pub.failWith(nil)
		want[roles[1]] = "#0000bb"
	}

	tr.pub.Reset()
	got = tr.fork(map[string]any{"source": "builtin-dark", "name": "pref" + uuid.NewString()[:6]}, nil)
	if got.status != http.StatusCreated {
		t.Fatalf("fork: %d %s", got.status, got.body)
	}
	recs = tr.pub.records()
	if len(recs) != 1 || recs[0].Kind != "user-pref" || recs[0].UserID != tr.owner {
		t.Errorf("fork publications %+v, want one user-pref to the owner", recs)
	}
	c := tr.choice(tr.owner)
	if c.mode != "custom" || c.custom == nil || c.custom.String() != got.json(t)["id"] ||
		got.header.Get("Location") != "/api/v1/me/themes/"+c.custom.String() {
		t.Errorf("the active theme %+v, the answer %s, Location %q", c, got.body, got.header.Get("Location"))
	}
}

// TestThemes_PreviewThemeVariables — row 93 (US-4 previewThemeVariables,
// US-7): the preview goes to the caller and nothing is saved; a bad map
// is 400 with field and goes nowhere, with the code of the theme rule in
// validation when a rule refused it and no validation otherwise; a role outside the dictionary is
// sent and named in warning and roles; without a bus it is 503
// preview_unavailable, retryable, with the rate limit headers and the
// requestId of its header; a failed publication is 500.
func TestThemes_PreviewThemeVariables(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	tr := newThemeRig(t, pool, themes.DefaultInspectLimits())
	role := themeRoles(1)[0]
	preview := func(vars any) restCall {
		return tr.rest(tr.key, http.MethodPost, "/api/v1/me/themes/preview", map[string]any{"variables": vars}, nil)
	}
	count := tr.themeCount(tr.owner)
	choice := tr.choice(tr.owner)

	got := preview(map[string]any{role: "#123456"})
	if got.status != http.StatusOK || string(got.body) != `{"ok":true}` {
		t.Fatalf("preview: %d %s", got.status, got.body)
	}
	recs := tr.pub.records()
	if len(recs) != 1 || recs[0].Kind != "preview" || recs[0].UserID != tr.owner || recs[0].Variables[role] != "#123456" {
		t.Errorf("publications %+v, want one preview to the owner", recs)
	}

	got = preview(map[string]any{role: "#123456", "--no-such-role": "#654321"})
	if got.status != http.StatusOK {
		t.Fatalf("unknown role: %d %s", got.status, got.body)
	}
	if m := got.json(t); m["warning"] == nil || len(m["roles"].([]any)) != 1 {
		t.Errorf("unknown role: %s, want warning and one role", got.body)
	}
	if n := len(tr.pub.records()); n != 2 {
		t.Errorf("unknown role: %d publications, want the preview sent", n)
	}

	// A refusal of a theme rule carries the rule's code in validation; a
	// refusal of the shape of the body carries none.
	refusedKey := map[string]any{"a<b": "#fff"}
	_, _, ruleErr := themes.CheckVariablesInput(refusedKey)
	if ruleErr == nil || ruleErr.Code == "" {
		t.Fatalf("the rules accept %v or refuse it without a code: %+v", refusedKey, ruleErr)
	}
	for _, c := range []struct {
		name  string
		vars  any
		field string
		rule  string // "" — the problem carries no validation
	}{
		{"missing", nil, "variables", ""},
		{"not an object", 5, "variables", ""},
		{"empty", map[string]any{}, "variables", ""},
		{"a value not a string", map[string]any{role: true}, "variables." + role, ""},
		{"a key the rules refuse", refusedKey, "variables", ruleErr.Code},
	} {
		asked := tr.pub.asked()
		got := preview(c.vars)
		wantThemeField(t, c.name, got, http.StatusBadRequest, c.field)
		if v, present := got.json(t)["validation"]; c.rule == "" && present {
			t.Errorf("%s: validation %v, want none", c.name, v)
		} else if c.rule != "" && v != c.rule {
			t.Errorf("%s: validation %v, want %q", c.name, v, c.rule)
		}
		if tr.pub.asked() != asked {
			t.Errorf("%s: a refused preview was published", c.name)
		}
	}

	tr.pub.failWith(themes.ErrNATSDisabled)
	got = preview(map[string]any{role: "#123456"})
	wantProblem(t, "no bus", got, http.StatusServiceUnavailable, "preview_unavailable")
	if m := got.json(t); m["retryable"] != true || m["requestId"] == nil || m["requestId"] != got.header.Get(publicapi.RequestIDHeader) {
		t.Errorf("no bus: %s, header %q; want retryable and the requestId of the header", got.body, got.header.Get(publicapi.RequestIDHeader))
	}
	for _, name := range []string{"RateLimit-Limit", "RateLimit-Remaining", "RateLimit-Reset"} {
		if got.header.Get(name) == "" {
			t.Errorf("no bus: no %s", name)
		}
	}
	tr.pub.failWith(errors.New("bus down"))
	wantProblem(t, "bus down", preview(map[string]any{role: "#123456"}), http.StatusInternalServerError, "internal_error")
	tr.pub.failWith(nil)
	if tr.themeCount(tr.owner) != count || !sameChoice(choice, tr.choice(tr.owner)) {
		t.Error("a preview saved a theme or changed the choice")
	}
}

// TestThemes_DescribeGuideAndClear — row 94 (US-4 describeThemes,
// getThemeGuide, clearInspectSelections): the description holds the
// schema, the choice and only the caller's themes, the selections within
// the limits with the count of the rest; its statements do not grow with
// the number of themes; fields keeps top-level members; the guide is the
// Markdown of skein_theme(action=instructions) with its Content-Length and
// refuses fields; a reset
// with a query parameter or a bad body is 400 and clears nothing; the
// reset is 204 without a body and empties the next description.
func TestThemes_DescribeGuideAndClear(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	limits := themes.DefaultInspectLimits()
	limits.DescribeMaxEntries = 2
	tr := newThemeRig(t, pool, limits)
	own := tr.theme(tr.owner, "Mine"+uuid.NewString()[:6], "light", nil)
	foreign := tr.theme(tr.other, "Theirs"+uuid.NewString()[:6], "light", nil)
	for i := 0; i < 3; i++ {
		if err := tr.cache.Set(tr.owner, themes.InspectSelection{Selector: fmt.Sprintf(".pick-%d", i)}); err != nil {
			t.Fatalf("select: %v", err)
		}
	}

	got := tr.rest(tr.key, http.MethodGet, "/api/v1/me/themes", nil, nil)
	if got.status != http.StatusOK {
		t.Fatalf("describe: %d %s", got.status, got.body)
	}
	var d themes.Description
	if err := json.Unmarshal(got.body, &d); err != nil {
		t.Fatal(err)
	}
	if len(d.Schema) == 0 || d.ActiveTheme != nil || d.BuiltinPref == "" {
		t.Errorf("describe: schema %d sections, active %v, built-in %q", len(d.Schema), d.ActiveTheme, d.BuiltinPref)
	}
	if len(d.Themes) != 1 || d.Themes[0].ID != own.ID {
		t.Errorf("describe lists %v, want only %s (not %s)", d.Themes, own.ID, foreign.ID)
	}
	if len(d.SelectedTargets) != 2 || d.SelectedTargetsOmitted != 1 {
		t.Errorf("selections %d shown, %d omitted; want 2 and 1", len(d.SelectedTargets), d.SelectedTargetsOmitted)
	}

	got = tr.rest(tr.key, http.MethodGet, "/api/v1/me/themes?fields=builtinPref", nil, nil)
	if m := got.json(t); got.status != http.StatusOK || len(m) != 1 || m["builtinPref"] == nil {
		t.Errorf("fields=builtinPref: %d %s", got.status, got.body)
	}

	got = tr.rest(tr.key, http.MethodGet, "/api/v1/me/themes/guide", nil, nil)
	if got.status != http.StatusOK || !strings.HasPrefix(got.header.Get("Content-Type"), "text/markdown") ||
		string(got.body) != tools.ThemeInstructions {
		t.Errorf("guide: %d %q, %d bytes", got.status, got.header.Get("Content-Type"), len(got.body))
	}
	// The length is declared: net/http does not add it to a body larger
	// than its buffer.
	if l := got.header.Get("Content-Length"); l != fmt.Sprint(len(tools.ThemeInstructions)) {
		t.Errorf("guide: Content-Length %q, want %d", l, len(tools.ThemeInstructions))
	}
	wantThemeField(t, "guide with fields", tr.rest(tr.key, http.MethodGet, "/api/v1/me/themes/guide?fields=x", nil, nil),
		http.StatusBadRequest, "fields")

	// A refused reset clears nothing: the next description still lists
	// the selections.
	for _, c := range []struct {
		name, path string
		body       any
	}{
		{"a query parameter", "/api/v1/me/themes/inspect-selections?x=1", nil},
		{"an unknown member", "/api/v1/me/themes/inspect-selections", map[string]any{"x": 1}},
		{"a body that is not JSON", "/api/v1/me/themes/inspect-selections", "{"},
	} {
		wantProblem(t, "clear with "+c.name, tr.rest(tr.key, http.MethodDelete, c.path, c.body, nil),
			http.StatusBadRequest, "validation_error")
		after := tr.rest(tr.key, http.MethodGet, "/api/v1/me/themes?fields=selectedTargets", nil, nil)
		if s, _ := after.json(t)["selectedTargets"].([]any); after.status != http.StatusOK || len(s) != 2 {
			t.Errorf("describe after a clear with %s: %d %s, want the 2 selections kept", c.name, after.status, after.body)
		}
	}

	got = tr.rest(tr.key, http.MethodDelete, "/api/v1/me/themes/inspect-selections", nil, nil)
	if got.status != http.StatusNoContent || len(got.body) != 0 {
		t.Errorf("clear: %d %s, want 204 without a body", got.status, got.body)
	}
	got = tr.rest(tr.key, http.MethodGet, "/api/v1/me/themes?fields=selectedTargets", nil, nil)
	if got.status != http.StatusOK {
		t.Fatalf("describe after the reset: %d %s", got.status, got.body)
	}
	// Present and an array, then empty: a missing or null member must not
	// pass for the empty list.
	raw, present := got.json(t)["selectedTargets"]
	s, isList := raw.([]any)
	switch {
	case !present:
		t.Errorf("describe after the reset has no selectedTargets: %s", got.body)
	case !isList:
		t.Errorf("selectedTargets after the reset is %T, want an array: %s", raw, got.body)
	case len(s) != 0:
		t.Errorf("selectedTargets after the reset: %v, want none", s)
	}
}

// TestThemes_DescribeStatementsDoNotGrow — row 94: the SQL statements of
// one describeThemes are the same with one and with twenty own themes.
func TestThemes_DescribeStatementsDoNotGrow(t *testing.T) {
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
	tr := newThemeRig(t, pool, themes.DefaultInspectLimits())
	inner := tr.restH
	tr.restH = http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		inner.ServeHTTP(rw, r.WithContext(context.WithValue(r.Context(), countedRequest{}, true)))
	})
	count := func(themesWanted int) int {
		for tr.themeCount(tr.owner) < themesWanted {
			tr.theme(tr.owner, "Cnt"+uuid.NewString()[:8], "light", nil)
		}
		counter.mu.Lock()
		counter.n = 0
		counter.mu.Unlock()
		if got := tr.rest(tr.key, http.MethodGet, "/api/v1/me/themes", nil, nil); got.status != http.StatusOK {
			t.Fatalf("describe: %d %s", got.status, got.body)
		}
		counter.mu.Lock()
		defer counter.mu.Unlock()
		return counter.n
	}
	// The first request of a key also authenticates it cold: warm it
	// before counting.
	if got := tr.rest(tr.key, http.MethodGet, "/api/v1/me/themes", nil, nil); got.status != http.StatusOK {
		t.Fatalf("warm-up: %d %s", got.status, got.body)
	}
	one := count(1)
	if one == 0 {
		t.Fatal("no statement counted: the tracer does not see the request")
	}
	if n := count(20); n != one {
		t.Errorf("describeThemes ran %d statements with twenty themes and %d with one", n, one)
	}
}

// waitBlockedBy waits until n backends wait, directly or through the
// queue, for a lock that holder's transaction holds: the second waiter for
// a row is blocked by the first one (it queues on the tuple lock), so the
// count follows pg_blocking_pids from the holder transitively. A statement
// of another test of the same database is never counted.
func waitBlockedBy(t *testing.T, pool *pgxpool.Pool, holder pgx.Tx, n int) {
	t.Helper()
	pid := int32(holder.Conn().PgConn().PID())
	deadline := time.Now().Add(10 * time.Second)
	for {
		var waiting int
		if err := pool.QueryRow(context.Background(),
			`WITH RECURSIVE w(pid) AS (
   SELECT pid FROM pg_stat_activity WHERE $1::int = ANY(pg_blocking_pids(pid))
 UNION
   SELECT a.pid FROM pg_stat_activity a JOIN w ON w.pid = ANY(pg_blocking_pids(a.pid))
)
SELECT count(*) FROM w`, pid).Scan(&waiting); err != nil {
			t.Fatalf("read the backends blocked by the fixture: %v", err)
		}
		if waiting >= n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d backends wait for the fixture's lock, want %d", waiting, n)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestThemes_ConcurrentMerges — row 111 (INV-9 over REST): with the
// theme's row lock held, two updateThemeVariables with different roles,
// and then updateThemeVariables and MCP skein_theme set_variables, both
// wait for it; after it is released both succeed and the theme holds both
// roles. Red when REST reads and replaces the whole map.
func TestThemes_ConcurrentMerges(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	tr := newThemeRig(t, pool, themes.DefaultInspectLimits())
	roles := themeRoles(4)
	// The MCP session is opened before the race: the rig keeps it in a map.
	if a := tr.tool(tr.key, "skein_theme", map[string]any{"action": "describe"}); a.code != "" {
		t.Fatalf("describe over MCP: %s", a.text)
	}
	type outcome struct {
		name string
		ok   bool
		text string
	}
	rest := func(id uuid.UUID, role, value string) func() outcome {
		return func() outcome {
			got := tr.rest(tr.key, http.MethodPatch, "/api/v1/me/themes/"+id.String(),
				map[string]any{"variables": map[string]any{role: value}}, nil)
			return outcome{"REST " + role, got.status == http.StatusOK, fmt.Sprintf("%d %s", got.status, got.body)}
		}
	}
	mcp := func(id uuid.UUID, role, value string) func() outcome {
		return func() outcome {
			a := tr.tool(tr.key, "skein_theme", map[string]any{"action": "set_variables", "themeId": id.String(),
				"variables": map[string]any{role: value}})
			return outcome{"MCP " + role, a.code == "", a.text}
		}
	}
	for _, c := range []struct {
		name       string
		a, b       func(uuid.UUID, string, string) func() outcome
		ra, rb, rc string
	}{
		{"REST and REST", rest, rest, roles[0], roles[1], roles[2]},
		{"REST and MCP", rest, mcp, roles[1], roles[2], roles[3]},
	} {
		t.Run(c.name, func(t *testing.T) {
			th := tr.theme(tr.owner, "Race"+uuid.NewString()[:6], "light", map[string]string{c.rc: "#00000c"})
			ctx := context.Background()
			holder, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = holder.Rollback(ctx) }()
			if _, err := holder.Exec(ctx, `SELECT 1 FROM themes WHERE id = $1 FOR UPDATE`, th.ID); err != nil {
				t.Fatal(err)
			}
			done := make(chan outcome, 2)
			for _, call := range []func() outcome{c.a(th.ID, c.ra, "#00000a"), c.b(th.ID, c.rb, "#00000b")} {
				go func() { done <- call() }()
			}
			waitBlockedBy(t, pool, holder, 2)
			if err := holder.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if o := <-done; !o.ok {
					t.Errorf("%s: %s", o.name, o.text)
				}
			}
			want := map[string]string{c.ra: "#00000a", c.rb: "#00000b", c.rc: "#00000c"}
			if got := tr.variables(th.ID); !maps.Equal(got, want) {
				t.Errorf("after both merges %v, want %v", got, want)
			}
		})
	}
}

// TestThemes_MergeFailureLeavesNothing: a merge whose answer cannot be built
// after the UPDATE (a stored value of an untouched role that is not a
// string) is refused, and the database keeps the variables, updated_at and
// updated_by it had; nothing is published.
func TestThemes_MergeFailureLeavesNothing(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	tr := newThemeRig(t, pool, themes.DefaultInspectLimits())
	roles := themeRoles(2)
	th := tr.theme(tr.owner, "Brk"+uuid.NewString()[:6], "light", map[string]string{roles[0]: "#000001"})
	ctx := context.Background()
	if _, err := pool.Exec(ctx,
		`UPDATE themes SET variables = jsonb_set(variables, ARRAY[$2::text], '7'::jsonb), updated_at = now() - interval '1 hour' WHERE id = $1`,
		th.ID, roles[1]); err != nil {
		t.Fatalf("store a broken value: %v", err)
	}
	type state struct {
		vars      string
		updatedAt time.Time
		updatedBy uuid.UUID
	}
	read := func() state {
		t.Helper()
		var s state
		if err := pool.QueryRow(ctx, `SELECT variables::text, updated_at, updated_by FROM themes WHERE id = $1`, th.ID).
			Scan(&s.vars, &s.updatedAt, &s.updatedBy); err != nil {
			t.Fatalf("read the theme row: %v", err)
		}
		return s
	}
	before := read()

	got := tr.rest(tr.key, http.MethodPatch, "/api/v1/me/themes/"+th.ID.String(),
		map[string]any{"variables": map[string]any{roles[0]: "#0000aa"}}, nil)
	if got.status != http.StatusInternalServerError {
		t.Fatalf("a merge whose answer cannot be built: %d %s, want 500", got.status, got.body)
	}
	if after := read(); after != before {
		t.Errorf("the row changed: %+v, was %+v", after, before)
	}
	if recs := tr.pub.records(); len(recs) != 0 {
		t.Errorf("publications %+v, want none", recs)
	}
}

// TestThemes_ForkNameBytes: the name limit is 100 bytes (UTF-8) after
// trimming. 50 two-byte letters fit with spaces around them; 51 do not.
func TestThemes_ForkNameBytes(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	tr := newThemeRig(t, pool, themes.DefaultInspectLimits())
	fits := strings.Repeat("ж", 50)
	got := tr.fork(map[string]any{"source": "builtin-light", "name": "  " + fits + "\t"}, nil)
	if got.status != http.StatusCreated {
		t.Fatalf("50 two-byte letters with spaces around: %d %s, want 201", got.status, got.body)
	}
	if m := got.json(t); m["name"] != fits {
		t.Errorf("the stored name %v, want it trimmed to %q", m["name"], fits)
	}
	before := tr.themeCount(tr.owner)
	over := tr.fork(map[string]any{"source": "builtin-light", "name": " " + strings.Repeat("ж", 51) + " "}, nil)
	wantThemeField(t, "51 two-byte letters", over, http.StatusBadRequest, "name")
	if n := tr.themeCount(tr.owner); n != before {
		t.Errorf("a refused name created a theme: %d themes, want %d", n, before)
	}
}

package themes

// ops_test.go — the shared steps of the theme operations: the fork that
// creates and activates in one transaction (INV-8), the source matrix of a
// fork, a built-in choice made between resolving the source and writing
// the fork, the merge of variables that loses no concurrent role (INV-9),
// the check of a variables input, the description, and the budget of the
// inspector selections the description hands out.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"skein-api/internal/testsupport"
)

// ---------- the budget of the inspector selections (moved with describeTargets) ----------

func rawEntries(sizes ...int) []json.RawMessage {
	out := make([]json.RawMessage, len(sizes))
	for i, n := range sizes {
		// {"s":"<pad>"} of exactly n bytes
		out[i] = json.RawMessage(fmt.Sprintf(`{"s":"%s"}`, strings.Repeat("x", n-8)))
	}
	return out
}

func arrayBytes(entries []json.RawMessage) int {
	b, _ := json.Marshal(entries)
	return len(b)
}

// sk-977.7.10: describe hands out the freshest contiguous tail of the live
// selections, oldest first inside it, within the entry and byte limits of
// the whole JSON array (brackets and commas counted), and says how many
// older ones it left out.
func TestDescribeTargets(t *testing.T) {
	t.Run("empty", func(t *testing.T) {
		got, omitted := describeTargets([]json.RawMessage{}, 20, 32<<10)
		if len(got) != 0 || omitted != 0 {
			t.Fatalf("got %d entries, %d omitted; want 0, 0", len(got), omitted)
		}
	})
	t.Run("all twenty usual clicks fit", func(t *testing.T) {
		in := rawEntries(repeat(872, 20)...)
		got, omitted := describeTargets(in, 20, 32<<10)
		if len(got) != 20 || omitted != 0 {
			t.Fatalf("got %d, omitted %d; want 20, 0", len(got), omitted)
		}
	})
	t.Run("entry count", func(t *testing.T) {
		in := rawEntries(repeat(100, 25)...)
		got, omitted := describeTargets(in, 20, 32<<10)
		if len(got) != 20 || omitted != 5 || &got[0][0] != &in[5][0] {
			t.Fatalf("got %d, omitted %d; want the last 20 and 5 omitted", len(got), omitted)
		}
	})
	t.Run("exact byte boundary", func(t *testing.T) {
		in := rawEntries(100, 100, 100)
		exact := arrayBytes(in[1:]) // two entries, brackets, one comma
		got, omitted := describeTargets(in, 20, exact)
		if len(got) != 2 || omitted != 1 || arrayBytes(got) != exact {
			t.Fatalf("budget %d: got %d (%d bytes), omitted %d; want 2 and 1", exact, len(got), arrayBytes(got), omitted)
		}
		got, omitted = describeTargets(in, 20, exact-1)
		if len(got) != 1 || omitted != 2 {
			t.Fatalf("budget %d: got %d, omitted %d; want 1 and 2", exact-1, len(got), omitted)
		}
	})
	t.Run("ten large clicks", func(t *testing.T) {
		in := rawEntries(repeat(3016, 12)...)
		got, omitted := describeTargets(in, 20, 32<<10)
		if len(got) != 10 || omitted != 2 || arrayBytes(got) > 32<<10 {
			t.Fatalf("got %d (%d bytes), omitted %d; want 10 within 32 KiB and 2 omitted", len(got), arrayBytes(got), omitted)
		}
	})
}

func repeat(n, times int) []int {
	out := make([]int, times)
	for i := range out {
		out[i] = n
	}
	return out
}

// The exact byte boundary on real stored entries whose JSON needs escaping
// (quotes, <, non-ASCII): the budget is that of the array the tool emits.
func TestDescribeTargets_EscapedEntriesBoundary(t *testing.T) {
	cache := NewInspectCache(DefaultInspectLimits())
	u := uuid.New()
	for i := 0; i < 3; i++ {
		if err := cache.Set(u, InspectSelection{Selector: fmt.Sprintf(`a[title="x<%d>"] > .ж`, i)}); err != nil {
			t.Fatal(err)
		}
	}
	entries := cache.Get(u)
	exact := arrayBytes(entries[1:])
	got, omitted := describeTargets(entries, 20, exact)
	if len(got) != 2 || omitted != 1 || arrayBytes(got) != exact {
		t.Fatalf("budget %d: %d entries (%d bytes), %d omitted; want 2 and 1", exact, len(got), arrayBytes(got), omitted)
	}
	if got, _ := describeTargets(entries, 20, exact-1); len(got) != 1 {
		t.Fatalf("budget %d: %d entries, want 1", exact-1, len(got))
	}
}

// ---------- the fork, the merge, the description ----------

// roleKeys are n roles of the current dictionary.
func roleKeys(t *testing.T, n int) []string {
	t.Helper()
	var out []string
	for _, sec := range TokenSchema {
		for _, tok := range sec.Tokens {
			if len(out) < n {
				out = append(out, tok.Key)
			}
		}
	}
	if len(out) < n {
		t.Fatalf("the dictionary has fewer than %d roles", n)
	}
	return out
}

type themeUser struct {
	pool  *pgxpool.Pool
	store *Store
	id    uuid.UUID
	name  string
}

func newThemeUser(t *testing.T, pool *pgxpool.Pool) *themeUser {
	t.Helper()
	id, name := testsupport.SeedUser(t, pool, "user")
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = pool.Exec(ctx, `UPDATE users SET custom_theme_id = NULL WHERE id = $1`, id)
		_, _ = pool.Exec(ctx, `DELETE FROM themes WHERE author_id = $1`, id)
	})
	return &themeUser{pool: pool, store: NewStore(pool), id: id, name: name}
}

// theme seeds a theme of u with base and vars.
func (u *themeUser) theme(t *testing.T, name, base string, vars map[string]string) uuid.UUID {
	t.Helper()
	b, _ := json.Marshal(vars)
	var id uuid.UUID
	if err := u.pool.QueryRow(context.Background(), `
INSERT INTO themes (name, base, variables, created_by, updated_by, author_id)
VALUES ($1, $2, $3::jsonb, $4, $4, $4) RETURNING id`, name, base, string(b), u.id).Scan(&id); err != nil {
		t.Fatalf("seed theme %s: %v", name, err)
	}
	return id
}

// setPref writes the user's choice directly.
func (u *themeUser) setPref(t *testing.T, mode, builtin string, custom *uuid.UUID) {
	t.Helper()
	if _, err := u.pool.Exec(context.Background(),
		`UPDATE users SET theme_mode = $2, builtin_theme = $3, custom_theme_id = $4 WHERE id = $1`,
		u.id, mode, builtin, custom); err != nil {
		t.Fatalf("set the theme choice: %v", err)
	}
}

type prefRow struct {
	mode, builtin string
	custom        *uuid.UUID
}

func (u *themeUser) pref(t *testing.T) prefRow {
	t.Helper()
	var p prefRow
	if err := u.pool.QueryRow(context.Background(),
		`SELECT theme_mode, builtin_theme, custom_theme_id FROM users WHERE id = $1`, u.id).Scan(&p.mode, &p.builtin, &p.custom); err != nil {
		t.Fatalf("read the theme choice: %v", err)
	}
	return p
}

func (u *themeUser) themeCount(t *testing.T) int {
	t.Helper()
	var n int
	if err := u.pool.QueryRow(context.Background(), `SELECT count(*) FROM themes WHERE author_id = $1`, u.id).Scan(&n); err != nil {
		t.Fatalf("count themes: %v", err)
	}
	return n
}

func samePref(a, b prefRow) bool {
	if a.mode != b.mode || a.builtin != b.builtin {
		return false
	}
	if (a.custom == nil) != (b.custom == nil) {
		return false
	}
	return a.custom == nil || *a.custom == *b.custom
}

// fork resolves source and forks it under name.
func (u *themeUser) fork(t *testing.T, source, name string) (*ThemeDTO, error) {
	t.Helper()
	ctx := context.Background()
	seed, err := ResolveForkSource(ctx, u.store, u.id, source)
	if err != nil {
		return nil, err
	}
	return u.store.ForkTheme(ctx, ForkInput{Owner: u.id, Name: name, Base: seed.Base, Variables: seed.Variables, Builtin: seed.Builtin}, nil)
}

// TestForkTheme_Atomic — row 82 (INV-8): a fork creates the theme and
// makes it the active one; a taken name (case-insensitively) and a failing
// beforeCommit leave neither the theme nor a change of the choice.
func TestForkTheme_Atomic(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	u := newThemeUser(t, pool)
	u.theme(t, "Taken", "light", map[string]string{})
	u.setPref(t, "builtin", "dark", nil)
	ctx := context.Background()
	in := ForkInput{Owner: u.id, Base: "light", Variables: map[string]string{}, Builtin: SetBuiltin("light")}

	before := u.pref(t)
	in.Name = "taken"
	if _, err := u.store.ForkTheme(ctx, in, nil); !errors.Is(err, ErrNameTaken) {
		t.Fatalf("a taken name in another case: %v, want ErrNameTaken", err)
	}
	if n, p := u.themeCount(t), u.pref(t); n != 1 || !samePref(p, before) {
		t.Errorf("after ErrNameTaken: %d themes, choice %+v; want 1 and %+v", n, p, before)
	}

	boom := errors.New("before commit")
	in.Name = "fresh"
	var seen *ThemeDTO
	_, err := u.store.ForkTheme(ctx, in, func(ctx context.Context, tx pgx.Tx, d *ThemeDTO) error {
		seen = d
		var mode string
		if err := tx.QueryRow(ctx, `SELECT theme_mode FROM users WHERE id = $1`, u.id).Scan(&mode); err != nil {
			return err
		}
		if mode != "custom" {
			return fmt.Errorf("inside the transaction the mode is %q", mode)
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("a failing beforeCommit: %v, want its error", err)
	}
	if seen == nil || seen.Name != "fresh" || seen.CreatedBy.Username != u.name {
		t.Errorf("beforeCommit got %+v, want the new theme with its author", seen)
	}
	if n, p := u.themeCount(t), u.pref(t); n != 1 || !samePref(p, before) {
		t.Errorf("after a failing beforeCommit: %d themes, choice %+v; want 1 and %+v", n, p, before)
	}

	d, err := u.store.ForkTheme(ctx, in, nil)
	if err != nil {
		t.Fatalf("fork: %v", err)
	}
	p := u.pref(t)
	if p.mode != "custom" || p.custom == nil || *p.custom != d.ID || p.builtin != "light" {
		t.Errorf("after the fork the choice is %+v, want custom %s, light", p, d.ID)
	}
	if u.themeCount(t) != 2 {
		t.Error("the fork created no theme")
	}
}

// TestForkTheme_SourceMatrix — row 83: every row of the source matrix.
func TestForkTheme_SourceMatrix(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	roles := roleKeys(t, 2)
	ctx := context.Background()

	t.Run("builtin sources", func(t *testing.T) {
		u := newThemeUser(t, pool)
		for _, c := range []struct{ source, base, other string }{
			{SourceBuiltinLight, "light", "dark"}, {SourceBuiltinDark, "dark", "light"},
		} {
			u.setPref(t, "builtin", c.other, nil)
			d, err := u.fork(t, c.source, "copy "+c.source)
			if err != nil {
				t.Fatalf("%s: %v", c.source, err)
			}
			if d.Base != c.base || !maps.Equal(d.Variables, DefaultVariablesForBase(c.base)) {
				t.Errorf("%s: base %s, %d variables; want the built-in %s", c.source, d.Base, len(d.Variables), c.base)
			}
			if p := u.pref(t); p.builtin != c.base {
				t.Errorf("%s: the built-in choice is %s, want %s", c.source, p.builtin, c.base)
			}
		}
	})

	t.Run("active own theme", func(t *testing.T) {
		u := newThemeUser(t, pool)
		vars := map[string]string{roles[0]: "#101010"}
		own := u.theme(t, "own light", "light", vars)
		u.setPref(t, "custom", "dark", &own)
		d, err := u.fork(t, SourceActive, "copy of active")
		if err != nil {
			t.Fatal(err)
		}
		if d.Base != "light" || !maps.Equal(d.Variables, vars) {
			t.Errorf("active: base %s variables %v; want light %v", d.Base, d.Variables, vars)
		}
		if p := u.pref(t); p.builtin != "dark" {
			t.Errorf("active: the built-in choice became %s, want dark kept", p.builtin)
		}
		// The same theme by its id: the choice becomes its base.
		u.setPref(t, "custom", "dark", &own)
		d, err = u.fork(t, own.String(), "copy by id")
		if err != nil {
			t.Fatal(err)
		}
		if d.Base != "light" || !maps.Equal(d.Variables, vars) {
			t.Errorf("by id: base %s variables %v", d.Base, d.Variables)
		}
		if p := u.pref(t); p.builtin != "light" {
			t.Errorf("by id: the built-in choice is %s, want light", p.builtin)
		}
	})

	t.Run("active builtin or deleted", func(t *testing.T) {
		u := newThemeUser(t, pool)
		u.setPref(t, "builtin", "dark", nil)
		d, err := u.fork(t, SourceActive, "copy of builtin dark")
		if err != nil {
			t.Fatal(err)
		}
		if d.Base != "dark" || !maps.Equal(d.Variables, DefaultVariablesForBase("dark")) {
			t.Errorf("active with built-in dark: base %s", d.Base)
		}
		if p := u.pref(t); p.builtin != "dark" {
			t.Errorf("active with built-in dark: choice %s", p.builtin)
		}
		gone := u.theme(t, "gone", "light", map[string]string{})
		u.setPref(t, "custom", "dark", &gone)
		if _, err := pool.Exec(ctx, `DELETE FROM themes WHERE id = $1`, gone); err != nil {
			t.Fatal(err)
		}
		d, err = u.fork(t, SourceActive, "copy of a deleted one")
		if err != nil {
			t.Fatal(err)
		}
		// The chosen base, not the deleted theme's (light).
		if d.Base != "dark" || !maps.Equal(d.Variables, DefaultVariablesForBase("dark")) {
			t.Errorf("active deleted, built-in dark chosen: base %s, want dark", d.Base)
		}
		if p := u.pref(t); p.builtin != "dark" {
			t.Errorf("active deleted: choice %q, want dark kept", p.builtin)
		}
	})

	t.Run("foreign, missing and malformed", func(t *testing.T) {
		u := newThemeUser(t, pool)
		other := newThemeUser(t, pool)
		foreign := other.theme(t, "theirs", "light", map[string]string{})
		before, n := u.pref(t), u.themeCount(t)
		for _, src := range []string{foreign.String(), uuid.NewString()} {
			if _, err := ResolveForkSource(ctx, u.store, u.id, src); !errors.Is(err, ErrNotFound) {
				t.Errorf("source %s: %v, want ErrNotFound", src, err)
			}
		}
		for _, src := range []string{"", "light", "builtin-blue", "Active"} {
			_, err := ResolveForkSource(ctx, u.store, u.id, src)
			if ve, ok := IsValidationError(err); !ok || ve.Code != "invalid_source" {
				t.Errorf("source %q: %v, want invalid_source", src, err)
			}
		}
		if p := u.pref(t); !samePref(p, before) || u.themeCount(t) != n {
			t.Error("a refused source changed something")
		}
	})

	t.Run("snapshots", func(t *testing.T) {
		u := newThemeUser(t, pool)
		empty := u.theme(t, "empty", "dark", map[string]string{})
		d, err := u.fork(t, empty.String(), "copy of empty")
		if err != nil {
			t.Fatal(err)
		}
		if len(d.Variables) != 0 || d.Base != "dark" {
			t.Errorf("an empty snapshot: %v base %s", d.Variables, d.Base)
		}
		bad := u.theme(t, "bad", "light", map[string]string{roles[0]: "red; color: blue"})
		before, n := u.pref(t), u.themeCount(t)
		if _, err := u.fork(t, bad.String(), "copy of bad"); !errors.Is(err, ErrInvalidSnapshot) {
			t.Errorf("an invalid snapshot: %v, want ErrInvalidSnapshot", err)
		}
		if p := u.pref(t); !samePref(p, before) || u.themeCount(t) != n {
			t.Error("an invalid snapshot created a theme or changed the choice")
		}
	})
}

// TestForkTheme_ActiveKeepsChoiceMadeMeanwhile — row 84: a built-in choice
// made through the web UI between resolving "active" and writing the fork
// is the one the fork leaves; an explicit builtin-dark sets dark.
func TestForkTheme_ActiveKeepsChoiceMadeMeanwhile(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	u := newThemeUser(t, pool)
	ctx := context.Background()
	u.setPref(t, "builtin", "light", nil)
	seed, err := ResolveForkSource(ctx, u.store, u.id, SourceActive)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := u.store.SetUserThemePref(ctx, u.id, SetThemePrefInput{Mode: "builtin", BuiltinTheme: "dark"}); err != nil {
		t.Fatalf("choose dark meanwhile: %v", err)
	}
	if _, err := u.store.ForkTheme(ctx, ForkInput{Owner: u.id, Name: "meanwhile", Base: seed.Base, Variables: seed.Variables, Builtin: seed.Builtin}, nil); err != nil {
		t.Fatal(err)
	}
	if p := u.pref(t); p.builtin != "dark" || p.mode != "custom" {
		t.Errorf("after the fork: %+v, want the built-in choice dark made meanwhile", p)
	}

	u.setPref(t, "builtin", "light", nil)
	if _, err := u.fork(t, SourceBuiltinDark, "explicit dark"); err != nil {
		t.Fatal(err)
	}
	if p := u.pref(t); p.builtin != "dark" {
		t.Errorf("an explicit builtin-dark: choice %s", p.builtin)
	}
}

// TestMergeThemeVariables_Concurrent — row 85 (INV-9): two merges with
// different roles queued behind a held row lock both land; the roles
// passed are replaced, the others kept; the updater is the merge's actor;
// another author's and a missing theme are ErrNotFound.
func TestMergeThemeVariables_Concurrent(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	roles := roleKeys(t, 3)
	u := newThemeUser(t, pool)
	ctx := context.Background()
	id := u.theme(t, "merged", "light", map[string]string{roles[0]: "#000001", roles[1]: "#000002", roles[2]: "#000003"})

	holder, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback(ctx) }()
	if _, err := holder.Exec(ctx, `SELECT 1 FROM themes WHERE id = $1 FOR UPDATE`, id); err != nil {
		t.Fatal(err)
	}
	type res struct {
		d   *ThemeDTO
		err error
	}
	done := make(chan res, 2)
	for i, role := range roles[:2] {
		go func() {
			d, err := u.store.MergeThemeVariables(ctx, id, u.id, u.id, map[string]string{role: fmt.Sprintf("#0000a%d", i)})
			done <- res{d, err}
		}()
	}
	waitBlockedBy(t, pool, holder, 2)
	if err := holder.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		r := <-done
		if r.err != nil {
			t.Fatalf("merge: %v", r.err)
		}
		if r.d.UpdatedBy.ID != u.id || r.d.UpdatedBy.Username != u.name {
			t.Errorf("the updater is %+v, want the merge's actor", r.d.UpdatedBy)
		}
	}
	got, err := u.store.GetTheme(ctx, id, u.id)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{roles[0]: "#0000a0", roles[1]: "#0000a1", roles[2]: "#000003"}
	if !maps.Equal(got.Variables, want) {
		t.Errorf("after both merges %v, want %v", got.Variables, want)
	}

	other := newThemeUser(t, pool)
	for _, c := range []struct {
		name  string
		id    uuid.UUID
		owner uuid.UUID
	}{{"another author's", id, other.id}, {"missing", uuid.New(), u.id}} {
		if _, err := u.store.MergeThemeVariables(ctx, c.id, c.owner, c.owner, map[string]string{roles[0]: "#ffffff"}); !errors.Is(err, ErrNotFound) {
			t.Errorf("%s theme: %v, want ErrNotFound", c.name, err)
		}
	}
	if got, _ := u.store.GetTheme(ctx, id, u.id); got.Variables[roles[0]] != "#0000a0" {
		t.Error("a refused merge wrote")
	}
}

// TestCheckVariablesInput — row 86: the refusals of a variables input,
// each with its field, and the roles out of the current dictionary.
func TestCheckVariablesInput(t *testing.T) {
	role := roleKeys(t, 1)[0]
	for _, c := range []struct {
		name  string
		raw   any
		field string
		code  string
	}{
		{"absent", nil, "variables", ""},
		{"not an object", []any{"x"}, "variables", ""},
		{"empty", map[string]any{}, "variables", ""},
		{"value not a string", map[string]any{role: 1}, "variables." + role, ""},
		{"empty key", map[string]any{" ": "#fff"}, "variables", "invalid_variables"},
		{"key with a statement end", map[string]any{"--a;b": "#fff"}, "variables", "invalid_variables"},
		{"empty value", map[string]any{role: "  "}, "variables", "invalid_variables"},
		{"value with a tag", map[string]any{role: "<b>"}, "variables", "invalid_variables"},
		{"value too long", map[string]any{role: strings.Repeat("a", 300)}, "variables", "invalid_variables"},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, _, ie := CheckVariablesInput(c.raw)
			if ie == nil {
				t.Fatal("accepted")
			}
			if ie.Field != c.field || ie.Code != c.code || ie.Message == "" {
				t.Errorf("refusal %+v, want field %s code %q", ie, c.field, c.code)
			}
		})
	}
	patch, issues, ie := CheckVariablesInput(map[string]any{role: " #fff ", "--no-such-role": "#000"})
	if ie != nil {
		t.Fatalf("a valid input refused: %+v", ie)
	}
	if patch[role] != "#fff" {
		t.Errorf("the value is not canonical: %q", patch[role])
	}
	if len(issues) != 1 || issues[0].Key != "--no-such-role" || issues[0].Status != RoleUnknown {
		t.Errorf("roles out of the dictionary %+v, want --no-such-role unknown", issues)
	}
}

// TestDescribe — row 87: the schema, the active theme, the built-in
// choice, only the caller's themes, and the inspector selections within
// the limits with the count of the ones left out.
func TestDescribe(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	u := newThemeUser(t, pool)
	other := newThemeUser(t, pool)
	ctx := context.Background()
	other.theme(t, "theirs", "dark", map[string]string{})
	mine := u.theme(t, "mine", "light", map[string]string{})
	u.setPref(t, "custom", "dark", &mine)

	limits := DefaultInspectLimits()
	cache := NewInspectCache(limits)
	total := limits.DescribeMaxEntries + 3
	if total > limits.MaxEntriesPerUser {
		limits.MaxEntriesPerUser = total
		cache = NewInspectCache(limits)
	}
	for i := 0; i < total; i++ {
		if err := cache.Set(u.id, InspectSelection{Selector: fmt.Sprintf(".pick-%d", i)}); err != nil {
			t.Fatal(err)
		}
	}
	d, err := Describe(ctx, u.store, cache, u.id)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Schema) != len(TokenSchema) {
		t.Errorf("schema of %d sections, want %d", len(d.Schema), len(TokenSchema))
	}
	if d.ActiveTheme == nil || d.ActiveTheme.ID != mine || d.BuiltinPref != "dark" {
		t.Errorf("active %v, built-in %s; want %s and dark", d.ActiveTheme, d.BuiltinPref, mine)
	}
	if len(d.Themes) != 1 || d.Themes[0].ID != mine {
		t.Errorf("themes %v, want only the caller's", d.Themes)
	}
	if len(d.SelectedTargets) != limits.DescribeMaxEntries || d.SelectedTargetsOmitted != total-limits.DescribeMaxEntries {
		t.Errorf("%d selections, %d omitted; want %d and %d", len(d.SelectedTargets), d.SelectedTargetsOmitted,
			limits.DescribeMaxEntries, total-limits.DescribeMaxEntries)
	}
	if len(cache.Get(u.id)) != total {
		t.Error("describing removed selections from the cache")
	}

	if _, err := Describe(ctx, u.store, nil, uuid.New()); !errors.Is(err, ErrUserNotFound) {
		t.Errorf("a missing user: %v, want ErrUserNotFound", err)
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

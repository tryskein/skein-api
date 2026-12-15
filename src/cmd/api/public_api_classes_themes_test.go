package main

// public_api_classes_themes_test.go — the theme operations beyond the
// common classes, on the product server: forkTheme with and without
// Idempotency-Key, theme writes record no issue event, a repeated fields is
// refused, and the served document declares the Markdown of the guide and
// the bodies of the writes.

import (
	"maps"
	"net/http"
	"slices"
	"testing"

	"github.com/google/uuid"

	"skein-api/internal/apikeys"
)

func TestPublicAPIClasses_ThemesFork(t *testing.T) {
	w := newClassWorld(t)
	key := w.key(w.owner, levelKey(apikeys.LevelWrite))
	body := map[string]any{"source": "builtin-light", "name": w.fresh("theme")}
	fork := opCall{http.MethodPost, "/api/v1/me/themes", body, nil}

	// With Idempotency-Key a repeat is the first answer.
	h := map[string]string{"Idempotency-Key": "classes-" + uuid.NewString()}
	first := w.do(key, fork, "", h)
	if first.status != http.StatusCreated {
		t.Fatalf("first: %d %s", first.status, first.body)
	}
	again := w.do(key, fork, "", h)
	if again.status != http.StatusCreated || again.object(t)["id"] != first.object(t)["id"] ||
		again.header.Get("Location") != first.header.Get("Location") || first.header.Get("Location") == "" {
		t.Errorf("repeat %d %s Location %q; first %s Location %q", again.status, again.body, again.header.Get("Location"),
			first.body, first.header.Get("Location"))
	}

	// Without it the request runs again: the name is now taken.
	plain := w.do(key, opCall{http.MethodPost, "/api/v1/me/themes", map[string]any{"source": "builtin-dark", "name": w.fresh("theme")}, nil}, "", nil)
	if plain.status != http.StatusCreated {
		t.Fatalf("without the key: %d %s", plain.status, plain.body)
	}
	if a := w.do(key, fork, "", nil); a.status != http.StatusUnprocessableEntity || a.code() != "validation_error" {
		t.Errorf("the first body again without the key: %d %s, want 422 validation_error (name taken)", a.status, a.body)
	}
}

func TestPublicAPIClasses_ThemesWriteNoEvent(t *testing.T) {
	w := newClassWorld(t)
	key := w.key(w.owner, levelKey(apikeys.LevelWrite))
	for _, id := range []string{"forkTheme", "updateThemeVariables", "previewThemeVariables", "clearInspectSelections"} {
		t.Run(id, func(t *testing.T) {
			op := themeOp(t, id)
			c := w.call(op, w.p, key)
			since := w.lastEvent()
			if a := w.do(key, c, "", nil); !success(a.status) {
				t.Fatalf("%d %s", a.status, a.body)
			}
			w.wantNothingWritten(t, id, since)
		})
	}
}

func TestPublicAPIClasses_ThemesRepeatedFields(t *testing.T) {
	w := newClassWorld(t)
	key := w.key(w.owner, levelKey(apikeys.LevelRead))
	if a := w.do(key, opCall{http.MethodGet, "/api/v1/me/themes?fields=builtinPref&fields=builtinPref", nil, nil}, "", nil); a.status != http.StatusBadRequest || a.code() != "validation_error" {
		t.Errorf("describeThemes, fields twice: %d %s, want 400 validation_error", a.status, a.body)
	}
}

func TestPublicAPIClasses_ThemesDocument(t *testing.T) {
	w := newClassWorld(t)
	doc := servedDocument(t, w.h)
	guide := documentOperation(doc, http.MethodGet, "/api/v1/me/themes/guide")
	if guide == nil {
		t.Fatal("getThemeGuide is not in the served document")
	}
	if r := guide.Responses.Status(http.StatusOK); r == nil || r.Value == nil || r.Value.Content.Get("text/markdown") == nil {
		t.Error("getThemeGuide does not declare 200 text/markdown")
	}
	// The bodies are exactly what the decoder takes: the members required,
	// no other member, and variables with at least one role. name has no
	// maxLength: its limit is bytes after trimming, which a length of the
	// raw string cannot state.
	for _, c := range []struct {
		method, path string
		required     []string
		minProps     string // the member that must declare minProperties 1
	}{
		{http.MethodPost, "/api/v1/me/themes", []string{"name", "source"}, ""},
		{http.MethodPatch, "/api/v1/me/themes/{theme}", []string{"variables"}, "variables"},
		{http.MethodPost, "/api/v1/me/themes/preview", []string{"variables"}, "variables"},
	} {
		op := documentOperation(doc, c.method, c.path)
		if op == nil {
			t.Errorf("%s %s is not in the served document", c.method, c.path)
			continue
		}
		if op.RequestBody == nil || op.RequestBody.Value == nil || op.RequestBody.Value.Content.Get("application/json") == nil {
			t.Errorf("%s %s declares no JSON body", c.method, c.path)
			continue
		}
		ref := op.RequestBody.Value.Content.Get("application/json").Schema
		if ref == nil || ref.Value == nil {
			t.Errorf("%s %s: the body has no schema", c.method, c.path)
			continue
		}
		body := ref.Value
		if got := slices.Sorted(slices.Values(body.Required)); !slices.Equal(got, c.required) {
			t.Errorf("%s %s: required %v, want %v", c.method, c.path, got, c.required)
		}
		if ap := body.AdditionalProperties; ap.Has == nil || *ap.Has || ap.Schema != nil {
			t.Errorf("%s %s: the body does not refuse other members (additionalProperties %+v)", c.method, c.path, ap)
		}
		if got := slices.Sorted(maps.Keys(body.Properties)); !slices.Equal(got, c.required) {
			t.Errorf("%s %s: members %v, want %v", c.method, c.path, got, c.required)
		}
		if c.minProps != "" {
			if m := body.Properties[c.minProps]; m == nil || m.Value == nil || m.Value.MinProps != 1 {
				t.Errorf("%s %s: %s does not declare minProperties 1", c.method, c.path, c.minProps)
			}
		}
		if n := body.Properties["name"]; n != nil && n.Value != nil && n.Value.MaxLength != nil {
			t.Errorf("%s %s: name declares maxLength %d", c.method, c.path, *n.Value.MaxLength)
		}
	}
}

// themeOp is the literal row of a theme operation.
func themeOp(t *testing.T, id string) publicOp {
	t.Helper()
	for _, op := range publicOps {
		if op.id == id {
			return op
		}
	}
	t.Fatalf("%s is not in publicOps", id)
	return publicOp{}
}

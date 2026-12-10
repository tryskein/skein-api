package imports_test

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"

	"skein-api/internal/imports"
)

// compileManifestSchema compiles the served bytes of the v1 schema with the
// dialect the schema declares.
func compileManifestSchema(t *testing.T) *jsonschema.Schema {
	t.Helper()
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(imports.ManifestSchemaV1()))
	if err != nil {
		t.Fatalf("the manifest schema is not JSON: %v", err)
	}
	const url = "urn:skein-import:v1:manifest"
	comp := jsonschema.NewCompiler()
	if err := comp.AddResource(url, doc); err != nil {
		t.Fatalf("add the manifest schema: %v", err)
	}
	schema, err := comp.Compile(url)
	if err != nil {
		t.Fatalf("compile the manifest schema: %v", err)
	}
	return schema
}

func decodeInstance(t *testing.T, raw []byte) any {
	t.Helper()
	v, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("instance is not JSON: %v", err)
	}
	return v
}

// TestManifestSchema_AcceptsReferences — SC-008: the schema accepts the
// served example and the reference manifests of SC-001, SC-010 and the custom
// id mode.
func TestManifestSchema_AcceptsReferences(t *testing.T) {
	schema := compileManifestSchema(t)
	cases := map[string][]byte{"served example": imports.ExampleV1()}
	for _, name := range []string{"sc001-scale.json", "sc010-tree.json", "custom-roots.json"} {
		raw, err := os.ReadFile(filepath.Join("testdata", name))
		if err != nil {
			t.Fatalf("read fixture %s: %v", name, err)
		}
		cases[name] = raw
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			if err := schema.Validate(decodeInstance(t, raw)); err != nil {
				t.Errorf("the schema refuses %s: %v", name, err)
			}
		})
	}
}

// validManifest is the smallest manifest the format accepts in full: one
// item without a parent and one with, an edge to an item and an edge to an
// existing issue.
func validManifest() map[string]any {
	return map[string]any{
		"schema":   "skein-import/v1",
		"importId": "probe-1",
		"project":  "probe",
		"items": []any{
			map[string]any{"key": "a", "type": "epic", "title": "A"},
			map[string]any{"key": "b", "parent": "a", "type": "task", "title": "B"},
		},
		"edges": []any{
			map[string]any{"from": "b", "to": "a", "type": "related"},
			map[string]any{"from": "b", "toId": "probe-9", "type": "blocks"},
		},
	}
}

func item(m map[string]any, i int) map[string]any { return m["items"].([]any)[i].(map[string]any) }
func edge(m map[string]any, i int) map[string]any { return m["edges"].([]any)[i].(map[string]any) }

// TestManifestSchema_Rejects — FR-001…FR-004: a manifest without each
// required member, with a member outside the closed sets, or with both to
// and toId on an edge is refused; null counts as an absent member. The
// schema refuses no less and no more than the server on keys (Unicode
// whitespace at an edge), titles (length after trimming), component ids and
// gates (waits-for only).
func TestManifestSchema_Rejects(t *testing.T) {
	schema := compileManifestSchema(t)

	validate := func(t *testing.T, m map[string]any) ([]byte, error) {
		t.Helper()
		raw, err := json.Marshal(m)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		return raw, schema.Validate(decodeInstance(t, raw))
	}
	if _, err := validate(t, validManifest()); err != nil {
		t.Fatalf("the base manifest of the table is refused: %v", err)
	}

	const invalidComponentCase = "component id that is not a UUID"
	refused := []struct {
		name   string
		mutate func(m map[string]any)
	}{
		{"no schema", func(m map[string]any) { delete(m, "schema") }},
		{"no importId", func(m map[string]any) { delete(m, "importId") }},
		{"no project", func(m map[string]any) { delete(m, "project") }},
		{"no items", func(m map[string]any) { delete(m, "items") }},
		{"empty items", func(m map[string]any) { m["items"] = []any{} }},
		{"item without key", func(m map[string]any) { delete(item(m, 0), "key") }},
		{"item without type", func(m map[string]any) { delete(item(m, 0), "type") }},
		{"item without title", func(m map[string]any) { delete(item(m, 0), "title") }},
		{"edge without from", func(m map[string]any) { delete(edge(m, 0), "from") }},
		{"edge without type", func(m map[string]any) { delete(edge(m, 0), "type") }},
		{"edge without to and toId", func(m map[string]any) { delete(edge(m, 0), "to") }},
		{"edge with to and toId", func(m map[string]any) { edge(m, 0)["toId"] = "probe-9" }},
		{"unknown schema", func(m map[string]any) { m["schema"] = "skein-import/v2" }},
		{"top-level member outside the set", func(m map[string]any) { m["metadata"] = map[string]any{} }},
		{"item member outside the set", func(m map[string]any) { item(m, 0)["idMode"] = "custom" }},
		{"item member standing", func(m map[string]any) { item(m, 0)["standing"] = true }},
		{"edge member outside the set", func(m map[string]any) { edge(m, 0)["force"] = true }},
		{"root member outside the set", func(m map[string]any) { m["root"] = map[string]any{"id": "probe-1"} }},
		{"importId of 65 characters", func(m map[string]any) {
			m["importId"] = "a234567890123456789012345678901234567890123456789012345678901234x"
		}},
		{"importId with a non-ASCII letter", func(m map[string]any) { m["importId"] = "importé" }},
		{"key with leading space", func(m map[string]any) { item(m, 0)["key"] = " a" }},
		{"key with a control character", func(m map[string]any) { item(m, 0)["key"] = "a\tb" }},
		{"key with a no-break space at the start", func(m map[string]any) { item(m, 0)["key"] = "\u00a0a" }},
		{"key with a no-break space at the end", func(m map[string]any) { item(m, 0)["key"] = "a\u00a0" }},
		{"title of spaces only", func(m map[string]any) { item(m, 0)["title"] = "   " }},
		{"title of Unicode whitespace only", func(m map[string]any) { item(m, 0)["title"] = "\u00a0\u3000\t" }},
		{invalidComponentCase, func(m map[string]any) {
			item(m, 0)["componentIds"] = []any{"z62f5f87-83ea-4bf2-ae05-d0c9956f77b1"}
		}},
		{"gate on a blocks edge", func(m map[string]any) { edge(m, 1)["gate"] = "all-children" }},
		{"edge of type parent-child", func(m map[string]any) { edge(m, 0)["type"] = "parent-child" }},
	}
	for _, c := range refused {
		t.Run(c.name, func(t *testing.T) {
			m := validManifest()
			c.mutate(m)
			raw, err := validate(t, m)
			if err == nil {
				t.Error("the schema accepts it")
			}
			if c.name == invalidComponentCase {
				_, diagnostics := imports.Parse(raw)
				if len(diagnostics) != 1 || diagnostics[0].Code != "validation_error" || diagnostics[0].Path != "items[0].componentIds[0]" {
					t.Errorf("the parser reported %+v, want the invalid component ID", diagnostics)
				}
			}
		})
	}

	accepted := []struct {
		name   string
		mutate func(m map[string]any)
	}{
		{"null optional members", func(m map[string]any) {
			m["root"] = nil
			item(m, 0)["description"] = nil
			item(m, 0)["priority"] = nil
			item(m, 0)["status"] = nil
			edge(m, 1)["gate"] = nil
		}},
		{"null to beside toId", func(m map[string]any) { edge(m, 1)["to"] = nil }},
		{"importId of 64 characters", func(m map[string]any) {
			m["importId"] = "a234567890123456789012345678901234567890123456789012345678901234"
		}},
		{"key with a no-break space inside", func(m map[string]any) {
			item(m, 0)["key"] = "a\u00a0b"
			item(m, 1)["parent"] = "a\u00a0b"
			edge(m, 0)["to"] = "a\u00a0b"
		}},
		{"title of 1000 characters after a leading space", func(m map[string]any) {
			item(m, 0)["title"] = " " + strings.Repeat("x", 1000)
		}},
		{"component id that is a UUID", func(m map[string]any) {
			item(m, 0)["componentIds"] = []any{"0f8fad5b-d9cb-469f-a165-70867728950e"}
		}},
		{"gate on a waits-for edge", func(m map[string]any) {
			edge(m, 1)["type"] = "waits-for"
			edge(m, 1)["gate"] = "any-children"
		}},
		{"null gate on a blocks edge", func(m map[string]any) { edge(m, 1)["gate"] = nil }},
	}
	for _, c := range accepted {
		t.Run(c.name, func(t *testing.T) {
			m := validManifest()
			c.mutate(m)
			if _, err := validate(t, m); err != nil {
				t.Errorf("the schema refuses it: %v", err)
			}
		})
	}
}

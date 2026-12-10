package imports

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"
)

// item is one item of a test manifest, as JSON members without braces.
func item(members string) string { return "{" + members + "}" }

// manifest builds a version 1 manifest: the top-level members after schema,
// then the items and the edges as JSON arrays of their elements.
func manifest(top string, items []string, edges []string) string {
	var b strings.Builder
	b.WriteString(`{"schema":"skein-import/v1"`)
	if top != "" {
		b.WriteString("," + top)
	}
	if items != nil {
		b.WriteString(`,"items":[` + strings.Join(items, ",") + "]")
	}
	if edges != nil {
		b.WriteString(`,"edges":[` + strings.Join(edges, ",") + "]")
	}
	b.WriteString("}")
	return b.String()
}

const topOK = `"importId":"imp-1","project":"demo"`

func okItem(key string) string {
	return item(`"key":` + quote(key) + `,"type":"task","title":"T"`)
}

func quote(s string) string {
	raw, _ := json.Marshal(s)
	return string(raw)
}

type found struct {
	code, path, key string
}

func foundOf(d []Diagnostic) []found {
	out := make([]found, 0, len(d))
	for _, x := range d {
		out = append(out, found{x.Code, x.Path, x.Key})
	}
	return out
}

func sameFound(t *testing.T, got []Diagnostic, want []found) {
	t.Helper()
	g := foundOf(got)
	if len(g) != len(want) {
		t.Fatalf("got %d findings %+v, want %d %+v", len(g), g, len(want), want)
	}
	for i := range want {
		if g[i] != want[i] {
			t.Errorf("finding %d = %+v, want %+v", i, g[i], want[i])
		}
	}
}

// TestParse_DefectClasses — matrix row 8 (FR-001…FR-005, FR-004, US-2): each
// class of defect of the parse gives its code at its path, as FR-005 and
// the edge table name them; a valid file gives none.
func TestParse_DefectClasses(t *testing.T) {
	key100 := strings.Repeat("ж", 100)
	key101 := strings.Repeat("ж", 101)
	id64 := strings.Repeat("a", 59) + "AZz.:"
	id65 := strings.Repeat("a", 65)
	composed := "é"    // é as one code point
	decomposed := "é" // e + combining acute accent

	cases := []struct {
		name string
		in   string
		want []found
	}{
		{"valid", manifest(topOK, []string{okItem("a")}, nil), nil},
		{"unknown top-level member",
			manifest(topOK+`,"extra":1`, []string{okItem("a")}, nil),
			[]found{{"unknown_field", "extra", ""}}},
		{"unknown item member",
			manifest(topOK, []string{item(`"key":"a","type":"task","title":"T","standing":true`)}, nil),
			[]found{{"unknown_field", "items[0].standing", "a"}}},
		{"unknown edge member",
			manifest(topOK, []string{okItem("a"), okItem("b")}, []string{`{"from":"a","to":"b","type":"blocks","reason":"x"}`}),
			[]found{{"unknown_field", "edges[0].reason", "a"}}},
		{"unknown member of root",
			manifest(topOK+`,"root":{"parentId":"demo-1","projectId":"x"}`, []string{okItem("a")}, nil),
			[]found{{"unknown_field", "root.projectId", ""}}},
		{"duplicate top-level member",
			manifest(`"importId":"imp-1","project":"demo","project":"other"`, []string{okItem("a")}, nil),
			[]found{{"duplicate_json_field", "project", ""}}},
		{"duplicate member of an item",
			manifest(topOK, []string{item(`"key":"a","type":"task","title":"T","title":"U"`)}, nil),
			[]found{{"duplicate_json_field", "items[0].title", "a"}}},
		{"duplicate member nested in root",
			manifest(topOK+`,"root":{"parentId":"demo-1","parentId":"demo-2"}`, []string{okItem("a")}, nil),
			[]found{{"duplicate_json_field", "root.parentId", ""}}},
		{"duplicate member of an edge",
			manifest(topOK, []string{okItem("a"), okItem("b")}, []string{`{"from":"a","to":"b","type":"blocks","type":"related"}`}),
			[]found{{"duplicate_json_field", "edges[0].type", "a"}}},
		{"schema missing: only schema_unsupported, items not checked",
			`{"importId":"imp-1","project":"demo","items":[{"key":"a","bogus":1}]}`,
			[]found{{"schema_unsupported", "schema", ""}}},
		{"schema unknown: only schema_unsupported, items not checked",
			`{"schema":"skein-import/v2","importId":"","items":[{"key":"a","bogus":1}]}`,
			[]found{{"schema_unsupported", "schema", ""}}},
		{"schema null counts as absent",
			`{"schema":null,"importId":"imp-1","project":"demo","items":[]}`,
			[]found{{"schema_unsupported", "schema", ""}}},
		{"null members count as absent",
			manifest(topOK+`,"root":null`, []string{item(`"key":"a","type":"task","title":"T","parent":null,"id":null,"description":null,"labels":null,"priority":null,"status":null,"closeTarget":null,"componentIds":null,"kind":null`)}, nil),
			nil},
		{"edges null counts as absent",
			`{"schema":"skein-import/v1",` + topOK + `,"items":[` + okItem("a") + `],"edges":null}`,
			nil},
		{"required member null counts as absent",
			manifest(topOK, []string{item(`"key":"a","type":"task","title":null`)}, nil),
			[]found{{"validation_error", "items[0].title", "a"}}},
		{"importId empty",
			manifest(`"importId":"","project":"demo"`, []string{okItem("a")}, nil),
			[]found{{"validation_error", "importId", ""}}},
		{"importId of 64 characters", manifest(`"importId":"`+id64+`","project":"demo"`, []string{okItem("a")}, nil), nil},
		{"importId of 65 characters",
			manifest(`"importId":"`+id65+`","project":"demo"`, []string{okItem("a")}, nil),
			[]found{{"validation_error", "importId", ""}}},
		{"importId not ASCII",
			manifest(`"importId":"импорт","project":"demo"`, []string{okItem("a")}, nil),
			[]found{{"validation_error", "importId", ""}}},
		{"importId with a character outside the set",
			manifest(`"importId":"/ab","project":"demo"`, []string{okItem("a")}, nil),
			[]found{{"validation_error", "importId", ""}}},
		{"key of 100 characters", manifest(topOK, []string{okItem(key100)}, nil), nil},
		{"key of 101 characters",
			manifest(topOK, []string{okItem(key101)}, nil),
			[]found{{"validation_error", "items[0].key", ""}}},
		{"key with a control character",
			manifest(topOK, []string{okItem("a\u0001b")}, nil),
			[]found{{"validation_error", "items[0].key", ""}}},
		{"key with leading whitespace",
			manifest(topOK, []string{okItem(" a")}, nil),
			[]found{{"validation_error", "items[0].key", ""}}},
		{"key with trailing no-break space",
			manifest(topOK, []string{okItem("a ")}, nil),
			[]found{{"validation_error", "items[0].key", ""}}},
		{"keys equal in NFC are one key",
			manifest(topOK, []string{okItem(composed), okItem(decomposed)}, nil),
			[]found{{"duplicate_key", "items[1].key", composed}}},
		{"duplicate key",
			manifest(topOK, []string{okItem("a"), okItem("b"), okItem("a")}, nil),
			[]found{{"duplicate_key", "items[2].key", "a"}}},
		{"items empty",
			manifest(topOK, []string{}, nil),
			[]found{{"validation_error", "items", ""}}},
		{"items missing",
			manifest(topOK, nil, nil),
			[]found{{"validation_error", "items", ""}}},
		{"required top-level members missing",
			manifest("", []string{okItem("a")}, nil),
			[]found{{"validation_error", "importId", ""}, {"validation_error", "project", ""}}},
		{"edge with neither to nor toId",
			manifest(topOK, []string{okItem("a")}, []string{`{"from":"a","type":"blocks"}`}),
			[]found{{"validation_error", "edges[0]", "a"}}},
		{"edge with both to and toId",
			manifest(topOK, []string{okItem("a"), okItem("b")}, []string{`{"from":"a","to":"b","toId":"demo-1","type":"blocks"}`}),
			[]found{{"validation_error", "edges[0]", "a"}}},
		{"edge of type parent-child",
			manifest(topOK, []string{okItem("a"), okItem("b")}, []string{`{"from":"a","to":"b","type":"parent-child"}`}),
			[]found{{"validation_error", "edges[0].type", "a"}}},
		{"item of an unknown type",
			manifest(topOK, []string{item(`"key":"a","type":"story","title":"T"`)}, nil),
			[]found{{"validation_error", "items[0].type", "a"}}},
		{"status blocked is not writable",
			manifest(topOK, []string{item(`"key":"a","type":"task","title":"T","status":"blocked"`)}, nil),
			[]found{{"validation_error", "items[0].status", "a"}}},
		{"priority out of range and not an integer",
			manifest(topOK, []string{item(`"key":"a","type":"task","title":"T","priority":5`), item(`"key":"b","type":"task","title":"T","priority":1.5`)}, nil),
			[]found{{"validation_error", "items[0].priority", "a"}, {"validation_error", "items[1].priority", "b"}}},
		{"title of whitespace only",
			manifest(topOK, []string{item(`"key":"a","type":"task","title":"   "`)}, nil),
			[]found{{"validation_error", "items[0].title", "a"}}},
		{"component id not in canonical UUID form",
			manifest(topOK, []string{item(`"key":"a","type":"task","title":"T","componentIds":["562f5f8783ea4bf2ae05d0c9956f77b1"]`)}, nil),
			[]found{{"validation_error", "items[0].componentIds[0]", "a"}}},
		{"member of the wrong type",
			manifest(topOK, []string{item(`"key":"a","type":"task","title":"T","unassigned":"yes"`)}, nil),
			[]found{{"validation_error", "items[0].unassigned", "a"}}},
		{"assignee together with unassigned:true",
			manifest(topOK, []string{item(`"key":"a","type":"task","title":"T","assignee":" bob ","unassigned":true`)}, nil),
			[]found{{"validation_error", "items[0].unassigned", "a"}}},
		{"blank assignee with unassigned:true",
			manifest(topOK, []string{item(`"key":"a","type":"task","title":"T","assignee":"  ","unassigned":true`)}, nil),
			nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, got := Parse([]byte(tc.in))
			sameFound(t, got, tc.want)
			if tc.name == "title of whitespace only" && !strings.Contains(got[0].Reason, "besides leading and trailing whitespace") {
				t.Errorf("the blank title has reason %q, want the title length diagnostic", got[0].Reason)
			}
		})
	}
}

// TestParse_DuplicateKeyOfItsElement — INV-22: a duplicate_json_field
// inside an element carries the key of that element, also when the element
// belongs to a repeated top-level items or edges array, whose elements are
// dropped: the accepted array's element at the same index has another key.
func TestParse_DuplicateKeyOfItsElement(t *testing.T) {
	cases := []struct {
		name, in, path, key string
	}{
		{"in a repeated items array",
			`{"schema":"skein-import/v1",` + topOK + `,"items":[` + okItem("a") + `],` +
				`"items":[` + item(`"key":"b","type":"task","title":"T","title":"U"`) + `]}`,
			"items[0].title", "b"},
		{"in a repeated edges array",
			`{"schema":"skein-import/v1",` + topOK + `,"items":[` + okItem("a") + `,` + okItem("b") + `],` +
				`"edges":[{"from":"a","to":"b","type":"blocks"}],` +
				`"edges":[{"from":"b","to":"a","type":"blocks","type":"related"}]}`,
			"edges[0].type", "b"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, got := Parse([]byte(tc.in))
			var inner []found
			for _, f := range foundOf(got) {
				if f.code == "duplicate_json_field" && f.path == tc.path {
					inner = append(inner, f)
				}
			}
			if len(inner) != 1 || inner[0].key != tc.key {
				t.Fatalf("duplicate_json_field at %s: %+v (all: %+v), want one with the key %q of its own element",
					tc.path, inner, foundOf(got), tc.key)
			}
		})
	}
}

// TestParse_AssigneeAsCreate — FR-007: assignee and unassigned read as
// skein_create reads them: the assignee trimmed, a blank one absent.
func TestParse_AssigneeAsCreate(t *testing.T) {
	m, d := Parse([]byte(manifest(topOK, []string{
		item(`"key":"a","type":"task","title":"T","assignee":"  bob  "`),
		item(`"key":"b","type":"task","title":"T","assignee":" \t "`),
		item(`"key":"c","type":"task","title":"T","assignee":"","unassigned":false`),
	}, nil)))
	sameFound(t, d, nil)
	if a := m.Items[0].Assignee; a == nil || *a != "bob" {
		t.Errorf("assignee of a = %v, want bob trimmed", a)
	}
	for _, i := range []int{1, 2} {
		if a := m.Items[i].Assignee; a != nil {
			t.Errorf("assignee of item %d = %q, want none for a blank value", i, *a)
		}
	}
}

// TestParse_NullManifestMembers — FR-002: null equals absence, so the
// manifest read from a file with null members equals the one read without
// them.
func TestParse_NullManifestMembers(t *testing.T) {
	withNull := `{"schema":"skein-import/v1",` + topOK + `,"root":{"parentId":null},"items":[{"key":"a","type":"task","title":"T","parent":null,"status":null,"labels":null,"reviewRequired":null}],"edges":null}`
	m, d := Parse([]byte(withNull))
	sameFound(t, d, nil)
	if m.RootParentID != "" || len(m.Edges) != 0 {
		t.Errorf("root.parentId %q, edges %d: want both absent", m.RootParentID, len(m.Edges))
	}
	it := m.Items[0]
	if it.Parent != "" || it.Status != "" || it.Labels != nil || it.WantsReview != nil {
		t.Errorf("item %+v: null members must read as absent", it)
	}
}

// TestParse_InvalidJSON — FR-005: malformed JSON is one finding, invalid_json,
// with the line and column of the byte that broke it.
func TestParse_InvalidJSON(t *testing.T) {
	cases := []struct {
		name         string
		in           string
		line, column int
		reason       string
	}{
		{"bad value", "{\n  \"schema\": \"skein-import/v1\",\n  \"importId\": x\n}", 3, 15, "not valid JSON"},
		{"trailing comma", `{"schema":"skein-import/v1",}`, 1, 29, "not valid JSON"},
		{"truncated", `{"schema": "skein-import/v1"`, 1, 29, "ends before its JSON value does"},
		{"data after the value", "{}\n x", 2, 2, "data after its JSON value"},
		{"empty file", "", 1, 1, "ends before its JSON value does"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m, d := Parse([]byte(tc.in))
			if m != nil {
				t.Error("a manifest was returned for malformed JSON")
			}
			if len(d) != 1 {
				t.Fatalf("got %d findings %+v, want exactly one", len(d), foundOf(d))
			}
			if d[0].Code != "invalid_json" || d[0].Line != tc.line || d[0].Column != tc.column {
				t.Errorf("got %s at %d:%d, want invalid_json at %d:%d", d[0].Code, d[0].Line, d[0].Column, tc.line, tc.column)
			}
			if !strings.Contains(d[0].Reason, tc.reason) {
				t.Errorf("got reason %q, want it to mention %q", d[0].Reason, tc.reason)
			}
		})
	}
}

// TestParse_InvalidUTF8 — matrix row 8 (FR-005, RFC 8259 8.1): a byte that
// is not UTF-8 inside a string is one invalid_json finding at its position,
// not a silent U+FFFD; an encoded U+FFFD is an ordinary character; of a
// syntax error and a bad byte the earlier one is the finding.
func TestParse_InvalidUTF8(t *testing.T) {
	cases := []struct {
		name         string
		in           string
		line, column int
	}{
		{"bad byte in a string", "{\n\"schema\":\"skein-import/v1\",\n\"project\":\"ж\xffx\"}", 3, 13},
		{"truncated sequence", "{\"schema\":\"\xd0\"}", 1, 12},
		{"bad byte after a syntax error", "{\"schema\": x \"\xff\"}", 1, 12},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m, d := Parse([]byte(tc.in))
			if m != nil {
				t.Error("a manifest was returned for a file that is not UTF-8")
			}
			if len(d) != 1 {
				t.Fatalf("got %d findings %+v, want exactly one", len(d), foundOf(d))
			}
			if d[0].Code != "invalid_json" || d[0].Line != tc.line || d[0].Column != tc.column {
				t.Errorf("got %s at %d:%d, want invalid_json at %d:%d", d[0].Code, d[0].Line, d[0].Column, tc.line, tc.column)
			}
		})
	}

	t.Run("encoded U+FFFD is accepted", func(t *testing.T) {
		in := manifest(topOK, []string{item(`"key":"a\uFFFD","type":"task","title":"T \ufffd"`),
			item(`"key":"b","type":"task","title":"` + "\uFFFD" + `"`)}, nil)
		m, d := Parse([]byte(in))
		if len(d) != 0 {
			t.Fatalf("got findings %+v for valid UTF-8 with U+FFFD", foundOf(d))
		}
		if m.Items[1].Title != "\uFFFD" {
			t.Errorf("title = %q, want the U+FFFD character", m.Items[1].Title)
		}
	})
}

// scrambled is a file whose defects appear in the file in another order
// than INV-22 lists them: edges first, then items, then a top-level member.
func scrambled() string {
	return `{"schema":"skein-import/v1",
"edges":[{"from":"a","to":"b","type":"nope"},{"from":"a","type":"blocks"}],
"items":[{"key":"a","type":"task","title":"T","x":1},{"key":"b","type":"bad","title":"T","y":2,"z":3},{"key":"a","type":"task","title":"T"}],
"importId":"bad id","project":"demo","extra":true}`
}

// TestParse_OrderAndRepeat — matrix row 9 (INV-22): the same file twice
// gives byte for byte the same report, ordered top level, then items by
// index, then edges by index, whatever the order in the file.
func TestParse_OrderAndRepeat(t *testing.T) {
	in := []byte(scrambled())
	_, first := Parse(in)
	want := []found{
		{"validation_error", "importId", ""},
		{"unknown_field", "extra", ""},
		{"unknown_field", "items[0].x", "a"},
		{"validation_error", "items[1].type", "b"},
		{"unknown_field", "items[1].y", "b"},
		{"unknown_field", "items[1].z", "b"},
		{"duplicate_key", "items[2].key", "a"},
		{"validation_error", "edges[0].type", "a"},
		{"validation_error", "edges[1]", "a"},
	}
	sameFound(t, first, want)

	firstErrs, _ := ReportErrors(first)
	wantBytes, err := json.Marshal(firstErrs)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 20; i++ {
		_, again := Parse(in)
		errs, _ := ReportErrors(again)
		raw, _ := json.Marshal(errs)
		if string(raw) != string(wantBytes) {
			t.Fatalf("parse %d differs:\n%s\nwant\n%s", i+2, raw, wantBytes)
		}
	}
}

// TestParse_OrderWithinElement — matrix row 9 (INV-22): the findings of one
// element follow the order of its members in the file, whatever check found
// them; a missing member comes after the members the element has; a
// repeated member is found where it repeats and carries the key of its
// element; the check of the graph keeps the same order.
func TestParse_OrderWithinElement(t *testing.T) {
	in := manifest(topOK, []string{
		item(`"title":5,"zzz":1,"type":"bad","labels":[""],"title":"again"`),
		item(`"closeTarget":"nope","key":"b","type":"task","title":"T","parent":"none","key":"b2"`),
	}, []string{
		`{"toId":"demo-1","from":"b","to":"b","type":"blocks"}`,
	})
	_, d := Parse([]byte(in))
	sameFound(t, d, []found{
		{"validation_error", "items[0].title", ""},
		{"unknown_field", "items[0].zzz", ""},
		{"validation_error", "items[0].type", ""},
		{"validation_error", "items[0].labels[0]", ""},
		{"duplicate_json_field", "items[0].title", ""},
		{"validation_error", "items[0].key", ""},
		{"duplicate_json_field", "items[1].key", "b"},
		{"validation_error", "edges[0]", "b"},
	})
	if got := d[0].Reason; !strings.Contains(got, "must be a string") {
		t.Errorf("the numeric title has reason %q, want a string type diagnostic", got)
	}

	m, d := Parse([]byte(manifest(topOK, []string{
		item(`"closeTarget":"nope","closeOutcome":"duplicate","status":"closed","key":"b","type":"task","title":"T","parent":"none"`),
	}, nil)))
	if len(d) != 0 {
		t.Fatalf("parse findings %+v, want none", foundOf(d))
	}
	g := CheckGraph(m, GraphOptions{})
	sameFound(t, g.Diagnostics, []found{
		{"unknown_key", "items[0].closeTarget", "b"},
		{"unknown_key", "items[0].parent", "b"},
	})
}

// TestDiagnostic_BriefFitsWithMarker — matrix row 9 (INV-22): in the MCP
// form a finding with a key of 100 four-byte characters is at most 200
// bytes, its key cut at a character boundary and marked, the report form
// keeps the key whole.
func TestDiagnostic_BriefFitsWithMarker(t *testing.T) {
	long := strings.Repeat("𝔸", 100)
	_, d := Parse([]byte(manifest(topOK, []string{okItem(long), okItem(long)}, nil)))
	sameFound(t, d, []found{{"duplicate_key", "items[1].key", long}})

	b := d[0].Brief()
	raw, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) > 200 {
		t.Errorf("brief form is %d bytes, want at most 200: %s", len(raw), raw)
	}
	if !b.Truncated {
		t.Error("brief form of a cut key has no truncation marker")
	}
	if !utf8.ValidString(b.Key) || !strings.HasSuffix(b.Key, "…") {
		t.Errorf("brief key %q: want valid UTF-8 ending with …", b.Key)
	}
	if !strings.HasPrefix(long, strings.TrimSuffix(b.Key, "…")) || b.Key == "…" {
		t.Errorf("brief key %q is not a non-empty prefix of the key", b.Key)
	}
	if b.Code != "duplicate_key" || b.Path != "items[1].key" {
		t.Errorf("brief form lost code or path: %+v", b)
	}
	if r := d[0].Report(); r.Key != long {
		t.Error("report form must keep the whole key")
	}

	atLimit := Diagnostic{Code: "duplicate_key", Path: "items[1].key", Key: strings.Repeat("a", 100), Reason: strings.Repeat("x", 33)}
	brief := atLimit.Brief()
	if brief.Truncated || brief.Key != atLimit.Key || brief.Reason != atLimit.Reason {
		t.Errorf("a finding that fits is cut: %+v", brief)
	}
	if raw, err := json.Marshal(brief); err != nil || len(raw) != 200 {
		t.Errorf("the complete brief has %d bytes (%v), want exactly 200", len(raw), err)
	}
}

// TestDiagnostic_BriefCutsLongPath — matrix row 9 (INV-22): a path built
// from a long member name of the file (unknown_field, duplicate_json_field)
// with a short key is cut at a character boundary and marked, so the MCP
// form, as compact JSON, stays within 200 bytes; the key stays whole and the
// report keeps the whole path.
func TestDiagnostic_BriefCutsLongPath(t *testing.T) {
	name := strings.Repeat("ж", 300)
	in := manifest(topOK+`,`+quote(name)+`:1,`+quote(name)+`:2`,
		[]string{item(`"key":"k","type":"task","title":"T",` + quote(name) + `:1`)}, nil)
	_, d := Parse([]byte(in))
	sameFound(t, d, []found{
		{"unknown_field", name, ""},
		{"duplicate_json_field", name, ""},
		{"unknown_field", "items[0]." + name, "k"},
	})
	for _, x := range d {
		b := x.Brief()
		raw, err := json.Marshal(b)
		if err != nil {
			t.Fatal(err)
		}
		if len(raw) > MaxBriefBytes {
			t.Errorf("%s at %.20s…: brief form is %d bytes, want at most %d", x.Code, x.Path, len(raw), MaxBriefBytes)
		}
		if !b.Truncated {
			t.Errorf("%s: a cut path has no truncation marker", x.Code)
		}
		if !utf8.ValidString(b.Path) || !strings.HasSuffix(b.Path, "…") ||
			!strings.HasPrefix(x.Path, strings.TrimSuffix(b.Path, "…")) {
			t.Errorf("%s: brief path %q is not a marked prefix of the path", x.Code, b.Path)
		}
		if b.Key != x.Key || b.Code != x.Code || b.Reason != x.Reason {
			t.Errorf("%s: brief form changed more than the path: %+v", x.Code, b)
		}
		if x.Report().Path != x.Path {
			t.Errorf("%s: report form must keep the whole path", x.Code)
		}
	}
}

// TestDiagnostic_CycleForms — matrix row 9 (INV-22): a cycle of 15 keys shows
// at most 10 with "N more" in the report, keys whole; the MCP form stays
// within 200 bytes with a marker and counts what it does not show.
func TestDiagnostic_CycleForms(t *testing.T) {
	var cycle []string
	for i := 1; i <= 15; i++ {
		cycle = append(cycle, fmt.Sprintf("node-with-a-long-key-%02d", i))
	}
	d := Diagnostic{Code: "parent_cycle", Path: "items[0].parent", Key: cycle[0], Reason: "the parents form a cycle", Cycle: cycle}

	r := d.Report()
	if len(r.Cycle) != 10 || r.CycleMore != 5 {
		t.Fatalf("report cycle shows %d keys and %d more, want 10 and 5", len(r.Cycle), r.CycleMore)
	}
	for i, k := range r.Cycle {
		if k != cycle[i] {
			t.Errorf("report cycle key %d = %q, want %q whole", i, k, cycle[i])
		}
	}

	b := d.Brief()
	raw, _ := json.Marshal(b)
	if len(raw) > 200 {
		t.Errorf("brief cycle is %d bytes, want at most 200: %s", len(raw), raw)
	}
	if !b.Truncated || len(b.Cycle)+b.CycleMore != 15 {
		t.Errorf("brief cycle shows %d keys and %d more (truncated %t), want a marker and 15 in all", len(b.Cycle), b.CycleMore, b.Truncated)
	}
	for _, k := range b.Cycle {
		if !utf8.ValidString(k) {
			t.Errorf("brief cycle key %q is not valid UTF-8", k)
		}
	}
}

// TestParse_SizeLimits — matrix row 9 (INV-14): items, edges and depth past
// their limits are import_too_large before any check of the elements; at
// the limit the file passes.
func TestParse_SizeLimits(t *testing.T) {
	// The public import limits in docs/public-api.md set the test boundaries.
	const (
		itemLimit     = 1000
		edgeLimit     = 3000
		depthLimit    = 16
		manifestLimit = 10 << 20
	)
	bad := item(`"key":"x","type":"bad","title":"T","bogus":1`)

	items := func(n int, el func(i int) string) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = el(i)
		}
		return out
	}
	keyed := func(i int) string { return okItem(fmt.Sprintf("k%d", i)) }

	t.Run("items past the limit", func(t *testing.T) {
		in := manifest(topOK, append(items(itemLimit, keyed), bad), nil)
		m, d := Parse([]byte(in))
		// Only the importId is read, for the report (sk-1208).
		if m == nil || !m.Unchecked || m.ImportID != "imp-1" || m.Project != "" || len(m.Items) != 0 {
			t.Errorf("past the limit the manifest is %+v, want unchecked with importId imp-1 alone", m)
		}
		sameFound(t, d, []found{{"import_too_large", "items", ""}})
	})
	t.Run("an invalid importId past the limit", func(t *testing.T) {
		in := manifest(`"importId":"bad id","project":"demo"`, append(items(MaxItems, keyed), bad), nil)
		m, d := Parse([]byte(in))
		if m == nil || m.ImportID != "" {
			t.Errorf("past the limit with an invalid importId the manifest is %+v, want no importId", m)
		}
		sameFound(t, d, []found{{"import_too_large", "items", ""}})
	})
	t.Run("items at the limit", func(t *testing.T) {
		_, d := Parse([]byte(manifest(topOK, items(itemLimit, keyed), nil)))
		sameFound(t, d, nil)
	})
	t.Run("edges past the limit", func(t *testing.T) {
		edge := func(int) string { return `{"from":"a","to":"b","type":"nope"}` }
		in := manifest(topOK, []string{okItem("a"), okItem("b")}, items(edgeLimit+1, edge))
		m, d := Parse([]byte(in))
		if m == nil || !m.Unchecked || m.ImportID != "imp-1" || len(m.Items) != 0 || len(m.Edges) != 0 {
			t.Errorf("past the limit the manifest is %+v, want unchecked with importId imp-1 alone", m)
		}
		sameFound(t, d, []found{{"import_too_large", "edges", ""}})
		if want := fmt.Sprintf("more than %d elements", edgeLimit); len(d) == 1 && !strings.Contains(d[0].Reason, want) {
			t.Errorf("the edge limit diagnostic has reason %q, want it to mention %q", d[0].Reason, want)
		}
	})
	chain := func(n int) []string {
		return items(n, func(i int) string {
			if i == 0 {
				return okItem("k0")
			}
			return item(fmt.Sprintf(`"key":"k%d","parent":"k%d","type":"task","title":"T"`, i, i-1))
		})
	}
	t.Run("depth at the limit", func(t *testing.T) {
		_, d := Parse([]byte(manifest(topOK, chain(depthLimit), nil)))
		sameFound(t, d, nil)
	})
	t.Run("depth past the limit", func(t *testing.T) {
		_, d := Parse([]byte(manifest(topOK, chain(depthLimit+1), nil)))
		sameFound(t, d, []found{{"import_too_large", fmt.Sprintf("items[%d].parent", depthLimit), fmt.Sprintf("k%d", depthLimit)}})
	})
	t.Run("file past the limit", func(t *testing.T) {
		in := manifest(topOK, []string{okItem("a")}, nil)
		data := []byte(in + strings.Repeat(" ", manifestLimit+1-len(in)))
		m, d := Parse(data)
		if m != nil {
			t.Error("a manifest was returned past the file limit")
		}
		sameFound(t, d, []found{{"import_too_large", "", ""}})
		if want := fmt.Sprintf("%d bytes", manifestLimit); len(d) == 1 && !strings.Contains(d[0].Reason, want) {
			t.Errorf("the file limit diagnostic has reason %q, want it to mention %q", d[0].Reason, want)
		}
	})
}

// TestReportErrors_Cap — matrix row 10 (FR-011, INV-4): a file with 250
// defects reports the first 200 findings whole and errorCount 250; the MCP
// response carries the first 5.
func TestReportErrors_Cap(t *testing.T) {
	its := make([]string, 250)
	for i := range its {
		its[i] = item(fmt.Sprintf(`"key":"k%d","type":"task","title":"T","bogus":1`, i))
	}
	_, d := Parse([]byte(manifest(topOK, its, nil)))
	if len(d) != 250 {
		t.Fatalf("got %d findings, want 250", len(d))
	}
	errs, count := ReportErrors(d)
	if count != 250 || len(errs) != 200 {
		t.Fatalf("report carries %d findings and errorCount %d, want 200 and 250", len(errs), count)
	}
	for i, e := range errs {
		wantPath := fmt.Sprintf("items[%d].bogus", i)
		if e.Code != "unknown_field" || e.Path != wantPath || e.Key != fmt.Sprintf("k%d", i) || e.Reason == "" {
			t.Errorf("report finding %d = %+v, want unknown_field at %s with key and reason", i, e, wantPath)
		}
	}
	if brief := BriefErrors(d); len(brief) != 5 || brief[4].Path != "items[4].bogus" {
		t.Errorf("MCP response carries %d findings, want the first 5", len(brief))
	}
}

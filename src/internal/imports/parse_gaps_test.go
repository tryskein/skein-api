package imports

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// parseGapsChain is n items k0 … k(n-1), each the child of the one before;
// k0 has the parent top, or none when top is empty.
func parseGapsChain(n int, top string) []string {
	out := make([]string, n)
	for i := range out {
		parent := top
		if i > 0 {
			parent = fmt.Sprintf("k%d", i-1)
		}
		if parent == "" {
			out[i] = okItem(fmt.Sprintf("k%d", i))
			continue
		}
		out[i] = item(fmt.Sprintf(`"key":"k%d","parent":%s,"type":"task","title":"T"`, i, quote(parent)))
	}
	return out
}

// parseGapsBriefLimit is the published bound of one finding in an MCP
// response, in bytes of compact JSON (INV-22).
const parseGapsBriefLimit = 200

// parseGapsBriefSize is the size of the brief form as compact JSON, the
// measure parseGapsBriefLimit bounds.
func parseGapsBriefSize(t *testing.T, b BriefDiagnostic) int {
	t.Helper()
	raw, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	return len(raw)
}

// TestParseGaps_RootNotAnObject — FR-005: a file whose JSON value is not an
// object is not a version 1 manifest: no manifest and exactly one
// schema_unsupported at schema, whatever the kind of the value, an array
// included.
func TestParseGaps_RootNotAnObject(t *testing.T) {
	for _, in := range []string{`[]`, `[{"schema":"skein-import/v1"}]`, `"skein-import/v1"`, `1`, `true`, `null`} {
		t.Run(in, func(t *testing.T) {
			m, d := Parse([]byte(in))
			if m != nil {
				t.Errorf("Parse(%s) returned a manifest %+v, want none", in, m)
			}
			sameFound(t, d, []found{{"schema_unsupported", "schema", ""}})
		})
	}
}

// TestParseGaps_SyntaxPosition — FR-005, RFC 8259 8.1: of a byte that is not
// UTF-8 and a later syntax error the earlier defect is the finding; a
// defect at the first character of a file is at line 1, column 1.
func TestParseGaps_SyntaxPosition(t *testing.T) {
	cases := []struct {
		name         string
		in           string
		line, column int
	}{
		// The bad byte is the 12th character; the trailing comma comes later.
		{"bad byte before a syntax error", "{\"schema\":\"\xff\",}", 1, 12},
		{"bad value at the first character", "x", 1, 1},
		{"closing bracket at the first character", "]", 1, 1},
		{"bad byte at the first character", "\xff{}", 1, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m, d := Parse([]byte(tc.in))
			if m != nil {
				t.Error("a manifest was returned for a file that is not a JSON value")
			}
			if len(d) != 1 {
				t.Fatalf("got %d findings %+v, want exactly one", len(d), foundOf(d))
			}
			if d[0].Code != "invalid_json" || d[0].Line != tc.line || d[0].Column != tc.column {
				t.Errorf("got %s at %d:%d, want invalid_json at %d:%d", d[0].Code, d[0].Line, d[0].Column, tc.line, tc.column)
			}
		})
	}
}

// TestParseGaps_MemberForms — FR-002, FR-004, FR-005: a member of the wrong
// form, an empty required value, a value with U+0000 or with tool-call
// syntax is a validation_error at the path of the member, found by the
// parse; an element of items or edges that is not an object, null
// included, is one finding about the element.
func TestParseGaps_MemberForms(t *testing.T) {
	toolCall := "see <" + "/invoke> here"
	cases := []struct {
		name string
		in   string
		want []found
	}{
		{"project with U+0000",
			manifest(`"importId":"imp-1","project":"de\u0000mo"`, []string{okItem("a")}, nil),
			[]found{{"validation_error", "project", ""}}},
		{"project empty",
			manifest(`"importId":"imp-1","project":""`, []string{okItem("a")}, nil),
			[]found{{"validation_error", "project", ""}}},
		{"root not an object",
			manifest(topOK+`,"root":"demo-1"`, []string{okItem("a")}, nil),
			[]found{{"validation_error", "root", ""}}},
		{"edges not an array",
			manifest(topOK+`,"edges":5`, []string{okItem("a")}, nil),
			[]found{{"validation_error", "edges", ""}}},
		{"description with tool-call syntax",
			manifest(topOK, []string{item(`"key":"a","type":"task","title":"T","description":` + quote(toolCall))}, nil),
			[]found{{"validation_error", "items[0].description", "a"}}},
		{"key empty",
			manifest(topOK, []string{item(`"key":"","type":"task","title":"T"`)}, nil),
			[]found{{"validation_error", "items[0].key", ""}}},
		{"labels not an array",
			manifest(topOK, []string{item(`"key":"a","type":"task","title":"T","labels":"x"`)}, nil),
			[]found{{"validation_error", "items[0].labels", "a"}}},
		{"componentIds not an array",
			manifest(topOK, []string{item(`"key":"a","type":"task","title":"T","componentIds":"x"`)}, nil),
			[]found{{"validation_error", "items[0].componentIds", "a"}}},
		{"each bad label and component id is its own finding",
			manifest(topOK, []string{
				item(`"key":"a","type":"task","title":"T","labels":[5,6],"componentIds":["x","y"]`),
				item(`"key":"b","type":"task","title":"T","labels":["ok","a\u0000b"]`),
				item(`"key":"c","type":"task","title":"T","labels":[""," "]`),
			}, nil),
			[]found{
				{"validation_error", "items[0].labels[0]", "a"},
				{"validation_error", "items[0].labels[1]", "a"},
				{"validation_error", "items[0].componentIds[0]", "a"},
				{"validation_error", "items[0].componentIds[1]", "a"},
				{"validation_error", "items[1].labels[1]", "b"},
				{"validation_error", "items[2].labels[0]", "c"},
				{"validation_error", "items[2].labels[1]", "c"},
			}},
		{"status empty",
			manifest(topOK, []string{item(`"key":"a","type":"task","title":"T","status":""`)}, nil),
			[]found{{"validation_error", "items[0].status", "a"}}},
		{"status with whitespace around a status",
			manifest(topOK, []string{item(`"key":"a","type":"task","title":"T","status":" open "`)}, nil),
			[]found{{"validation_error", "items[0].status", "a"}}},
		{"items of a scalar and null",
			manifest(topOK, []string{"5", "null"}, nil),
			[]found{{"validation_error", "items[0]", ""}, {"validation_error", "items[1]", ""}}},
		{"edges of a scalar and null",
			manifest(topOK, []string{okItem("a")}, []string{`"a"`, "null"}),
			[]found{{"validation_error", "edges[0]", ""}, {"validation_error", "edges[1]", ""}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, got := Parse([]byte(tc.in))
			sameFound(t, got, tc.want)
		})
	}
}

// TestParseGaps_AssigneeWithUnassignedFalse — FR-007: an explicit
// unassigned:false with an assignee is no conflict; the assignee stays.
func TestParseGaps_AssigneeWithUnassignedFalse(t *testing.T) {
	m, d := Parse([]byte(manifest(topOK, []string{
		item(`"key":"a","type":"task","title":"T","assignee":"bob","unassigned":false`),
	}, nil)))
	sameFound(t, d, nil)
	if a := m.Items[0].Assignee; a == nil || *a != "bob" {
		t.Errorf("assignee = %v, want bob", a)
	}
}

// TestParseGaps_DuplicateFieldPlace — INV-22: a repeated member is ordered
// by the part of the file it is in: inside a value of items that is not an
// array it belongs to the top level, inside an element of edges to that
// element, after the top level and the items.
func TestParseGaps_DuplicateFieldPlace(t *testing.T) {
	t.Run("inside an items object", func(t *testing.T) {
		in := `{"schema":"skein-import/v1","importId":"imp-1","project":"demo","items":{"x":{"a":1,"a":2}},"extra":1}`
		_, d := Parse([]byte(in))
		sameFound(t, d, []found{
			{"validation_error", "items", ""},
			{"duplicate_json_field", "items.x.a", ""},
			{"unknown_field", "extra", ""},
		})
	})
	t.Run("inside an edge placed before the other parts", func(t *testing.T) {
		in := `{"schema":"skein-import/v1","edges":[{"from":"a","to":"b","type":"blocks","type":"related"}],` +
			topOK + `,"items":[` + item(`"key":"a","type":"task","title":"T","bogus":1`) + `,` + okItem("b") + `],"extra":1}`
		_, d := Parse([]byte(in))
		sameFound(t, d, []found{
			{"unknown_field", "extra", ""},
			{"unknown_field", "items[0].bogus", "a"},
			{"duplicate_json_field", "edges[0].type", "a"},
		})
	})
	t.Run("an invalid key leaves the repeated member without a key", func(t *testing.T) {
		_, d := Parse([]byte(manifest(topOK, []string{item(`"key":" bad","type":"task","title":"T","title":"U"`)}, nil)))
		sameFound(t, d, []found{
			{"validation_error", "items[0].key", ""},
			{"duplicate_json_field", "items[0].title", ""},
		})
	})
}

// TestParseGaps_KeysAndDepth — FR-004, INV-14: an item without a usable key
// is neither a duplicate of another keyless item nor the end of the check
// of the items after it; each later repeat of a key is reported; a chain
// that ends at a parent outside the manifest or runs into a cycle counts
// only its items, and a keyless item is not measured.
func TestParseGaps_KeysAndDepth(t *testing.T) {
	keyless := item(`"type":"task","title":"T"`)
	cases := []struct {
		name  string
		items []string
		want  []found
	}{
		{"two keyless items", []string{keyless, keyless},
			[]found{{"validation_error", "items[0].key", ""}, {"validation_error", "items[1].key", ""}}},
		{"a duplicate after a keyless item", []string{keyless, okItem("a"), okItem("a")},
			[]found{{"validation_error", "items[0].key", ""}, {"duplicate_key", "items[2].key", "a"}}},
		{"two keys repeated", []string{okItem("a"), okItem("a"), okItem("b"), okItem("b")},
			[]found{{"duplicate_key", "items[1].key", "a"}, {"duplicate_key", "items[3].key", "b"}}},
		{"16 levels under a parent outside the manifest", parseGapsChain(MaxDepth, "outside"), nil},
		{"an item whose parents run into a cycle",
			[]string{
				item(`"key":"x","parent":"a","type":"task","title":"T"`),
				item(`"key":"a","parent":"b","type":"task","title":"T"`),
				item(`"key":"b","parent":"a","type":"task","title":"T"`),
			}, nil},
		{"a keyless item below 16 levels",
			append(parseGapsChain(MaxDepth, ""), item(fmt.Sprintf(`"parent":"k%d","type":"task","title":"T"`, MaxDepth-1))),
			[]found{{"validation_error", fmt.Sprintf("items[%d].key", MaxDepth), ""}}},
		{"17 levels after a keyless item",
			append([]string{keyless}, parseGapsChain(MaxDepth+1, "")...),
			[]found{
				{"validation_error", "items[0].key", ""},
				{"import_too_large", fmt.Sprintf("items[%d].parent", MaxDepth+1), fmt.Sprintf("k%d", MaxDepth)},
			}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, d := Parse([]byte(manifest(topOK, tc.items, nil)))
			sameFound(t, d, tc.want)
		})
	}
}

// TestParseGaps_LaterFindingsInFileOrder — INV-22: the findings of the check
// of the graph follow the order of the members in the file within each
// element, whatever check found them: a finding about the element as a
// whole first, one about a member the element does not have last, and the
// two ends of an edge as the file has them.
func TestParseGaps_LaterFindingsInFileOrder(t *testing.T) {
	m, d := Parse([]byte(manifest(topOK, []string{
		item(`"id":"x-1","closeTargetId":"demo-1","closeTarget":"b","key":"a","type":"task","title":"T","status":"closed","closeOutcome":"duplicate"`),
		item(`"id":"x-2","closeOutcome":"done","key":"b","type":"task","title":"T"`),
		item(`"id":"x-3","key":"c","type":"task","title":"T","status":"closed"`),
	}, []string{`{"to":"zz","type":"blocks","from":"yy"}`})))
	sameFound(t, d, nil)
	g := CheckGraph(m, GraphOptions{})
	sameFound(t, g.Diagnostics, []found{
		{"close_target_conflict", "items[0]", "a"},
		{"id_not_allowed", "items[0].id", "a"},
		{"id_not_allowed", "items[1].id", "b"},
		{"validation_error", "items[1].closeOutcome", "b"},
		{"id_not_allowed", "items[2].id", "c"},
		{"validation_error", "items[2].closeOutcome", "c"},
		{"unknown_key", "edges[0].to", "yy"},
		{"unknown_key", "edges[0].from", "yy"},
	})
}

// TestParseGaps_SelfParentCycle — INV-22: an item that is its own parent is a
// cycle of one key, shown in the report and in the MCP form.
func TestParseGaps_SelfParentCycle(t *testing.T) {
	m, d := Parse([]byte(manifest(topOK, []string{item(`"key":"a","parent":"a","type":"task","title":"T"`)}, nil)))
	sameFound(t, d, nil)
	g := CheckGraph(m, GraphOptions{})
	sameFound(t, g.Diagnostics, []found{{"parent_cycle", "items[0].parent", "a"}})
	if r := g.Diagnostics[0].Report(); len(r.Cycle) != 1 || r.Cycle[0] != "a" || r.CycleMore != 0 {
		t.Errorf("report cycle %v and %d more, want [a] and none", r.Cycle, r.CycleMore)
	}
	b := g.Diagnostics[0].Brief()
	if len(b.Cycle) != 1 || b.Cycle[0] != "a" || b.CycleMore != 0 || b.Truncated {
		t.Errorf("brief cycle %v, %d more, truncated %t; want [a] whole", b.Cycle, b.CycleMore, b.Truncated)
	}
}

// TestParseGaps_BriefForms — INV-22, FR-011: the MCP form of a finding is at
// most 200 bytes of compact JSON, marks every cut and only a cut, and cuts
// no more than it must. The sizes in the comments are counted by hand from
// the JSON of the expected form.
func TestParseGaps_BriefForms(t *testing.T) {
	const reason = "the parents of the items form a cycle"

	t.Run("201 bytes whole is cut", func(t *testing.T) {
		// Whole: 200 bytes with a reason of 33 characters, 201 with 34.
		d := Diagnostic{Code: "duplicate_key", Path: "items[1].key", Key: strings.Repeat("a", 100), Reason: strings.Repeat("x", 34)}
		b := d.Brief()
		if size := parseGapsBriefSize(t, b); size > parseGapsBriefLimit || !b.Truncated {
			t.Errorf("brief of %d bytes, truncated %t; want at most %d and a marker", size, b.Truncated, parseGapsBriefLimit)
		}
	})

	t.Run("a cycle that fits is whole", func(t *testing.T) {
		d := Diagnostic{Code: "parent_cycle", Path: "items[0].parent", Key: "a", Reason: reason, Cycle: []string{"a", "b"}}
		b := d.Brief()
		if b.Truncated || b.CycleMore != 0 || strings.Join(b.Cycle, ",") != "a,b" {
			t.Errorf("brief %+v, want the cycle a,b whole and no marker", b)
		}
	})

	t.Run("one key of the cycle past the shown ten", func(t *testing.T) {
		keys := strings.Split("a,b,c,d,e,f,g,h,i,j,k", ",")
		d := Diagnostic{Code: "parent_cycle", Path: "items[0].parent", Key: "a", Reason: reason, Cycle: keys}
		b := d.Brief()
		// Ten keys and cycleMore 1 take 188 bytes: nothing else is cut.
		if len(b.Cycle) != 10 || b.CycleMore != 1 || !b.Truncated {
			t.Errorf("brief shows %d keys, %d more, truncated %t; want 10, 1 more and a marker", len(b.Cycle), b.CycleMore, b.Truncated)
		}
	})

	t.Run("a long key is cut while the cycle stays whole", func(t *testing.T) {
		// The key whole without the cycle takes 237 bytes; the key cut to 48
		// characters with both keys of the cycle 192.
		d := Diagnostic{Code: "parent_cycle", Path: "items[0].parent", Key: strings.Repeat("k", 100), Reason: reason,
			Cycle: []string{"a", "b"}}
		b := d.Brief()
		if b.Key != strings.Repeat("k", 48)+"…" || strings.Join(b.Cycle, ",") != "a,b" || b.CycleMore != 0 || !b.Truncated {
			t.Errorf("brief key %q, cycle %v, %d more, truncated %t; want the key cut to 48 characters, the cycle whole and a marker",
				b.Key, b.Cycle, b.CycleMore, b.Truncated)
		}
	})

	t.Run("a cycle of a key that does not fit even alone", func(t *testing.T) {
		// The key of 100 two-byte characters takes 200 bytes by itself.
		key := strings.Repeat("é", 100)
		d := Diagnostic{Code: "parent_cycle", Path: "items[0].parent", Key: key, Reason: reason, Cycle: []string{key}}
		b := d.Brief()
		if size := parseGapsBriefSize(t, b); size > parseGapsBriefLimit || !b.Truncated {
			t.Errorf("brief of %d bytes, truncated %t; want at most %d and a marker", size, b.Truncated, parseGapsBriefLimit)
		}
	})

	t.Run("the whole path fits only with the key cut to nothing", func(t *testing.T) {
		// A path of 124 characters with the key "…" takes exactly 200 bytes;
		// one character of the key (4 bytes) more does not fit.
		path := "items[0]." + strings.Repeat("x", 115)
		d := Diagnostic{Code: "unknown_field", Path: path, Key: strings.Repeat("𝔸", 100), Reason: "r"}
		b := d.Brief()
		if b.Path != path || b.Key != "…" || !b.Truncated {
			t.Errorf("brief path %.20q… (%d bytes), key %q; want the path whole and the key …", b.Path, len(b.Path), b.Key)
		}
		if size := parseGapsBriefSize(t, b); size != parseGapsBriefLimit {
			t.Errorf("brief of %d bytes, want exactly %d", size, parseGapsBriefLimit)
		}
	})

	t.Run("the reason fits whole only with the path cut to nothing", func(t *testing.T) {
		// Path "…", key "k" and a reason of 124 characters take exactly 200
		// bytes; the shortest other cut of the path, "items[0].жжж…", 215.
		path := "items[0]." + strings.Repeat("ж", 300)
		r := strings.Repeat("r", 124)
		d := Diagnostic{Code: "unknown_field", Path: path, Key: "k", Reason: r}
		b := d.Brief()
		if b.Path != "…" || b.Key != "k" || b.Reason != r || !b.Truncated {
			t.Errorf("brief path %q, key %q, reason of %d characters; want path …, key k and the reason whole",
				b.Path, b.Key, len(b.Reason))
		}
		if size := parseGapsBriefSize(t, b); size != parseGapsBriefLimit {
			t.Errorf("brief of %d bytes, want exactly %d", size, parseGapsBriefLimit)
		}
	})
}

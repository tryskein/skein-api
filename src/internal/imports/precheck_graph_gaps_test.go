package imports

import (
	"reflect"
	"testing"
)

// precheckGraphParsedWithDefects parses a manifest that the case builds
// with defects of the parse on purpose and fails when Parse finds none, so
// a case measures what the check of the graph makes of the elements a
// failed parse leaves behind.
func precheckGraphParsedWithDefects(t *testing.T, in string) *Manifest {
	t.Helper()
	m, d := Parse([]byte(in))
	if m == nil || len(d) == 0 {
		t.Fatalf("the manifest of the case was meant to have findings of the parse, got %+v", foundOf(d))
	}
	return m
}

// TestCheckGraph_LeftoversOfAFailedParse — the check of the graph reads only
// what Parse left valid: an element whose member failed the parse adds no
// finding of the graph and no edge of a unit; the finding of the parse is
// the only one it gets.
func TestCheckGraph_LeftoversOfAFailedParse(t *testing.T) {
	custom := GraphOptions{CustomProject: true}
	cases := []struct {
		name  string
		items []string
		edges []string
		opt   GraphOptions
		units []unitView
	}{
		{name: "an edge without from and an edge without to or toId",
			items: []string{it("a", ""), it("b", "")},
			edges: []string{edge(`"to":"a","type":"blocks"`), edge(`"from":"a","type":"blocks"`),
				edge(`"from":"a","to":"b","type":"related"`)},
			units: []unitView{{"", "a,b", []int{2}}}},
		{name: "two items with an empty externalRef",
			items: []string{it("a", `"externalRef":""`), it("b", `"externalRef":""`), item(`"type":"task"`)}},
		{name: "an item without a key closed by closeTargetId",
			items: []string{it("a", ""),
				item(`"type":"task","title":"T","status":"closed","closeOutcome":"duplicate","closeTargetId":"demo-9"`)}},
		{name: "an item without a key and without an id at the top of a custom project",
			items: []string{it("a", `"id":"demo-a"`), item(`"type":"task","title":"T"`)}, opt: custom},
		{name: "a gate on an edge of an unknown type",
			items: []string{it("a", ""), it("b", "")},
			edges: []string{edge(`"from":"a","to":"b","type":"bogus","gate":"all-children"`)},
			units: []unitView{{"", "a,b", nil}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := precheckGraphParsedWithDefects(t, manifest(topOK, tc.items, tc.edges))
			r := CheckGraph(m, tc.opt)
			sameFound(t, r.Diagnostics, nil)
			if len(r.Warnings) != 0 {
				t.Errorf("warnings %+v, want none", foundOf(r.Warnings))
			}
			if tc.units != nil {
				if got := viewUnits(m, r.Units); !reflect.DeepEqual(got, normalize(tc.units)) {
					t.Errorf("units %+v, want %+v", got, tc.units)
				}
			}
		})
	}
}

// TestCheckGraph_CloseMembersOfAnOpenItem — an item that is not closed
// writes no close link: its closeOutcome and closeTarget are refused as
// members allowed only with status closed, and an edge against the link it
// would write is no conflict.
func TestCheckGraph_CloseMembersOfAnOpenItem(t *testing.T) {
	m := parsed(t, manifest(topOK, []string{
		it("a", `"status":"open","closeOutcome":"duplicate","closeTarget":"b"`), it("b", ""),
	}, []string{edge(`"from":"b","to":"a","type":"duplicates"`)}))
	r := CheckGraph(m, GraphOptions{})
	sameFound(t, r.Diagnostics, []found{
		{"validation_error", "items[0].closeOutcome", "a"},
		{"validation_error", "items[0].closeTarget", "a"},
	})
}

// TestCheckGraph_UnusableEdgesBeforeARepeatedOne — an edge without a usable
// end or without a known type takes no part in the search for repeated
// edges, and skipping it does not end the check of the edges after it.
func TestCheckGraph_UnusableEdgesBeforeARepeatedOne(t *testing.T) {
	m := precheckGraphParsedWithDefects(t, manifest(topOK, []string{it("a", ""), it("b", "")}, []string{
		edge(`"from":"a","type":"blocks"`), edge(`"from":"a","type":"blocks"`),
		edge(`"from":"a","to":"b","type":"bogus"`), edge(`"from":"a","to":"b","type":"bogus"`),
		edge(`"from":"a","to":"b","type":"blocks"`), edge(`"from":"a","to":"b","type":"blocks"`),
	}))
	r := CheckGraph(m, GraphOptions{})
	sameFound(t, r.Diagnostics, []found{{"duplicate_edge", "edges[5]", "a"}})
}

// precheckGraphOfCode is the findings of code in d.
func precheckGraphOfCode(d []Diagnostic, code string) []Diagnostic {
	var out []Diagnostic
	for _, x := range d {
		if x.Code == code {
			out = append(out, x)
		}
	}
	return out
}

// TestCheckGraph_CyclesOnlyOfLocalEdges — the search for cycles of blocks
// and waits-for walks only edges between two items of the manifest: an edge
// to an existing issue or to an unknown key closes no cycle.
func TestCheckGraph_CyclesOnlyOfLocalEdges(t *testing.T) {
	m := parsed(t, manifest(topOK, []string{it("a", ""), it("b", "")}, []string{
		edge(`"from":"a","to":"b","type":"blocks"`),
		edge(`"from":"b","toId":"demo-1","type":"blocks"`),
		edge(`"from":"b","to":"zzz","type":"waits-for"`),
	}))
	r := CheckGraph(m, GraphOptions{})
	sameFound(t, r.Diagnostics, []found{{"unknown_key", "edges[2].to", "b"}})
}

// TestCheckGraph_CycleAfterAnEdgeIntoIt — an edge from outside into a cycle
// found earlier does not split the cycle: the cycle is still reported.
func TestCheckGraph_CycleAfterAnEdgeIntoIt(t *testing.T) {
	m := parsed(t, manifest(topOK, []string{it("a", ""), it("b", ""), it("c", "")}, []string{
		edge(`"from":"a","to":"b","type":"blocks"`),
		edge(`"from":"b","to":"a","type":"blocks"`),
		edge(`"from":"c","to":"a","type":"blocks"`),
	}))
	r := CheckGraph(m, GraphOptions{})
	sameFound(t, r.Diagnostics, []found{{"dependency_cycle", "edges[0]", "a"}})
	if got, want := r.Diagnostics[0].Cycle, []string{"a", "b"}; !reflect.DeepEqual(got, want) {
		t.Errorf("cycle %v, want %v", got, want)
	}
}

// TestCheckGraph_UnitsBesideUnreachableItems — an item under an unknown
// parent and an item without a key belong to no unit: an edge between such
// an item and an item of a unit goes to that unit, an edge from it to an
// existing issue to none.
func TestCheckGraph_UnitsBesideUnreachableItems(t *testing.T) {
	m := precheckGraphParsedWithDefects(t, manifest(topOK, []string{
		it("a", ""), it("b", `"parent":"a"`), it("x", `"parent":"ghost"`), item(`"type":"task","title":"T"`),
	}, []string{
		edge(`"from":"a","to":"x","type":"related"`),
		edge(`"from":"x","to":"a","type":"related"`),
		edge(`"from":"x","toId":"demo-1","type":"related"`),
		edge(`"from":"x","to":"b","type":"related"`),
	}))
	r := CheckGraph(m, GraphOptions{PerNode: true})
	sameFound(t, r.Diagnostics, []found{{"unknown_key", "items[2].parent", "x"}})
	want := []unitView{{"", "a", []int{0, 1}}, {"a", "b", []int{3}}}
	if got := viewUnits(m, r.Units); !reflect.DeepEqual(got, want) {
		t.Errorf("units %+v, want %+v", got, want)
	}
}

// TestCheckGraph_CloseTargetsBetweenUnits — only a closed item reachable
// from the root whose close target is reachable in another unit makes its
// unit wait for the target's; an open item, an item under an unknown
// parent and a target under one make none. A closed item waiting for its
// own child is a cycle of units.
func TestCheckGraph_CloseTargetsBetweenUnits(t *testing.T) {
	const closed = `"status":"closed","closeOutcome":"duplicate","closeTarget":`
	cases := []struct {
		name  string
		items []string
		diags []found
		units []unitView
	}{
		{name: "an open item with a close target in another unit",
			items: []string{it("a", ""), it("b", `"parent":"a"`), it("c", `"closeTarget":"b"`)},
			diags: []found{{"validation_error", "items[2].closeTarget", "c"}},
			units: []unitView{{"", "a,c", nil}, {"a", "b", nil}}},
		{name: "a closed item under an unknown parent",
			items: []string{it("a", ""), it("x", `"parent":"ghost",`+closed+`"a"`)},
			diags: []found{{"unknown_key", "items[1].parent", "x"}},
			units: []unitView{{"", "a", nil}}},
		{name: "a close target under an unknown parent",
			items: []string{it("a", closed+`"x"`), it("x", `"parent":"ghost"`)},
			diags: []found{{"unknown_key", "items[1].parent", "x"}},
			units: []unitView{{"", "a", nil}}},
		{name: "a closed item of the root waiting for its child",
			items: []string{it("a", closed+`"b"`), it("b", `"parent":"a"`)},
			diags: []found{{"unit_order_cycle", "items[0].closeTarget", "a"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := parsed(t, manifest(topOK, tc.items, nil))
			r := CheckGraph(m, GraphOptions{PerNode: true})
			sameFound(t, r.Diagnostics, tc.diags)
			if got, want := viewUnits(m, r.Units), normalize(append([]unitView{}, tc.units...)); !reflect.DeepEqual(got, want) {
				t.Errorf("units %+v, want %+v", got, want)
			}
		})
	}
}

// TestCheckGraph_UnitCycleNamedByTheLowestClose — a cycle of units is named
// from the close target of its lowest item, also when that close target
// points at the unit of the root, beside the link of the hierarchy to it.
func TestCheckGraph_UnitCycleNamedByTheLowestClose(t *testing.T) {
	const closed = `"status":"closed","closeOutcome":"duplicate","closeTarget":`
	m := parsed(t, manifest(topOK, []string{
		it("x", `"parent":"a",`+closed+`"z"`), it("a", ""), it("b", `"parent":"a"`), it("z", closed+`"b"`),
	}, nil))
	r := CheckGraph(m, GraphOptions{PerNode: true})
	cycles := precheckGraphOfCode(r.Diagnostics, "unit_order_cycle")
	sameFound(t, cycles, []found{{"unit_order_cycle", "items[0].closeTarget", "x"}})
	if got, want := cycles[0].Cycle, []string{"x", "z"}; !reflect.DeepEqual(got, want) {
		t.Errorf("cycle %v, want %v", got, want)
	}
	if r.Units != nil {
		t.Errorf("units %+v, want none for a cycle of units", viewUnits(m, r.Units))
	}
}

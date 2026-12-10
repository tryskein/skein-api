package imports

import (
	"reflect"
	"strings"
	"testing"
)

// parsed parses a manifest the test builds valid and fails on any finding
// of the parse, so a case measures only the check of the graph.
func parsed(t *testing.T, in string) *Manifest {
	t.Helper()
	m, d := Parse([]byte(in))
	if len(d) > 0 || m == nil {
		t.Fatalf("the manifest of the case does not parse: %+v", foundOf(d))
	}
	return m
}

// it builds an item with key, type task and title T, plus members.
func it(key, members string) string {
	s := `"key":` + quote(key) + `,"type":"task","title":"T"`
	if members != "" {
		s += "," + members
	}
	return item(s)
}

func edge(members string) string { return "{" + members + "}" }

// TestCheckGraph_DefectClasses — matrix row 11 (the edge table, defects of
// the manifest): each class gives its code at its path; the allowed
// neighbours of a class give nothing.
func TestCheckGraph_DefectClasses(t *testing.T) {
	custom := GraphOptions{CustomProject: true}
	cases := []struct {
		name  string
		top   string
		items []string
		edges []string
		opt   GraphOptions
		want  []found
		warn  []found
		cycle []string
		units []unitView
	}{
		{name: "dangling parent",
			items: []string{it("a", `"parent":"zz"`)},
			want:  []found{{"unknown_key", "items[0].parent", "a"}},
			units: []unitView{}},
		{name: "dangling close target",
			items: []string{it("a", `"status":"closed","closeOutcome":"duplicate","closeTarget":"zz"`)},
			want:  []found{{"unknown_key", "items[0].closeTarget", "a"}}},
		{name: "dangling edge ends",
			items: []string{it("a", "")},
			edges: []string{edge(`"from":"a","to":"zz","type":"blocks"`), edge(`"from":"zz","to":"a","type":"related"`),
				edge(`"from":"a","toId":"demo-9","type":"related"`)},
			want:  []found{{"unknown_key", "edges[0].to", "a"}, {"unknown_key", "edges[1].from", "zz"}},
			units: []unitView{{"", "a", []int{2}}}},
		{name: "cycle of parents, by keys",
			items: []string{it("root-child", `"parent":"root"`), it("root", ""),
				it("child", `"parent":"c"`), it("a", `"parent":"c"`),
				it("b", `"parent":"a"`), it("c", `"parent":"b"`)},
			want:  []found{{"parent_cycle", "items[3].parent", "a"}},
			cycle: []string{"a", "c", "b"},
			units: []unitView{}},
		{name: "cycle of blocks and waits-for",
			items: []string{it("a", ""), it("b", ""), it("c", ""), it("d", ""), it("e", "")},
			edges: []string{edge(`"from":"d","to":"a","type":"blocks"`), edge(`"from":"c","to":"b","type":"related"`),
				edge(`"from":"a","to":"b","type":"waits-for"`), edge(`"from":"b","to":"c","type":"blocks"`),
				edge(`"from":"c","to":"a","type":"blocks"`), edge(`"from":"b","to":"e","type":"blocks"`),
				edge(`"from":"e","to":"a","type":"blocks"`)},
			want:  []found{{"dependency_cycle", "edges[2]", "a"}},
			cycle: []string{"a", "b", "c"}},
		{name: "related edges do not form a dependency cycle",
			items: []string{it("a", ""), it("b", "")},
			edges: []string{edge(`"from":"a","to":"b","type":"related"`), edge(`"from":"b","to":"a","type":"related"`)}},
		{name: "gate on an edge that is not waits-for",
			items: []string{it("a", ""), it("b", "")},
			edges: []string{edge(`"from":"a","to":"b","type":"blocks","gate":"all-children"`),
				edge(`"from":"a","to":"b","type":"waits-for","gate":"any-children"`)},
			want: []found{{"gate_not_allowed", "edges[0].gate", "a"}}},
		{name: "edge to itself",
			items: []string{it("a", "")},
			edges: []string{edge(`"from":"a","to":"a","type":"related"`),
				edge(`"from":"a","to":"a","type":"blocks"`)},
			want: []found{{"dependency_self_reference", "edges[0].to", "a"}, {"dependency_self_reference", "edges[1].to", "a"}}},
		{name: "repeated edge",
			items: []string{it("a", ""), it("b", "")},
			edges: []string{edge(`"from":"a","to":"b","type":"blocks"`), edge(`"from":"a","to":"b","type":"blocks"`),
				edge(`"from":"a","to":"b","type":"blocks"`)},
			want: []found{{"duplicate_edge", "edges[1]", "a"}, {"duplicate_edge", "edges[2]", "a"}}},
		{name: "closed without an outcome",
			items: []string{it("a", `"status":"closed"`)},
			want:  []found{{"validation_error", "items[0].closeOutcome", "a"}}},
		{name: "outcome without status closed",
			items: []string{it("a", `"status":"open","closeOutcome":"done"`)},
			want:  []found{{"validation_error", "items[0].closeOutcome", "a"}}},
		{name: "duplicate and superseded without a target",
			items: []string{it("a", `"status":"closed","closeOutcome":"duplicate"`), it("b", `"status":"closed","closeOutcome":"superseded"`)},
			want:  []found{{"close_outcome_link_required", "items[0].closeOutcome", "a"}, {"close_outcome_link_required", "items[1].closeOutcome", "b"}}},
		{name: "closeTarget together with closeTargetId",
			items: []string{it("a", `"status":"closed","closeOutcome":"duplicate","closeTarget":"b","closeTargetId":"demo-9"`), it("b", "")},
			want:  []found{{"close_target_conflict", "items[0]", "a"}}},
		{name: "a target for done and wont_do",
			items: []string{it("a", `"status":"closed","closeOutcome":"done","closeTarget":"b"`), it("b", `"status":"closed","closeOutcome":"wont_do","closeTargetId":"demo-9"`)},
			want:  []found{{"close_target_conflict", "items[0].closeTarget", "a"}, {"close_target_conflict", "items[1].closeTargetId", "b"}}},
		{name: "an item as its own close target",
			items: []string{it("a", `"status":"closed","closeOutcome":"duplicate","closeTarget":"a"`)},
			want:  []found{{"dependency_self_reference", "items[0].closeTarget", "a"}}},
		{name: "duplicates edge against the close link",
			items: []string{it("b", ""), it("a", `"status":"closed","closeOutcome":"duplicate","closeTarget":"b"`)},
			edges: []string{edge(`"from":"b","to":"a","type":"duplicates"`)},
			want:  []found{{"close_target_conflict", "edges[0]", "b"}}},
		{name: "duplicates edge equal to the close link",
			items: []string{it("a", `"status":"closed","closeOutcome":"duplicate","closeTarget":"b"`), it("b", "")},
			edges: []string{edge(`"from":"a","to":"b","type":"duplicates"`)}},
		{name: "supersedes edge against the close link",
			items: []string{it("a", `"status":"closed","closeOutcome":"superseded","closeTarget":"b"`), it("b", "")},
			edges: []string{edge(`"from":"a","to":"b","type":"supersedes"`)},
			want:  []found{{"close_target_conflict", "edges[0]", "a"}}},
		{name: "supersedes edge equal to the close link",
			items: []string{it("a", `"status":"closed","closeOutcome":"superseded","closeTarget":"b"`), it("b", "")},
			edges: []string{edge(`"from":"b","to":"a","type":"supersedes"`)}},
		{name: "two items closed as duplicates of each other",
			items: []string{it("a", `"status":"closed","closeOutcome":"duplicate","closeTarget":"b"`),
				it("b", `"status":"closed","closeOutcome":"duplicate","closeTarget":"a"`)},
			want: []found{{"close_target_conflict", "items[1].closeTarget", "b"}}},
		{name: "two items each superseded by the other",
			items: []string{it("a", `"status":"closed","closeOutcome":"superseded","closeTarget":"b"`),
				it("b", `"status":"closed","closeOutcome":"superseded","closeTarget":"a"`)},
			want: []found{{"close_target_conflict", "items[1].closeTarget", "b"}}},
		{name: "mutual duplicates with an edge equal to the first link",
			items: []string{it("a", `"status":"closed","closeOutcome":"duplicate","closeTarget":"b"`),
				it("b", `"status":"closed","closeOutcome":"duplicate","closeTarget":"a"`),
				it("c", `"status":"closed","closeOutcome":"duplicate","closeTarget":"a"`)},
			edges: []string{edge(`"from":"a","to":"b","type":"duplicates"`),
				edge(`"from":"a","to":"c","type":"duplicates"`)},
			want: []found{{"close_target_conflict", "items[1].closeTarget", "b"}, {"close_target_conflict", "edges[1]", "a"}}},
		{name: "duplicate of one item, superseded by it: two types, no conflict",
			items: []string{it("a", `"status":"closed","closeOutcome":"duplicate","closeTarget":"b"`),
				it("b", `"status":"closed","closeOutcome":"superseded","closeTarget":"a"`)}},
		{name: "supersedes edge against the close link by id",
			items: []string{it("a", `"status":"closed","closeOutcome":"superseded","closeTargetId":"demo-9"`)},
			edges: []string{edge(`"from":"a","toId":"demo-9","type":"supersedes"`)},
			want:  []found{{"close_target_conflict", "edges[0]", "a"}}},
		{name: "custom project: top-level item without an id",
			items: []string{it("a", "")}, opt: custom,
			want: []found{{"id_required", "items[0].id", "a"}}},
		{name: "custom project: top-level item with an id, child without",
			items: []string{it("a", `"id":"demo-a"`), it("b", `"parent":"a"`)}, opt: custom},
		{name: "custom project: child with an id",
			items: []string{it("a", `"id":"demo-a"`), it("b", `"parent":"a","id":"demo-b"`)}, opt: custom,
			want: []found{{"id_not_allowed", "items[1].id", "b"}}},
		{name: "custom project under root.parentId: id not allowed, none required",
			top:   `"root":{"parentId":"demo-1"}`,
			items: []string{it("a", `"id":"demo-a"`), it("b", "")}, opt: custom,
			want: []found{{"id_not_allowed", "items[0].id", "a"}}},
		{name: "project with a counter: id not allowed",
			items: []string{it("a", `"id":"demo-a"`)},
			want:  []found{{"id_not_allowed", "items[0].id", "a"}}},
		{name: "standing child of a standing item",
			items: []string{it("a", `"status":"standing"`), it("b", `"parent":"a","status":"standing"`),
				it("c", `"parent":"a"`), it("d", `"parent":"c","status":"standing"`)},
			want: []found{{"nested_standing_forbidden", "items[1].status", "b"}}},
		{name: "blocks and waits-for at a standing item, related allowed",
			items: []string{it("a", `"status":"standing"`), it("b", "")},
			edges: []string{edge(`"from":"b","to":"a","type":"blocks"`), edge(`"from":"b","to":"a","type":"waits-for"`),
				edge(`"from":"b","to":"a","type":"related"`), edge(`"from":"b","toId":"demo-1","type":"blocks"`)},
			want: []found{{"blocker_target_standing", "edges[0].to", "b"}, {"blocker_target_standing", "edges[1].to", "b"}}},
		{name: "same externalRef twice is a warning",
			items: []string{it("a", `"externalRef":"X-1"`), it("b", `"externalRef":"X-1"`), it("c", `"externalRef":"X-2"`)},
			warn:  []found{{"external_ref_duplicate", "items[1].externalRef", "b"}}},
		{name: "closed parent with open children",
			items: []string{it("b", `"parent":"a"`), it("a", `"status":"closed","closeOutcome":"done"`),
				it("c", `"parent":"a","status":"in_progress"`)},
			opt:   GraphOptions{PerNode: true},
			units: []unitView{{"", "a", nil}, {"a", "b,c", nil}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			top := topOK
			if tc.top != "" {
				top += "," + tc.top
			}
			m := parsed(t, manifest(top, tc.items, tc.edges))
			r := CheckGraph(m, tc.opt)
			sameFound(t, r.Diagnostics, tc.want)
			if len(r.Warnings) != len(tc.warn) || (len(tc.warn) > 0 && !reflect.DeepEqual(foundOf(r.Warnings), tc.warn)) {
				t.Errorf("warnings %+v, want %+v", foundOf(r.Warnings), tc.warn)
			}
			if tc.cycle != nil && !reflect.DeepEqual(r.Diagnostics[0].Cycle, tc.cycle) {
				t.Errorf("cycle %v, want %v", r.Diagnostics[0].Cycle, tc.cycle)
			}
			if tc.units != nil {
				if got := viewUnits(m, r.Units); !reflect.DeepEqual(got, normalize(tc.units)) {
					t.Errorf("units %+v, want %+v", got, tc.units)
				}
			}
		})
	}
}

// unitView is a unit by the keys of its items and the indexes of its edges.
type unitView struct {
	parent string
	items  string
	edges  []int
}

func viewUnits(m *Manifest, units []Unit) []unitView {
	out := make([]unitView, 0, len(units))
	for _, u := range units {
		keys := make([]string, 0, len(u.Items))
		for _, i := range u.Items {
			keys = append(keys, m.Items[i].Key)
		}
		out = append(out, unitView{u.Parent, strings.Join(keys, ","), append([]int{}, u.Edges...)})
	}
	return out
}

// TestCheckGraph_Units — matrix row 12 (INV-28): the unit of the root holds
// the items without a parent, the unit of a node its children; a close
// target by key makes the unit of the closed item wait for the unit of the
// target; an edge goes to the unit of its later end; the order is
// topological, ties broken by a breadth-first walk in manifest order; a
// cycle of units is a defect only under per-node.
func TestCheckGraph_Units(t *testing.T) {
	t.Run("tree and edges", func(t *testing.T) {
		m := parsed(t, manifest(topOK, []string{
			it("g1", `"parent":"c1"`), it("r1", ""), it("c2", `"parent":"r2"`), it("c1", `"parent":"r1"`), it("r2", ""),
		}, []string{
			edge(`"from":"g1","to":"r2","type":"blocks"`),
			edge(`"from":"c1","to":"c2","type":"related"`),
			edge(`"from":"r1","toId":"demo-5","type":"related"`),
			edge(`"from":"r1","to":"r2","type":"related"`),
		}))
		r := CheckGraph(m, GraphOptions{PerNode: true})
		sameFound(t, r.Diagnostics, nil)
		want := []unitView{
			{"", "r1,r2", []int{2, 3}},
			{"r1", "c1", nil},
			{"r2", "c2", []int{1}},
			{"c1", "g1", []int{0}},
		}
		if got := viewUnits(m, r.Units); !reflect.DeepEqual(got, normalize(want)) {
			t.Errorf("units %+v, want %+v", got, want)
		}
	})
	t.Run("a close target by key orders the units", func(t *testing.T) {
		m := parsed(t, manifest(topOK, []string{
			it("p", ""), it("q", ""),
			it("c1", `"parent":"p","status":"closed","closeOutcome":"duplicate","closeTarget":"d1"`),
			it("d1", `"parent":"q"`),
		}, []string{edge(`"from":"c1","to":"d1","type":"related"`)}))
		r := CheckGraph(m, GraphOptions{PerNode: true})
		sameFound(t, r.Diagnostics, nil)
		want := []unitView{
			{"", "p,q", nil},
			{"q", "d1", nil},
			{"p", "c1", []int{0}},
		}
		if got := viewUnits(m, r.Units); !reflect.DeepEqual(got, normalize(want)) {
			t.Errorf("units %+v, want %+v", got, want)
		}
	})
	cyclic := manifest(topOK, []string{
		it("intro", `"parent":"p","status":"closed","closeOutcome":"duplicate","closeTarget":"z"`),
		it("p", ""), it("q", ""),
		it("x", `"parent":"q","status":"closed","closeOutcome":"duplicate","closeTarget":"z"`),
		it("z", `"parent":"y","status":"closed","closeOutcome":"superseded","closeTarget":"x"`),
		it("y", `"parent":"q"`),
		it("w", `"parent":"y","status":"closed","closeOutcome":"superseded","closeTarget":"x"`),
	}, nil)
	t.Run("cycle of units under per-node", func(t *testing.T) {
		r := CheckGraph(parsed(t, cyclic), GraphOptions{PerNode: true})
		sameFound(t, r.Diagnostics, []found{{"unit_order_cycle", "items[3].closeTarget", "x"}})
		if !reflect.DeepEqual(r.Diagnostics[0].Cycle, []string{"x", "z"}) {
			t.Errorf("cycle %v, want [x z]", r.Diagnostics[0].Cycle)
		}
		if r.Units != nil {
			t.Error("units were ordered despite the cycle")
		}
	})
	t.Run("the same file under all", func(t *testing.T) {
		r := CheckGraph(parsed(t, cyclic), GraphOptions{})
		sameFound(t, r.Diagnostics, nil)
	})
}

// normalize turns empty edge lists into the form viewUnits builds.
func normalize(in []unitView) []unitView {
	for i := range in {
		if in[i].edges == nil {
			in[i].edges = []int{}
		}
	}
	return in
}

// TestChildIDs_Plan — matrix row 13 (FR-006, the plan of ids): children of
// one parent take .(s+1)…(s+N) in manifest order, wherever the parent
// stands; the top level keeps manifest order; an explicit id P.k of the
// manifest raises s.
func TestChildIDs_Plan(t *testing.T) {
	m := parsed(t, manifest(topOK, []string{
		it("z-child", `"parent":"P"`), it("t", ""), it("P", ""), it("a-child", `"parent":"P"`), it("b", ""),
	}, nil))
	top, byParent := Children(m)
	if !reflect.DeepEqual(top, []int{1, 2, 4}) {
		t.Errorf("top level %v, want [1 2 4] (manifest order)", top)
	}
	if !reflect.DeepEqual(byParent["P"], []int{0, 3}) {
		t.Errorf("children of P %v, want [0 3] (manifest order, not by key)", byParent["P"])
	}
	if got := ChildIDs(m, "demo-7", len(byParent["P"]), 3); !reflect.DeepEqual(got, []string{"demo-7.4", "demo-7.5"}) {
		t.Errorf("ids %v, want [demo-7.4 demo-7.5] after the occupied .3", got)
	}

	explicit := parsed(t, manifest(topOK, []string{
		it("x", `"id":"demo-p.90"`), it("y", `"id":"demo-p.90a"`), it("w", `"id":"demo-pp.97"`),
		it("overflow", `"id":"demo-p.999999999999999999999999"`), it("c", ""), it("d", ""),
	}, nil))
	if got := ChildIDs(explicit, "demo-p", 2, 0); !reflect.DeepEqual(got, []string{"demo-p.91", "demo-p.92"}) {
		t.Errorf("ids %v, want [demo-p.91 demo-p.92] after the largest representable suffix .90", got)
	}
	if got := ChildIDs(explicit, "demo-p", 1, 95); !reflect.DeepEqual(got, []string{"demo-p.96"}) {
		t.Errorf("ids %v, want [demo-p.96]: the occupied .95 is higher than the explicit .90", got)
	}

	// The insert stores an explicit id trimmed and in lower case, so
	// " DEMO-P.4 " takes demo-p.4 and the children start after it.
	upper := parsed(t, manifest(topOK, []string{it("x", `"id":" DEMO-P.4 "`), it("c", "")}, nil))
	if got := ChildIDs(upper, "demo-p", 1, 0); !reflect.DeepEqual(got, []string{"demo-p.5"}) {
		t.Errorf("ids %v, want [demo-p.5]: the explicit DEMO-P.4 is demo-p.4 once inserted", got)
	}
}

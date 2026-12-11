package imports

import (
	"slices"
	"testing"

	"skein-api/internal/issues"
)

// viewOf is the pass view of the items and edges of a manifest, with the
// items applied by earlier units given their ids.
func viewOf(t *testing.T, items []Item, edges []Edge, applied ...int) *passView {
	t.Helper()
	for i := range items {
		items[i].Index = i
	}
	for i := range edges {
		edges[i].Index = i
	}
	pg := &Progress{IDs: make([]string, len(items)), Planned: make([]string, len(items)),
		Edges: make([]string, len(edges)), Closes: map[int]string{}}
	for i := range pg.Edges {
		pg.Edges[i] = EdgeWaiting
	}
	for _, i := range applied {
		pg.IDs[i] = "P-" + items[i].Key
	}
	v, err := newPassView(&Manifest{Items: items, Edges: edges}, pg)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// TestProgress_OutOfItsRange — an item or an edge past the progress read
// is not applied and still waiting, not out of range.
func TestProgress_OutOfItsRange(t *testing.T) {
	p := &Progress{IDs: []string{"P-1"}, Edges: []string{EdgeWritten}}
	if !p.Applied(0) || p.Applied(1) || p.Applied(5) {
		t.Errorf("applied: 0 %v, 1 %v, 5 %v; want only 0", p.Applied(0), p.Applied(1), p.Applied(5))
	}
	if p.Waiting(0) || !p.Waiting(1) || !p.Waiting(5) {
		t.Errorf("waiting: 0 %v, 1 %v, 5 %v; want 1 and 5", p.Waiting(0), p.Waiting(1), p.Waiting(5))
	}
}

// TestProgress_TopApplied — the top is applied only when every item
// without a parent is, whichever of them is not.
func TestProgress_TopApplied(t *testing.T) {
	m := &Manifest{Items: []Item{{Index: 0, Key: "a"}, {Index: 1, Key: "c", Parent: "a"}, {Index: 2, Key: "b"}}}
	for _, tc := range []struct {
		name string
		ids  []string
		want bool
	}{
		{"every top item", []string{"P-1", "", "P-2"}, true},
		{"the first not", []string{"", "", "P-2"}, false},
		{"a later one not", []string{"P-1", "P-3", ""}, false},
	} {
		if got := (&Progress{IDs: tc.ids}).TopApplied(m); got != tc.want {
			t.Errorf("%s: top applied %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestPassView_ProgressOfAnotherManifest — a progress whose items or edges
// do not match the manifest in number is refused.
func TestPassView_ProgressOfAnotherManifest(t *testing.T) {
	m := &Manifest{Items: []Item{{Key: "a"}, {Key: "b"}}, Edges: []Edge{{From: "a", To: "b"}}}
	for _, tc := range []struct {
		name         string
		items, edges int
		ok           bool
	}{
		{"the same", 2, 1, true},
		{"fewer items", 1, 1, false},
		{"more items", 3, 1, false},
		{"fewer edges", 2, 0, false},
		{"more edges", 2, 2, false},
	} {
		_, err := newPassView(m, &Progress{IDs: make([]string, tc.items), Edges: make([]string, tc.edges)})
		if (err == nil) != tc.ok {
			t.Errorf("%s: err %v, want ok %v", tc.name, err, tc.ok)
		}
	}
}

// TestPassView_Ready — a unit is ready when the unit of its parent and the
// unit of the close target by key of each of its closed items committed;
// a close target by id, an outcome without a close link and a target in
// the unit itself wait for nothing.
func TestPassView_Ready(t *testing.T) {
	dup, done := issues.CloseOutcomeDuplicate, "done"
	items := func() []Item {
		return []Item{
			{Key: "p"},
			{Key: "t"},
			{Key: "a", Parent: "p", CloseOutcome: dup, CloseTargetID: "X-1"},
			{Key: "b", Parent: "p", CloseOutcome: dup, CloseTarget: "t"},
			{Key: "c", Parent: "p", CloseOutcome: done, CloseTarget: "t"},
			{Key: "d", Parent: "p", CloseOutcome: dup, CloseTarget: "e"},
			{Key: "e", Parent: "p"},
		}
	}
	for _, tc := range []struct {
		name    string
		unit    []int
		applied []int
		want    bool
	}{
		{"the parent not applied", []int{2}, []int{1}, false},
		{"a target by id", []int{2}, []int{0}, true},
		{"after a target by id, a target by key not applied", []int{2, 3}, []int{0}, false},
		{"a target by key applied by another unit", []int{2, 3}, []int{0, 1}, true},
		{"an outcome without a close link", []int{4}, []int{0}, true},
		{"the target in the unit itself", []int{5, 6}, []int{0}, true},
	} {
		v := viewOf(t, items(), nil, tc.applied...)
		if got := v.ready(Unit{Parent: "p", Items: tc.unit}); got != tc.want {
			t.Errorf("%s: ready %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestPassView_UnitEdges — a unit writes the waiting edges with one end in
// it and the other applied, in it or an existing issue: the unit of the
// second end (INV-28).
func TestPassView_UnitEdges(t *testing.T) {
	items := func() []Item { return []Item{{Key: "a"}, {Key: "b"}, {Key: "c"}, {Key: "d"}} }
	for _, tc := range []struct {
		name    string
		edge    Edge
		unit    []int
		applied []int
		want    bool
	}{
		{"both ends in the unit", Edge{From: "a", To: "b"}, []int{0, 1}, nil, true},
		{"from in the unit, to applied", Edge{From: "b", To: "a"}, []int{1}, []int{0}, true},
		{"to at index 0 in the unit, from applied", Edge{From: "b", To: "a"}, []int{0}, []int{1}, true},
		{"to in the unit, from applied", Edge{From: "a", To: "c"}, []int{2}, []int{0}, true},
		{"from in the unit, to not applied", Edge{From: "a", To: "c"}, []int{0}, nil, false},
		{"to in the unit, from not applied", Edge{From: "c", To: "a"}, []int{0}, nil, false},
		{"both ends applied by other units", Edge{From: "c", To: "d"}, []int{0}, []int{2, 3}, false},
		{"to an existing issue from the unit", Edge{From: "a", ToID: "X-1"}, []int{0}, nil, true},
		{"to an existing issue from another unit", Edge{From: "a", ToID: "X-1"}, []int{1}, []int{0}, false},
	} {
		v := viewOf(t, items(), []Edge{tc.edge}, tc.applied...)
		if got := len(v.unitEdges(Unit{Items: tc.unit})) == 1; got != tc.want {
			t.Errorf("%s: written by the unit %v, want %v", tc.name, got, tc.want)
		}
	}
	t.Run("an edge no longer waiting", func(t *testing.T) {
		v := viewOf(t, items(), []Edge{{From: "a", To: "b"}})
		v.pg.Edges[0] = EdgeWritten
		if got := v.unitEdges(Unit{Items: []int{0, 1}}); len(got) != 0 {
			t.Errorf("the unit writes %v, want nothing", got)
		}
	})
}

// TestFailedItems — each item of a refused unit fails with the first
// finding of its own (at the item, a member of it, or an edge that leaves
// it), else with the first finding of the unit.
func TestFailedItems(t *testing.T) {
	m := &Manifest{Items: []Item{{Index: 0, Key: "a"}, {Index: 1, Key: "b"}, {Index: 2, Key: "c"}}}
	diags := []Diagnostic{
		placedByPath(Diagnostic{Code: "first", Path: "root.parentId"}),
		placedByPath(Diagnostic{Code: "b-title", Path: "items[1].title"}),
		placedByPath(Diagnostic{Code: "b-later", Path: "items[1]"}),
		placedByPath(Diagnostic{Code: "c-edge", Path: "edges[0].toId", Key: "c"}),
	}
	got := failedItems(m, Unit{Items: []int{0, 1, 2}}, diags)
	want := []failedItem{{Index: 0, Code: "first", Path: "root.parentId"},
		{Index: 1, Code: "b-title", Path: "items[1].title"}, {Index: 2, Code: "c-edge", Path: "edges[0].toId"}}
	if !slices.Equal(got, want) {
		t.Errorf("failed items %+v, want %+v", got, want)
	}
}

// TestPlacedByPath — a finding is placed by the element its path names.
func TestPlacedByPath(t *testing.T) {
	for _, tc := range []struct {
		path    string
		section int
		index   int
	}{
		{"items[3].title", sectionItems, 3},
		{"edges[2]", sectionEdges, 2},
		{"root.parentId", sectionTop, 0},
	} {
		d := placedByPath(Diagnostic{Path: tc.path})
		if int(d.section) != tc.section || d.index != tc.index {
			t.Errorf("%s: section %d index %d, want %d %d", tc.path, d.section, d.index, tc.section, tc.index)
		}
	}
}

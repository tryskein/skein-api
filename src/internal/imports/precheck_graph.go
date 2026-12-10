package imports

// precheck_graph.go — the check of the graph of a parsed manifest that needs
// no database (US-2, the edge table of the specification): references by
// key, cycles, edges, statuses and close targets, the rule of explicit ids;
// then the split into units of commitment of per-node (INV-28) and the plan
// of child ids (FR-006). Existence, visibility and rights of what the
// manifest names outside itself are checked against the database later.

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	"skein-api/internal/dependencies"
	"skein-api/internal/errcode"
	"skein-api/internal/issues"
)

// GraphOptions are what the check of the graph needs to know besides the
// manifest.
type GraphOptions struct {
	// CustomProject tells that the target project gives its top-level
	// issues explicit ids (custom mode) instead of a counter.
	CustomProject bool
	// PerNode tells that the import commits unit by unit (atomic=per-node);
	// only then is a cycle between units a defect.
	PerNode bool
}

// GraphResult is the outcome of the check of the graph.
type GraphResult struct {
	// Diagnostics are the defects, ordered by SortDiagnostics.
	Diagnostics []Diagnostic
	// Warnings are findings that do not refuse the import
	// (external_ref_duplicate), in the same order.
	Warnings []Diagnostic
	// Units are the units of commitment in the order they are committed
	// (INV-28); nil when the parent links or the dependencies of the units
	// have a cycle.
	Units []Unit
}

// Unit is one unit of commitment of per-node (INV-28): the items without a
// parent in the manifest, or the direct children of one item.
type Unit struct {
	// Parent is the key of the item whose children the unit holds; empty
	// for the unit of the root.
	Parent string
	// Items are the indexes of the items of the unit, in manifest order.
	Items []int
	// Edges are the indexes of the edges committed with the unit: those
	// whose later end, in the order of the units, is in it.
	Edges []int
}

// CheckGraph checks the graph of a parsed manifest. It reads only what Parse
// left valid: an item or an edge whose key failed its check takes no part.
func CheckGraph(m *Manifest, opt GraphOptions) GraphResult {
	g := newGraph(m)
	g.checkReferences()
	g.checkParentCycles()
	g.checkItems(opt)
	g.checkEdges()
	g.checkDependencyCycles()
	units, unitDiag := g.units()
	if unitDiag != nil && opt.PerNode {
		g.diags = append(g.diags, *unitDiag)
	}
	if unitDiag != nil {
		units = nil
	}
	m.place(g.diags)
	m.place(g.warns)
	SortDiagnostics(g.diags)
	SortDiagnostics(g.warns)
	return GraphResult{Diagnostics: g.diags, Warnings: g.warns, Units: units}
}

type graph struct {
	m *Manifest
	// byKey is the index of the item of each key: the first, when Parse
	// found the key twice.
	byKey map[string]int
	// parentOK tells, by item index, that the parent of the item is a key
	// of the manifest; closeOK the same of the close target.
	parentOK []bool
	closeOK  []bool
	// toOK tells, by edge index, that both ends of the edge are usable:
	// from is a key, to a key or toId is given.
	toOK []bool
	// inParentCycle marks the items on a cycle of parent links.
	inParentCycle []bool
	diags         []Diagnostic
	warns         []Diagnostic
}

func newGraph(m *Manifest) *graph {
	g := &graph{
		m:             m,
		byKey:         map[string]int{},
		parentOK:      make([]bool, len(m.Items)),
		closeOK:       make([]bool, len(m.Items)),
		toOK:          make([]bool, len(m.Edges)),
		inParentCycle: make([]bool, len(m.Items)),
	}
	for _, it := range m.Items {
		if it.Key == "" {
			continue
		}
		if _, dup := g.byKey[it.Key]; !dup {
			g.byKey[it.Key] = it.Index
		}
	}
	return g
}

func itemPath(i int) string { return "items[" + strconv.Itoa(i) + "]" }
func edgePath(i int) string { return "edges[" + strconv.Itoa(i) + "]" }

func (g *graph) itemDiag(i int, code errcode.Code, path, reason string) {
	g.diags = append(g.diags, Diagnostic{Code: code.String(), Path: path, Key: g.m.Items[i].Key,
		Reason: reason, section: sectionItems, index: i})
}

func (g *graph) edgeDiag(i int, code errcode.Code, path, reason string) {
	g.diags = append(g.diags, Diagnostic{Code: code.String(), Path: path, Key: g.m.Edges[i].From,
		Reason: reason, section: sectionEdges, index: i})
}

// The reasons of unknown_key. The key of the finding is the element the
// reference is on (the item, or the from of the edge), not the missing
// key, so each reason names the member at the path and what the key is;
// a reason never quotes the manifest.
const (
	reasonUnknownParent      = "parent is not the key of any item; key is the item that names it"
	reasonUnknownCloseTarget = "closeTarget is not the key of any item; key is the item that names it"
	reasonUnknownFrom        = "from is not the key of any item; key is that from"
	reasonUnknownTo          = "to is not the key of any item; key is the from of the edge"
)

// checkReferences reports a parent, close target or edge end that is not a
// key of the manifest.
func (g *graph) checkReferences() {
	for _, it := range g.m.Items {
		if it.Parent != "" {
			if _, ok := g.byKey[it.Parent]; ok {
				g.parentOK[it.Index] = true
			} else {
				g.itemDiag(it.Index, errcode.UnknownKey, itemPath(it.Index)+".parent", reasonUnknownParent)
			}
		}
		if it.CloseTarget != "" {
			if _, ok := g.byKey[it.CloseTarget]; ok {
				g.closeOK[it.Index] = true
			} else {
				g.itemDiag(it.Index, errcode.UnknownKey, itemPath(it.Index)+".closeTarget", reasonUnknownCloseTarget)
			}
		}
	}
	for _, e := range g.m.Edges {
		ok := e.From != "" && (e.To != "" || e.ToID != "")
		if e.From != "" {
			if _, known := g.byKey[e.From]; !known {
				g.edgeDiag(e.Index, errcode.UnknownKey, edgePath(e.Index)+".from", reasonUnknownFrom)
				ok = false
			}
		}
		if e.To != "" {
			if _, known := g.byKey[e.To]; !known {
				g.edgeDiag(e.Index, errcode.UnknownKey, edgePath(e.Index)+".to", reasonUnknownTo)
				ok = false
			}
		}
		g.toOK[e.Index] = ok
	}
}

// parentIndex is the index of the parent item of item i, or -1.
func (g *graph) parentIndex(i int) int {
	if !g.parentOK[i] {
		return -1
	}
	return g.byKey[g.m.Items[i].Parent]
}

// checkParentCycles reports each cycle of parent links once, at the item of
// the cycle with the lowest index, with the keys of the cycle from that
// item along its parents.
func (g *graph) checkParentCycles() {
	// state: 0 not seen, 1 on the current walk, 2 done.
	state := make([]int, len(g.m.Items))
	for start := range g.m.Items {
		if state[start] != 0 {
			continue
		}
		var walk []int
		cur := start
		for cur >= 0 && state[cur] == 0 {
			state[cur] = 1
			walk = append(walk, cur)
			cur = g.parentIndex(cur)
		}
		if cur >= 0 && state[cur] == 1 {
			// The walk closed on itself at cur: the cycle is the tail of
			// the walk from cur.
			pos := indexOf(walk, cur)
			low := pos
			for p := pos; p < len(walk); p++ {
				if walk[p] < walk[low] {
					low = p
				}
			}
			rotated := append(append([]int(nil), walk[low:]...), walk[pos:low]...)
			keys := make([]string, 0, len(rotated))
			for _, i := range rotated {
				keys = append(keys, g.m.Items[i].Key)
				g.inParentCycle[i] = true
			}
			first := rotated[0]
			d := Diagnostic{Code: errcode.ParentCycle.String(), Path: itemPath(first) + ".parent",
				Key: g.m.Items[first].Key, Reason: "the parents of the items form a cycle", Cycle: keys,
				section: sectionItems, index: first}
			g.diags = append(g.diags, d)
		}
		for _, i := range walk {
			state[i] = 2
		}
	}
}

func indexOf(s []int, v int) int {
	for i, x := range s {
		if x == v {
			return i
		}
	}
	return -1
}

// checkItems checks each item against the rules of statuses, close targets
// and explicit ids, and warns of an externalRef two items share.
func (g *graph) checkItems(opt GraphOptions) {
	refs := map[string]bool{}
	for _, it := range g.m.Items {
		i := it.Index
		path := itemPath(i)
		g.checkClose(it)
		if it.Status == issues.StatusStanding {
			if p := g.parentIndex(i); p >= 0 && g.m.Items[p].Status == issues.StatusStanding {
				g.itemDiag(i, errcode.NestedStandingForbidden, path+".status",
					"a standing item cannot be the child of a standing item")
			}
		}
		g.checkID(it, opt)
		if it.ExternalRef != nil && *it.ExternalRef != "" {
			if refs[*it.ExternalRef] {
				g.warns = append(g.warns, Diagnostic{Code: WarningExternalRefDuplicate, Path: path + ".externalRef",
					Key: it.Key, Reason: "another item has the same externalRef", section: sectionItems, index: i})
			}
			refs[*it.ExternalRef] = true
		}
	}
}

// checkClose checks the members of closing: an outcome only with status
// closed and always with it; a target exactly for duplicate and superseded,
// by key or by id, not both.
func (g *graph) checkClose(it Item) {
	i, path := it.Index, itemPath(it.Index)
	hasTarget := it.CloseTarget != "" || it.CloseTargetID != ""
	if it.Status != issues.StatusClosed {
		for _, c := range []struct {
			set  bool
			name string
		}{
			{it.CloseOutcome != "", "closeOutcome"},
			{it.ClosedReason != nil, "closedReason"},
			{it.CloseTarget != "", "closeTarget"},
			{it.CloseTargetID != "", "closeTargetId"},
		} {
			if c.set {
				g.itemDiag(i, errcode.ValidationError, path+"."+c.name, "the member is allowed only with status closed")
			}
		}
		return
	}
	if it.CloseOutcome == "" {
		g.itemDiag(i, errcode.ValidationError, path+".closeOutcome", "an item with status closed needs closeOutcome")
		return
	}
	if it.CloseTarget != "" && it.CloseTargetID != "" {
		g.itemDiag(i, errcode.CloseTargetConflict, path, "an item names closeTarget or closeTargetId, not both")
		return
	}
	needsTarget := it.CloseOutcome == issues.CloseOutcomeDuplicate || it.CloseOutcome == issues.CloseOutcomeSuperseded
	switch {
	case needsTarget && !hasTarget:
		g.itemDiag(i, errcode.CloseOutcomeLinkRequired, path+".closeOutcome",
			"closeOutcome "+it.CloseOutcome+" needs closeTarget or closeTargetId")
	case !needsTarget && hasTarget:
		member := "closeTarget"
		if it.CloseTargetID != "" {
			member = "closeTargetId"
		}
		g.itemDiag(i, errcode.CloseTargetConflict, path+"."+member,
			"closeOutcome "+it.CloseOutcome+" takes no close target")
	case it.CloseTarget != "" && it.CloseTarget == it.Key:
		g.itemDiag(i, errcode.DependencySelfReference, path+".closeTarget", "an item cannot be its own close target")
	}
}

// checkID applies the rule of explicit ids: an id exactly for an item that
// becomes a top-level issue of a custom project.
func (g *graph) checkID(it Item, opt GraphOptions) {
	path := itemPath(it.Index)
	topOfCustom := opt.CustomProject && it.Parent == "" && g.m.RootParentID == ""
	switch {
	case it.ID != "" && !topOfCustom:
		g.itemDiag(it.Index, errcode.IDNotAllowed, path+".id",
			"only an item that becomes a top-level issue of a custom project takes an id")
	case it.ID == "" && topOfCustom && it.Key != "":
		g.itemDiag(it.Index, errcode.IDRequired, path+".id",
			"an item that becomes a top-level issue of a custom project needs an id")
	}
}

// closeLink is the edge closing an item writes (INV-24): duplicates from
// the closed item to its target, supersedes from the target to the closed
// item; ok is false for an item that writes none by key or id.
func (g *graph) closeLink(it Item) (from, to endpoint, depType string, ok bool) {
	if it.Status != issues.StatusClosed || it.Key == "" {
		return endpoint{}, endpoint{}, "", false
	}
	var target endpoint
	switch {
	case it.CloseTarget != "" && g.closeOK[it.Index]:
		target = endpoint{key: it.CloseTarget}
	case it.CloseTargetID != "":
		target = endpoint{id: it.CloseTargetID}
	default:
		return endpoint{}, endpoint{}, "", false
	}
	self := endpoint{key: it.Key}
	switch it.CloseOutcome {
	case issues.CloseOutcomeDuplicate:
		return self, target, dependencies.DepDuplicates, true
	case issues.CloseOutcomeSuperseded:
		return target, self, dependencies.DepSupersedes, true
	}
	return endpoint{}, endpoint{}, "", false
}

// endpoint is an end of an edge: a key of the manifest or the id of an
// existing issue.
type endpoint struct {
	key string
	id  string
}

type edgeTriple struct {
	from, to endpoint
	depType  string
}

// checkEdges checks the close links of the items against each other, then
// each usable edge: gate only on waits-for, no edge to itself, no repeated
// edge, no blocking edge at a standing item of the manifest, and an edge
// against the close link of its item. An edge with the ends and type of a
// close link is that link: one edge is written.
func (g *graph) checkEdges() {
	closeLinks := map[edgeTriple]bool{}
	for _, it := range g.m.Items {
		from, to, t, ok := g.closeLink(it)
		if !ok {
			continue
		}
		link := edgeTriple{from, to, t}
		// Two items closed as duplicates of each other, or each superseded
		// by the other, write two links of one type in opposite
		// directions: the write of the later one refuses (INV-24), so the
		// manifest is refused here, at the later item.
		if closeLinks[edgeTriple{to, from, t}] {
			g.itemDiag(it.Index, errcode.CloseTargetConflict, itemPath(it.Index)+".closeTarget",
				"the close target is closed against this item the same way")
			continue
		}
		closeLinks[link] = true
	}
	seen := map[edgeTriple]bool{}
	for _, e := range g.m.Edges {
		i, path := e.Index, edgePath(e.Index)
		if e.Gate != "" && e.Type != "" && e.Type != dependencies.DepWaitsFor {
			g.edgeDiag(i, errcode.GateNotAllowed, path+".gate", "gate is allowed only on a waits-for edge")
		}
		if !g.toOK[i] || e.Type == "" {
			continue
		}
		if e.To != "" && e.To == e.From {
			g.edgeDiag(i, errcode.DependencySelfReference, path+".to", "an edge cannot point at its own item")
			continue
		}
		t := edgeTriple{endpoint{key: e.From}, endpoint{key: e.To, id: e.ToID}, e.Type}
		if seen[t] {
			g.edgeDiag(i, errcode.DuplicateEdge, path, "another edge has the same ends and type")
			continue
		}
		seen[t] = true
		reverse := edgeTriple{t.to, t.from, t.depType}
		if closeLinks[reverse] && !closeLinks[t] {
			g.edgeDiag(i, errcode.CloseTargetConflict, path,
				"the edge runs against the edge closing its item writes")
		}
		if e.To != "" && (e.Type == dependencies.DepBlocks || e.Type == dependencies.DepWaitsFor) {
			if g.m.Items[g.byKey[e.To]].Status == issues.StatusStanding {
				g.edgeDiag(i, errcode.BlockerTargetStanding, path+".to",
					"a "+e.Type+" edge cannot point at a standing item")
			}
		}
	}
}

// checkDependencyCycles reports each cycle of blocks and waits-for edges
// between items of the manifest once: at its edge of the lowest index, with
// the keys of the cycle from the start of that edge.
func (g *graph) checkDependencyCycles() {
	n := len(g.m.Items)
	out := make([][]Edge, n)
	for _, e := range g.m.Edges {
		if !g.toOK[e.Index] || e.To == "" || e.To == e.From {
			continue
		}
		if e.Type != dependencies.DepBlocks && e.Type != dependencies.DepWaitsFor {
			continue
		}
		from := g.byKey[e.From]
		out[from] = append(out[from], e)
	}
	comp := stronglyConnected(n, func(v int) []int {
		next := make([]int, 0, len(out[v]))
		for _, e := range out[v] {
			next = append(next, g.byKey[e.To])
		}
		return next
	})
	reported := map[int]bool{}
	for _, e := range g.m.Edges {
		if !g.toOK[e.Index] || e.To == "" || e.To == e.From {
			continue
		}
		if e.Type != dependencies.DepBlocks && e.Type != dependencies.DepWaitsFor {
			continue
		}
		from, to := g.byKey[e.From], g.byKey[e.To]
		c := comp[from]
		if c != comp[to] || reported[c] {
			continue
		}
		reported[c] = true
		// The shortest way back from the end of this edge to its start,
		// inside the component, taking edges in manifest order.
		path := g.shortestPath(out, comp, to, from)
		keys := []string{e.From, e.To}
		for _, v := range path[:len(path)-1] {
			keys = append(keys, g.m.Items[v].Key)
		}
		g.diags = append(g.diags, Diagnostic{Code: errcode.DependencyCycle.String(), Path: edgePath(e.Index),
			Key: e.From, Reason: "the blocks and waits-for edges form a cycle", Cycle: keys,
			section: sectionEdges, index: e.Index})
	}
}

// shortestPath is the breadth-first path from a to b inside one component,
// as the items after a up to and including b.
func (g *graph) shortestPath(out [][]Edge, comp []int, a, b int) []int {
	prev := map[int]int{a: -1}
	queue := []int{a}
	for len(queue) > 0 {
		v := queue[0]
		queue = queue[1:]
		if v == b {
			break
		}
		for _, e := range out[v] {
			w := g.byKey[e.To]
			if _, seen := prev[w]; seen || comp[w] != comp[a] {
				continue
			}
			prev[w] = v
			queue = append(queue, w)
		}
	}
	var path []int
	for v := b; v != a; v = prev[v] {
		path = append([]int{v}, path...)
	}
	if a == b {
		return []int{b}
	}
	return path
}

// stronglyConnected numbers the strongly connected components of a graph of
// n vertices (Tarjan); a vertex alone without a loop is a component of its
// own.
func stronglyConnected(n int, next func(int) []int) []int {
	index := make([]int, n)
	low := make([]int, n)
	onStack := make([]bool, n)
	comp := make([]int, n)
	for i := range index {
		index[i] = -1
	}
	var stack []int
	counter, comps := 0, 0
	var visit func(v int)
	visit = func(v int) {
		index[v], low[v] = counter, counter
		counter++
		stack = append(stack, v)
		onStack[v] = true
		for _, w := range next(v) {
			if index[w] < 0 {
				visit(w)
				low[v] = min(low[v], low[w])
			} else if onStack[w] {
				low[v] = min(low[v], index[w])
			}
		}
		if low[v] == index[v] {
			for {
				w := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				onStack[w] = false
				comp[w] = comps
				if w == v {
					break
				}
			}
			comps++
		}
	}
	for v := 0; v < n; v++ {
		if index[v] < 0 {
			visit(v)
		}
	}
	return comp
}

// ---- units of commitment (INV-28) ----

// unitDep is a dependency of one unit on another and the item that makes
// it: the node whose children the unit holds, or the closed item whose
// target is in the other unit.
type unitDep struct {
	on   int
	item int
	// close tells a dependency of a close target from one of the
	// hierarchy.
	close bool
}

// units splits the items into units of commitment and orders them:
// topologically by their dependencies, ties broken by a breadth-first walk
// of the tree in manifest order. A cycle between units gives the
// unit_order_cycle finding and no order; so does a cycle of parents, which
// is its own finding.
func (g *graph) units() ([]Unit, *Diagnostic) {
	for _, in := range g.inParentCycle {
		if in {
			return nil, nil
		}
	}
	// Unit 0 is the root; a unit of a node is made for each item that has
	// children.
	unitOfNode := map[int]int{}
	units := []Unit{{}}
	children := make([][]int, len(g.m.Items))
	for _, it := range g.m.Items {
		if p := g.parentIndex(it.Index); p >= 0 {
			children[p] = append(children[p], it.Index)
		}
	}
	unitOfItem := make([]int, len(g.m.Items))
	for i := range unitOfItem {
		unitOfItem[i] = -1
	}
	// The breadth-first walk from the root gives each reachable item its
	// unit and each unit its rank.
	var queue []int
	for _, it := range g.m.Items {
		if it.Key == "" || it.Parent != "" {
			continue
		}
		unitOfItem[it.Index] = 0
		units[0].Items = append(units[0].Items, it.Index)
		queue = append(queue, it.Index)
	}
	for len(queue) > 0 {
		v := queue[0]
		queue = queue[1:]
		if len(children[v]) == 0 {
			continue
		}
		u := len(units)
		unitOfNode[v] = u
		units = append(units, Unit{Parent: g.m.Items[v].Key})
		for _, c := range children[v] {
			unitOfItem[c] = u
			units[u].Items = append(units[u].Items, c)
			queue = append(queue, c)
		}
	}

	// Dependencies: a unit of a node on the unit holding the node; the unit
	// of a closed item on the unit of its close target by key.
	deps := make([][]unitDep, len(units))
	for v, u := range unitOfNode {
		deps[u] = append(deps[u], unitDep{on: unitOfItem[v], item: v})
	}
	for _, it := range g.m.Items {
		if it.Status != issues.StatusClosed || !g.closeOK[it.Index] {
			continue
		}
		own, target := unitOfItem[it.Index], unitOfItem[g.byKey[it.CloseTarget]]
		if own >= 0 && target >= 0 && own != target {
			deps[own] = append(deps[own], unitDep{on: target, item: it.Index, close: true})
		}
	}
	for u := range deps {
		sort.Slice(deps[u], func(a, b int) bool { return deps[u][a].item < deps[u][b].item })
	}

	order, rest := topoOrder(deps)
	if len(rest) > 0 {
		return nil, g.unitCycle(deps, rest)
	}
	position := make([]int, len(units))
	for p, u := range order {
		position[u] = p
	}
	for _, e := range g.m.Edges {
		if !g.toOK[e.Index] || e.Type == "" {
			continue
		}
		u := unitOfItem[g.byKey[e.From]]
		if e.To != "" {
			if w := unitOfItem[g.byKey[e.To]]; w >= 0 && (u < 0 || position[w] > position[u]) {
				u = w
			}
		}
		if u >= 0 {
			units[u].Edges = append(units[u].Edges, e.Index)
		}
	}
	out := make([]Unit, 0, len(units))
	for _, u := range order {
		if u == 0 && len(units[0].Items) == 0 {
			continue
		}
		out = append(out, units[u])
	}
	return out, nil
}

// topoOrder orders units so that each comes after those it depends on,
// taking among the ready units the lowest number, which is the rank of the
// breadth-first walk. The units it cannot order are returned as rest.
func topoOrder(deps [][]unitDep) (order []int, rest []int) {
	n := len(deps)
	waiting := make([]int, n)
	dependents := make([][]int, n)
	for u, ds := range deps {
		for _, d := range ds {
			waiting[u]++
			dependents[d.on] = append(dependents[d.on], u)
		}
	}
	done := make([]bool, n)
	for len(order) < n {
		next := -1
		for u := 0; u < n; u++ {
			if !done[u] && waiting[u] == 0 {
				next = u
				break
			}
		}
		if next < 0 {
			break
		}
		done[next] = true
		order = append(order, next)
		for _, d := range dependents[next] {
			waiting[d]--
		}
	}
	for u := 0; u < n; u++ {
		if !done[u] {
			rest = append(rest, u)
		}
	}
	return order, rest
}

// unitCycle names one cycle among the units that could not be ordered: the
// walk from the lowest of them along the first dependency inside the rest,
// by the keys of the items that make each dependency.
func (g *graph) unitCycle(deps [][]unitDep, rest []int) *Diagnostic {
	left := map[int]bool{}
	for _, u := range rest {
		left[u] = true
	}
	// Every unit left waits on another unit left, so the walk closes.
	seenAt := map[int]int{}
	var walk []unitDep
	u := rest[0]
	for {
		if p, ok := seenAt[u]; ok {
			walk = walk[p:]
			break
		}
		seenAt[u] = len(walk)
		var step unitDep
		for _, d := range deps[u] {
			if left[d.on] {
				step = d
				break
			}
		}
		walk = append(walk, step)
		u = step.on
	}
	// A cycle among units holds at least one close target: the links of the
	// hierarchy alone form a tree. The cycle is named from the close target
	// of the lowest item.
	first := -1
	for p, d := range walk {
		if d.close && (first < 0 || d.item < walk[first].item) {
			first = p
		}
	}
	walk = append(walk[first:], walk[:first]...)
	keys := make([]string, 0, len(walk))
	for _, d := range walk {
		keys = append(keys, g.m.Items[d.item].Key)
	}
	at := walk[0].item
	return &Diagnostic{Code: errcode.UnitOrderCycle.String(), Path: itemPath(at) + ".closeTarget",
		Key: g.m.Items[at].Key, Reason: fmt.Sprintf("the units of per-node depend on each other in a cycle of %d links", len(keys)),
		Cycle: keys, section: sectionItems, index: at}
}

// ---- the plan of ids (FR-006) ----

// Children returns the indexes of the items without a parent and, by key,
// those of the children of each item, all in manifest order: the order in
// which they receive their ids, wherever the parent stands in the file.
func Children(m *Manifest) (top []int, byParent map[string][]int) {
	byParent = map[string][]int{}
	for _, it := range m.Items {
		if it.Key == "" {
			continue
		}
		if it.Parent == "" {
			top = append(top, it.Index)
			continue
		}
		byParent[it.Parent] = append(byParent[it.Parent], it.Index)
	}
	return top, byParent
}

// ChildIDs plans the ids of n children of the issue parentID:
// parentID.(s+1) … parentID.(s+n), where s is the larger of occupied (the
// highest suffix already taken under the parent, as nextChildID counts it)
// and the highest suffix k of an explicit id parentID.k in the manifest.
// An explicit id is compared in the canonical form its insert gives it
// (issues.ValidateCustomID: trimmed, lower case), so " DEMO-P.1 " takes
// demo-p.1.
func ChildIDs(m *Manifest, parentID string, n, occupied int) []string {
	s := occupied
	prefix := parentID + "."
	for _, it := range m.Items {
		rest, ok := strings.CutPrefix(strings.TrimSpace(strings.ToLower(it.ID)), prefix)
		if !ok || rest == "" || strings.ContainsFunc(rest, func(r rune) bool { return r < '0' || r > '9' }) {
			continue
		}
		if k, err := strconv.Atoi(rest); err == nil && k > s {
			s = k
		}
	}
	out := make([]string, n)
	for i := range out {
		out[i] = prefix + strconv.Itoa(s+i+1)
	}
	return out
}

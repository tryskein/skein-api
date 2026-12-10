package imports

// render_test.go — the rendering of a result for its reader (INV-29,
// SC-025) and the store of renderings (one row per snapshot and rendering).

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"skein-api/internal/attachments"
	"skein-api/internal/auth"
	"skein-api/internal/authz"
	"skein-api/internal/dependencies"
	"skein-api/internal/errcode"
	"skein-api/internal/issues"
	"skein-api/internal/testsupport"
)

// strings collects every string value of a decoded JSON document.
func jsonStrings(v any, out *[]string) {
	switch x := v.(type) {
	case string:
		*out = append(*out, x)
	case []any:
		for _, e := range x {
			jsonStrings(e, out)
		}
	case map[string]any:
		for _, e := range x {
			jsonStrings(e, out)
		}
	}
}

// nodeByListing is the node a reader must get for parent: its children as
// the reader lists them, isBlocked from the listing and the unavailable
// blocking links from each child's card.
func (e *resultEnv) nodeByListing(parent, key string, reader uuid.UUID, name string) ResultNode {
	e.t.Helper()
	ctx := auth.WithUserRole(auth.WithUserID(context.Background(), reader), "user")
	listed, err := e.store.ListAllIssues(ctx, issues.ListAllIssuesArgs{Scope: authz.ForUser(reader), Caller: reader,
		CallerUsername: name, ParentID: &parent, Limit: 100})
	if err != nil {
		e.t.Fatalf("list the children of %s: %v", parent, err)
	}
	n := ResultNode{Key: key, ID: parent, Children: len(listed.Items)}
	for _, it := range listed.Items {
		if it.IsBlocked {
			n.Blocked++
		}
		card, err := e.store.GetIssue(ctx, it.ID)
		if err != nil {
			e.t.Fatalf("read the card of %s: %v", it.ID, err)
		}
		n.UnavailableBlockingLinks += card.UnavailableBlockingLinks
	}
	n.Unblocked = n.Children - n.Blocked
	return n
}

// TestRender_ReaderHorizon — INV-29, SC-025, matrix row 47: a reader with
// a narrow horizon gets no status of an external target and only the code
// of an unreachable target; counters only by targets in the horizon;
// external targets and root.parentId by path; the ids of issues created
// under a parent of another project are the same for every reader.
func TestRender_ReaderHorizon(t *testing.T) {
	e := newResultEnv(t)
	bob, bName := testsupport.SeedUser(t, e.pool, "user")
	testsupport.AddProjectMember(t, e.pool, e.p, bob, "member")
	q, qPrefix := testsupport.SeedProject(t, e.pool, e.alice, "resq")
	parent := testsupport.SeedIssue(t, e.pool, q, e.alice, qPrefix+"-1", "parent elsewhere", "open", 2)
	target := testsupport.SeedIssue(t, e.pool, q, e.alice, qPrefix+"-2", "external target", "in_progress", 2)
	closedTarget := testsupport.SeedIssue(t, e.pool, q, e.alice, qPrefix+"-3", "external closed", "closed", 2)

	root := e.imported("root", issues.StatusOpen, parent)
	child := e.imported("child", issues.StatusOpen, root)
	other := e.imported("other", issues.StatusOpen, root)
	testsupport.SeedDep(t, e.pool, child, closedTarget, dependencies.DepRelated, e.alice)
	testsupport.SeedDep(t, e.pool, child, target, dependencies.DepBlocks, e.alice)

	m := &Manifest{ImportID: "res-import", RootParentID: parent,
		Items: []Item{{Key: "root"}, {Key: "child", Parent: "root"}, {Key: "other", Parent: "root"},
			{Key: "pending", Parent: "root", Status: issues.StatusClosed,
				CloseOutcome: issues.CloseOutcomeDuplicate, CloseTarget: "root"}},
		Edges: []Edge{
			{From: "child", ToID: closedTarget, Type: dependencies.DepRelated},
			{From: "other", ToID: closedTarget, Type: dependencies.DepBlocks},
			{From: "child", ToID: target, Type: dependencies.DepBlocks},
		}}
	standing := Diagnostic{Code: errcode.BlockerTargetStanding.String(), Path: "edges[1].toId", Key: "other",
		Reason: "a blocks edge cannot point at a closed issue"}
	parentClosed := Diagnostic{Code: errcode.ParentClosed.String(), Path: rootParentPath,
		Reason: "root.parentId is closed and takes no children"}
	s := e.snapshot(SnapshotInput{ImportID: "res-import", Project: e.p, State: ResultPartial, Manifest: m,
		IssueIDs: []string{root, child, other, ""}, EdgeStates: []string{EdgeWritten, EdgeRefused, EdgeWritten},
		Errors: []Diagnostic{parentClosed, standing},
		// A failed item whose finding is at root.parentId: the reader gets
		// for it the code the finding itself gets.
		Partial: &SnapshotPartial{Committed: []string{"root", "child", "other"}, NotStarted: []string{"pending"},
			Failed:       []PartialFinding{{Key: "other", Code: parentClosed.Code, Origin: rootParentPath}},
			WaitingEdges: []string{}, RefusedEdges: []PartialFinding{{Path: "edges[1]", Code: standing.Code, TargetProject: &q}}}})
	if len(s.Edges) != 3 || s.Edges[0].Target != nil || s.Edges[1].Target != nil || s.Edges[2].Target == nil {
		t.Errorf("snapshot edges %+v, want target metadata only on the written block", s.Edges)
	}

	full := e.render(s, authz.ForUser(e.alice))
	narrow := e.render(s, authz.ForUser(bob))
	if got := full.Summary.Edges[dependencies.DepDuplicates]; got != 0 {
		t.Errorf("the pending child's close target contributed %d edges, want none", got)
	}

	if want := e.nodeByListing(root, "root", e.alice, e.aName); len(full.Nodes) != 1 || full.Nodes[0] != want || want.Blocked != 1 {
		t.Errorf("full horizon: nodes %+v, the listing gives %+v (one blocked child)", full.Nodes, want)
	}
	if want := e.nodeByListing(root, "root", bob, bName); len(narrow.Nodes) != 1 || narrow.Nodes[0] != want || want.Blocked != 0 {
		t.Errorf("narrow horizon: nodes %+v, the listing gives %+v (no blocked child)", narrow.Nodes, want)
	}

	if full.Errors[0].Code != errcode.ParentClosed.String() || full.Errors[1].Code != errcode.BlockerTargetStanding.String() {
		t.Errorf("full horizon findings: %+v", full.Errors)
	}
	wantNarrow := []ReportDiagnostic{
		{Code: errcode.ParentNotFound.String(), Path: rootParentPath, Reason: reasonUnreachable},
		{Code: errcode.IssueNotFound.String(), Path: "edges[1].toId", Key: "other", Reason: reasonUnreachable},
	}
	if got, _ := json.Marshal(narrow.Errors); string(got) != string(mustJSON(t, wantNarrow)) {
		t.Errorf("narrow horizon findings %s, want only the code of an unreachable target %s", got, mustJSON(t, wantNarrow))
	}
	if narrow.Partial == nil || narrow.Partial.RefusedEdges[0].Code != errcode.IssueNotFound.String() ||
		full.Partial.RefusedEdges[0].Code != errcode.BlockerTargetStanding.String() {
		t.Errorf("refused edges: narrow %+v, full %+v", narrow.Partial, full.Partial)
	}
	if len(narrow.Partial.Failed) != 1 || narrow.Partial.Failed[0].Code != errcode.ParentNotFound.String() ||
		narrow.Partial.Failed[0].Origin != "" || narrow.Partial.Failed[0].TargetProject != nil ||
		full.Partial.Failed[0].Code != errcode.ParentClosed.String() {
		t.Errorf("failed items: narrow %+v, full %+v; want the code of root.parentId, as in errors", narrow.Partial.Failed, full.Partial.Failed)
	}
	if narrow.ErrorCodes[errcode.IssueNotFound.String()] != 1 || narrow.ErrorCodes[errcode.ParentNotFound.String()] != 1 {
		t.Errorf("narrow errorCodes %v: counted by the codes the reader gets", narrow.ErrorCodes)
	}

	for name, d := range map[string]ResultDocument{"full": full, "narrow": narrow} {
		raw := mustJSON(t, d)
		var decoded any
		if err := json.Unmarshal(raw, &decoded); err != nil {
			t.Fatal(err)
		}
		var values []string
		jsonStrings(decoded, &values)
		for _, v := range values {
			switch v {
			case parent, target, closedTarget, q.String():
				t.Errorf("%s: the file names %q outside the target project: %s", name, v, raw)
			}
		}
		if len(d.Items) != 4 || d.Items[0].ID != root || d.Items[1].ID != child || d.Items[2].ID != other ||
			d.Items[3].Key != "pending" || d.Items[3].ID != "" {
			t.Errorf("%s: items %+v, want the created IDs under the parent's prefix and no ID for the pending child", name, d.Items)
		}
	}
	if narrow.Items[0].ID[:len(qPrefix)] != qPrefix {
		t.Errorf("the root created under %s has id %s", parent, narrow.Items[0].ID)
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// renderEnv adds a recorded snapshot and the result service to resultEnv.
type renderEnv struct {
	*resultEnv
	results *Results
	record  uuid.UUID
}

func newRenderEnv(t *testing.T) *renderEnv {
	e := newResultEnv(t)
	return &renderEnv{resultEnv: e, results: &Results{Pool: e.pool, LinkTTL: 10 * time.Minute},
		record: e.record(e.p, "running")}
}

// recorded records a snapshot of the items ids (one per key) as pass passNo.
func (e *renderEnv) recorded(passNo int, ids ...string) uuid.UUID {
	e.t.Helper()
	m := &Manifest{ImportID: "res-import"}
	for i := range ids {
		m.Items = append(m.Items, Item{Key: "k" + string(rune('a'+i))})
	}
	s := e.snapshot(SnapshotInput{ImportID: "res-import", Project: e.p, State: ResultPartial, Manifest: m,
		IssueIDs: ids, EdgeStates: []string{}})
	id, _ := e.pass(e.record, passNo, s, true)
	return id
}

func (e *renderEnv) renderings(snapshot uuid.UUID) int {
	e.t.Helper()
	var n int
	if err := e.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM import_renderings WHERE snapshot_id = $1`, snapshot).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

func (e *renderEnv) usage() int64 {
	e.t.Helper()
	var n int64
	if err := e.pool.QueryRow(context.Background(), `
SELECT COALESCE((SELECT u.bytes FROM space_storage_usage u JOIN projects p ON p.space_id = u.space_id WHERE p.id = $1), 0)`,
		e.p).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

func (e *renderEnv) renderingSize(id uuid.UUID) int64 {
	e.t.Helper()
	var size, octets int64
	if err := e.pool.QueryRow(context.Background(),
		`SELECT size_bytes, octet_length(document::text) FROM import_renderings WHERE id = $1`, id).Scan(&size, &octets); err != nil {
		e.t.Fatal(err)
	}
	if size != octets {
		e.t.Errorf("rendering %s: size %d, octet_length %d", id, size, octets)
	}
	return size
}

// TestRender_OneRowPerRendering — matrix row 48: N issues of one rendering
// store one row; a change of the reader's horizon between two issues gives
// a second row, and the old token still reads the old rendering.
func TestRender_OneRowPerRendering(t *testing.T) {
	e := newRenderEnv(t)
	ctx := context.Background()
	bob, _ := testsupport.SeedUser(t, e.pool, "user")
	testsupport.AddProjectMember(t, e.pool, e.p, bob, "member")
	target := testsupport.SeedIssue(t, e.pool, e.hidden, e.carol, e.hPrefix+"-1", "hidden target", "open", 2)
	root := e.imported("root", issues.StatusOpen, "")
	child := e.imported("child", issues.StatusOpen, root)
	testsupport.SeedDep(t, e.pool, child, target, dependencies.DepBlocks, e.alice)
	m := &Manifest{ImportID: "res-import", Items: []Item{{Key: "root"}, {Key: "child", Parent: "root"}},
		Edges: []Edge{{From: "child", ToID: target, Type: dependencies.DepBlocks}}}
	s := e.snapshot(SnapshotInput{ImportID: "res-import", Project: e.p, State: ResultSucceeded, Manifest: m,
		IssueIDs: []string{root, child}, EdgeStates: []string{EdgeWritten}})
	snapshot, _ := e.pass(e.record, 1, s, true)
	src := ResultSource{SnapshotID: snapshot}

	var first ResultToken
	for i := range 3 {
		tok, err := e.results.Issue(ctx, src, Reader{UserID: e.alice, Scope: authz.ForUser(e.alice)})
		if err != nil {
			t.Fatalf("issue %d: %v", i, err)
		}
		if i == 0 {
			first = tok
		} else if tok.RenderingID != first.RenderingID || tok.Token == first.Token {
			t.Errorf("issue %d: rendering %s token fresh %v, want rendering %s and a fresh token",
				i, tok.RenderingID, tok.Token != first.Token, first.RenderingID)
		}
	}
	if n := e.renderings(snapshot); n != 1 {
		t.Errorf("three issues of one rendering stored %d rows", n)
	}

	before, err := e.results.Issue(ctx, src, Reader{UserID: bob, Scope: authz.ForUser(bob)})
	if err != nil {
		t.Fatal(err)
	}
	if before.RenderingID != first.RenderingID {
		t.Error("bob, who sees what alice sees, got a rendering of his own")
	}
	oldDoc, err := e.results.Read(ctx, before.Token)
	if err != nil {
		t.Fatal(err)
	}
	testsupport.AddProjectMember(t, e.pool, e.hidden, bob, "member")
	after, err := e.results.Issue(ctx, src, Reader{UserID: bob, Scope: authz.ForUser(bob)})
	if err != nil {
		t.Fatal(err)
	}
	if after.RenderingID == before.RenderingID {
		t.Error("a wider horizon gave the same rendering")
	}
	if n := e.renderings(snapshot); n != 2 {
		t.Errorf("%d rendering rows, want 2 (the view of alice and bob before the change; bob after it)", n)
	}
	again, err := e.results.Read(ctx, before.Token)
	if err != nil || string(again) != string(oldDoc) {
		t.Errorf("the old token reads %s (%v), want the old rendering %s", again, err, oldDoc)
	}
	newDoc, err := e.results.Read(ctx, after.Token)
	if err != nil || string(newDoc) == string(oldDoc) {
		t.Errorf("the new token reads %s (%v), want a rendering of the wider horizon", newDoc, err)
	}
	var oldNode, newNode ResultDocument
	if err := json.Unmarshal(oldDoc, &oldNode); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(newDoc, &newNode); err != nil {
		t.Fatal(err)
	}
	if oldNode.Nodes[0].Blocked != 0 || newNode.Nodes[0].Blocked != 1 {
		t.Errorf("blocked children: before %d, after %d; want 0 then 1", oldNode.Nodes[0].Blocked, newNode.Nodes[0].Blocked)
	}
}

// TestRender_FirstIssuesRace — matrix row 48a: two first issues of one
// rendering store one row and charge it once; an issue at an exhausted
// quota passes and is charged; a second snapshot gets its own rendering.
func TestRender_FirstIssuesRace(t *testing.T) {
	e := newRenderEnv(t)
	ctx := context.Background()
	a := e.imported("a", issues.StatusOpen, "")

	t.Run("two first issues of one rendering", func(t *testing.T) {
		snapshot := e.recorded(1, a)
		var arrived atomic.Int32
		both := make(chan struct{})
		e.results.beforeRenderingInsert = func() {
			if arrived.Add(1) == 2 {
				close(both)
			}
			select {
			case <-both:
			case <-time.After(10 * time.Second):
			}
		}
		defer func() { e.results.beforeRenderingInsert = nil }()
		usage := e.usage()
		var wg sync.WaitGroup
		toks := make([]ResultToken, 2)
		errs := make([]error, 2)
		for i := range 2 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				toks[i], errs[i] = e.results.Issue(ctx, ResultSource{SnapshotID: snapshot},
					Reader{UserID: e.alice, Scope: authz.ForUser(e.alice)})
			}()
		}
		wg.Wait()
		if arrived.Load() != 2 {
			t.Fatalf("%d issues reached the insert", arrived.Load())
		}
		if errs[0] != nil || errs[1] != nil {
			t.Fatalf("issues: %v, %v", errs[0], errs[1])
		}
		if toks[0].RenderingID != toks[1].RenderingID {
			t.Errorf("the tokens point at %s and %s, want one rendering", toks[0].RenderingID, toks[1].RenderingID)
		}
		for i, tok := range toks {
			stored, err := e.results.Read(ctx, tok.Token)
			if err != nil {
				t.Fatalf("read result for token %d: %v", i, err)
			}
			if len(tok.Document) == 0 || string(tok.Document) != string(stored) {
				t.Errorf("token %d returned %d document bytes, want the same %d bytes served by the token", i, len(tok.Document), len(stored))
			}
		}
		if n := e.renderings(snapshot); n != 1 {
			t.Errorf("%d rendering rows, want 1", n)
		}
		if got, want := e.usage()-usage, e.renderingSize(toks[0].RenderingID); got != want {
			t.Errorf("charged %d, want one rendering of %d bytes", got, want)
		}
	})

	t.Run("an exhausted quota does not refuse an issue", func(t *testing.T) {
		snapshot := e.recorded(2, a)
		zero := int64(0)
		err := pgx.BeginFunc(ctx, e.pool, func(tx pgx.Tx) error {
			return Quota{SpaceBytes: &zero}.Reserve(ctx, tx, e.p, e.record, 3, 1, e.alice)
		})
		var quota *attachments.ErrStorageQuota
		if !errors.Is(err, ErrStorageQuotaExceeded) || !errors.As(err, &quota) {
			t.Fatalf("a reservation at the exhausted quota: %v", err)
		}
		usage := e.usage()
		tok, err := e.results.Issue(ctx, ResultSource{SnapshotID: snapshot}, Reader{UserID: e.alice, Scope: authz.ForUser(e.alice)})
		if err != nil {
			t.Fatalf("an issue at the exhausted quota: %v", err)
		}
		if got, want := e.usage()-usage, e.renderingSize(tok.RenderingID); got != want {
			t.Errorf("charged %d, want %d", got, want)
		}
	})

	t.Run("a second snapshot gets its own rendering", func(t *testing.T) {
		b := e.imported("b", issues.StatusOpen, "")
		firstSnap := e.recorded(4, a, "")
		secondSnap := e.recorded(5, a, b)
		reader := Reader{UserID: e.alice, Scope: authz.ForUser(e.alice)}
		first, err := e.results.Issue(ctx, ResultSource{SnapshotID: firstSnap}, reader)
		if err != nil {
			t.Fatal(err)
		}
		second, err := e.results.Issue(ctx, ResultSource{SnapshotID: secondSnap}, reader)
		if err != nil {
			t.Fatal(err)
		}
		if first.RenderingID == second.RenderingID {
			t.Fatal("two snapshots share a rendering")
		}
		raw, err := e.results.Read(ctx, second.Token)
		if err != nil {
			t.Fatal(err)
		}
		var d ResultDocument
		if err := json.Unmarshal(raw, &d); err != nil {
			t.Fatal(err)
		}
		if len(d.Items) != 2 || d.Items[1].ID != b {
			t.Errorf("the second token reads %s, want the second snapshot", raw)
		}
	})
}

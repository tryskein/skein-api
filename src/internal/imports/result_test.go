package imports

// result_test.go — the snapshot of a terminal pass (INV-33), its node
// counters against the issue listing (SC-006, INV-29), errorCodes, and the
// term and form of a result token (INV-25, FR-013, SC-018).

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

	"skein-api/internal/auth"
	"skein-api/internal/authz"
	"skein-api/internal/dependencies"
	"skein-api/internal/errcode"
	"skein-api/internal/issues"
	"skein-api/internal/testsupport"
)

// resultEnv: alice imports into her project p; carol's project hidden lies
// in the same shared space, which alice does not see.
type resultEnv struct {
	t       *testing.T
	pool    *pgxpool.Pool
	store   *issues.Store
	alice   uuid.UUID
	aName   string
	carol   uuid.UUID
	p       uuid.UUID
	pPrefix string
	hidden  uuid.UUID
	hPrefix string
}

func newResultEnv(t *testing.T) *resultEnv {
	t.Helper()
	pool := testsupport.NewTestPool(t)
	e := &resultEnv{t: t, pool: pool, store: issues.NewStore(pool)}
	e.alice, e.aName = testsupport.SeedUser(t, pool, "user")
	e.carol, _ = testsupport.SeedUser(t, pool, "user")
	e.p, e.pPrefix = testsupport.SeedProject(t, pool, e.alice, "res")
	e.hidden, e.hPrefix = testsupport.SeedProject(t, pool, e.carol, "reshid")
	return e
}

func (e *resultEnv) exec(sql string, args ...any) {
	e.t.Helper()
	if _, err := e.pool.Exec(context.Background(), sql, args...); err != nil {
		e.t.Fatalf("%s: %v", sql, err)
	}
}

// imported creates an issue of project p the way an import creates it
// (CreateIssueInput.Import), under parent when it is not empty.
func (e *resultEnv) imported(title, status, parent string) string {
	e.t.Helper()
	in := issues.CreateIssueInput{Title: title, Type: "task", Priority: 2,
		Import: &issues.ImportCreate{ImportID: "res-import", Status: status}}
	if parent != "" {
		in.ParentID = &parent
		in.DependenciesCaller = &issues.DependenciesCaller{UserID: e.alice, Role: "user"}
	}
	dto, err := e.store.CreateIssue(e.t.Context(), e.p, e.pPrefix, "counter", in, e.alice,
		issues.HumanActor(e.alice, e.aName))
	if err != nil {
		e.t.Fatalf("create imported %q: %v", title, err)
	}
	return dto.ID
}

// record inserts an import record of project in state.
func (e *resultEnv) record(project uuid.UUID, state string) uuid.UUID {
	e.t.Helper()
	var id uuid.UUID
	finished := "now()"
	if state == "running" {
		finished = "NULL"
	}
	if err := e.pool.QueryRow(context.Background(), `
INSERT INTO imports (project_id, import_id, sha256, atomic, dup_check, call_kind, state, created_by,
                     actor_session_id, defaults, executor_token, finished_at)
VALUES ($1, 'res-' || left(gen_random_uuid()::text, 8), decode(repeat('cd', 32), 'hex'), 'per-node', 'off',
        'human', $2, $3, 'mcp-session-result', '{}'::jsonb, gen_random_uuid(), `+finished+`)
RETURNING id`, project, state, e.alice).Scan(&id); err != nil {
		e.t.Fatalf("insert an import record: %v", err)
	}
	e.t.Cleanup(func() { _, _ = e.pool.Exec(context.Background(), `DELETE FROM imports WHERE id = $1`, id) })
	return id
}

// inTx runs fn in a transaction that commits.
func (e *resultEnv) inTx(fn func(tx pgx.Tx) error) {
	e.t.Helper()
	if err := pgx.BeginFunc(context.Background(), e.pool, fn); err != nil {
		e.t.Fatal(err)
	}
}

// snapshot builds the snapshot of in, in a transaction.
func (e *resultEnv) snapshot(in SnapshotInput) Snapshot {
	e.t.Helper()
	var s Snapshot
	e.inTx(func(tx pgx.Tx) error {
		var err error
		s, err = BuildSnapshot(context.Background(), tx, in)
		return err
	})
	return s
}

// render renders s for scope.
func (e *resultEnv) render(s Snapshot, scope authz.Scope) ResultDocument {
	e.t.Helper()
	var d ResultDocument
	e.inTx(func(tx pgx.Tx) error {
		var err error
		d, err = Render(context.Background(), tx, s, scope)
		return err
	})
	return d
}

// pass records snapshot s as pass passNo of record, with its reservation.
func (e *resultEnv) pass(record uuid.UUID, passNo int, s Snapshot, progressed bool) (uuid.UUID, bool) {
	e.t.Helper()
	var id uuid.UUID
	var fresh bool
	e.inTx(func(tx pgx.Tx) error {
		if err := (Quota{}).Reserve(context.Background(), tx, e.p, record, passNo, 1024, e.alice); err != nil {
			return err
		}
		var err error
		id, fresh, err = RecordSnapshot(context.Background(), tx, record, e.p, passNo, s, progressed)
		return err
	})
	return id, fresh
}

func diag(code, path, key string) Diagnostic {
	return Diagnostic{Code: code, Path: path, Key: key, Reason: "reason of " + code}
}

// TestResult_NodeCountersMatchTheListing — SC-006, INV-29, matrix row 46:
// the counters of a node of the snapshot equal the listing of its children
// by the same caller: blocks on a closed target does not block, waits-for
// does, a target outside the horizon is an unavailable link, not a blocker.
func TestResult_NodeCountersMatchTheListing(t *testing.T) {
	e := newResultEnv(t)
	ctx := context.Background()
	open := testsupport.SeedIssue(t, e.pool, e.p, e.alice, e.pPrefix+"-901", "open target", "open", 2)
	closed := testsupport.SeedIssue(t, e.pool, e.p, e.alice, e.pPrefix+"-902", "closed target", "closed", 2)
	hidden := testsupport.SeedIssue(t, e.pool, e.hidden, e.carol, e.hPrefix+"-903", "hidden target", "open", 2)

	root := e.imported("root", issues.StatusOpen, "")
	a := e.imported("a", issues.StatusOpen, root)
	b := e.imported("b", issues.StatusOpen, root)
	c := e.imported("c", issues.StatusOpen, root)
	d := e.imported("d", issues.StatusOpen, root)
	testsupport.SeedDep(t, e.pool, a, closed, dependencies.DepBlocks, e.alice)
	testsupport.SeedDep(t, e.pool, b, open, dependencies.DepWaitsFor, e.alice)
	testsupport.SeedDep(t, e.pool, c, hidden, dependencies.DepBlocks, e.alice)
	testsupport.SeedDep(t, e.pool, d, a, dependencies.DepBlocks, e.alice)

	m := &Manifest{ImportID: "res-import", Items: []Item{
		{Key: "a", Parent: "root"}, {Key: "root"}, {Key: "b", Parent: "root"}, {Key: "c", Parent: "root"}, {Key: "d", Parent: "root"},
	}, Edges: []Edge{
		{From: "a", ToID: closed, Type: dependencies.DepBlocks},
		{From: "b", ToID: open, Type: dependencies.DepWaitsFor},
		{From: "c", ToID: hidden, Type: dependencies.DepBlocks},
		{From: "d", To: "a", Type: dependencies.DepBlocks},
	}}
	s := e.snapshot(SnapshotInput{ImportID: "res-import", Project: e.p, State: ResultSucceeded, Manifest: m,
		IssueIDs:   []string{a, root, b, c, d},
		EdgeStates: []string{EdgeWritten, EdgeWritten, EdgeWritten, EdgeWritten}})
	doc := e.render(s, authz.ForUser(e.alice))
	if doc.Summary.Nodes != 1 || !sameMap(doc.Summary.Edges, map[string]int{dependencies.DepBlocks: 3, dependencies.DepWaitsFor: 1}) {
		t.Errorf("summary %+v, want one node, three blocks edges and one waits-for edge", doc.Summary)
	}
	if len(doc.Nodes) != 1 {
		t.Fatalf("nodes: %+v, want one (root)", doc.Nodes)
	}
	node := doc.Nodes[0]

	// The listing reads its horizon from the request context: alice's.
	asAlice := auth.WithUserRole(auth.WithUserID(ctx, e.alice), "user")
	listed, err := e.store.ListAllIssues(asAlice, issues.ListAllIssuesArgs{Scope: authz.ForUser(e.alice), Caller: e.alice,
		CallerUsername: e.aName, ParentID: &root, Limit: 100})
	if err != nil {
		t.Fatalf("list the children: %v", err)
	}
	// The listing row carries isBlocked; the number of unavailable blocking
	// links is on the issue card read by the same caller.
	var blocked, unavailable int
	for _, it := range listed.Items {
		if it.IsBlocked {
			blocked++
		}
		card, err := e.store.GetIssue(asAlice, it.ID)
		if err != nil {
			t.Fatalf("read the card of %s: %v", it.ID, err)
		}
		unavailable += card.UnavailableBlockingLinks
	}
	want := ResultNode{Key: "root", ID: root, Children: len(listed.Items), Blocked: blocked,
		Unblocked: len(listed.Items) - blocked, UnavailableBlockingLinks: unavailable}
	if node != want {
		t.Errorf("node %+v, the listing gives %+v", node, want)
	}
	// The fixture itself: b (waits-for an open target) and d (blocks on an
	// open item) are blocked; a (blocks on a closed target) is not; c's
	// hidden target is an unavailable link.
	if want.Children != 4 || want.Blocked != 2 || want.UnavailableBlockingLinks != 1 {
		t.Errorf("the listing of the fixture: %+v, want 4 children, 2 blocked, 1 unavailable link", want)
	}
}

// TestResult_SnapshotPerPass — INV-33, matrix row 49: a new snapshot for
// new progress with the same findings and for a new reason; none for a pass
// without progress and with the same findings.
func TestResult_SnapshotPerPass(t *testing.T) {
	e := newResultEnv(t)
	record := e.record(e.p, "running")
	ctx := context.Background()
	e.inTx(func(tx pgx.Tx) error {
		if id, found, err := LastSnapshot(ctx, tx, record); err != nil || found || id != uuid.Nil {
			t.Errorf("the last snapshot ID before the first pass: %s (%v, %v), want no snapshot", id, found, err)
		}
		if id, _, found, err := lastSnapshot(ctx, tx, record); err != nil || found || id != uuid.Nil {
			t.Errorf("the last snapshot document before the first pass: %s (%v, %v), want no snapshot", id, found, err)
		}
		return nil
	})
	m := &Manifest{ImportID: "res-import", Items: []Item{{Key: "a"}, {Key: "b"}}}
	linkChanged := []Diagnostic{diag(errcode.LinkChangedAfterImport.String(), "edges[0]", "a")}
	snap := func(ids []string, errs []Diagnostic) Snapshot {
		return e.snapshot(SnapshotInput{ImportID: "res-import", Project: e.p, State: ResultPartial, Manifest: m,
			IssueIDs: ids, EdgeStates: []string{}, Errors: errs})
	}
	a := e.imported("a", issues.StatusOpen, "")
	b := e.imported("b", issues.StatusOpen, "")

	first, fresh := e.pass(record, 1, snap([]string{a, ""}, linkChanged), true)
	if !fresh {
		t.Fatal("the first pass recorded no snapshot")
	}
	second, fresh := e.pass(record, 2, snap([]string{a, b}, linkChanged), true)
	if !fresh || second == first {
		t.Errorf("new progress with the same findings: fresh %v, id %s (first %s), want a new snapshot", fresh, second, first)
	}
	third, fresh := e.pass(record, 3, snap([]string{a, b}, linkChanged), false)
	if fresh || third != second {
		t.Errorf("a pass without progress, same findings: fresh %v, id %s, want the last snapshot %s", fresh, third, second)
	}
	newReason := append(linkChanged, diag(errcode.TargetDeleted.String(), "edges[1]", "b"))
	fourth, fresh := e.pass(record, 4, snap([]string{a, b}, newReason), false)
	if !fresh || fourth == second {
		t.Errorf("a pass without progress, a new reason: fresh %v, id %s, want a new snapshot", fresh, fourth)
	}
	var snapshots, reservations int
	if err := e.pool.QueryRow(ctx, `
SELECT (SELECT count(*) FROM import_result_snapshots WHERE import_record_id = $1),
       (SELECT count(*) FROM import_storage_reservations WHERE import_record_id = $1)`, record).Scan(&snapshots, &reservations); err != nil {
		t.Fatal(err)
	}
	if snapshots != 3 || reservations != 0 {
		t.Errorf("%d snapshots and %d reservations left, want 3 and 0", snapshots, reservations)
	}
	last, found, err := LastSnapshot(ctx, e.pool, record)
	if err != nil || !found || last != fourth {
		t.Errorf("the last snapshot %s (found %v, %v), want %s", last, found, err, fourth)
	}
}

// TestResult_ErrorCodes — matrix row 49: a map of at most MaxErrorCodes
// codes plus other, summing to errorCount, the same for a refusal and for
// partial; link_changed_after_import counted under its own key.
func TestResult_ErrorCodes(t *testing.T) {
	codes := []string{"code_11"}
	for i := range 11 {
		for range max(12-i, 3) {
			codes = append(codes, fmt.Sprintf("code_%02d", i))
		}
	}
	got := ErrorCodes(codes)
	if len(got) != MaxErrorCodes+1 {
		t.Errorf("%d keys, want %d codes plus %s: %v", len(got), MaxErrorCodes, ErrorCodesOther, got)
	}
	total := 0
	for _, n := range got {
		total += n
	}
	if total != len(codes) {
		t.Errorf("the values sum to %d, want errorCount %d", total, len(codes))
	}
	if got[ErrorCodesOther] != 3+1 || got["code_00"] != 12 || got["code_09"] != 3 {
		t.Errorf("errorCodes %v: want the ten most frequent, keeping code_09 before the tied code_10 and counting code_10 and code_11 in other", got)
	}
	if ErrorCodes(nil) != nil {
		t.Error("no findings give a map")
	}

	e := newResultEnv(t)
	m := &Manifest{ImportID: "res-import", Items: []Item{{Key: "a"}}, Edges: []Edge{
		{From: "a", To: "a", Type: dependencies.DepRelated}, {From: "a", To: "a", Type: dependencies.DepRelated},
		{From: "a", To: "a", Type: dependencies.DepRelated}}}
	findings := []Diagnostic{
		diag(errcode.LinkChangedAfterImport.String(), "edges[0]", "a"),
		diag(errcode.LinkChangedAfterImport.String(), "edges[1]", "a"),
		diag(errcode.TargetDeleted.String(), "edges[2]", "a"),
		diag(errcode.LinkChangedAfterImport.String(), "edges[2]", "a"),
	}
	in := SnapshotInput{ImportID: "res-import", Project: e.p, Manifest: m, IssueIDs: []string{""},
		EdgeStates: []string{EdgeRefused, EdgeRefused, EdgeRefused}, Errors: findings}
	in.State = ResultRejected
	refusal := e.render(e.snapshot(in), authz.ForUser(e.alice))
	in.State = ResultPartial
	partial := e.render(e.snapshot(in), authz.ForUser(e.alice))
	want := map[string]int{errcode.LinkChangedAfterImport.String(): 3, errcode.TargetDeleted.String(): 1}
	for name, d := range map[string]ResultDocument{"refusal": refusal, "partial": partial} {
		if fmt.Sprint(d.ErrorCodes) != fmt.Sprint(want) || d.ErrorCount != 4 {
			t.Errorf("%s: errorCodes %v, errorCount %d; want %v and 4", name, d.ErrorCodes, d.ErrorCount, want)
		}
	}
}

// TestResult_TokenTermAndForm — INV-25, FR-013, SC-018, matrix row 51.
func TestResult_TokenTermAndForm(t *testing.T) {
	e := newResultEnv(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	results := &Results{Pool: e.pool, LinkTTL: 10 * time.Minute, now: func() time.Time { return now }}
	reader := Reader{UserID: e.alice, Scope: authz.ForUser(e.alice)}

	existing := testsupport.SeedIssue(t, e.pool, e.p, e.alice, e.pPrefix+"-911", "existing", "open", 2)
	ref := "ext-1"
	e.exec(`UPDATE issues SET external_ref = $2 WHERE id = $1`, existing, ref)
	first := e.imported("first", issues.StatusOpen, "")
	second := e.imported("second", issues.StatusInProgress, "")
	e.exec(`UPDATE issues SET external_ref = $2 WHERE id = $1`, second, ref)
	m := &Manifest{ImportID: "res-import", Items: []Item{{Key: "second", ExternalRef: &ref}, {Key: "first"}}}
	warning := Diagnostic{Code: WarningExternalRefDuplicate, Path: "items[0].externalRef", Key: "second",
		Reason: "an issue of the project has this externalRef", Existing: []string{existing}}
	in := SnapshotInput{ImportID: "res-import", Project: e.p, State: ResultSucceeded, Manifest: m,
		IssueIDs: []string{second, first}, EdgeStates: []string{}, Warnings: []ReportDiagnostic{warning.Report()}}

	t.Run("form of the file", func(t *testing.T) {
		d := e.render(e.snapshot(in), reader.Scope)
		if d.Schema != ResultSchema || d.ImportID != "res-import" || d.Project == nil || *d.Project != e.p || d.State != ResultSucceeded || len(d.Sha256) != 64 {
			t.Errorf("head of the file: %+v", d)
		}
		if len(d.Items) != 2 || d.Items[0].Key != "second" || d.Items[0].ID != second || d.Items[0].Status != issues.StatusInProgress ||
			d.Items[0].Version < 1 || d.Items[0].ExternalRef == nil || *d.Items[0].ExternalRef != ref || d.Items[1].ID != first {
			t.Errorf("items in manifest order with version, status and externalRef: %+v", d.Items)
		}
		if d.Summary.Items != 2 || len(d.Warnings) != 1 || len(d.Warnings[0].Existing) != 1 || d.Warnings[0].Existing[0] != existing {
			t.Errorf("summary %+v, warnings %+v: want the existing issue named in the warning", d.Summary, d.Warnings)
		}
	})

	t.Run("a valid result carries no id", func(t *testing.T) {
		v := in
		v.State = ResultValid
		v.IssueIDs = []string{"", ""}
		raw, err := json.Marshal(e.render(e.snapshot(v), reader.Scope))
		if err != nil {
			t.Fatal(err)
		}
		for _, id := range []string{existing, first, second, e.pPrefix + "-"} {
			if strings.Contains(string(raw), id) {
				t.Errorf("the valid result names %q: %s", id, raw)
			}
		}
		var top map[string]json.RawMessage
		if err := json.Unmarshal(raw, &top); err != nil {
			t.Fatal(err)
		}
		if _, ok := top["items"]; ok {
			t.Errorf("the valid result carries items: %s", raw)
		}
		if _, ok := top["nodes"]; ok {
			t.Errorf("the valid result carries nodes: %s", raw)
		}
	})

	issue := func(state string, age time.Duration) (ResultToken, error) {
		t.Helper()
		record := e.record(e.p, state)
		id, _ := e.pass(record, 1, e.snapshot(in), true)
		e.exec(`UPDATE import_result_snapshots SET created_at = $2 WHERE id = $1`, id, now.Add(-age))
		return results.Issue(ctx, ResultSource{SnapshotID: id}, reader)
	}
	t.Run("a permanent snapshot: the term of the link", func(t *testing.T) {
		tok, err := issue("succeeded", 48*time.Hour)
		if err != nil {
			t.Fatalf("issue permanent result token: %v", err)
		}
		if !tok.ExpiresAt.Equal(now.Add(results.LinkTTL)) {
			t.Errorf("token expires at %s, want %s", tok.ExpiresAt, now.Add(results.LinkTTL))
		}
		if !strings.HasPrefix(tok.Token, "skr_") || len(tok.Token) != 47 {
			t.Errorf("result token has length %d, want the skr_ prefix and 47 characters", len(tok.Token))
		}
	})
	t.Run("a failed record's report: the remaining life when shorter", func(t *testing.T) {
		tok, err := issue("failed", ReportAvailable-time.Minute)
		if err != nil {
			t.Fatalf("issue a report with a minute left: %v", err)
		}
		if !tok.ExpiresAt.Equal(now.Add(time.Minute)) {
			t.Errorf("token expires at %s, want the end of the report %s", tok.ExpiresAt, now.Add(time.Minute))
		}
		doc, err := results.Read(ctx, tok.Token)
		if err != nil || len(doc) == 0 {
			t.Errorf("read the live token: %d bytes, %v", len(doc), err)
		}
		results.now = func() time.Time { return now.Add(time.Minute) }
		defer func() { results.now = func() time.Time { return now } }()
		if _, err := results.Read(ctx, tok.Token); !errors.Is(err, ErrResultTokenInvalid) {
			t.Errorf("read at the end of the report: %v, want ErrResultTokenInvalid", err)
		}
	})
	t.Run("a report with less than a minute left is not issued", func(t *testing.T) {
		if _, err := issue("failed", ReportAvailable-30*time.Second); !errors.Is(err, ErrReportExpired) {
			t.Errorf("issue with 30 s left: %v, want ErrReportExpired", err)
		}
	})
}

// TestResult_ValidDryRunCountsNodes — the MCP answer of a valid dry run is
// the summary without ids: its nodes are the items of the manifest that
// have children, though none was created.
func TestResult_ValidDryRunCountsNodes(t *testing.T) {
	e := newResultEnv(t)
	m := &Manifest{ImportID: "res-import", Items: []Item{
		{Key: "r"}, {Key: "c1", Parent: "r"}, {Key: "c2", Parent: "r"}, {Key: "g", Parent: "c1"}, {Key: "alone"}}}
	in := SnapshotInput{ImportID: "res-import", Project: e.p, State: ResultValid, Manifest: m,
		IssueIDs: []string{"", "", "", "", ""}, EdgeStates: []string{}}
	d := e.render(e.snapshot(in), authz.ForUser(e.alice))
	if d.Summary.Nodes != 2 || d.Summary.Items != 5 {
		t.Errorf("summary %+v, want 2 nodes (r and c1) of 5 items", d.Summary)
	}
	if d.Nodes != nil || d.Items != nil {
		t.Errorf("the valid result lists nodes %v and items %v, want none", d.Nodes, d.Items)
	}
}

// TestResult_PartialCountsWhatWasWritten — sk-1203: the summary of a partial
// per-node pass counts the items it created and the edges it wrote, not the
// items left for the continuation or the edges waiting for them.
func TestResult_PartialCountsWhatWasWritten(t *testing.T) {
	e := newResultEnv(t)
	a := e.imported("a", issues.StatusOpen, "")
	b := e.imported("b", issues.StatusOpen, "")
	m := &Manifest{ImportID: "res-import", Items: []Item{{Key: "a"}, {Key: "b"}, {Key: "c"}},
		Edges: []Edge{{Index: 0, From: "a", To: "b", Type: "related"}, {Index: 1, From: "c", To: "a", Type: "blocks"},
			{Index: 2, From: "c", To: "b", Type: "related"}}}
	in := SnapshotInput{ImportID: "res-import", Project: e.p, State: ResultPartial, Manifest: m,
		IssueIDs: []string{a, b, ""}, EdgeStates: []string{EdgeWritten, EdgeWaiting, EdgeRefused}}
	d := e.render(e.snapshot(in), authz.ForUser(e.alice))
	if d.Summary.Items != 2 {
		t.Errorf("the partial summary counts %d items, want the 2 created", d.Summary.Items)
	}
	if want := map[string]int{"related": 1}; !maps.Equal(d.Summary.Edges, want) {
		t.Errorf("the partial summary counts the edges %v, want %v", d.Summary.Edges, want)
	}
}

package imports

import (
	"context"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"skein-api/internal/dependencies"
	"skein-api/internal/issueops"
	"skein-api/internal/issues"
	"skein-api/internal/projects"
	"skein-api/internal/testsupport"
)

// precheckDBTracer is the query tracer of the pool a steered checker runs
// on: onStart sees each statement as it starts and may hand pgx the context
// it runs under; onEnd sees it end.
type precheckDBTracer struct {
	mu      sync.Mutex
	onStart func(ctx context.Context, sql string) context.Context
	onEnd   func(sql string, err error)
}

type precheckDBSQLKey struct{}

func (tr *precheckDBTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	tr.mu.Lock()
	start := tr.onStart
	tr.mu.Unlock()
	ctx = context.WithValue(ctx, precheckDBSQLKey{}, d.SQL)
	if start != nil {
		ctx = start(ctx, d.SQL)
	}
	return ctx
}

func (tr *precheckDBTracer) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryEndData) {
	tr.mu.Lock()
	end := tr.onEnd
	tr.mu.Unlock()
	if end != nil {
		sql, _ := ctx.Value(precheckDBSQLKey{}).(string)
		end(sql, d.Err)
	}
}

func (tr *precheckDBTracer) set(start func(context.Context, string) context.Context, end func(string, error)) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.onStart, tr.onEnd = start, end
}

// precheckDBFailedCtx is a context that is over with err: a statement pgx
// starts under it fails before it is sent, with err as its cause, while the
// window of the call stays open.
type precheckDBFailedCtx struct {
	context.Context
	err error
}

var precheckDBClosed = func() chan struct{} {
	c := make(chan struct{})
	close(c)
	return c
}()

func (c precheckDBFailedCtx) Done() <-chan struct{} { return precheckDBClosed }
func (c precheckDBFailedCtx) Err() error            { return c.err }

// precheckDBEmbedder is a semantic layer that is always available: it
// records each text it is asked to embed and fails the texts that contain
// failOn.
type precheckDBEmbedder struct {
	mu     sync.Mutex
	texts  []string
	failOn string
}

func (em *precheckDBEmbedder) EmbedSingle(_ context.Context, text string) ([]float32, error) {
	em.mu.Lock()
	defer em.mu.Unlock()
	em.texts = append(em.texts, text)
	if em.failOn != "" && strings.Contains(text, em.failOn) {
		return nil, errors.New("the embedding service is down")
	}
	vec := make([]float32, 1024)
	vec[0] = 1
	return vec, nil
}

func (em *precheckDBEmbedder) Available() bool { return true }

func (em *precheckDBEmbedder) embedded() []string {
	em.mu.Lock()
	defer em.mu.Unlock()
	return append([]string(nil), em.texts...)
}

// precheckDBSteered is a dbEnv with a second checker whose pool runs under
// a tracer the test steers.
type precheckDBSteered struct {
	*dbEnv
	tr      *precheckDBTracer
	sp      *pgxpool.Pool
	steered DBChecker
}

func newPrecheckDBSteered(t *testing.T, maxConns int32, emb dependencies.QueryEmbedder) *precheckDBSteered {
	t.Helper()
	e := newDBEnv(t)
	cfg, err := pgxpool.ParseConfig(os.Getenv(testsupport.TestDatabaseURL))
	if err != nil {
		t.Fatalf("parse %s: %v", testsupport.TestDatabaseURL, err)
	}
	tr := &precheckDBTracer{}
	cfg.MaxConns = maxConns
	cfg.ConnConfig.Tracer = tr
	sp, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatalf("connect the steered pool: %v", err)
	}
	t.Cleanup(sp.Close)
	deps := dependencies.NewStore(sp)
	if emb != nil {
		deps = dependencies.NewStoreWithEmbedder(sp, emb)
	}
	return &precheckDBSteered{dbEnv: e, tr: tr, sp: sp,
		steered: DBChecker{Pool: sp, Projects: projects.NewStore(sp), Deps: deps}}
}

// failNth makes the nth statement (from 1) whose SQL contains pattern fail
// with err before it is sent; the returned func tells how many such
// statements started.
func (s *precheckDBSteered) failNth(pattern string, nth int, err error) func() int {
	var mu sync.Mutex
	seen := 0
	s.tr.set(func(ctx context.Context, sql string) context.Context {
		if !strings.Contains(sql, pattern) {
			return ctx
		}
		mu.Lock()
		seen++
		hit := seen == nth
		mu.Unlock()
		if hit {
			return precheckDBFailedCtx{Context: ctx, err: err}
		}
		return ctx
	}, nil)
	s.t.Cleanup(func() { s.tr.set(nil, nil) })
	return func() int {
		mu.Lock()
		defer mu.Unlock()
		return seen
	}
}

// TestInternalFailure_WindowOrCause — a step that could not finish answers
// import_precheck_timeout when the window of the call is over or the error
// is a deadline or a cancellation, even one nested in it while the window
// is open; any other error is internal_error (INV-19).
func TestInternalFailure_WindowOrCause(t *testing.T) {
	over, cancel := context.WithCancel(context.Background())
	cancel()
	plain := errors.New("connection reset by peer")
	cases := []struct {
		name string
		ctx  context.Context
		err  error
		want string
	}{
		{"an ordinary error in an open window", context.Background(), plain, "internal_error"},
		{"an ordinary error after the window", over, plain, "import_precheck_timeout"},
		{"a nested deadline in an open window", context.Background(),
			fmt.Errorf("statement: %w", context.DeadlineExceeded), "import_precheck_timeout"},
		{"a nested cancellation in an open window", context.Background(),
			fmt.Errorf("statement: %w", context.Canceled), "import_precheck_timeout"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if f := internalFailure(tc.ctx, "step", tc.err); f == nil || f.Code != tc.want {
				t.Errorf("internalFailure(%v) = %+v, want %s", tc.err, f, tc.want)
			}
		})
	}
}

// TestPrecheckDB_StepFailures — a statement of the precheck that fails while
// the window is open refuses the call, whichever step it belongs to: the
// project, the gate, the project row, the read-only transaction, each step
// of the transaction, its end and the duplicate search. A nested deadline
// or cancellation is the timeout of the precheck.
func TestPrecheckDB_StepFailures(t *testing.T) {
	s := newPrecheckDBSteered(t, 4, nil)
	far := s.issue(s.far, s.fPrefix, "1", "open")
	mine := s.issue(s.p, s.pPrefix, "1", "open")
	standing := s.issue(s.p, s.pPrefix, "2", "standing")
	injected := errors.New("injected statement failure")
	plain := s.manifestFor("", []string{it("a", "")}, nil)
	byRoot := func(root string) string {
		return s.manifestFor(`"root":{"parentId":"`+root+`"}`, []string{it("a", "")}, nil)
	}
	cases := []struct {
		name    string
		in      string
		opt     CheckOptions
		pattern string
		nth     int
		err     error
		want    string
	}{
		{name: "resolving the handle", in: plain, opt: CheckOptions{},
			pattern: "skein_project_access($2::uuid, $3::uuid)", nth: 1, want: "internal_error"},
		{name: "the gate of rights", in: plain,
			pattern: "skein_project_access($2::uuid, $3::uuid)", nth: 1, want: "internal_error"},
		{name: "reading the project", in: plain,
			pattern: "SELECT id_prefix, default_id_mode FROM projects WHERE id = $1", nth: 1, want: "internal_error"},
		{name: "opening the read-only transaction", in: plain,
			pattern: "begin isolation level repeatable read read only", nth: 1, want: "internal_error"},
		{name: "reading root.parentId", in: byRoot(mine),
			pattern: "SELECT project_id, status FROM issues WHERE id = $1", nth: 1, want: "internal_error"},
		{name: "comparing the space of root.parentId", in: byRoot(far),
			pattern: "pa.space_id = pb.space_id", nth: 1, want: "internal_error"},
		{name: "a nested deadline reading root.parentId", in: byRoot(mine),
			pattern: "SELECT project_id, status FROM issues WHERE id = $1", nth: 1,
			err: fmt.Errorf("statement timeout: %w", context.DeadlineExceeded), want: "import_precheck_timeout"},
		{name: "a nested cancellation reading root.parentId", in: byRoot(mine),
			pattern: "SELECT project_id, status FROM issues WHERE id = $1", nth: 1,
			err: fmt.Errorf("statement cancelled: %w", context.Canceled), want: "import_precheck_timeout"},
		{name: "checking the assignee",
			in:      s.manifestFor("", []string{it("a", `"assignee":"`+s.bob.String()+`"`)}, nil),
			pattern: "SELECT u.id FROM users u", nth: 1, want: "internal_error"},
		{name: "reading the close target",
			in: s.manifestFor("", []string{
				it("a", `"status":"closed","closeOutcome":"duplicate","closeTargetId":"`+mine+`"`)}, nil),
			pattern: "SELECT project_id FROM issues WHERE id = $1", nth: 1, want: "internal_error"},
		{name: "reading the target of an edge",
			in: s.manifestFor("", []string{it("a", "")},
				[]string{edge(`"from":"a","toId":"` + mine + `","type":"related"`)}),
			pattern: "SELECT project_id FROM issues WHERE id = $1", nth: 1, want: "internal_error"},
		{name: "reading the status of a blocked target",
			in: s.manifestFor("", []string{it("a", "")},
				[]string{edge(`"from":"a","toId":"` + standing + `","type":"blocks"`)}),
			pattern: "SELECT status FROM issues WHERE id = $1", nth: 1, want: "internal_error"},
		{name: "matching externalRef",
			in:      s.manifestFor("", []string{it("a", `"externalRef":"EXT-9"`)}, nil),
			pattern: "external_ref = $2", nth: 1, want: "internal_error"},
		{name: "ending the read-only transaction", in: plain,
			pattern: "rollback", nth: 1, want: "internal_error"},
		{name: "the duplicate search", in: plain, opt: CheckOptions{DupCheck: true},
			pattern: "show_trgm", nth: 1, want: "internal_error"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			opt := tc.opt
			opt.UserID = s.alice
			if tc.name != "resolving the handle" {
				opt.ProjectID = s.p
			}
			cause := tc.err
			if cause == nil {
				cause = injected
			}
			m := parsed(t, tc.in)
			if _, f := s.steered.Check(context.Background(), m, opt); f != nil {
				t.Fatalf("the precheck of the case refused the call before any failure: %s %s", f.Code, f.Message)
			}
			seen := s.failNth(tc.pattern, tc.nth, cause)
			_, f := s.steered.Check(context.Background(), m, opt)
			s.tr.set(nil, nil)
			if n := seen(); n < tc.nth {
				t.Fatalf("statements matching %q: %d, the case fails number %d", tc.pattern, n, tc.nth)
			}
			if f == nil || f.Code != tc.want {
				t.Errorf("the precheck whose statement %q failed answered %+v, want %s", tc.pattern, f, tc.want)
			}
		})
	}
}

// TestPrecheckDB_GateRefusalStands — a project the caller no longer reaches
// is refused by the gate even when the call already resolved it.
func TestPrecheckDB_GateRefusalStands(t *testing.T) {
	e := newDBEnv(t)
	m := parsed(t, e.manifestFor("", []string{it("a", "")}, nil))
	_, f := e.checker.Check(context.Background(), m, CheckOptions{UserID: e.alice, ProjectID: e.hidden})
	if f == nil || f.Code != "project_not_found" {
		t.Errorf("the precheck in a project out of reach answered %+v, want project_not_found", f)
	}
}

// TestPrecheckDB_WindowEndsAroundTheAnswer — INV-19: a precheck whose
// window ends after its last statement answers the timeout, not its
// result; a refusal of the call stands when the window ends after it; a
// failure of the gate made by the end of the window is the timeout.
func TestPrecheckDB_WindowEndsAroundTheAnswer(t *testing.T) {
	s := newPrecheckDBSteered(t, 4, nil)
	m := parsed(t, s.manifestFor("", []string{it("a", "")}, nil))
	const access = "skein_project_access($2::uuid, $3::uuid)"
	cases := []struct {
		name    string
		project uuid.UUID
		arm     func(cancel context.CancelFunc)
		want    string
	}{
		{name: "after the end of the read-only transaction", project: s.p, want: "import_precheck_timeout",
			arm: func(cancel context.CancelFunc) {
				s.tr.set(nil, func(sql string, err error) {
					if sql == "rollback" {
						cancel()
					}
				})
			}},
		{name: "after the gate refused the project", project: s.hidden, want: "project_not_found",
			arm: func(cancel context.CancelFunc) {
				s.tr.set(nil, func(sql string, err error) {
					if strings.Contains(sql, access) {
						cancel()
					}
				})
			}},
		{name: "during the statement of the gate", project: s.p, want: "import_precheck_timeout",
			arm: func(cancel context.CancelFunc) {
				s.tr.set(func(ctx context.Context, sql string) context.Context {
					if strings.Contains(sql, access) {
						cancel()
					}
					return ctx
				}, nil)
			}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			window, cancel := context.WithCancel(context.Background())
			defer cancel()
			tc.arm(cancel)
			_, f := s.steered.Check(window, m, CheckOptions{UserID: s.alice, ProjectID: tc.project})
			s.tr.set(nil, nil)
			if window.Err() == nil {
				t.Fatal("the window of the case did not end during the precheck")
			}
			if f == nil || f.Code != tc.want {
				t.Errorf("the precheck answered %+v, want %s", f, tc.want)
			}
		})
	}
}

// TestPrecheckDB_ContinuationChecksWhatIsLeft — INV-32: the dry run of a
// partial record checks only what is still to write: not root.parentId once
// every top item is applied, not an applied item, not an edge already
// written; an item and an edge still waiting after them are checked.
func TestPrecheckDB_ContinuationChecksWhatIsLeft(t *testing.T) {
	e := newDBEnv(t)
	root := e.issue(e.p, e.pPrefix, "1", "closed")
	hidden := e.issue(e.hidden, e.hPrefix, "1", "open")
	in := e.manifestFor(`"root":{"parentId":"`+root+`"}`, []string{
		it("a", `"componentIds":["`+e.component(e.far).String()+`"]`),
		it("b", `"parent":"a","assignee":"`+e.carol.String()+`"`),
	}, []string{
		edge(`"from":"a","toId":"` + hidden + `","type":"related"`),
		edge(`"from":"b","toId":"` + hidden + `","type":"related"`),
	})
	pg := &Progress{IDs: []string{e.pPrefix + "-2", ""}, Planned: []string{"", ""},
		Edges: []string{EdgeWritten, EdgeWaiting}}
	p := e.check(in, CheckOptions{PerNode: true, Progress: pg})
	sameFound(t, p.Diagnostics, []found{
		{"assignee_not_allowed", "items[1].assignee", "b"},
		{"issue_not_found", "edges[1].toId", "b"},
	})
}

// TestPrecheckDB_FindingsInFileOrder — two findings of one item come in the
// order of their members in the file, not in the order they were checked.
func TestPrecheckDB_FindingsInFileOrder(t *testing.T) {
	e := newDBEnv(t)
	in := e.manifestFor("", []string{
		it("a", `"componentIds":["`+e.component(e.far).String()+`"],"assignee":"`+e.carol.String()+`"`),
	}, nil)
	want := []found{
		{"components_wrong_project", "items[0].componentIds", "a"},
		{"assignee_not_allowed", "items[0].assignee", "a"},
	}
	t.Run("precheck", func(t *testing.T) {
		sameFound(t, e.check(in, CheckOptions{}).Diagnostics, want)
	})
	t.Run("recheck in the write transaction", func(t *testing.T) {
		got := precheckDBRecheck(t, e.pool, func(ctx context.Context, tx pgx.Tx) ([]Diagnostic, error) {
			return recheckInTx(ctx, tx, parsed(t, in), e.p, e.pPrefix, false, issues.DependenciesCaller{UserID: e.alice})
		})
		sameFound(t, got, want)
	})
}

// precheckDBRecheck runs a recheck in a transaction of pool it rolls back.
func precheckDBRecheck(t *testing.T, pool *pgxpool.Pool,
	run func(context.Context, pgx.Tx) ([]Diagnostic, error),
) []Diagnostic {
	t.Helper()
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	d, err := run(ctx, tx)
	if err != nil {
		t.Fatalf("the recheck failed: %v", err)
	}
	return d
}

// TestPrecheckDB_StandingChildUnderAnOpenItem — a standing item under an
// open item of the manifest is not the child of a standing root.parentId.
func TestPrecheckDB_StandingChildUnderAnOpenItem(t *testing.T) {
	e := newDBEnv(t)
	root := e.issue(e.p, e.pPrefix, "1", "standing")
	p := e.check(e.manifestFor(`"root":{"parentId":"`+root+`"}`, []string{
		it("a", ""), it("c", `"parent":"a","status":"standing"`),
	}, nil), CheckOptions{})
	sameFound(t, p.Diagnostics, nil)
}

// TestPrecheckDB_ExplicitIDs — the database checks an explicit id only of an
// item that becomes a top-level issue of a custom project; any other id has
// only the finding of the graph. A malformed id is a finding of its own; a
// taken id the caller cannot see is left to the write.
func TestPrecheckDB_ExplicitIDs(t *testing.T) {
	e := newDBEnv(t)
	taken := e.issue(e.p, e.pPrefix, "taken", "open")
	parent := e.issue(e.p, e.pPrefix, "parent", "open")
	ghost := testsupport.SeedIssue(t, e.pool, e.hidden, e.carol, e.pPrefix+"-ghost", "Hidden", "open", 2)

	t.Run("an id in a project without explicit ids", func(t *testing.T) {
		p := e.check(e.manifestFor("", []string{it("a", `"id":"`+taken+`"`)}, nil), CheckOptions{})
		sameFound(t, p.Diagnostics, []found{{"id_not_allowed", "items[0].id", "a"}})
	})

	e.exec(`UPDATE projects SET default_id_mode = 'custom' WHERE id = $1`, e.p)
	cases := []struct {
		name  string
		top   string
		items []string
		want  []found
	}{
		{name: "a taken id of a child item",
			items: []string{it("a", `"id":"`+e.pPrefix+`-free"`), it("b", `"parent":"a","id":"`+taken+`"`)},
			want:  []found{{"id_not_allowed", "items[1].id", "b"}}},
		{name: "a taken id of an item under root.parentId",
			top:   `"root":{"parentId":"` + parent + `"}`,
			items: []string{it("a", `"id":"`+taken+`"`)},
			want:  []found{{"id_not_allowed", "items[0].id", "a"}}},
		{name: "a top item without an id",
			items: []string{it("a", "")},
			want:  []found{{"id_required", "items[0].id", "a"}}},
		{name: "a malformed id",
			items: []string{it("a", `"id":"nope"`)},
			want:  []found{{"validation_error", "items[0].id", "a"}}},
		{name: "the id of an issue the caller cannot see",
			items: []string{it("a", `"id":"`+ghost+`"`)}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := e.check(e.manifestFor(tc.top, tc.items, nil), CheckOptions{})
			sameFound(t, p.Diagnostics, tc.want)
		})
	}
}

// TestPrecheckDB_ExplicitIDReadFails — the read of the owner of an explicit
// id that fails refuses the call.
func TestPrecheckDB_ExplicitIDReadFails(t *testing.T) {
	s := newPrecheckDBSteered(t, 4, nil)
	s.exec(`UPDATE projects SET default_id_mode = 'custom' WHERE id = $1`, s.p)
	m := parsed(t, s.manifestFor("", []string{it("a", `"id":"`+s.pPrefix+`-free"`)}, nil))
	opt := CheckOptions{UserID: s.alice, ProjectID: s.p}
	if _, f := s.steered.Check(context.Background(), m, opt); f != nil {
		t.Fatalf("the precheck of the case refused the call: %s %s", f.Code, f.Message)
	}
	seen := s.failNth("SELECT project_id FROM issues WHERE id = $1", 1, errors.New("injected statement failure"))
	_, f := s.steered.Check(context.Background(), m, opt)
	if seen() == 0 {
		t.Fatal("the precheck never read the owner of the id")
	}
	if f == nil || f.Code != "internal_error" {
		t.Errorf("the precheck whose read of the id failed answered %+v, want internal_error", f)
	}
}

// TestPrecheckDB_EdgesOfAFailedParse — an edge that names no target, or both
// kinds of target, has only the finding of the parse: the precheck does not
// look its toId up.
func TestPrecheckDB_EdgesOfAFailedParse(t *testing.T) {
	e := newDBEnv(t)
	hidden := e.issue(e.hidden, e.hPrefix, "1", "open")
	m := precheckGraphParsedWithDefects(t, e.manifestFor("", []string{it("a", ""), it("b", "")}, []string{
		edge(`"from":"a","type":"related"`),
		edge(`"from":"a","to":"b","toId":"` + hidden + `","type":"related"`),
	}))
	p, f := e.checker.Check(context.Background(), m, CheckOptions{UserID: e.alice})
	if f != nil {
		t.Fatalf("the precheck refused the call: %s %s", f.Code, f.Message)
	}
	sameFound(t, p.Diagnostics, nil)
}

// TestPrecheckDB_EdgesAfterAnUnreachableOne — an unreachable target does not
// end the check of the edges after it.
func TestPrecheckDB_EdgesAfterAnUnreachableOne(t *testing.T) {
	e := newDBEnv(t)
	hidden := e.issue(e.hidden, e.hPrefix, "1", "open")
	standing := e.issue(e.p, e.pPrefix, "1", "standing")
	p := e.check(e.manifestFor("", []string{it("a", "")}, []string{
		edge(`"from":"a","toId":"` + hidden + `","type":"blocks"`),
		edge(`"from":"a","toId":"` + standing + `","type":"blocks"`),
	}), CheckOptions{})
	sameFound(t, p.Diagnostics, []found{
		{"issue_not_found", "edges[0].toId", "a"},
		{"blocker_target_standing", "edges[1].toId", "a"},
	})
}

// TestPrecheckDB_ExternalRefMatches — a blank externalRef and the externalRef
// of an applied item are not looked up; a pending item after an applied one
// is.
func TestPrecheckDB_ExternalRefMatches(t *testing.T) {
	e := newDBEnv(t)
	blank := e.issue(e.p, e.pPrefix, "1", "open")
	used := e.issue(e.p, e.pPrefix, "2", "open")
	other := e.issue(e.p, e.pPrefix, "3", "open")
	e.exec(`UPDATE issues SET external_ref = '  ' WHERE id = $1`, blank)
	e.exec(`UPDATE issues SET external_ref = 'EXT-1' WHERE id = $1`, used)
	e.exec(`UPDATE issues SET external_ref = 'EXT-2' WHERE id = $1`, other)
	in := e.manifestFor("", []string{
		it("a", `"externalRef":"EXT-1"`),
		it("b", `"externalRef":"  "`),
		it("c", `"externalRef":"EXT-2"`),
	}, nil)
	pg := &Progress{IDs: []string{e.pPrefix + "-4", "", ""}, Planned: []string{"", "", ""}}
	p := e.check(in, CheckOptions{PerNode: true, Progress: pg})
	if got, want := foundOf(p.Warnings), []found{{WarningExternalRefDuplicate, "items[2].externalRef", "c"}}; !reflect.DeepEqual(got, want) {
		t.Errorf("warnings %+v, want %+v", got, want)
	}
}

// TestPrecheckDB_ExternalRefRowsFail — the rows of the externalRef match
// that fail to come refuse the call. The statement is prepared on the only
// connection of the pool first, so the wait for the held table, and its
// cancellation, comes while its rows are read.
func TestPrecheckDB_ExternalRefRowsFail(t *testing.T) {
	s := newPrecheckDBSteered(t, 1, nil)
	m := parsed(t, s.manifestFor("", []string{it("a", `"externalRef":"EXT-7"`)}, nil))
	opt := CheckOptions{UserID: s.alice, ProjectID: s.p}
	if _, f := s.steered.Check(context.Background(), m, opt); f != nil {
		t.Fatalf("the precheck of the case refused the call: %s %s", f.Code, f.Message)
	}
	var f *issueops.Failure
	_, _ = failAt(t, s.pool, "the externalRef match", []string{"issues"}, func(hold func()) {
		var once sync.Once
		s.tr.set(func(ctx context.Context, sql string) context.Context {
			if strings.HasPrefix(sql, "begin isolation level repeatable read read only") {
				once.Do(hold)
			}
			return ctx
		}, nil)
	}, func() (Outcome, error) {
		_, f = s.steered.Check(context.Background(), m, opt)
		return Outcome{}, nil
	})
	s.tr.set(nil, nil)
	if f == nil || f.Code != "internal_error" {
		t.Errorf("the precheck whose externalRef match failed answered %+v, want internal_error", f)
	}
}

// TestPrecheckDB_DuplicateSearch — the duplicate search skips an applied
// item and goes on to the pending items after it, embeds the title with the
// description, skips an item without a title and warns of a search without
// its semantic layer for any item, the first one included.
func TestPrecheckDB_DuplicateSearch(t *testing.T) {
	const (
		titleA = "Rotate the signing keys of the billing gateway"
		titleB = "Write the quarterly accessibility audit for the mobile onboarding"
		titleC = "Archive stale preview environments every night"
		descC  = "Only environments idle for a whole week"
		titleD = "Rename the staging buckets after the region move"
	)
	degradedOf := func(w []Diagnostic) int {
		n := 0
		for _, d := range w {
			if d.Code == WarningDupCheckDegraded {
				n++
			}
		}
		return n
	}

	t.Run("applied, pending and described items", func(t *testing.T) {
		emb := &precheckDBEmbedder{}
		s := newPrecheckDBSteered(t, 4, emb)
		testsupport.SeedIssue(t, s.pool, s.p, s.alice, s.pPrefix+"-1", titleA, "open", 2)
		testsupport.SeedIssue(t, s.pool, s.p, s.alice, s.pPrefix+"-2", titleB, "open", 2)
		m := parsed(t, s.manifestFor("", []string{
			item(`"key":"a","type":"task","title":` + quote(titleA)),
			item(`"key":"b","type":"task","title":` + quote(titleB)),
			item(`"key":"c","type":"task","title":` + quote(titleC) + `,"description":` + quote(descC)),
		}, nil))
		pg := &Progress{IDs: []string{s.pPrefix + "-3", "", ""}, Planned: []string{"", "", ""}}
		p, f := s.steered.Check(context.Background(), m,
			CheckOptions{UserID: s.alice, ProjectID: s.p, DupCheck: true, PerNode: true, Progress: pg})
		if f != nil {
			t.Fatalf("the precheck refused the call: %s %s", f.Code, f.Message)
		}
		var on []string
		for _, w := range p.Warnings {
			if w.Code == WarningPossibleDuplicate {
				on = append(on, w.Path)
			}
		}
		if len(on) == 0 || on[0] != "items[1]" {
			t.Errorf("similar-issue warnings on %v, want the first on items[1] and none on items[0]", on)
		}
		if n := degradedOf(p.Warnings); n != 0 {
			t.Errorf("dup_check_degraded warnings %d, want 0: the semantic layer answered", n)
		}
		if got, want := emb.embedded(), []string{titleC + "\n\n" + descC}; !reflect.DeepEqual(got, want) {
			t.Errorf("texts embedded %q, want %q", got, want)
		}
	})

	t.Run("an item without a title", func(t *testing.T) {
		emb := &precheckDBEmbedder{}
		s := newPrecheckDBSteered(t, 4, emb)
		m := precheckGraphParsedWithDefects(t, s.manifestFor("", []string{
			item(`"key":"a","type":"task","title":""`),
			item(`"key":"d","type":"task","title":` + quote(titleD)),
		}, nil))
		p, f := s.steered.Check(context.Background(), m,
			CheckOptions{UserID: s.alice, ProjectID: s.p, DupCheck: true})
		if f != nil {
			t.Fatalf("the precheck refused the call: %s %s", f.Code, f.Message)
		}
		if n := degradedOf(p.Warnings); n != 0 {
			t.Errorf("dup_check_degraded warnings %d, want 0: the item without a title is not searched", n)
		}
		if got, want := emb.embedded(), []string{titleD}; !reflect.DeepEqual(got, want) {
			t.Errorf("texts embedded %q, want %q", got, want)
		}
	})

	t.Run("the first item searched without its semantic layer", func(t *testing.T) {
		emb := &precheckDBEmbedder{failOn: titleC}
		s := newPrecheckDBSteered(t, 4, emb)
		m := parsed(t, s.manifestFor("", []string{
			item(`"key":"c","type":"task","title":` + quote(titleC)),
			item(`"key":"d","type":"task","title":` + quote(titleD)),
		}, nil))
		p, f := s.steered.Check(context.Background(), m,
			CheckOptions{UserID: s.alice, ProjectID: s.p, DupCheck: true})
		if f != nil {
			t.Fatalf("the precheck refused the call: %s %s", f.Code, f.Message)
		}
		if got := emb.embedded(); len(got) != 2 {
			t.Fatalf("texts embedded %q, want one per item", got)
		}
		if n := degradedOf(p.Warnings); n != 1 {
			t.Errorf("dup_check_degraded warnings %d, want 1 for the first item", n)
		}
	})
}

// TestPrecheckDB_RecheckOfAUnit — the recheck of a unit of per-node checks
// every item of the unit, and root.parentId only for the unit of the root.
func TestPrecheckDB_RecheckOfAUnit(t *testing.T) {
	e := newDBEnv(t)
	root := e.issue(e.p, e.pPrefix, "1", "closed")
	m := parsed(t, e.manifestFor(`"root":{"parentId":"`+root+`"}`, []string{
		it("a", ""),
		it("b", `"parent":"a","assignee":"`+e.bob.String()+`"`),
		it("c", `"parent":"a","assignee":"`+e.carol.String()+`"`),
	}, nil))
	caller := issues.DependenciesCaller{UserID: e.alice}
	cases := []struct {
		name string
		unit Unit
		want []found
	}{
		{name: "the unit of the root", unit: Unit{Items: []int{0}},
			want: []found{{"parent_closed", "root.parentId", ""}}},
		{name: "a unit of children", unit: Unit{Parent: "a", Items: []int{1, 2}},
			want: []found{{"assignee_not_allowed", "items[2].assignee", "c"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := precheckDBRecheck(t, e.pool, func(ctx context.Context, tx pgx.Tx) ([]Diagnostic, error) {
				return recheckUnitInTx(ctx, tx, m, tc.unit, e.p, e.pPrefix, false, caller)
			})
			sameFound(t, got, tc.want)
		})
	}
}

// TestPrecheckDB_RecheckFails — a statement of the recheck that fails is
// the error of the recheck.
func TestPrecheckDB_RecheckFails(t *testing.T) {
	s := newPrecheckDBSteered(t, 4, nil)
	root := s.issue(s.p, s.pPrefix, "1", "open")
	m := parsed(t, s.manifestFor(`"root":{"parentId":"`+root+`"}`, []string{it("a", "")}, nil))
	injected := errors.New("injected statement failure")
	ctx := context.Background()
	tx, err := s.sp.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	seen := s.failNth("SELECT project_id, status FROM issues WHERE id = $1", 1, injected)
	d, err := recheckInTx(ctx, tx, m, s.p, s.pPrefix, false, issues.DependenciesCaller{UserID: s.alice})
	if seen() == 0 {
		t.Fatal("the recheck never read root.parentId")
	}
	if !errors.Is(err, injected) {
		t.Errorf("the recheck whose read failed answered %+v, %v; want the failure of the read", foundOf(d), err)
	}
}

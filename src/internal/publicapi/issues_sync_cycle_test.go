package publicapi_test

// issues_sync_cycle_test.go — a client of the synchronisation cycle of
// listIssues, run against the server: an incremental pass reads the newest
// updatedAt M of the set, sets the bound T = M + 1µs and walks the set
// ascending by updatedAt from W − window up to T, then W = max(W, T); a full
// reconciliation walks the set ascending by createdAt and drops from the
// copy what it did not see. A row replaces the copy's row when its rowSeq is
// greater. The updatedAt of rows is set by the fixture (UPDATE in the
// test's transactions); the system clock is not changed.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"skein-api/internal/apikeys"
	"skein-api/internal/auth"
	"skein-api/internal/issues"
	"skein-api/internal/spaces"
	"skein-api/internal/testsupport"
)

// syncWindow is the overlap of incremental passes.
const syncWindow = 300 * time.Second

// syncRow is a row of the client's copy.
type syncRow struct {
	ID        string    `json:"id"`
	RowSeq    int64     `json:"rowSeq"`
	Version   int       `json:"version"`
	Labels    []string  `json:"labels"`
	UpdatedAt time.Time `json:"updatedAt"`
	IsBlocked bool      `json:"isBlocked"`
	Status    string    `json:"status"`
}

// syncClient keeps a copy of the set its filter names.
type syncClient struct {
	t      *testing.T
	rg     *resourceRig
	key    string
	filter string
	limit  int
	// w is the high-water mark; nil until a pass or a reconciliation that
	// saw a row sets it.
	w    *time.Time
	copy map[string]syncRow
	// curT is the bound of the pass in progress.
	curT time.Time
}

func newSyncClient(t *testing.T, rg *resourceRig, key, filter string, limit int) *syncClient {
	return &syncClient{t: t, rg: rg, key: key, filter: filter, limit: limit, copy: map[string]syncRow{}}
}

func syncTime(at time.Time) string { return url.QueryEscape(at.Format(time.RFC3339Nano)) }

// page reads one page: its rows, the next cursor and the answer.
func (c *syncClient) page(query string) ([]syncRow, string, restCall) {
	c.t.Helper()
	call := c.rg.rest(c.key, http.MethodGet, "/api/v1/issues?"+lsJoin(c.filter, query), nil, nil)
	if call.status != http.StatusOK {
		return nil, "", call
	}
	var body struct {
		Items      []syncRow `json:"items"`
		NextCursor *string   `json:"nextCursor"`
	}
	if err := json.Unmarshal(call.body, &body); err != nil {
		c.t.Fatalf("list body: %v", err)
	}
	next := ""
	if body.NextCursor != nil {
		next = *body.NextCursor
	}
	return body.Items, next, call
}

// mustPage is page that fails the test on anything but 200.
func (c *syncClient) mustPage(query string) ([]syncRow, string) {
	c.t.Helper()
	rows, next, call := c.page(query)
	if call.status != http.StatusOK {
		c.t.Fatalf("list %s: %d %.400s", query, call.status, call.body)
	}
	return rows, next
}

// apply puts r into the copy unless the copy holds a later state: a row
// replaces the copy when its rowSeq is not less than the stored one, so a
// reconciliation refreshes the computed fields of an unchanged row.
func (c *syncClient) apply(r syncRow) {
	if old, ok := c.copy[r.ID]; !ok || r.RowSeq >= old.RowSeq {
		c.copy[r.ID] = r
	}
}

// newest is the bound T of a pass: the newest updatedAt of the set plus a
// microsecond; ok is false for an empty set.
func (c *syncClient) newest() (time.Time, bool) {
	c.t.Helper()
	rows, _ := c.mustPage("sortBy=updated&order=desc&limit=1")
	if len(rows) == 0 {
		return time.Time{}, false
	}
	return rows[0].UpdatedAt.Add(time.Microsecond), true
}

func (c *syncClient) raiseW(t time.Time) {
	if c.w == nil || t.After(*c.w) {
		c.w = &t
	}
}

// pass is one incremental pass; between is called after each page it read
// (1-based) and stops the pass when it answers false (an interrupted pass:
// W is not moved). It returns the ids delivered, in order, with repeats.
func (c *syncClient) pass(between func(page int) bool) []string {
	c.t.Helper()
	bound, ok := c.newest()
	if !ok {
		return nil
	}
	c.curT = bound
	query := lsJoin("sortBy=updated", "order=asc", fmt.Sprintf("limit=%d", c.limit), "updatedBefore="+syncTime(bound))
	if c.w != nil {
		since := c.w.Add(-syncWindow)
		if !since.Before(bound) {
			// Nothing of the set changed after the overlap: the pass is
			// empty, and W stays.
			return nil
		}
		query = lsJoin(query, "updatedSince="+syncTime(since))
	}
	var delivered []string
	cursor := ""
	for n := 1; n < 100; n++ {
		q := query
		if cursor != "" {
			q = lsJoin(q, "cursor="+url.QueryEscape(cursor))
		}
		rows, next := c.mustPage(q)
		for _, r := range rows {
			c.apply(r)
			delivered = append(delivered, r.ID)
		}
		if between != nil && !between(n) {
			return delivered
		}
		if next == "" {
			break
		}
		cursor = next
	}
	c.raiseW(bound)
	return delivered
}

// reconcile is a full reconciliation: the set ascending by createdAt; what
// it did not see leaves the copy. W is set from the newest updatedAt read
// before the walk; an empty set leaves W as it was.
func (c *syncClient) reconcile(between func(page int) bool) []string {
	c.t.Helper()
	bound, ok := c.newest()
	query := lsJoin("sortBy=created", "order=asc", fmt.Sprintf("limit=%d", c.limit))
	var delivered []string
	seen := map[string]bool{}
	cursor := ""
	for n := 1; n < 100; n++ {
		q := query
		if cursor != "" {
			q = lsJoin(q, "cursor="+url.QueryEscape(cursor))
		}
		rows, next := c.mustPage(q)
		for _, r := range rows {
			c.apply(r)
			seen[r.ID] = true
			delivered = append(delivered, r.ID)
		}
		if between != nil && !between(n) {
			return delivered
		}
		if next == "" {
			break
		}
		cursor = next
	}
	for id := range c.copy {
		if !seen[id] {
			delete(c.copy, id)
		}
	}
	if ok {
		c.raiseW(bound)
	}
	return delivered
}

func syncCount(ids []string, id string) int {
	n := 0
	for _, x := range ids {
		if x == id {
			n++
		}
	}
	return n
}

// scWorld is the owner of a space and its stores.
type scWorld struct {
	pool      *pgxpool.Pool
	rg        *resourceRig
	owner     uuid.UUID
	ownerName string
	space     uuid.UUID
	key       string
	store     *issues.Store
	ctx       context.Context
	now       time.Time
}

func newSCWorld(t *testing.T) *scWorld {
	t.Helper()
	pool := testsupport.NewTestPool(t)
	owner, ownerName := testsupport.SeedUser(t, pool, "user")
	space, _ := seedOwnSpace(t, pool, owner)
	return &scWorld{pool: pool, rg: newResourceRig(t, pool), owner: owner, ownerName: ownerName, space: space,
		key: projectsKey(t, pool, owner, apikeys.LevelRead), store: issues.NewStore(pool),
		ctx: auth.WithUserRole(auth.WithUserID(context.Background(), owner), "user"),
		now: time.Now().UTC().Truncate(time.Microsecond)}
}

// project is a new project of the world's space, its filter and prefix.
func (w *scWorld) project(t *testing.T, name string) (uuid.UUID, string, string) {
	t.Helper()
	id, prefix := seedProject(t, w.pool, w.owner, w.space, name)
	return id, "project=" + id.String(), prefix
}

// seed is an issue of project updated and created at the given times.
func (w *scWorld) seed(t *testing.T, project uuid.UUID, id string, updated, created time.Time) string {
	t.Helper()
	testsupport.SeedIssue(t, w.pool, project, w.owner, id, "sync cycle "+id, "open", 2)
	lsSetTimes(t, w.pool, id, created, updated)
	return id
}

// setUpdated moves the updatedAt of id (a write the fixture times).
func (w *scWorld) setUpdated(t *testing.T, id string, at time.Time) {
	t.Helper()
	if _, err := w.pool.Exec(context.Background(), `UPDATE issues SET updated_at = $2 WHERE id = $1`, id, at); err != nil {
		t.Fatalf("set updated_at of %s: %v", id, err)
	}
}

// label adds (or, with remove, takes off) a label through the store, as a
// write of a client does.
func (w *scWorld) label(t *testing.T, id, label string, remove bool) {
	t.Helper()
	actor := issues.HumanActor(w.owner, w.ownerName)
	var err error
	if remove {
		_, err = w.store.RemoveLabel(w.ctx, id, label, actor, issues.LockOpts{})
	} else {
		_, err = w.store.AddLabel(w.ctx, id, label, actor, issues.LockOpts{})
	}
	if err != nil {
		t.Fatalf("label %s on %s (remove %v): %v", label, id, remove, err)
	}
}

// insertTx creates an issue inside tx, at the given times.
func insertTx(t *testing.T, tx pgx.Tx, project, owner uuid.UUID, id string, updated, created time.Time) {
	t.Helper()
	if _, err := tx.Exec(context.Background(), `
INSERT INTO issues (id, project_id, parent_id, version,
                    title, description, type, priority, status, pinned,
                    source, source_context, assignee,
                    design, acceptance_criteria, notes,
                    estimated_minutes, due_at, defer_until,
                    started_at, closed_at, closed_reason,
                    external_ref, created_by, created_at, updated_at, metadata)
VALUES ($1, $2, NULL, 1, $3, '', 'task', 2, 'open', false, 'human', NULL, NULL,
        '', '', '', NULL, NULL, NULL, NULL, NULL, NULL,
        NULL, $4, $5, $6, '{}'::jsonb)`, id, project, "sync cycle "+id, owner, created, updated); err != nil {
		t.Fatalf("insert %s in a transaction: %v", id, err)
	}
}

// begin is a transaction of the test, rolled back at the end if still open.
func (w *scWorld) begin(t *testing.T) pgx.Tx {
	t.Helper()
	tx, err := w.pool.Begin(context.Background())
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	return tx
}

func commit(t *testing.T, tx pgx.Tx) {
	t.Helper()
	if err := tx.Commit(context.Background()); err != nil {
		t.Fatalf("commit: %v", err)
	}
}

// TestSyncCycle_Passes: the incremental pass — (a) unchanged data, each
// issue once; (b) a write at or after T waits for the next pass, a write
// before T committed before its position is read comes in this pass, and an
// issue already delivered that moved forward past the cursor and stayed
// below T comes a second time; (c) a write held in an open transaction is
// not seen until it commits, a commit between the pages after the cursor
// passed its position comes in the next pass, and a row exactly at W −
// window is delivered; (d) a pass broken on its second page and repeated
// with the same W loses nothing; (o) a group sharing the newest updatedAt
// comes whole, and passes without writes neither lose it nor move W back.
func TestSyncCycle_Passes(t *testing.T) {
	w := newSCWorld(t)

	t.Run("a unchanged data", func(t *testing.T) {
		p, filter, pp := w.project(t, "scpa")
		var ids []string
		for i, d := range []time.Duration{50, 40, 40, 30, 10} {
			ids = append(ids, w.seed(t, p, fmt.Sprintf("%s-%d", pp, i+1), w.now.Add(-d*time.Second), w.now.Add(-time.Hour)))
		}
		c := newSyncClient(t, w.rg, w.key, filter, 2)
		got := c.pass(nil)
		if !slices.Equal(lsSorted(got), lsSorted(ids)) {
			t.Errorf("first pass %v, want each of %v once", got, ids)
		}
	})

	t.Run("b writes during a pass", func(t *testing.T) {
		p, filter, pp := w.project(t, "scpb")
		x1 := w.seed(t, p, pp+"-1", w.now.Add(-40*time.Second), w.now.Add(-time.Hour))
		x2 := w.seed(t, p, pp+"-2", w.now.Add(-30*time.Second), w.now.Add(-time.Hour))
		x3 := w.seed(t, p, pp+"-3", w.now.Add(-20*time.Second), w.now.Add(-time.Hour))
		x4 := w.seed(t, p, pp+"-4", w.now.Add(-10*time.Second), w.now.Add(-time.Hour))
		var z string
		c := newSyncClient(t, w.rg, w.key, filter, 1)
		got := c.pass(func(page int) bool {
			if page == 1 {
				// x3, not read yet, is written at T + 1s: after the pass.
				w.setUpdated(t, x3, c.curT.Add(time.Second))
				// x1, already delivered, moves forward past the cursor,
				// below T.
				w.setUpdated(t, x1, c.curT.Add(-5*time.Microsecond))
				// z is written below T before its position is read.
				z = w.seed(t, p, pp+"-5", c.curT.Add(-3*time.Microsecond), w.now)
			}
			return true
		})
		if syncCount(got, x1) != 2 || syncCount(got, x2) != 1 || syncCount(got, x4) != 1 || syncCount(got, z) != 1 || syncCount(got, x3) != 0 {
			t.Errorf("the pass %v: want %s twice, %s, %s and %s once, %s not at all", got, x1, x2, x4, z, x3)
		}
		if next := c.pass(nil); !slices.Contains(next, x3) {
			t.Errorf("the next pass %v does not bring %s", next, x3)
		}
	})

	t.Run("c open transaction", func(t *testing.T) {
		p, filter, pp := w.project(t, "scpc")
		a1 := w.seed(t, p, pp+"-1", w.now.Add(-60*time.Second), w.now.Add(-time.Hour))
		a2 := w.seed(t, p, pp+"-2", w.now.Add(-50*time.Second), w.now.Add(-time.Hour))
		a3 := w.seed(t, p, pp+"-3", w.now.Add(-40*time.Second), w.now.Add(-time.Hour))
		c := newSyncClient(t, w.rg, w.key, filter, 1)
		c.pass(nil)
		u := c.w.Add(-100 * time.Second)

		tx := w.begin(t)
		if _, err := tx.Exec(context.Background(), `UPDATE issues SET updated_at = $2 WHERE id = $1`, a1, u); err != nil {
			t.Fatalf("write in the transaction: %v", err)
		}
		for i := 0; i < 2; i++ {
			c.pass(nil)
			if c.copy[a1].UpdatedAt.Equal(u) {
				t.Fatalf("pass %d before the commit sees the uncommitted write", i+1)
			}
		}
		commit(t, tx)
		c.pass(nil)
		if !c.copy[a1].UpdatedAt.Equal(u) {
			t.Errorf("the first pass after the commit: %s updated %v, want %v", a1, c.copy[a1].UpdatedAt, u)
		}

		// A commit between the pages of a pass, after the cursor passed the
		// position of the write.
		u2 := c.w.Add(-250 * time.Second)
		tx2 := w.begin(t)
		if _, err := tx2.Exec(context.Background(), `UPDATE issues SET updated_at = $2 WHERE id = $1`, a2, u2); err != nil {
			t.Fatalf("write in the transaction: %v", err)
		}
		c.pass(func(page int) bool {
			if page == 2 {
				commit(t, tx2)
			}
			return true
		})
		if c.copy[a2].UpdatedAt.Equal(u2) {
			t.Fatalf("the pass the commit crossed delivered the write; the case is not the one meant")
		}
		c.pass(nil)
		if !c.copy[a2].UpdatedAt.Equal(u2) {
			t.Errorf("the pass after the crossing one: %s updated %v, want %v", a2, c.copy[a2].UpdatedAt, u2)
		}

		// A row exactly at W − window is in the pass.
		edge := c.w.Add(-syncWindow)
		w.setUpdated(t, a3, edge)
		if got := c.pass(nil); !slices.Contains(got, a3) || !c.copy[a3].UpdatedAt.Equal(edge) {
			t.Errorf("the pass %v: want %s at exactly W − window (%v)", got, a3, edge)
		}
	})

	t.Run("d interrupted pass", func(t *testing.T) {
		p, filter, pp := w.project(t, "scpd")
		var ids []string
		for i := 1; i <= 4; i++ {
			ids = append(ids, w.seed(t, p, fmt.Sprintf("%s-%d", pp, i), w.now.Add(-time.Duration(50-i)*time.Second), w.now.Add(-time.Hour)))
		}
		c := newSyncClient(t, w.rg, w.key, filter, 1)
		c.pass(nil)
		saved := *c.w
		for _, id := range ids {
			w.label(t, id, "touched", false)
		}
		broken := c.pass(func(page int) bool { return page < 2 })
		if len(broken) != 2 || !c.w.Equal(saved) {
			t.Fatalf("the broken pass delivered %v and W %v; want two rows and W %v", broken, c.w, saved)
		}
		again := c.pass(nil)
		if !slices.Equal(lsSorted(again), lsSorted(ids)) {
			t.Errorf("the repeated pass %v, want every one of %v", again, ids)
		}
		for _, id := range ids {
			if !slices.Contains(c.copy[id].Labels, "touched") {
				t.Errorf("%s in the copy has labels %v, want the write", id, c.copy[id].Labels)
			}
		}
	})

	t.Run("o group at the newest updatedAt", func(t *testing.T) {
		p, filter, pp := w.project(t, "scpo")
		top := w.now.Add(-5 * time.Second)
		w.seed(t, p, pp+"-1", w.now.Add(-30*time.Second), w.now.Add(-time.Hour))
		group := []string{
			w.seed(t, p, pp+"-2", top, w.now.Add(-time.Hour)),
			w.seed(t, p, pp+"-3", top, w.now.Add(-time.Hour)),
			w.seed(t, p, pp+"-4", top, w.now.Add(-time.Hour)),
		}
		c := newSyncClient(t, w.rg, w.key, filter, 1)
		c.pass(nil)
		saved := *c.w
		for i := 0; i < 2; i++ {
			got := c.pass(nil)
			for _, id := range group {
				if syncCount(got, id) != 1 {
					t.Errorf("pass %d without writes %v: want %s once", i+1, got, id)
				}
			}
			if !c.w.Equal(saved) {
				t.Errorf("pass %d moved W from %v to %v", i+1, saved, c.w)
			}
		}
		for _, id := range group {
			if _, ok := c.copy[id]; !ok {
				t.Errorf("the copy lost %s", id)
			}
		}
	})
}

// TestSyncCycle_Freshness: (e) a label added and removed between passes
// brings the row again with the same version, a greater rowSeq and the new
// labels, and it replaces the copy; (f) closing a blocker does not bring the
// blocked issue, updated long before the window, into an incremental pass;
// a full reconciliation brings its row with the same rowSeq and the new
// isBlocked.
func TestSyncCycle_Freshness(t *testing.T) {
	w := newSCWorld(t)

	t.Run("e labels", func(t *testing.T) {
		p, filter, pp := w.project(t, "scfe")
		d := w.seed(t, p, pp+"-1", w.now.Add(-30*time.Second), w.now.Add(-time.Hour))
		c := newSyncClient(t, w.rg, w.key, filter, 2)
		c.pass(nil)
		before := c.copy[d]
		w.label(t, d, "fresh", false)
		c.pass(nil)
		added := c.copy[d]
		if added.Version != before.Version || added.RowSeq <= before.RowSeq || !slices.Contains(added.Labels, "fresh") {
			t.Errorf("after adding a label: %+v (was %+v); want the same version, a greater rowSeq and the label", added, before)
		}
		w.label(t, d, "fresh", true)
		c.pass(nil)
		removed := c.copy[d]
		if removed.Version != before.Version || removed.RowSeq <= added.RowSeq || slices.Contains(removed.Labels, "fresh") {
			t.Errorf("after removing the label: %+v (was %+v); want the same version, a greater rowSeq, no label", removed, added)
		}
	})

	t.Run("f blocker closed", func(t *testing.T) {
		p, filter, pp := w.project(t, "scff")
		old := w.now.Add(-time.Hour)
		x := w.seed(t, p, pp+"-1", old, old)
		y := w.seed(t, p, pp+"-2", old, old)
		// A recent row, so W after the reconciliation is recent and x is
		// before the window.
		w.seed(t, p, pp+"-3", w.now.Add(-10*time.Second), old)
		testsupport.SeedDep(t, w.pool, x, y, "blocks", w.owner)
		c := newSyncClient(t, w.rg, w.key, filter, 1)
		c.reconcile(nil)
		if !c.copy[x].IsBlocked {
			t.Fatalf("%s is not blocked in the copy: %+v", x, c.copy[x])
		}
		seq := c.copy[x].RowSeq
		testsupport.SetStatus(t, w.pool, y, "closed")
		if got := c.pass(nil); slices.Contains(got, x) {
			t.Errorf("the incremental pass %v brought %s, updated before the window", got, x)
		}
		c.reconcile(nil)
		if r := c.copy[x]; r.IsBlocked || r.RowSeq != seq {
			t.Errorf("after the reconciliation %s is %+v; want isBlocked false with rowSeq %d", x, r, seq)
		}
	})
}

// TestSyncCycle_Reconciliation: the full reconciliation (sortBy=created,
// order=asc, limit=1) — an issue changed between its pages stays in it; an
// issue created by a transaction committed after the cursor passed its
// creation time is not in it and comes in the next incremental pass; (u)
// with statuses=open a closed issue is not brought by a pass and the next
// reconciliation drops it, with labels=x an issue whose label was removed
// for good likewise; (f) an issue closed after its page was read is in
// this reconciliation and not in the next; (c) an issue whose label x was
// removed before its page was read and put back after is not in the
// reconciliation and comes in the next incremental pass.
func TestSyncCycle_Reconciliation(t *testing.T) {
	w := newSCWorld(t)

	t.Run("changes during a reconciliation", func(t *testing.T) {
		p, filter, pp := w.project(t, "scra")
		var ids []string
		for i := 1; i <= 3; i++ {
			ids = append(ids, w.seed(t, p, fmt.Sprintf("%s-%d", pp, i), w.now.Add(-time.Minute), w.now.Add(-time.Duration(10-i)*time.Minute)))
		}
		late := pp + "-9"
		c := newSyncClient(t, w.rg, w.key, filter, 1)
		c.pass(nil)
		tx := w.begin(t)
		insertTx(t, tx, p, w.owner, late, w.now, w.now.Add(-20*time.Minute))
		got := c.reconcile(func(page int) bool {
			if page == 1 {
				w.label(t, ids[2], "between", false)
			}
			if page == 2 {
				commit(t, tx)
			}
			return true
		})
		if !slices.Contains(got, ids[2]) || slices.Contains(got, late) {
			t.Errorf("the reconciliation %v: want %s (changed between pages) and not %s (committed behind the cursor)", got, ids[2], late)
		}
		if next := c.pass(nil); !slices.Contains(next, late) {
			t.Errorf("the next pass %v does not bring %s", next, late)
		}
	})

	t.Run("u filtered sets", func(t *testing.T) {
		p, pf, pp := w.project(t, "scru")
		f1 := w.seed(t, p, pp+"-1", w.now.Add(-time.Minute), w.now.Add(-time.Hour))
		w.seed(t, p, pp+"-2", w.now.Add(-time.Minute), w.now.Add(-time.Hour))
		open := newSyncClient(t, w.rg, w.key, lsJoin(pf, "statuses=open"), 1)
		open.reconcile(nil)
		testsupport.SetStatus(t, w.pool, f1, "closed")
		if got := open.pass(nil); slices.Contains(got, f1) {
			t.Errorf("statuses=open: the pass %v brought the closed %s", got, f1)
		}
		open.reconcile(nil)
		if _, ok := open.copy[f1]; ok {
			t.Errorf("statuses=open: the reconciliation kept the closed %s", f1)
		}

		g1 := w.seed(t, p, pp+"-3", w.now.Add(-time.Minute), w.now.Add(-time.Hour))
		w.label(t, g1, "x", false)
		labelled := newSyncClient(t, w.rg, w.key, lsJoin(pf, "labels=x"), 1)
		labelled.reconcile(nil)
		if _, ok := labelled.copy[g1]; !ok {
			t.Fatalf("labels=x: %s is not in the first reconciliation", g1)
		}
		w.label(t, g1, "x", true)
		if got := labelled.pass(nil); slices.Contains(got, g1) {
			t.Errorf("labels=x: the pass %v brought %s without the label", got, g1)
		}
		labelled.reconcile(nil)
		if _, ok := labelled.copy[g1]; ok {
			t.Errorf("labels=x: the reconciliation kept %s without the label", g1)
		}
	})

	t.Run("f closed after its page", func(t *testing.T) {
		p, pf, pp := w.project(t, "scrf")
		f1 := w.seed(t, p, pp+"-1", w.now.Add(-time.Minute), w.now.Add(-3*time.Hour))
		w.seed(t, p, pp+"-2", w.now.Add(-time.Minute), w.now.Add(-2*time.Hour))
		c := newSyncClient(t, w.rg, w.key, lsJoin(pf, "statuses=open"), 1)
		got := c.reconcile(func(page int) bool {
			if page == 1 {
				testsupport.SetStatus(t, w.pool, f1, "closed")
			}
			return true
		})
		if !slices.Contains(got, f1) {
			t.Errorf("the reconciliation %v: want %s, closed after its page", got, f1)
		}
		if next := c.reconcile(nil); slices.Contains(next, f1) {
			t.Errorf("the next reconciliation %v still has the closed %s", next, f1)
		}
	})

	t.Run("c label taken off and put back", func(t *testing.T) {
		p, pf, pp := w.project(t, "scrc")
		h1 := w.seed(t, p, pp+"-1", w.now.Add(-time.Minute), w.now.Add(-3*time.Hour))
		h2 := w.seed(t, p, pp+"-2", w.now.Add(-time.Minute), w.now.Add(-2*time.Hour))
		h3 := w.seed(t, p, pp+"-3", w.now.Add(-time.Minute), w.now.Add(-time.Hour))
		for _, id := range []string{h1, h2, h3} {
			w.label(t, id, "x", false)
		}
		c := newSyncClient(t, w.rg, w.key, lsJoin(pf, "labels=x"), 1)
		c.pass(nil)
		w.label(t, h2, "x", true)
		// Page 1 holds h1, page 2 h3: the cursor is past h2's place when
		// its label comes back.
		got := c.reconcile(func(page int) bool {
			if page == 2 {
				w.label(t, h2, "x", false)
			}
			return true
		})
		if slices.Contains(got, h2) {
			t.Errorf("the reconciliation %v has %s, whose label was off when its page was read", got, h2)
		}
		if next := c.pass(nil); !slices.Contains(next, h2) {
			t.Errorf("the next pass %v does not bring %s", next, h2)
		}
	})
}

// TestSyncCycle_Reach: (c) the project of the filter taken away between
// pages is 422 project_not_found; renaming it, and giving its old name to
// another project, changes nothing for a filter by UUID; (zh) deleting the
// space, and separately narrowing the key's scope, shows in no incremental
// pass (no rows, no refusal) and the reconciliation confirms the issues are
// gone; (z) access to a project with old issues is not shown by an
// incremental pass, and the reconciliation shows them.
func TestSyncCycle_Reach(t *testing.T) {
	w := newSCWorld(t)

	t.Run("c access taken away", func(t *testing.T) {
		reader, _ := testsupport.SeedUser(t, w.pool, "user")
		p, filter, pp := w.project(t, "scca")
		for i := 1; i <= 3; i++ {
			w.seed(t, p, fmt.Sprintf("%s-%d", pp, i), w.now.Add(-time.Minute), w.now.Add(-time.Duration(i)*time.Hour))
		}
		testsupport.AddProjectMember(t, w.pool, p, reader, "member")
		key := projectsKey(t, w.pool, reader, apikeys.LevelRead)
		c := newSyncClient(t, w.rg, key, filter, 1)
		before := c.reconcile(nil)

		other, _, _ := w.project(t, "sccb")
		var name string
		if err := w.pool.QueryRow(context.Background(), `SELECT name FROM projects WHERE id = $1`, p).Scan(&name); err != nil {
			t.Fatalf("project name: %v", err)
		}
		if _, err := w.pool.Exec(context.Background(), `UPDATE projects SET name = name || '-renamed' WHERE id = $1`, p); err != nil {
			t.Fatalf("rename: %v", err)
		}
		if _, err := w.pool.Exec(context.Background(), `UPDATE projects SET name = $2 WHERE id = $1`, other, name); err != nil {
			t.Fatalf("give the name away: %v", err)
		}
		testsupport.AddProjectMember(t, w.pool, other, reader, "member")
		if again := c.reconcile(nil); !slices.Equal(again, before) {
			t.Errorf("by UUID after the rename: %v, want %v", again, before)
		}

		_, next := c.mustPage("sortBy=created&order=asc&limit=1")
		if _, err := w.pool.Exec(context.Background(), `DELETE FROM project_members WHERE project_id = $1 AND user_id = $2`, p, reader); err != nil {
			t.Fatalf("take the access away: %v", err)
		}
		if _, err := w.pool.Exec(context.Background(), `DELETE FROM space_members WHERE space_id = $1 AND user_id = $2`, w.space, reader); err != nil {
			t.Fatalf("take the space away: %v", err)
		}
		_, _, refused := c.page("sortBy=created&order=asc&limit=1&cursor=" + url.QueryEscape(next))
		wantProblem(t, "access taken away between pages", refused, http.StatusUnprocessableEntity, "project_not_found")
	})

	t.Run("zh scope narrowed", func(t *testing.T) {
		a, _, ap := w.project(t, "sczna")
		b, _, bp := w.project(t, "scznb")
		ia := w.seed(t, a, ap+"-1", w.now.Add(-time.Minute), w.now.Add(-time.Hour))
		w.seed(t, b, bp+"-1", w.now.Add(-time.Minute), w.now.Add(-time.Hour))
		c := newSyncClient(t, w.rg, w.key, "space="+w.spaceShort(t), 2)
		c.reconcile(nil)
		if _, ok := c.copy[ia]; !ok {
			t.Fatalf("the first reconciliation has no %s", ia)
		}
		c.key = projectsKey(t, w.pool, w.owner, apikeys.LevelRead, b)
		got := c.pass(nil)
		if slices.Contains(got, ia) {
			t.Errorf("the pass with the narrower key %v brought %s", got, ia)
		}
		if _, ok := c.copy[ia]; !ok {
			t.Errorf("the incremental pass dropped %s: it cannot see disappearances", ia)
		}
		c.reconcile(nil)
		if _, ok := c.copy[ia]; ok {
			t.Errorf("the reconciliation kept %s, out of the key's scope", ia)
		}
	})

	t.Run("zh space deleted", func(t *testing.T) {
		gone := testsupport.SeedSpace(t, w.pool, w.owner)
		gp, gpp := seedProject(t, w.pool, w.owner, gone, "sczd")
		kept, _, kp := w.project(t, "sczk")
		ig := w.seed(t, gp, gpp+"-1", w.now.Add(-time.Minute), w.now.Add(-time.Hour))
		w.seed(t, kept, kp+"-1", w.now.Add(-time.Minute), w.now.Add(-time.Hour))
		c := newSyncClient(t, w.rg, w.key, "", 50)
		c.reconcile(nil)
		if _, ok := c.copy[ig]; !ok {
			t.Fatalf("the first reconciliation has no %s", ig)
		}
		var short, name string
		if err := w.pool.QueryRow(context.Background(), `SELECT short_id, name FROM spaces WHERE id = $1`, gone).Scan(&short, &name); err != nil {
			t.Fatalf("the space: %v", err)
		}
		svc := spaces.NewService(w.pool, spaces.Options{Creation: spaces.CreationAll})
		if err := svc.Delete(context.Background(), spaces.Caller{UserID: w.owner, Username: w.ownerName,
			Actor: spaces.Actor{UserID: w.owner, Username: w.ownerName, Type: "human"}}, short, name); err != nil {
			t.Fatalf("delete the space: %v", err)
		}
		if _, _, call := c.page("sortBy=updated&order=desc&limit=1"); call.status != http.StatusOK {
			t.Fatalf("the list after the deletion: %d %s", call.status, call.body)
		}
		got := c.pass(nil)
		if slices.Contains(got, ig) {
			t.Errorf("the pass %v brought %s of the deleted space", got, ig)
		}
		c.reconcile(nil)
		if _, ok := c.copy[ig]; ok {
			t.Errorf("the reconciliation kept %s of the deleted space", ig)
		}
	})

	t.Run("z access given", func(t *testing.T) {
		reader, _ := testsupport.SeedUser(t, w.pool, "user")
		mine, _, mp := w.project(t, "sczg")
		old, _, op := w.project(t, "sczo")
		testsupport.AddProjectMember(t, w.pool, mine, reader, "member")
		w.seed(t, mine, mp+"-1", w.now.Add(-time.Minute), w.now.Add(-time.Hour))
		io := w.seed(t, old, op+"-1", w.now.Add(-2*time.Hour), w.now.Add(-2*time.Hour))
		key := projectsKey(t, w.pool, reader, apikeys.LevelRead)
		// A project's visibility is members by default: the reader sees
		// only the projects he is a member of.
		c := newSyncClient(t, w.rg, key, "space="+w.spaceShort(t), 2)
		c.reconcile(nil)
		if _, ok := c.copy[io]; ok {
			t.Fatalf("the reader sees %s before access is given", io)
		}
		testsupport.AddProjectMember(t, w.pool, old, reader, "member")
		if got := c.pass(nil); slices.Contains(got, io) {
			t.Errorf("the pass %v brought %s, updated before the window", got, io)
		}
		c.reconcile(nil)
		if _, ok := c.copy[io]; !ok {
			t.Errorf("the reconciliation does not show %s of the project now within reach", io)
		}
	})
}

// spaceShort is the short id of the world's space.
func (w *scWorld) spaceShort(t *testing.T) string {
	t.Helper()
	var short string
	if err := w.pool.QueryRow(context.Background(), `SELECT short_id FROM spaces WHERE id = $1`, w.space).Scan(&short); err != nil {
		t.Fatalf("short id: %v", err)
	}
	return short
}

// TestSyncCycle_EmptySets: (p) the newest issue of the set left it and was
// deleted, so the next T is not after W − window: the pass is empty without
// a refusal, W does not go back, and the reconciliation drops the issue;
// (r) the last issue of the set gone — a reconciliation of no rows, 200, W
// kept; a set empty from the start — no rows and no W; a set emptied and
// filled again — its first issue comes by an incremental pass from the
// saved W.
func TestSyncCycle_EmptySets(t *testing.T) {
	w := newSCWorld(t)

	t.Run("p newest issue gone", func(t *testing.T) {
		p, pf, pp := w.project(t, "scep")
		k1 := w.seed(t, p, pp+"-1", w.now.Add(-time.Hour), w.now.Add(-time.Hour))
		k2 := w.seed(t, p, pp+"-2", w.now.Add(-time.Hour), w.now.Add(-time.Hour))
		w.label(t, k1, "y", false)
		w.setUpdated(t, k1, w.now.Add(-time.Hour))
		w.label(t, k2, "y", false)
		c := newSyncClient(t, w.rg, w.key, lsJoin(pf, "labels=y"), 2)
		c.pass(nil)
		saved := *c.w
		w.label(t, k2, "y", true)
		if _, err := w.pool.Exec(context.Background(), `DELETE FROM issues WHERE id = $1`, k2); err != nil {
			t.Fatalf("delete %s: %v", k2, err)
		}
		bound, ok := c.newest()
		if !ok || bound.After(saved.Add(-syncWindow)) {
			t.Fatalf("the next T %v is after W − window %v; the case is not the one meant", bound, saved.Add(-syncWindow))
		}
		if got := c.pass(nil); len(got) != 0 {
			t.Errorf("the pass %v, want an empty one", got)
		}
		if !c.w.Equal(saved) {
			t.Errorf("W moved from %v to %v", saved, c.w)
		}
		c.reconcile(nil)
		if _, ok := c.copy[k2]; ok {
			t.Errorf("the reconciliation kept the deleted %s", k2)
		}
		if _, ok := c.copy[k1]; !ok {
			t.Errorf("the reconciliation lost %s", k1)
		}
	})

	t.Run("r set emptied", func(t *testing.T) {
		p, pf, pp := w.project(t, "scer")
		m1 := w.seed(t, p, pp+"-1", w.now.Add(-time.Minute), w.now.Add(-time.Hour))
		w.label(t, m1, "z", false)
		c := newSyncClient(t, w.rg, w.key, lsJoin(pf, "labels=z"), 2)
		c.pass(nil)
		saved := *c.w
		w.label(t, m1, "z", true)
		if got := c.reconcile(nil); len(got) != 0 || len(c.copy) != 0 {
			t.Errorf("the reconciliation of the emptied set: %v (copy %v), want none", got, c.copy)
		}
		if c.w == nil || !c.w.Equal(saved) {
			t.Errorf("W after the empty reconciliation: %v, want %v", c.w, saved)
		}

		empty := newSyncClient(t, w.rg, w.key, lsJoin(pf, "labels=never-used"), 2)
		if got := empty.reconcile(nil); len(got) != 0 || empty.w != nil {
			t.Errorf("a set empty from the start: %v, W %v; want no rows and no W", got, empty.w)
		}

		m2 := w.seed(t, p, pp+"-2", w.now, w.now)
		w.label(t, m2, "z", false)
		if got := c.pass(nil); !slices.Contains(got, m2) {
			t.Errorf("the set filled again: the pass %v does not bring %s", got, m2)
		}
	})
}

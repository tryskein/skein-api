package main

// public_sync_measure_test.go — the measurement of a synchronisation pass of
// listIssues and of the issue count, over the authenticated HTTP path of the
// public API (key, request accounting, project resolution, parameter
// parsing), against the database of a seeded measurement stand.
//
// It is a measurement harness, not an assertion: it runs only with
// SKEIN_MEASURE_PUBLIC_SYNC=1 and TEST_DATABASE_URL, never as part of
// `go test ./...`. It lives in package main for the product stores of
// classDeps.
//
// Switches (test only; the service reads none of them):
//
//	SKEIN_MEASURE_PUBLIC_SYNC=1    run at all
//	SKEIN_MEASURE_PREPARE_ONLY=1   prepare the database and check the horizon,
//	                               then stop (no series)
//	SKEIN_MEASURE_KEY_FILE=<path>  where the raw key of the measuring user is
//	                               kept (mode 0600); required
//	SKEIN_MEASURE_SNAPSHOT=<text>  the version of the stand's snapshot (the
//	                               sha256 of its dump), printed in the report;
//	                               required unless preparing only
//
// Preparation is idempotent: a database already prepared keeps its user,
// its memberships and its slice. Without the key file the previous keys of
// the measuring user are revoked and a new one is written to the file.
//
// The report is lines beginning with MEASURE_. Data lines are printed only
// when every series was executed and accepted.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"skein-api/internal/agenda"
	"skein-api/internal/apikeys"
	"skein-api/internal/auth"
	"skein-api/internal/authz"
	"skein-api/internal/dependencies"
	"skein-api/internal/idempotency"
	"skein-api/internal/imports"
	"skein-api/internal/issues"
	"skein-api/internal/publicapi"
	"skein-api/internal/spaces"
)

const (
	measureSyncEnv     = "SKEIN_MEASURE_PUBLIC_SYNC"
	measurePrepareEnv  = "SKEIN_MEASURE_PREPARE_ONLY"
	measureKeyFileEnv  = "SKEIN_MEASURE_KEY_FILE"
	measureSnapshotEnv = "SKEIN_MEASURE_SNAPSHOT"

	// measureUsername is the measuring user: internal, not an admin.
	measureUsername = "syncmeasure"
	// measureProjects is the size of the measuring user's horizon.
	measureProjects = 20
	// measureSliceTotal issues of the horizon get an updatedAt inside the
	// slice; at least measureSliceLargest of them in the largest project.
	measureSliceTotal   = 5000
	measureSliceLargest = 2000
	// measureAgendaAssigned open issues of the horizon outside the slice are
	// assigned to the measuring user, so the agenda has a ready section.
	measureAgendaAssigned = 20

	measureWarmup = 10
	measureRuns   = 200
	// measurePage is the page of a pass.
	measurePage = 100
	// measureRetries is how often an invalid series is repeated.
	measureRetries = 3
	// measureRequestsPerMinute is above every counted request of the run:
	// warm-up, series, repeats and the checking walks.
	measureRequestsPerMinute = 1_000_000
	// measureBcryptCost is the cost of SKEIN_BCRYPT_COST's default.
	measureBcryptCost = 12
)

// The slice: its issues get updatedAt sliceStart + k seconds, k = 1..5000;
// passEnd is the bound T of the pass, after the interval. The moments are
// fixed, so a prepared database is recognised and every run measures the
// same rows; they lie after every moment of the corpus, so no issue outside
// the slice falls into the window.
var (
	sliceStart = time.Date(2030, time.January, 1, 0, 0, 0, 0, time.UTC)
	passEnd    = sliceStart.Add(2 * time.Hour)
)

// TestMeasurePublicSync measures SC-007 (the pages of a pass) and SC-008
// (the count) on a seeded stand.
func TestMeasurePublicSync(t *testing.T) {
	if os.Getenv(measureSyncEnv) != "1" {
		t.Skipf("measurement harness: set %s=1 to run", measureSyncEnv)
	}
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}
	keyFile := os.Getenv(measureKeyFileEnv)
	if keyFile == "" {
		t.Fatalf("%s must name the key file", measureKeyFileEnv)
	}
	prepareOnly := os.Getenv(measurePrepareEnv) == "1"
	snapshot := os.Getenv(measureSnapshotEnv)
	if !prepareOnly && snapshot == "" {
		t.Fatalf("%s must carry the version of the stand's snapshot", measureSnapshotEnv)
	}
	ctx := context.Background()

	tracer := &recordingTracer{}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse TEST_DATABASE_URL: %v", err)
	}
	cfg.ConnConfig.Tracer = tracer
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("open the pool: %v", err)
	}
	defer pool.Close()

	m := prepareMeasurement(t, ctx, pool, keyFile)
	if prepareOnly {
		t.Log("prepared; no series (" + measurePrepareEnv + "=1)")
		return
	}

	// The router of the product (the count among its routes), behind the product chain.
	deps := classDeps(pool)
	deps.Pool = pool
	deps.DefaultVisibility = spaces.VisibilityMembers
	deps.Outcomes = idempotency.Hooks{}
	doc, err := publicapi.NewOpenAPIDocument("")
	if err != nil {
		t.Fatalf("NewOpenAPIDocument: %v", err)
	}
	deps.Doc = doc
	deps.Agenda = measureAgendaSources(agenda.NewDeps(pool, deps.Issues, deps.Dependencies))
	chain := publicapi.NewProductChain(pool, measureBcryptCost, measureRequestsPerMinute, measureRequestsPerMinute, nil)
	router := publicapi.NewRouter(publicapi.RouterOptions{
		OperationTimeout: 30 * time.Second, Chain: chain,
		Versions:        publicapi.IssueVersions{Pool: pool, Issues: deps.Issues},
		Idempotency:     idempotency.NewMiddleware(pool, 30*time.Second),
		ImportReadLimit: imports.MultipartReadLimit, ReadTimeout: publicapi.ReadTimeout,
	}, publicapi.ProductRoutes(deps))
	srv := httptest.NewServer(router)
	defer srv.Close()
	// One keep-alive connection, no concurrent load.
	client := &http.Client{Transport: &http.Transport{MaxConnsPerHost: 1, MaxIdleConnsPerHost: 1}}
	h := &measureClient{t: t, base: srv.URL, key: m.key, client: client}

	window := lsWindow()
	largest := "project=" + m.projects[0].String()
	b1 := []struct{ name, filter string }{
		{"b1_project", largest},
		{"b1_all", ""},
	}
	var lines []string
	var plans []string
	for _, b := range b1 {
		first, cont := m.expectedPages(t, ctx, pool, b.filter != "")
		q1 := measureJoin(b.filter, window, fmt.Sprintf("limit=%d", measurePage))
		// The cursor of the first page, read once on the snapshot.
		_, cursor := h.page(q1)
		q2 := measureJoin(q1, "cursor="+url.QueryEscape(cursor))
		for _, s := range []struct {
			name  string
			query string
			want  []measureRow
		}{{b.name + "_first", q1, first}, {b.name + "_continued", q2, cont}} {
			want := s.want
			durations := h.series(s.name, "/api/v1/issues?"+s.query, func(body []byte) error { return pageIs(body, want) })
			lines = append(lines, seriesLine(s.name, durations))
			plans = append(plans, h.plan(t, ctx, pool, tracer, s.name, "/api/v1/issues?"+s.query)...)
		}
	}
	for _, c := range []struct{ name, filter string }{{"b5_all", ""}, {"b5_project", largest}} {
		want := h.walk(c.filter)
		durations := h.series(c.name, "/api/v1/issues/count?"+c.filter, func(body []byte) error { return countIs(body, want) })
		lines = append(lines, seriesLine(c.name, durations)+fmt.Sprintf(" count=%d", want))
		plans = append(plans, h.plan(t, ctx, pool, tracer, c.name, "/api/v1/issues/count?"+c.filter)...)
	}

	// The plans of every agenda section and of the hydration of its rows:
	// information only.
	agendaPlan, ready := h.agendaPlan(t, ctx, pool, tracer)
	if ready == 0 {
		t.Fatalf("the agenda's readyForMe is empty; the preparation did not give it rows")
	}

	// Every series was executed and accepted: the data.
	fmt.Printf("MEASURE_SNAPSHOT sha256=%s\n", snapshot)
	fmt.Printf("MEASURE_KEY id=%s\n", m.keyID)
	fmt.Printf("MEASURE_HORIZON projects=%d issues=%d\n", len(m.projects), m.horizonIssues)
	fmt.Printf("MEASURE_SLICE in_horizon=%d largest_project=%d start=%s end=%s\n",
		m.sliceAll, m.sliceLargest, sliceStart.Format(time.RFC3339), passEnd.Format(time.RFC3339))
	for _, l := range lines {
		fmt.Println(l)
	}
	fmt.Printf("MEASURE_AGENDA ready_rows=%d\n", ready)
	for _, p := range plans {
		fmt.Println(p)
	}
	for _, p := range agendaPlan {
		fmt.Println(p)
	}
}

// measurement is the prepared state: the user, the key, the horizon.
type measurement struct {
	user          uuid.UUID
	key           string
	keyID         uuid.UUID
	projects      []uuid.UUID // the largest first
	horizonIssues int
	sliceAll      int
	sliceLargest  int
}

// prepareMeasurement prepares the database once (idempotent) and checks the
// horizon by the actual access relation.
func prepareMeasurement(t *testing.T, ctx context.Context, pool *pgxpool.Pool, keyFile string) *measurement {
	t.Helper()
	m := &measurement{}
	// The projects: the largest by its number of issues, then the next 19,
	// ties by id. The choice depends only on the corpus.
	rows, err := pool.Query(ctx, `
SELECT p.id
  FROM projects p
  LEFT JOIN issues i ON i.project_id = p.id
 GROUP BY p.id
 ORDER BY count(i.id) DESC, p.id
 LIMIT $1`, measureProjects)
	if err != nil {
		t.Fatalf("choose the projects: %v", err)
	}
	m.projects, err = pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil || len(m.projects) != measureProjects {
		t.Fatalf("choose the projects: %d of %d (%v)", len(m.projects), measureProjects, err)
	}

	err = pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT id FROM users WHERE username = $1`, measureUsername).Scan(&m.user); errors.Is(err, pgx.ErrNoRows) {
			m.user = uuid.New()
			if _, err := tx.Exec(ctx, `
INSERT INTO users (id, email, username, name, role, password_hash, created_at, metadata)
VALUES ($1, $2, $3, $3, 'user', 'no-password-measurement-user', now(), '{}'::jsonb)`,
				m.user, measureUsername+"@measure.invalid", measureUsername); err != nil {
				return fmt.Errorf("create the measuring user: %w", err)
			}
		} else if err != nil {
			return fmt.Errorf("find the measuring user: %w", err)
		}
		// The spaces of the projects, then the projects, as member.
		if _, err := tx.Exec(ctx, `
INSERT INTO space_members (space_id, user_id, role)
SELECT DISTINCT p.space_id, $2::uuid, 'member' FROM projects p WHERE p.id = ANY($1)
ON CONFLICT DO NOTHING`, m.projects, m.user); err != nil {
			return fmt.Errorf("space membership: %w", err)
		}
		if _, err := tx.Exec(ctx, `
INSERT INTO project_members (project_id, user_id, role, added_by)
SELECT p.id, $2::uuid, 'member', s.owner_id
  FROM projects p JOIN spaces s ON s.id = p.space_id
 WHERE p.id = ANY($1)
ON CONFLICT DO NOTHING`, m.projects, m.user); err != nil {
			return fmt.Errorf("project membership: %w", err)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("prepare the user: %v", err)
	}

	// The horizon by the access relation: exactly the 20 projects.
	rows, err = pool.Query(ctx, `SELECT project_id FROM skein_project_access_set($1) ORDER BY project_id`, m.user)
	if err != nil {
		t.Fatalf("read the horizon: %v", err)
	}
	visible, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		t.Fatalf("read the horizon: %v", err)
	}
	want := slices.Clone(m.projects)
	slices.SortFunc(want, func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) })
	if !slices.Equal(visible, want) {
		t.Fatalf("the measuring user sees %d projects, want exactly the %d chosen: %v", len(visible), len(want), visible)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM issues WHERE project_id = ANY($1)`, m.projects).Scan(&m.horizonIssues); err != nil {
		t.Fatalf("count the horizon: %v", err)
	}

	prepareSlice(t, ctx, pool, m)
	prepareAgenda(t, ctx, pool, m)
	m.key, m.keyID = measureKey(t, ctx, pool, m.user, keyFile)
	fmt.Printf("MEASURE_PREPARED user=%s projects=%d horizon_issues=%d slice=%d slice_largest=%d key_id=%s\n",
		m.user, len(m.projects), m.horizonIssues, m.sliceAll, m.sliceLargest, m.keyID)
	return m
}

// prepareSlice gives measureSliceTotal issues of the horizon an updatedAt
// inside the slice — measureSliceLargest of the largest project, the rest
// spread over the other 19 — unless the database already has the slice.
func prepareSlice(t *testing.T, ctx context.Context, pool *pgxpool.Pool, m *measurement) {
	t.Helper()
	count := func() {
		if err := pool.QueryRow(ctx, `
SELECT count(*), count(*) FILTER (WHERE project_id = $4)
  FROM issues
 WHERE project_id = ANY($1) AND updated_at >= $2 AND updated_at < $3`,
			m.projects, sliceStart, passEnd, m.projects[0]).Scan(&m.sliceAll, &m.sliceLargest); err != nil {
			t.Fatalf("count the slice: %v", err)
		}
	}
	count()
	if m.sliceAll == 0 {
		tag, err := pool.Exec(ctx, `
WITH big AS (
    SELECT id FROM issues WHERE project_id = $1 ORDER BY id LIMIT $4
), rest AS (
    SELECT id FROM (
        SELECT id, project_id, row_number() OVER (PARTITION BY project_id ORDER BY id) AS rn
          FROM issues WHERE project_id = ANY($2)
    ) x ORDER BY rn, project_id, id LIMIT $5
), sl AS (
    SELECT id, row_number() OVER (ORDER BY id) AS k FROM (SELECT id FROM big UNION ALL SELECT id FROM rest) u
)
UPDATE issues i SET updated_at = $3::timestamptz + sl.k * interval '1 second'
  FROM sl WHERE i.id = sl.id`,
			m.projects[0], m.projects[1:], sliceStart, measureSliceLargest, measureSliceTotal-measureSliceLargest)
		if err != nil {
			t.Fatalf("lay the slice: %v", err)
		}
		if tag.RowsAffected() != measureSliceTotal {
			t.Fatalf("the slice took %d issues, want %d: the corpus is too small", tag.RowsAffected(), measureSliceTotal)
		}
		count()
	}
	if m.sliceAll != measureSliceTotal || m.sliceLargest < measureSliceLargest {
		t.Fatalf("the slice in the horizon has %d issues (%d in the largest project), want %d (at least %d)",
			m.sliceAll, m.sliceLargest, measureSliceTotal, measureSliceLargest)
	}
}

// prepareAgenda assigns measureAgendaAssigned open issues of the horizon
// outside the slice, with no blocks or waits-for edge, to the measuring
// user, keeping their updatedAt, unless they are assigned already.
func prepareAgenda(t *testing.T, ctx context.Context, pool *pgxpool.Pool, m *measurement) {
	t.Helper()
	var assigned int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM issues WHERE assignee_user_id = $1`, m.user).Scan(&assigned); err != nil {
		t.Fatalf("count the assigned issues: %v", err)
	}
	if assigned >= measureAgendaAssigned {
		return
	}
	// One statement: the assignment and the old updatedAt in the same
	// write, so neither the slice nor the bounds of a pass move.
	if _, err := pool.Exec(ctx, `
UPDATE issues i SET assignee = $2, updated_at = i.updated_at
 WHERE i.id IN (
     SELECT c.id FROM issues c
      WHERE c.project_id = ANY($1) AND c.status = 'open' AND c.assignee IS NULL
        AND NOT (c.updated_at >= $3 AND c.updated_at < $4)
        AND NOT EXISTS (SELECT 1 FROM dependencies d WHERE d.from_id = c.id AND d.type IN ('blocks', 'waits-for'))
      ORDER BY c.id
      LIMIT $5)`, m.projects, measureUsername, sliceStart, passEnd, measureAgendaAssigned-assigned); err != nil {
		t.Fatalf("assign the agenda's issues: %v", err)
	}
}

// measureKey reads the raw key from keyFile, or — without the file —
// revokes the measuring user's keys and writes a new read key of scope all
// there (mode 0600). The raw key is never printed.
func measureKey(t *testing.T, ctx context.Context, pool *pgxpool.Pool, user uuid.UUID, keyFile string) (string, uuid.UUID) {
	t.Helper()
	if raw, err := os.ReadFile(keyFile); err == nil {
		key := strings.TrimSpace(string(raw))
		var id uuid.UUID
		if err := pool.QueryRow(ctx, `
SELECT id FROM api_keys WHERE user_id = $1 AND prefix = $2 AND revoked_at IS NULL`, user, auth.ExtractPrefix(key)).Scan(&id); err != nil {
			t.Fatalf("the key of %s is not a live key of the measuring user: %v", keyFile, err)
		}
		return key, id
	} else if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("read the key file: %v", err)
	}
	store := apikeys.New(pool)
	if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		_, err := store.RevokeAllForUser(ctx, tx, user)
		return err
	}); err != nil {
		t.Fatalf("revoke the previous keys: %v", err)
	}
	plain, prefix, hash, err := auth.GenerateAPIKey(measureBcryptCost)
	if err != nil {
		t.Fatalf("GenerateAPIKey: %v", err)
	}
	c, err := store.Create(ctx, apikeys.NewKey{
		UserID: user, Label: "sync measurement", Prefix: prefix, Hash: hash,
		Grant: apikeys.Grant{Level: apikeys.LevelRead, Scope: apikeys.Scope{Mode: apikeys.ScopeAll}},
	}, apikeys.TTLPolicy{Default: 30 * 24 * time.Hour, Max: 365 * 24 * time.Hour})
	if err != nil {
		t.Fatalf("create the key: %v", err)
	}
	if err := os.WriteFile(keyFile, []byte(plain+"\n"), 0o600); err != nil {
		t.Fatalf("write the key file: %v", err)
	}
	return plain, c.ID
}

// measureRow is a row the series expects: its id and its stored updatedAt.
type measureRow struct {
	ID        string
	UpdatedAt time.Time
}

// expectedPages are the rows of the first and the continued page of a
// pass, read from the database before the series: the slice in the
// horizon ordered by (updatedAt, id), the largest project only when
// project is set.
func (m *measurement) expectedPages(t *testing.T, ctx context.Context, pool *pgxpool.Pool, project bool) ([]measureRow, []measureRow) {
	t.Helper()
	only := m.projects
	if project {
		only = m.projects[:1]
	}
	r, err := pool.Query(ctx, `
SELECT id, updated_at FROM issues
 WHERE project_id = ANY($1) AND updated_at >= $2 AND updated_at < $3
 ORDER BY updated_at, id
 LIMIT $4`, only, sliceStart, passEnd, 2*measurePage)
	if err != nil {
		t.Fatalf("expected pages: %v", err)
	}
	rows, err := pgx.CollectRows(r, pgx.RowToStructByPos[measureRow])
	if err != nil || len(rows) != 2*measurePage {
		t.Fatalf("expected pages: %d rows, want %d (%v); the series would be invalid", len(rows), 2*measurePage, err)
	}
	return rows[:measurePage], rows[measurePage:]
}

// lsWindow is the window of the measured pass.
func lsWindow() string {
	return "sortBy=updated&order=asc&updatedSince=" + url.QueryEscape(sliceStart.Format(time.RFC3339Nano)) +
		"&updatedBefore=" + url.QueryEscape(passEnd.Format(time.RFC3339Nano))
}

func measureJoin(parts ...string) string {
	var out []string
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, "&")
}

// measureClient sends the requests of the measurement.
type measureClient struct {
	t      *testing.T
	base   string
	key    string
	client *http.Client
}

// get sends one GET and reads the whole body; d is from sending the request
// to the end of the body.
func (h *measureClient) get(path string) (int, []byte, time.Duration) {
	h.t.Helper()
	req, err := http.NewRequest(http.MethodGet, h.base+path, nil)
	if err != nil {
		h.t.Fatalf("request %s: %v", path, err)
	}
	req.Header.Set("X-Skein-Api-Key", h.key)
	start := time.Now()
	resp, err := h.client.Do(req)
	if err != nil {
		h.t.Fatalf("GET %s: %v", path, err)
	}
	body, err := io.ReadAll(resp.Body)
	d := time.Since(start)
	resp.Body.Close()
	if err != nil {
		h.t.Fatalf("read %s: %v", path, err)
	}
	return resp.StatusCode, body, d
}

type measureList struct {
	Items []struct {
		ID        string    `json:"id"`
		UpdatedAt time.Time `json:"updatedAt"`
	} `json:"items"`
	NextCursor *string `json:"nextCursor"`
	HasMore    bool    `json:"hasMore"`
}

// page reads one page of listIssues; it fails the test on anything but 200.
func (h *measureClient) page(query string) ([]string, string) {
	h.t.Helper()
	status, body, _ := h.get("/api/v1/issues?" + query)
	if status != http.StatusOK {
		h.t.Fatalf("list %s: %d %.400s", query, status, body)
	}
	var l measureList
	if err := json.Unmarshal(body, &l); err != nil {
		h.t.Fatalf("list body: %v", err)
	}
	ids := make([]string, len(l.Items))
	for i, it := range l.Items {
		ids[i] = it.ID
	}
	next := ""
	if l.NextCursor != nil {
		next = *l.NextCursor
	}
	return ids, next
}

// pageIs is nil when body is a page of exactly the rows of want, in order:
// each id with the updatedAt stored for it, inside the pass's interval
// [sliceStart, passEnd).
func pageIs(body []byte, want []measureRow) error {
	var l measureList
	if err := json.Unmarshal(body, &l); err != nil {
		return fmt.Errorf("list body: %w", err)
	}
	if len(l.Items) != len(want) {
		return fmt.Errorf("the page has %d rows, want %d", len(l.Items), len(want))
	}
	for i, it := range l.Items {
		if it.ID != want[i].ID {
			return fmt.Errorf("row %d is %s, want %s", i, it.ID, want[i].ID)
		}
		if !it.UpdatedAt.Equal(want[i].UpdatedAt) {
			return fmt.Errorf("row %d (%s) has updatedAt %s, stored %s", i, it.ID,
				it.UpdatedAt.Format(time.RFC3339Nano), want[i].UpdatedAt.Format(time.RFC3339Nano))
		}
		if it.UpdatedAt.Before(sliceStart) || !it.UpdatedAt.Before(passEnd) {
			return fmt.Errorf("row %d (%s) has updatedAt %s outside [%s, %s)", i, it.ID,
				it.UpdatedAt.Format(time.RFC3339Nano), sliceStart.Format(time.RFC3339), passEnd.Format(time.RFC3339))
		}
	}
	return nil
}

// countIs is nil when body is a count of want.
func countIs(body []byte, want int) error {
	var c struct {
		Count *int `json:"count"`
	}
	if err := json.Unmarshal(body, &c); err != nil {
		return fmt.Errorf("count body: %w", err)
	}
	if c.Count == nil || *c.Count != want {
		return fmt.Errorf("count %v, want %d", c.Count, want)
	}
	return nil
}

// walk is the number of issues of a full walk of listIssues with filter:
// the reference of a count, independent of the count's own query builder.
func (h *measureClient) walk(filter string) int {
	h.t.Helper()
	n, cursor := 0, ""
	for page := 0; ; page++ {
		q := measureJoin(filter, fmt.Sprintf("limit=%d", measurePage))
		if cursor != "" {
			q = measureJoin(q, "cursor="+url.QueryEscape(cursor))
		}
		ids, next := h.page(q)
		n += len(ids)
		if next == "" {
			return n
		}
		cursor = next
		if page > 100000 {
			h.t.Fatalf("the walk of %q does not end", filter)
		}
	}
}

// series runs measureWarmup and then measureRuns sequential executions of
// path. Every response — warm-up included — must be 200 and pass valid;
// one that does not makes the series invalid, and it is repeated. It
// returns the durations of the measured executions; parsing a response is
// not part of its duration.
func (h *measureClient) series(name, path string, valid func([]byte) error) []time.Duration {
	h.t.Helper()
	for attempt := 1; attempt <= measureRetries; attempt++ {
		durations := make([]time.Duration, 0, measureRuns)
		var bad error
		for i := 0; i < measureWarmup+measureRuns; i++ {
			status, body, d := h.get(path)
			if status != http.StatusOK {
				bad = fmt.Errorf("execution %d: status %d %.200s", i, status, body)
				break
			}
			if err := valid(body); err != nil {
				bad = fmt.Errorf("execution %d: %w", i, err)
				break
			}
			if i >= measureWarmup {
				durations = append(durations, d)
			}
		}
		if bad == nil {
			return durations
		}
		h.t.Logf("series %s attempt %d invalid: %v", name, attempt, bad)
	}
	h.t.Fatalf("series %s stayed invalid after %d attempts", name, measureRetries)
	return nil
}

// seriesLine is the report line of one series: p50 and p95 by the nearest
// rank.
func seriesLine(name string, durations []time.Duration) string {
	s := slices.Clone(durations)
	slices.Sort(s)
	rank := func(p float64) time.Duration { return s[int(math.Ceil(p*float64(len(s))))-1] }
	ms := func(d time.Duration) string { return fmt.Sprintf("%.2f", float64(d)/float64(time.Millisecond)) }
	return fmt.Sprintf("MEASURE_SERIES name=%s runs=%d p50_ms=%s p95_ms=%s max_ms=%s",
		name, len(s), ms(rank(0.50)), ms(rank(0.95)), ms(s[len(s)-1]))
}

// plan runs path once with the tracer recording, then EXPLAIN (ANALYZE,
// BUFFERS) of every reading statement over issues it executed, with its
// arguments. The lines are prefixed with the series' name.
func (h *measureClient) plan(t *testing.T, ctx context.Context, pool *pgxpool.Pool, tr *recordingTracer, name, path string) []string {
	t.Helper()
	tr.start()
	status, body, _ := h.get(path)
	queries := tr.stop()
	if status != http.StatusOK {
		t.Fatalf("traced %s: %d %.400s", path, status, body)
	}
	return explainAll(t, ctx, pool, name, queries, func(sql string) bool { return strings.Contains(sql, "FROM issues i") })
}

// measureSection is the context key of the agenda section a statement
// belongs to; the tracer records its value.
type measureSection struct{}

// measureAgendaGroups are the groups of statements of one agenda read: the
// sources of agenda.Compute, by the section label measureAgendaSources
// gives them, and the hydration of the rows given out.
var measureAgendaGroups = []string{
	"candidates",
	agenda.InProgress.String(),
	agenda.Ready.String(),
	agenda.Blocked.String(),
	agenda.Activity.String(),
	"hydration",
}

// measureAgendaSources runs the product's agenda sources with their
// statements labelled by section.
func measureAgendaSources(d agenda.Deps) agenda.Deps {
	d.Projects = measureCandidates{d.Projects}
	d.Assigned = measureAssigned{d.Assigned}
	d.Ready = measureReady{d.Ready}
	d.Events = measureEvents{d.Events}
	return d
}

func measureLabel(ctx context.Context, section string) context.Context {
	return context.WithValue(ctx, measureSection{}, section)
}

type measureCandidates struct{ agenda.Candidates }

func (m measureCandidates) CandidateProjects(ctx context.Context, horizon authz.Scope, assignee string) ([]uuid.UUID, error) {
	return m.Candidates.CandidateProjects(measureLabel(ctx, "candidates"), horizon, assignee)
}

type measureAssigned struct{ agenda.AssignedLister }

func (m measureAssigned) ListIssues(ctx context.Context, args issues.ListIssuesArgs) (*issues.ListResult, error) {
	section := agenda.InProgress
	if args.IsBlocked != nil && *args.IsBlocked {
		section = agenda.Blocked
	}
	return m.AssignedLister.ListIssues(measureLabel(ctx, section.String()), args)
}

type measureReady struct{ agenda.ReadyLister }

func (m measureReady) ListReadyRanked(ctx context.Context, projectIDs []uuid.UUID, filters dependencies.ReadyFilters, limit int) ([]dependencies.IssueSummary, error) {
	return m.ReadyLister.ListReadyRanked(measureLabel(ctx, agenda.Ready.String()), projectIDs, filters, limit)
}

type measureEvents struct{ agenda.EventReader }

func (m measureEvents) RecentEventsForUser(ctx context.Context, userID uuid.UUID, scope authz.Scope, projectID *uuid.UUID, limit int) ([]issues.UserEventDTO, error) {
	return m.EventReader.RecentEventsForUser(measureLabel(ctx, agenda.Activity.String()), userID, scope, projectID, limit)
}

// agendaPlan reads the agenda once with the tracer recording and explains
// the reading statements of every group of measureAgendaGroups: each
// section's source and the hydration of its rows (SummariesForIDsVisible).
// A group without a statement fails the test. It returns the plan lines and
// the number of ready rows.
func (h *measureClient) agendaPlan(t *testing.T, ctx context.Context, pool *pgxpool.Pool, tr *recordingTracer) ([]string, int) {
	t.Helper()
	tr.start()
	status, body, _ := h.get("/api/v1/me/agenda")
	queries := tr.stop()
	if status != http.StatusOK {
		t.Fatalf("agenda: %d %.400s", status, body)
	}
	var a struct {
		ReadyForMe []json.RawMessage `json:"readyForMe"`
	}
	if err := json.Unmarshal(body, &a); err != nil {
		t.Fatalf("agenda body: %v", err)
	}
	groups := map[string][]tracedQuery{}
	for _, q := range queries {
		switch {
		case q.section != "":
			groups[q.section] = append(groups[q.section], q)
		case strings.Contains(q.sql, "FROM issues i") && strings.Contains(q.sql, "WHERE i.id = ANY("):
			groups["hydration"] = append(groups["hydration"], q)
		}
	}
	var lines []string
	for _, g := range measureAgendaGroups {
		plan := explainAll(t, ctx, pool, "agenda_"+strings.ReplaceAll(g, " ", "_"), groups[g], func(string) bool { return true })
		if len(plan) == 0 {
			t.Fatalf("the agenda executed no reading statement of the group %q", g)
		}
		lines = append(lines, plan...)
	}
	return lines, len(a.ReadyForMe)
}

// explainAll explains the reading statements of queries that keep selects.
func explainAll(t *testing.T, ctx context.Context, pool *pgxpool.Pool, name string, queries []tracedQuery, keep func(string) bool) []string {
	t.Helper()
	var out []string
	n := 0
	for _, q := range queries {
		head := strings.ToUpper(strings.TrimSpace(q.sql))
		if !(strings.HasPrefix(head, "SELECT") || strings.HasPrefix(head, "WITH")) || !keep(q.sql) {
			continue
		}
		if strings.Contains(head, "UPDATE ") || strings.Contains(head, "INSERT ") || strings.Contains(head, "DELETE ") {
			continue
		}
		n++
		rows, err := pool.Query(ctx, "EXPLAIN (ANALYZE, BUFFERS) "+q.sql, q.args...)
		if err != nil {
			t.Fatalf("explain %s #%d: %v", name, n, err)
		}
		plan, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatalf("explain %s #%d: %v", name, n, err)
		}
		out = append(out, fmt.Sprintf("MEASURE_PLAN name=%s statement=%d sql=%q", name, n, oneLine(q.sql)))
		for _, l := range plan {
			out = append(out, fmt.Sprintf("MEASURE_PLAN name=%s statement=%d | %s", name, n, l))
		}
	}
	return out
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

// tracedQuery is one statement the pool executed while recording.
type tracedQuery struct {
	sql  string
	args []any
	// section is the agenda section of the statement (measureSection), ""
	// outside one.
	section string
}

// recordingTracer records the statements of the pool between start and
// stop; the requests of the measurement are sequential, so what it records
// belongs to the one request in flight.
type recordingTracer struct {
	on      atomic.Bool
	mu      sync.Mutex
	queries []tracedQuery
}

func (r *recordingTracer) start() {
	r.mu.Lock()
	r.queries = nil
	r.mu.Unlock()
	r.on.Store(true)
}

func (r *recordingTracer) stop() []tracedQuery {
	r.on.Store(false)
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.queries
}

func (r *recordingTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if r.on.Load() {
		r.mu.Lock()
		section, _ := ctx.Value(measureSection{}).(string)
		r.queries = append(r.queries, tracedQuery{sql: data.SQL, args: slices.Clone(data.Args), section: section})
		r.mu.Unlock()
	}
	return ctx
}

func (r *recordingTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

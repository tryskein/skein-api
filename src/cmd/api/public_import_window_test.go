package main

// public_import_window_test.go — row 104 (INV-19, OST-3-5): the window ω of
// an import call on the public API, on the production build — config.Load
// with SKEIN_PUBLIC_API_WRITE_TIMEOUT of 7s (below W), publicAPIServer over
// it, its handler — and on controlled time only. The import service of the
// product runs with the test's clock (omegaClock): every timer it asks for
// is recorded with the absolute moment it fires at, and fires only when the
// test moves the clock there. The window of a call is one such timer, so its
// moment is read off the clock instead of awaited.
//
// Two holds keep a call where a case needs it, without a production seam:
// the checks before acceptance wait for a lock on the table of the import
// records (the read of the record of the pair runs after the window opens
// and before the acceptance); the accepted executor waits for a lock on the
// parent issue of the manifest, as the MCP import tests hold it.
//
// t0 is the clock's reading when the body of the call ends. Each case is a
// separate import.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"skein-api/internal/apikeys"
	"skein-api/internal/auth"
	"skein-api/internal/config"
	"skein-api/internal/imports"
	"skein-api/internal/publicapi"
	"skein-api/internal/testsupport"
)

// windowWriteTimeout is the operation timeout of the row: below W, so
// ω = min(W, timeout) = this value.
const windowWriteTimeout = 7 * time.Second

// omegaClock is a clock the test moves. Now and Elapsed read the moment the
// test set; a timer fires when the clock is moved to or past its moment.
type omegaClock struct {
	mu      sync.Mutex
	origin  time.Time
	now     time.Time
	pending []*omegaTimer
	created chan *omegaTimer
}

// omegaTimer is a timer of omegaClock: the duration asked for and the
// absolute moment it fires at.
type omegaTimer struct {
	d    time.Duration
	at   time.Time
	c    chan time.Time
	mu   sync.Mutex
	done bool
}

func newOmegaClock() *omegaClock {
	now := time.Now().UTC()
	return &omegaClock{origin: now, now: now, created: make(chan *omegaTimer, 64)}
}

func (c *omegaClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *omegaClock) Elapsed() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now.Sub(c.origin)
}

func (c *omegaClock) NewTimer(d time.Duration) imports.Timer {
	c.mu.Lock()
	t := &omegaTimer{d: d, at: c.now.Add(d), c: make(chan time.Time, 1)}
	if d <= 0 {
		t.fire(c.now)
	} else {
		c.pending = append(c.pending, t)
	}
	c.mu.Unlock()
	c.created <- t
	return t
}

// set moves the clock to at and fires every timer due by then.
func (c *omegaClock) set(at time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = at
	kept := c.pending[:0]
	for _, t := range c.pending {
		if !t.at.After(at) {
			t.fire(at)
			continue
		}
		kept = append(kept, t)
	}
	c.pending = kept
}

func (t *omegaTimer) fire(at time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.done {
		t.done = true
		t.c <- at
	}
}

func (t *omegaTimer) C() <-chan time.Time { return t.c }

func (t *omegaTimer) Stop() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	was := !t.done
	t.done = true
	return was
}

// next is the next timer asked of the clock; the test fails if none is
// asked within the safety bound.
func (c *omegaClock) next(t *testing.T, what string) *omegaTimer {
	t.Helper()
	select {
	case tm := <-c.created:
		return tm
	case <-time.After(20 * time.Second):
		t.Fatalf("no timer asked for %s", what)
		return nil
	}
}

// none fails when a timer was asked of the clock since the last read.
func (c *omegaClock) none(t *testing.T, what string) {
	t.Helper()
	select {
	case tm := <-c.created:
		t.Fatalf("%s: a timer of %v was asked (moment %v)", what, tm.d, tm.at)
	default:
	}
}

// windowStand is the production public server with the import service on
// the test's clock, a user with a write key, a project and the parent issue
// of the manifests.
type windowStand struct {
	t       *testing.T
	pool    *pgxpool.Pool
	h       http.Handler
	clock   *omegaClock
	w       *classWorld
	key     string
	project uuid.UUID
	parent  string
	n       int
}

func newWindowStand(t *testing.T) *windowStand {
	t.Helper()
	pool := testsupport.NewTestPool(t)
	stub := newS3Stub(t)
	t.Setenv("DATABASE_URL", os.Getenv(testsupport.TestDatabaseURL))
	t.Setenv("SKEIN_INTERNAL_SECRET", wiringInternalSecret)
	t.Setenv("ENVIRONMENT", "development")
	t.Setenv("SKEIN_AGENT_PUBLIC_URL", "http://skein-window.test")
	t.Setenv("SKEIN_PUBLIC_API_WRITE_TIMEOUT", windowWriteTimeout.String())
	t.Setenv("SKEIN_PUBLIC_API_RATE_LIMIT_PER_MINUTE", "1000")
	for _, kv := range s3StubEnv(stub) {
		k, v, _ := strings.Cut(kv, "=")
		t.Setenv(k, v)
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	if cfg.PublicAPIWriteTimeout != windowWriteTimeout {
		t.Fatalf("the configuration carries a write timeout of %v, want %v", cfg.PublicAPIWriteTimeout, windowWriteTimeout)
	}
	clock := newOmegaClock()
	svc := classImports(t, pool, cfg)
	svc.Intake.Clock = clock
	deps := classDeps(pool)
	deps.Imports = publicImportDeps(cfg, svc)
	srv, err := publicAPIServer(cfg, pool, deps, slog.New(&recordingHandler{}))
	if err != nil || srv == nil {
		t.Fatalf("publicAPIServer: %v %v", srv, err)
	}

	user, _ := testsupport.SeedUser(t, pool, "")
	project, prefix := testsupport.SeedProject(t, pool, user, "impwin")
	parent := testsupport.SeedIssue(t, pool, project, user, prefix+"-1", "Parent of the imports", "open", 2)
	seedImportChildCounter(t, pool, parent)
	t.Cleanup(func() {
		for _, q := range []string{
			`DELETE FROM import_attempts WHERE project_id = $1 OR owner_project_id = $1`,
			`DELETE FROM imports WHERE project_id = $1`,
			`DELETE FROM import_uploads WHERE project_id = $1`,
		} {
			if _, err := pool.Exec(context.Background(), q, project); err != nil {
				t.Errorf("removing the imports of the test project: %v", err)
			}
		}
	})
	w := &classWorld{t: t, pool: pool, h: srv.Handler, owner: user, s3: stub,
		sfx: strings.ReplaceAll(uuid.NewString()[:8], "-", "")}
	return &windowStand{t: t, pool: pool, h: srv.Handler, clock: clock, w: w,
		key: w.key(user, levelKey(apikeys.LevelWrite)), project: project, parent: parent}
}

// manifest is a one-item manifest under the stand's parent.
func (s *windowStand) manifest(importID string) []byte {
	return []byte(fmt.Sprintf(`{"schema":%q,"importId":%q,"project":%q,"root":{"parentId":%q},`+
		`"items":[{"key":"a","type":"task","title":"Windowed %s"}]}`,
		imports.SchemaV1, importID, s.project.String(), s.parent, importID))
}

func (s *windowStand) importID() string {
	s.n++
	return fmt.Sprintf("win-%s-%d", s.w.sfx, s.n)
}

// call is one request in flight: its body is written by the test through a
// pipe, so the test decides when the body ends.
type call struct {
	body *io.PipeWriter
	done chan answer
}

// send starts a request of the stand's key with contentType; the body is
// written by the caller.
func (s *windowStand) send(path, contentType string) *call {
	pr, pw := io.Pipe()
	req := httptest.NewRequest(http.MethodPost, path, pr)
	req.Header.Set("Content-Type", contentType)
	req.Header.Set(auth.HeaderAPIKey, s.key)
	c := &call{body: pw, done: make(chan answer, 1)}
	go func() {
		rec := httptest.NewRecorder()
		s.h.ServeHTTP(rec, req)
		_ = pr.Close()
		c.done <- answer{status: rec.Code, header: rec.Header(), body: rec.Body.Bytes()}
	}()
	return c
}

// write writes part of the body; end closes it.
func (c *call) write(t *testing.T, b []byte) {
	t.Helper()
	if _, err := c.body.Write(b); err != nil {
		t.Fatalf("writing the body: %v", err)
	}
}

func (c *call) end() { _ = c.body.Close() }

// answered fails when the call already answered.
func (c *call) notAnswered(t *testing.T, what string) {
	t.Helper()
	select {
	case a := <-c.done:
		t.Fatalf("%s: the call answered %d %s", what, a.status, a.body)
	default:
	}
}

// answer waits for the answer within the safety bound.
func (c *call) answer(t *testing.T) answer {
	t.Helper()
	select {
	case a := <-c.done:
		return a
	case <-time.After(30 * time.Second):
		t.Fatal("no answer within the safety bound")
		return answer{}
	}
}

// holdChecks makes the checks before acceptance wait: the record of the
// pair is read under a lock this transaction takes first. release ends it.
func (s *windowStand) holdChecks() (release func()) {
	s.t.Helper()
	tx, err := s.pool.Begin(context.Background())
	if err != nil {
		s.t.Fatal(err)
	}
	if _, err := tx.Exec(context.Background(), `LOCK TABLE imports IN ACCESS EXCLUSIVE MODE`); err != nil {
		s.t.Fatal(err)
	}
	var once sync.Once
	release = func() { once.Do(func() { _ = tx.Rollback(context.Background()) }) }
	s.t.Cleanup(release)
	return release
}

// holdExecutor makes the accepted executor wait: it writes under the
// parent issue, which this transaction locks first.
func (s *windowStand) holdExecutor() (release func()) {
	s.t.Helper()
	tx, err := s.pool.Begin(context.Background())
	if err != nil {
		s.t.Fatal(err)
	}
	if _, err := tx.Exec(context.Background(), `SELECT 1 FROM issues WHERE id = $1 FOR UPDATE`, s.parent); err != nil {
		s.t.Fatal(err)
	}
	var once sync.Once
	release = func() { once.Do(func() { _ = tx.Rollback(context.Background()) }) }
	s.t.Cleanup(release)
	return release
}

// until polls cond within the safety bound.
func (s *windowStand) until(what string, cond func() bool) {
	s.t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			s.t.Fatalf("%s did not happen within the safety bound", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (s *windowStand) count(sql string, args ...any) int {
	s.t.Helper()
	var n int
	if err := s.pool.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		s.t.Fatalf("count: %v", err)
	}
	return n
}

// checksWaiting: a session waits for the lock of the table of the records.
func (s *windowStand) checksWaiting() bool {
	return s.count(`SELECT count(*) FROM pg_locks l JOIN pg_class c ON c.oid = l.relation
WHERE NOT l.granted AND c.relname = 'imports'`) > 0
}

// executorWaiting: the import importID is accepted and a session waits for
// a lock (its executor, under the held parent).
func (s *windowStand) executorWaiting(importID string) bool {
	return s.count(`SELECT count(*) FROM imports WHERE project_id = $1 AND import_id = $2 AND state = 'running'`,
		s.project, importID) == 1 && s.count(`SELECT count(*) FROM pg_locks WHERE NOT granted`) > 0
}

// entry is a way to make an import call with a file.
type entry struct {
	name string
	// start sends the call and writes its body but the last part.
	start func(s *windowStand, importID string) (c *call, rest []byte)
}

var windowEntries = []entry{
	{"multipart", func(s *windowStand, importID string) (*call, []byte) {
		ct, body := importMultipart(s.t, `{}`, s.manifest(importID))
		c := s.send("/api/v1/imports", ct)
		// The part params, the head of the part file: the admission is made
		// and the file is being read.
		cut := bytes.Index(body, []byte(`"items"`))
		c.write(s.t, body[:cut])
		return c, body[cut:]
	}},
	{"uploadId", func(s *windowStand, importID string) (*call, []byte) {
		upload := s.w.uploadManifest(s.project, s.manifest(importID))
		body := []byte(`{"uploadId":"` + upload + `"}`)
		c := s.send("/api/v1/imports", "application/json")
		c.write(s.t, body[:5])
		return c, body[5:]
	}},
}

// ended ends the body of c; with heldBody the clock is moved by 10s first,
// while the body is open. It returns t0, the reading when the body ended.
func (s *windowStand) ended(c *call, rest []byte, heldBody bool) time.Time {
	s.t.Helper()
	if heldBody {
		s.clock.set(s.clock.Now().Add(10 * time.Second))
	}
	t0 := s.clock.Now()
	c.write(s.t, rest)
	c.end()
	return t0
}

// window reads the window timer of a call and checks its moment is t0 + ω:
// not t0 + W (ω does not follow the configuration), not before t0 (counted
// from the start of the request).
func (s *windowStand) window(t0 time.Time) *omegaTimer {
	s.t.Helper()
	tm := s.clock.next(s.t, "the window of the call")
	if want := t0.Add(windowWriteTimeout); !tm.at.Equal(want) {
		s.t.Fatalf("the window ends at t0%+v, want t0+%v (W = %v)", tm.at.Sub(t0), windowWriteTimeout, imports.ResponseWindow)
	}
	return tm
}

// running decodes a 202 whole: the header Retry-After and the body.
func running(t *testing.T, a answer, importID string) {
	t.Helper()
	if a.status != http.StatusAccepted {
		t.Fatalf("%d %s, want 202", a.status, a.body)
	}
	var body publicapi.ImportRunning
	dec := json.NewDecoder(bytes.NewReader(a.body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		t.Fatalf("the 202 body %s: %v", a.body, err)
	}
	if body.State != imports.RecordRunning || body.ImportID != importID || body.RetryAfter < 1 {
		t.Fatalf("the 202 body %+v", body)
	}
	if h := a.header.Get("Retry-After"); h != strconv.Itoa(body.RetryAfter) {
		t.Fatalf("Retry-After %q, body retryAfter %d", h, body.RetryAfter)
	}
}

// succeeded checks a 200 with the state succeeded.
func succeeded(t *testing.T, a answer) {
	t.Helper()
	if a.status != http.StatusOK {
		t.Fatalf("%d %s, want 200", a.status, a.body)
	}
	var body struct {
		State string `json:"state"`
	}
	if err := json.Unmarshal(a.body, &body); err != nil || body.State != "succeeded" {
		t.Fatalf("the 200 body %s: %v, want state succeeded", a.body, err)
	}
}

// retry repeats the import importID without a file.
func (s *windowStand) retry(importID string) *call {
	c := s.send("/api/v1/imports/retry", "application/json")
	go func() {
		_, _ = c.body.Write([]byte(`{"project":"` + s.project.String() + `","importId":"` + importID + `"}`))
		c.end()
	}()
	return c
}

// TestPublicImportWindow — row 104. Per entry (multipart, uploadId), with
// the body ended at once and with the body held while the clock moves 10s:
//   - the window is shared by the checks and the wait: the checks hold the
//     call for 4s of the clock; then the call is accepted and its executor
//     held; the window's moment is t0 + 7s, not the acceptance + 7s and not
//     t0 + 20s, and no other window is opened;
//   - before the boundary: after the same 4s, the clock at t0 + 7s − 1ms and
//     the executor released — 200 succeeded;
//   - at the boundary: after the same 4s, the clock at t0 + 7s with the
//     executor held — a whole 202 arrives while it is held; released, a
//     repeat gives 200.
//
// A repeat without a file has no checks before acceptance: its sides
// before and at the boundary count from the end of its body.
// Red when the window's moment is t0 + 20s (ω does not follow the
// configuration; the test fails at once, without waiting for an answer),
// t0 + 11s (ω restarted at acceptance) or before t0 (counted from the start
// of the request); when 202 arrives before the clock moves (the margin is
// subtracted, the window ≤ 0); when «before the boundary» gives 202 (the
// route always answers 202).
func TestPublicImportWindow(t *testing.T) {
	s := newWindowStand(t)
	for _, e := range windowEntries {
		for _, heldBody := range []bool{false, true} {
			name := e.name
			if heldBody {
				name += ", the body held"
			}
			t.Run(name+", the window shared by the checks and the wait", func(t *testing.T) {
				s.t, s.w.t = t, t
				importID := s.importID()
				checks := s.holdChecks()
				exec := s.holdExecutor()
				c, rest := e.start(s, importID)
				t0 := s.ended(c, rest, heldBody)
				s.window(t0)
				s.until("the checks waiting", s.checksWaiting)
				s.clock.set(t0.Add(4 * time.Second))
				checks()
				s.until("the executor of "+importID+" waiting", func() bool { return s.executorWaiting(importID) })
				s.clock.none(t, "after the acceptance")
				c.notAnswered(t, "before the clock reached the window's moment")
				exec()
				succeeded(t, c.answer(t))
			})
			t.Run(name+", before the boundary", func(t *testing.T) {
				s.t, s.w.t = t, t
				importID := s.importID()
				checks := s.holdChecks()
				exec := s.holdExecutor()
				c, rest := e.start(s, importID)
				t0 := s.ended(c, rest, heldBody)
				s.window(t0)
				s.until("the checks waiting", s.checksWaiting)
				s.clock.set(t0.Add(4 * time.Second))
				checks()
				s.until("the executor of "+importID+" waiting", func() bool { return s.executorWaiting(importID) })
				s.clock.set(t0.Add(windowWriteTimeout - time.Millisecond))
				c.notAnswered(t, "1ms before the boundary, the executor held")
				exec()
				succeeded(t, c.answer(t))
			})
			t.Run(name+", at the boundary", func(t *testing.T) {
				s.t, s.w.t = t, t
				importID := s.importID()
				checks := s.holdChecks()
				exec := s.holdExecutor()
				c, rest := e.start(s, importID)
				t0 := s.ended(c, rest, heldBody)
				s.window(t0)
				s.until("the checks waiting", s.checksWaiting)
				s.clock.set(t0.Add(4 * time.Second))
				checks()
				s.until("the executor of "+importID+" waiting", func() bool { return s.executorWaiting(importID) })
				c.notAnswered(t, "before the clock reached the window's moment")
				s.clock.set(t0.Add(windowWriteTimeout))
				running(t, c.answer(t), importID)
				// The executor is still held: the 202 came first.
				if !s.executorWaiting(importID) {
					t.Fatal("the executor is no longer held after the 202")
				}
				exec()
				again := s.retry(importID)
				s.clock.next(t, "the window of the repeat")
				succeeded(t, again.answer(t))
			})
		}
	}

	// A repeat without a file of an import whose executor is held.
	for _, heldBody := range []bool{false, true} {
		name := "repeat"
		if heldBody {
			name += ", the body held"
		}
		for _, atBoundary := range []bool{false, true} {
			side := ", before the boundary"
			if atBoundary {
				side = ", at the boundary"
			}
			t.Run(name+side, func(t *testing.T) {
				s.t, s.w.t = t, t
				importID := s.importID()
				exec := s.holdExecutor()
				first, rest := windowEntries[0].start(s, importID)
				first0 := s.ended(first, rest, false)
				s.window(first0)
				s.until("the executor of "+importID+" waiting", func() bool { return s.executorWaiting(importID) })
				s.clock.set(first0.Add(windowWriteTimeout))
				running(t, first.answer(t), importID)

				c := s.send("/api/v1/imports/retry", "application/json")
				body := []byte(`{"project":"` + s.project.String() + `","importId":"` + importID + `"}`)
				c.write(t, body[:5])
				t0 := s.ended(c, body[5:], heldBody)
				s.window(t0)
				if !atBoundary {
					s.clock.set(t0.Add(windowWriteTimeout - time.Millisecond))
					c.notAnswered(t, "1ms before the boundary, the executor held")
					exec()
					succeeded(t, c.answer(t))
					return
				}
				c.notAnswered(t, "before the clock reached the window's moment")
				s.clock.set(t0.Add(windowWriteTimeout))
				running(t, c.answer(t), importID)
				if !s.executorWaiting(importID) {
					t.Fatal("the executor is no longer held after the 202")
				}
				exec()
				again := s.retry(importID)
				s.clock.next(t, "the window of the repeat")
				succeeded(t, again.answer(t))
			})
		}
	}
}

package main

// public_request_log_test.go — the request id in the log lines of the
// public API, on the product server with the product logger (newLogger at
// level Debug, installed as the default slog logger for the test and the
// previous one restored after it):
//
//   - row 8: a write of the response body that fails after the status —
//     the first execution of an idempotent write (recorder.sendTo), its
//     repeat (replay) and a problem (WriteProblem) — logs a line with the
//     requestId the response header already carries; a client that goes
//     away after the headers has received X-Request-Id; a proposed id in
//     the form of a key, the raw key, its prefix and its stored hash appear
//     in no header, body or log line;
//   - row 12: the executor of an import logs with the request id while the
//     call still waits, and without it once the 202 has ended the response;
//     a failed settle of a pin attempt logs with the request id; refusals
//     of an import before and after its body is read carry the id.
//
// The records are read back from the logger's output with their
// attributes; every assertion about records first requires the records it
// looks at to exist.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"skein-api/internal/apikeys"
	"skein-api/internal/auth"
	"skein-api/internal/config"
	"skein-api/internal/imports"
	"skein-api/internal/testsupport"
)

// logSink is the output of the product logger of a test.
type logSink struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *logSink) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *logSink) text() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

// requestLogLine is one log line: its attributes by name, values as text.
type requestLogLine map[string]string

// records parses every line written so far: JSON (error and above) or
// logfmt (below error).
func (s *logSink) records(t *testing.T) []requestLogLine {
	t.Helper()
	var out []requestLogLine
	for _, line := range strings.Split(s.text(), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		r, err := parseLogLine(line)
		if err != nil {
			t.Fatalf("log line %q: %v", line, err)
		}
		out = append(out, r)
	}
	return out
}

// find is the records with message msg that match.
func (s *logSink) find(t *testing.T, msg string, match func(requestLogLine) bool) []requestLogLine {
	t.Helper()
	var out []requestLogLine
	for _, r := range s.records(t) {
		if r["msg"] == msg && (match == nil || match(r)) {
			out = append(out, r)
		}
	}
	return out
}

// await waits within the safety bound for a record with message msg that
// matches, and returns it.
func (s *logSink) await(t *testing.T, msg string, match func(requestLogLine) bool) requestLogLine {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		if found := s.find(t, msg, match); len(found) > 0 {
			return found[0]
		}
		if time.Now().After(deadline) {
			t.Fatalf("no log line %q within the safety bound; the log:\n%s", msg, s.text())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func parseLogLine(line string) (requestLogLine, error) {
	if strings.HasPrefix(line, "{") {
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			return nil, err
		}
		r := requestLogLine{}
		for k, v := range m {
			if s, ok := v.(string); ok {
				r[k] = s
			} else {
				r[k] = fmt.Sprint(v)
			}
		}
		return r, nil
	}
	r := requestLogLine{}
	for i := 0; i < len(line); {
		for i < len(line) && line[i] == ' ' {
			i++
		}
		if i >= len(line) {
			break
		}
		eq := strings.IndexByte(line[i:], '=')
		if eq < 0 {
			return nil, fmt.Errorf("no = after position %d", i)
		}
		key := line[i : i+eq]
		i += eq + 1
		var value string
		if i < len(line) && line[i] == '"' {
			j := i + 1
			for j < len(line) && line[j] != '"' {
				if line[j] == '\\' {
					j++
				}
				j++
			}
			if j >= len(line) {
				return nil, fmt.Errorf("an unterminated quote at position %d", i)
			}
			v, err := strconv.Unquote(line[i : j+1])
			if err != nil {
				return nil, err
			}
			value, i = v, j+1
		} else {
			j := strings.IndexByte(line[i:], ' ')
			if j < 0 {
				j = len(line) - i
			}
			value, i = line[i:i+j], i+j
		}
		r[key] = value
	}
	return r, nil
}

// useProductLogger installs the product logger, writing at level Debug to a
// sink of the test, as the default slog logger until the test ends.
func useProductLogger(t *testing.T, cfg *config.Config) *logSink {
	t.Helper()
	sink := &logSink{}
	prev := slog.Default()
	slog.SetDefault(newLogger(cfg, sink, slog.LevelDebug))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return sink
}

// snapshotGate holds the first write of a pinned snapshot to the object
// storage, then refuses it.
type snapshotGate struct {
	mu          sync.Mutex
	armed       bool
	arrived     chan struct{}
	release     chan struct{}
	releaseOnce *sync.Once
}

// arm makes the next snapshot write wait for open and fail.
func (g *snapshotGate) arm() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.armed, g.arrived, g.release, g.releaseOnce = true, make(chan struct{}), make(chan struct{}), &sync.Once{}
}

// open lets the held snapshot write go on; it may be called any number of
// times, and also when nothing was armed.
func (g *snapshotGate) open() {
	g.mu.Lock()
	release, once := g.release, g.releaseOnce
	g.mu.Unlock()
	if once != nil {
		once.Do(func() { close(release) })
	}
}

func (g *snapshotGate) take() (arrived, release chan struct{}, ok bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.armed {
		return nil, nil, false
	}
	g.armed = false
	return g.arrived, g.release, true
}

// newGatedS3 is a front of stub that passes every request on, except an
// armed write of a pinned snapshot, which it holds until released and then
// refuses with a non-retryable error.
func newGatedS3(t *testing.T, stub *s3Stub) (*s3Stub, *snapshotGate) {
	t.Helper()
	target, err := url.Parse(stub.srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	gate := &snapshotGate{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/"+imports.SnapshotKeyPrefix) {
			if arrived, release, ok := gate.take(); ok {
				close(arrived)
				select {
				case <-release:
				case <-r.Context().Done():
					return
				}
				w.Header().Set("Content-Type", "application/xml")
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code><Message>refused by the test</Message></Error>`))
				return
			}
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	// Runs before srv.Close (cleanups run last first): a held write is let
	// go whatever the test did.
	t.Cleanup(gate.open)
	return &s3Stub{srv: srv}, gate
}

// newLogStand is the stand of the import window (windowStand) with the
// product logger and the object storage behind a snapshotGate.
func newLogStand(t *testing.T) (*windowStand, *logSink, *snapshotGate) {
	t.Helper()
	pool := testsupport.NewTestPool(t)
	stub := newS3Stub(t)
	front, gate := newGatedS3(t, stub)
	t.Setenv("DATABASE_URL", os.Getenv(testsupport.TestDatabaseURL))
	t.Setenv("SKEIN_INTERNAL_SECRET", wiringInternalSecret)
	t.Setenv("ENVIRONMENT", "development")
	t.Setenv("SKEIN_AGENT_PUBLIC_URL", "http://skein-request-log.test")
	t.Setenv("SKEIN_PUBLIC_API_WRITE_TIMEOUT", windowWriteTimeout.String())
	t.Setenv("SKEIN_PUBLIC_API_RATE_LIMIT_PER_MINUTE", "1000")
	for _, kv := range s3StubEnv(front) {
		k, v, _ := strings.Cut(kv, "=")
		t.Setenv(k, v)
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	sink := useProductLogger(t, cfg)
	clock := newOmegaClock()
	svc := classImports(t, pool, cfg)
	svc.Intake.Clock = clock
	deps := classDeps(pool)
	deps.Imports = publicImportDeps(cfg, svc)
	srv, err := publicAPIServer(cfg, pool, deps, slog.Default())
	if err != nil || srv == nil {
		t.Fatalf("publicAPIServer: %v %v", srv, err)
	}

	user, _ := testsupport.SeedUser(t, pool, "")
	project, prefix := testsupport.SeedProject(t, pool, user, "reqlog")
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
	w := &classWorld{t: t, pool: pool, h: srv.Handler, owner: user, p: project, s3: stub,
		sfx: strings.ReplaceAll(uuid.NewString()[:8], "-", "")}
	w.prepKey()
	return &windowStand{t: t, pool: pool, h: srv.Handler, clock: clock, w: w,
		key: w.key(user, levelKey(apikeys.LevelWrite)), project: project, parent: parent}, sink, gate
}

// failingWriter passes the status and the headers on to the recorder and
// fails every write of the body, as a connection that broke after the
// headers.
type failingWriter struct{ rec *httptest.ResponseRecorder }

func (f failingWriter) Header() http.Header       { return f.rec.Header() }
func (f failingWriter) WriteHeader(status int)    { f.rec.WriteHeader(status) }
func (f failingWriter) Write([]byte) (int, error) { return 0, errors.New("the connection broke") }

// doFailing sends c with key and headers to the product router through a
// failingWriter and returns the status and the headers of the response.
func (s *windowStand) doFailing(c opCall, headers map[string]string) (int, http.Header) {
	s.t.Helper()
	raw, err := json.Marshal(c.body)
	if err != nil {
		s.t.Fatal(err)
	}
	req := httptest.NewRequest(c.method, c.path, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(auth.HeaderAPIKey, s.key)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	s.h.ServeHTTP(failingWriter{rec}, req)
	return rec.Code, rec.Result().Header
}

// wantRequestID checks that the record carries requestId equal to id.
func wantRequestID(t *testing.T, what string, r requestLogLine, id string) {
	t.Helper()
	if id == "" {
		t.Fatalf("%s: the response has no X-Request-Id", what)
	}
	if got, ok := r["requestId"]; !ok || got != id {
		t.Errorf("%s: requestId %q (present %v), want the X-Request-Id %q; the line %v", what, got, ok, id, r)
	}
}

// TestPublicRequestLog_WriteFailures — row 8: a body write that fails after
// the status logs a line with the request id of the response, on the first
// execution of an idempotent write, on its repeat and on a problem.
func TestPublicRequestLog_WriteFailures(t *testing.T) {
	s, sink, _ := newLogStand(t)
	create := opCall{http.MethodPost, "/api/v1/projects/" + s.project.String() + "/issues",
		map[string]any{"title": "Logged " + s.w.sfx, "type": "task", "force": true}, nil}
	idem := map[string]string{"Idempotency-Key": "reqlog-" + uuid.NewString()}

	status, h := s.doFailing(create, idem)
	if status != http.StatusCreated {
		t.Fatalf("createIssue: %d", status)
	}
	first := h.Get("X-Request-Id")
	found := sink.find(t, "idempotency: writing the response failed", nil)
	if len(found) != 1 {
		t.Fatalf("the first execution: %d lines of the failed write, want 1; the log:\n%s", len(found), sink.text())
	}
	wantRequestID(t, "the first execution", found[0], first)

	status, h = s.doFailing(create, idem)
	if status != http.StatusCreated {
		t.Fatalf("the repeat of createIssue: %d", status)
	}
	repeat := h.Get("X-Request-Id")
	if repeat == first {
		t.Errorf("the repeat answered the X-Request-Id %q of the first request", repeat)
	}
	found = sink.find(t, "idempotency: writing a stored response failed", nil)
	if len(found) != 1 {
		t.Fatalf("the repeat: %d lines of the failed write, want 1; the log:\n%s", len(found), sink.text())
	}
	wantRequestID(t, "the repeat", found[0], repeat)

	refused := opCall{http.MethodPost, create.path, map[string]any{"title": "Refused", "type": "nope"}, nil}
	status, h = s.doFailing(refused, nil)
	if status != http.StatusUnprocessableEntity {
		t.Fatalf("createIssue of an unknown type: %d, want 422", status)
	}
	found = sink.find(t, "public API: writing a problem response failed", nil)
	if len(found) != 1 {
		t.Fatalf("the problem: %d lines of the failed write, want 1; the log:\n%s", len(found), sink.text())
	}
	wantRequestID(t, "the problem", found[0], h.Get("X-Request-Id"))
}

// TestPublicRequestLog_ClientGoneAfterHeaders — row 8: a client that closes
// the connection once the headers arrived has received X-Request-Id.
func TestPublicRequestLog_ClientGoneAfterHeaders(t *testing.T) {
	s, _, _ := newLogStand(t)
	srv := httptest.NewServer(s.h)
	defer srv.Close()
	req, err := http.NewRequest(http.MethodGet, srv.URL+"/api/v1/projects/"+s.project.String(), nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set(auth.HeaderAPIKey, s.key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	id := resp.Header.Get("X-Request-Id")
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("getProject: %d", resp.StatusCode)
	}
	if _, err := uuid.Parse(id); err != nil {
		t.Errorf("X-Request-Id %q delivered with the headers is not a generated id: %v", id, err)
	}
}

// TestPublicRequestLog_NoKeyMaterial — row 8, INV-12: an X-Request-Id in the
// form of a key (any case), the raw key and its prefix are never taken over;
// none of them, nor the stored hash of the key, appears in a header, a body
// or a log line.
func TestPublicRequestLog_NoKeyMaterial(t *testing.T) {
	s, sink, _ := newLogStand(t)
	plain, prefix, hash, err := auth.GenerateAPIKey(auth.MinBcryptCost)
	if err != nil {
		t.Fatal(err)
	}
	created, err := apikeys.New(s.pool).Create(context.Background(), apikeys.NewKey{
		UserID: s.w.owner, Label: "request-log", Prefix: prefix, Hash: hash, Grant: levelKey(apikeys.LevelWrite),
	}, testsupport.KeyTTLPolicy)
	if err != nil {
		t.Fatalf("create key: %v", err)
	}
	t.Cleanup(func() {
		_, _ = s.pool.Exec(context.Background(), `DELETE FROM agents WHERE api_key_id = $1`, created.ID)
		_, _ = s.pool.Exec(context.Background(), `DELETE FROM api_keys WHERE id = $1`, created.ID)
	})
	var stored string
	if err := s.pool.QueryRow(context.Background(), `SELECT key_hash FROM api_keys WHERE id = $1`, created.ID).Scan(&stored); err != nil {
		t.Fatalf("read the hash: %v", err)
	}
	proposed := []string{"ska_" + s.w.sfx, "SKA_" + strings.ToUpper(s.w.sfx), "Ska_" + s.w.sfx, plain, prefix}
	secrets := append([]string{plain, prefix, stored}, proposed...)
	for _, v := range proposed {
		for _, key := range []string{plain, "ska_" + strings.Repeat("x", 43)} {
			req := httptest.NewRequest(http.MethodGet, "/api/v1/projects/"+s.project.String(), nil)
			req.Header.Set(auth.HeaderAPIKey, key)
			req.Header.Set("X-Request-Id", v)
			rec := httptest.NewRecorder()
			s.h.ServeHTTP(rec, req)
			if key == plain && rec.Code != http.StatusOK || key != plain && rec.Code != http.StatusUnauthorized {
				t.Fatalf("GET with the proposed id %q: %d %s", v, rec.Code, rec.Body)
			}
			sent := rec.Result().Header
			got := sent.Get("X-Request-Id")
			if _, err := uuid.Parse(got); err != nil || got == v {
				t.Errorf("the proposed id %q: X-Request-Id %q, want a new id", v, got)
			}
			for _, secret := range secrets {
				for name, values := range sent {
					if strings.Contains(strings.Join(values, " "), secret) {
						t.Errorf("header %s carries %q", name, secret)
					}
				}
				if strings.Contains(rec.Body.String(), secret) {
					t.Errorf("the body carries %q", secret)
				}
			}
		}
	}
	if len(sink.records(t)) == 0 {
		t.Fatal("no log line was written: nothing was checked")
	}
	if len(sink.find(t, "public API auth failed", nil)) == 0 {
		t.Fatalf("no line of the refused keys; the log:\n%s", sink.text())
	}
	log := sink.text()
	for _, secret := range secrets {
		if strings.Contains(log, secret) {
			t.Errorf("the log carries %q", secret)
		}
	}
}

// blockedBy is the backends that wait for a lock h holds.
func (s *windowStand) blockedBy(h *hold) []int {
	s.t.Helper()
	rows, err := s.pool.Query(context.Background(), `SELECT pid FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid))`, h.pid)
	if err != nil {
		s.t.Fatalf("read the blocked backends: %v", err)
	}
	defer rows.Close()
	var out []int
	for rows.Next() {
		var pid int
		if err := rows.Scan(&pid); err != nil {
			s.t.Fatal(err)
		}
		out = append(out, pid)
	}
	if err := rows.Err(); err != nil {
		s.t.Fatalf("read the blocked backends: %v", err)
	}
	return out
}

// cutWaiting ends the connection of the one backend that waits for h.
func (s *windowStand) cutWaiting(what string, h *hold) {
	s.t.Helper()
	s.until(what+" waiting for the lock", func() bool { return len(s.blockedBy(h)) > 0 })
	pids := s.blockedBy(h)
	if len(pids) != 1 {
		s.t.Fatalf("%s: %d backends wait for the lock, want 1", what, len(pids))
	}
	var ok bool
	if err := s.pool.QueryRow(context.Background(), `SELECT pg_terminate_backend($1)`, pids[0]).Scan(&ok); err != nil || !ok {
		s.t.Fatalf("terminating the backend of %s: %v %v", what, ok, err)
	}
}

// recordOf is the id of the import record of importID.
func (s *windowStand) recordOf(importID string) string {
	s.t.Helper()
	var id uuid.UUID
	if err := s.pool.QueryRow(context.Background(), `SELECT id FROM imports WHERE project_id = $1 AND import_id = $2`,
		s.project, importID).Scan(&id); err != nil {
		s.t.Fatalf("read the import record of %s: %v", importID, err)
	}
	return id.String()
}

// TestPublicRequestLog_ImportExecutor — row 12, the two sides of the end of
// the response. The executor is held on the parent of the manifest and its
// connection cut, so it logs "import execution failed": while the call
// still waits, the line carries the request id of the call's response;
// after the 202 has ended the response, it carries the import record and no
// request id.
func TestPublicRequestLog_ImportExecutor(t *testing.T) {
	s, sink, _ := newLogStand(t)
	const failed = "import execution failed"

	t.Run("while the call waits", func(t *testing.T) {
		s.t, s.w.t = t, t
		importID := s.importID()
		exec := s.holdExecutor()
		c, rest, _ := windowEntries[0].start(s, importID, false)
		t0 := s.ended(c, rest, false)
		s.window(t0)
		s.until("the executor of "+importID+" waiting", func() bool { return s.executorWaiting(importID, exec) })
		record := s.recordOf(importID)
		s.cutWaiting("the executor", exec)
		a := c.answer(t)
		exec.release()
		line := sink.await(t, failed, func(r requestLogLine) bool { return r["record"] == record })
		wantRequestID(t, "the executor before the answer", line, a.header.Get("X-Request-Id"))
	})

	t.Run("after the 202", func(t *testing.T) {
		s.t, s.w.t = t, t
		importID := s.importID()
		exec := s.holdExecutor()
		c, rest, _ := windowEntries[0].start(s, importID, false)
		t0 := s.ended(c, rest, false)
		s.window(t0)
		s.until("the executor of "+importID+" waiting", func() bool { return s.executorWaiting(importID, exec) })
		s.clock.set(t0.Add(windowWriteTimeout))
		a := c.answer(t)
		running(t, a, importID)
		if a.header.Get("X-Request-Id") == "" {
			t.Error("the 202 has no X-Request-Id")
		}
		record := s.recordOf(importID)
		s.cutWaiting("the executor", exec)
		line := sink.await(t, failed, func(r requestLogLine) bool { return r["record"] == record })
		exec.release()
		if id, ok := line["requestId"]; ok {
			t.Errorf("the executor after the 202 logs requestId %q: %v", id, line)
		}
	})
}

// TestPublicRequestLog_PinSettle — row 12: an attempt of pinning whose copy
// could not be written is settled as abandoned; when that update fails (the
// test locks the attempt row and cuts the connection that waits for it), the
// line carries the request id of the call's response.
func TestPublicRequestLog_PinSettle(t *testing.T) {
	s, sink, gate := newLogStand(t)
	importID := s.importID()
	upload := s.w.uploadManifest(s.project, s.manifest(importID))
	gate.arm()
	c := s.send("/api/v1/imports", "application/json")
	c.write(t, []byte(`{"uploadId":"`+upload+`"}`))
	c.end()
	select {
	case <-gate.arrived:
	case <-time.After(20 * time.Second):
		t.Fatal("the snapshot was not written within the safety bound")
	}
	row := s.lock(`SELECT 1 FROM import_pin_attempts WHERE upload_id = $1 FOR UPDATE`, upload)
	gate.open()
	s.cutWaiting("the settle of the attempt", row)
	a := c.answer(t)
	row.release()
	if a.status < http.StatusBadRequest {
		t.Fatalf("the import with a failed copy answered %d %s", a.status, a.body)
	}
	line := sink.await(t, "import pin: settling an attempt failed", nil)
	wantRequestID(t, "the settle", line, a.header.Get("X-Request-Id"))
}

// TestPublicRequestLog_ImportRefusals — row 12: a refusal of an import before
// its body is read (Idempotency-Key) and after (an unknown upload) carries
// X-Request-Id, and its problem the same requestId.
func TestPublicRequestLog_ImportRefusals(t *testing.T) {
	s, _, _ := newLogStand(t)
	s.w.importInto = s.project
	for _, tc := range []struct {
		name    string
		call    opCall
		headers map[string]string
	}{
		{"before the body", opCall{http.MethodPost, "/api/v1/imports", map[string]any{}, nil},
			map[string]string{"Idempotency-Key": "k-" + uuid.NewString()}},
		{"after the body", opCall{http.MethodPost, "/api/v1/imports", map[string]any{"uploadId": uuid.NewString()}, nil}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s.t, s.w.t = t, t
			a := s.w.do(s.key, tc.call, "", tc.headers)
			if a.status < http.StatusBadRequest {
				t.Fatalf("%d %s, want a refusal", a.status, a.body)
			}
			id := a.header.Get("X-Request-Id")
			if id == "" {
				t.Fatal("no X-Request-Id")
			}
			if got := a.object(t)["requestId"]; got != id {
				t.Errorf("requestId %v, X-Request-Id %q", got, id)
			}
		})
	}
}

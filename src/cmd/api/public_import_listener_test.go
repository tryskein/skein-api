package main

// public_import_listener_test.go — rows 104a (INV-27) and 105 (OST-3-6): the
// deadlines of the import route on a live server. publicapi.NewServer over
// the product route table behind the product chain, on loopback; the small
// base ReadTimeout and WriteTimeout and the much larger read limit of the
// import route are parameters of the test. The edges of reading and writing
// are tied to events the client observes; no duration is asserted, and the
// clock of ω (omegaClock) does not move them.
//
// The client of the import route is a raw connection with
// Expect: 100-continue. Receiving «100 Continue» is the event «the handler
// started to read the body»; the route sets its deadlines before reading,
// so by then they are set.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"skein-api/internal/apikeys"
	"skein-api/internal/auth"
	"skein-api/internal/authz"
	"skein-api/internal/config"
	"skein-api/internal/idempotency"
	"skein-api/internal/imports"
	"skein-api/internal/publicapi"
	"skein-api/internal/testsupport"
)

const (
	// listenerBaseRead and listenerBaseWrite are the base timeouts of the
	// server; listenerReadLimit is the read limit of the import route, far
	// above both.
	listenerBaseRead  = 300 * time.Millisecond
	listenerBaseWrite = 600 * time.Millisecond
	listenerReadLimit = 5 * time.Second

	controlWritePath = "/api/v1/listener-control/write"
	controlReadPath  = "/api/v1/listener-control/read"
)

// listenerStand is the live server, the import service on omegaClock, and
// the seeds of windowStand (a user with a write key, a project, the parent
// of the manifests).
type listenerStand struct {
	*windowStand
	addr string
	// writeEdge receives the error of the control route's first failed
	// write: the base write deadline of its request has passed.
	writeEdge chan error
}

func newListenerStand(t *testing.T) *listenerStand {
	t.Helper()
	pool := testsupport.NewTestPool(t)
	stub := newS3Stub(t)
	t.Setenv("DATABASE_URL", os.Getenv(testsupport.TestDatabaseURL))
	t.Setenv("SKEIN_INTERNAL_SECRET", wiringInternalSecret)
	t.Setenv("ENVIRONMENT", "development")
	t.Setenv("SKEIN_AGENT_PUBLIC_URL", "http://skein-listener.test")
	t.Setenv("SKEIN_PUBLIC_API_RATE_LIMIT_PER_MINUTE", "1000")
	for _, kv := range s3StubEnv(stub) {
		k, v, _ := strings.Cut(kv, "=")
		t.Setenv(k, v)
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	clock := newOmegaClock()
	svc := classImports(t, pool, cfg)
	svc.Intake.Clock = clock
	deps := classDeps(pool)
	deps.Imports = publicImportDeps(cfg, svc)
	deps.Pool = pool
	deps.DefaultVisibility = cfg.ProjectDefaultVisibility
	doc, err := publicapi.NewOpenAPIDocument("")
	if err != nil {
		t.Fatal(err)
	}
	deps.Doc = doc
	deps.Outcomes = idempotency.Hooks{}

	s := &listenerStand{writeEdge: make(chan error, 1)}
	control := []publicapi.Route{
		{
			// Writes and flushes until the base write deadline of its
			// request fails a write.
			OperationID: "listenerControlWrite", Method: http.MethodGet, Path: controlWritePath,
			Auth: publicapi.AuthNone, Key: authz.KeyRequirement{Right: authz.KeyRightNone},
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				rc := http.NewResponseController(w)
				for {
					_, err := w.Write(bytes.Repeat([]byte("x"), 512))
					if err == nil {
						err = rc.Flush()
					}
					if err != nil {
						s.writeEdge <- err
						return
					}
					time.Sleep(10 * time.Millisecond)
				}
			}),
		},
		{
			// A JSON route: the router reads its body within the base
			// read deadline.
			OperationID: "listenerControlRead", Method: http.MethodPost, Path: controlReadPath,
			Auth: publicapi.AuthNone, Key: authz.KeyRequirement{Right: authz.KeyRightNone},
			Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }),
		},
	}
	chain := publicapi.NewProductChain(pool, cfg.BcryptCost, cfg.PublicAPIRateLimitPerMinute,
		cfg.PublicAPIAuthFailuresPerMinute, cfg.PublicAPITrustedProxies)
	router := publicapi.NewRouter(publicapi.RouterOptions{
		OperationTimeout: cfg.PublicAPIWriteTimeout,
		Chain:            chain,
		Versions:         publicapi.IssueVersions{Pool: pool, Issues: deps.Issues},
		Idempotency:      idempotency.NewMiddleware(pool, cfg.PublicAPIWriteTimeout),
		ImportReadLimit:  listenerReadLimit,
		ReadTimeout:      listenerBaseRead,
	}, append(publicapi.ProductRoutes(deps), control...))
	srv := publicapi.NewServer("127.0.0.1:0", router, cfg.PublicAPIWriteTimeout)
	srv.ReadTimeout = listenerBaseRead
	srv.WriteTimeout = listenerBaseWrite
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	s.addr = ln.Addr().String()

	user, _ := testsupport.SeedUser(t, pool, "")
	project, prefix := testsupport.SeedProject(t, pool, user, "implst")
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
	w := &classWorld{t: t, pool: pool, h: router, owner: user, s3: stub,
		sfx: strings.ReplaceAll(uuid.NewString()[:8], "-", "")}
	s.windowStand = &windowStand{t: t, pool: pool, h: router, clock: clock, w: w,
		key: w.key(user, levelKey(apikeys.LevelWrite)), project: project, parent: parent}
	return s
}

// rawCall is an import request on its own connection.
type rawCall struct {
	t    *testing.T
	conn net.Conn
	br   *bufio.Reader
	rest []byte
}

// startImport dials, sends the headers of a multipart import of manifest
// with Expect: 100-continue and key, waits for 100 Continue, then sends the
// part params and the head of the part file — everything up to the file's
// content, which it holds.
func (s *listenerStand) startImport(t *testing.T, key string, manifest []byte) *rawCall {
	t.Helper()
	ct, body := importMultipart(t, `{}`, manifest)
	conn, err := net.Dial("tcp", s.addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	head := fmt.Sprintf("POST /api/v1/imports HTTP/1.1\r\nHost: %s\r\n%s: %s\r\nContent-Type: %s\r\nContent-Length: %d\r\nExpect: 100-continue\r\n\r\n",
		s.addr, auth.HeaderAPIKey, key, ct, len(body))
	if _, err := io.WriteString(conn, head); err != nil {
		t.Fatal(err)
	}
	c := &rawCall{t: t, conn: conn, br: bufio.NewReader(conn)}
	_ = conn.SetReadDeadline(time.Now().Add(20 * time.Second))
	cont, err := http.ReadResponse(c.br, nil)
	if err != nil || cont.StatusCode != http.StatusContinue {
		t.Fatalf("waiting for 100 Continue: %v %v", cont, err)
	}
	cut := bytes.Index(body, []byte(`{"schema"`))
	if cut < 0 {
		t.Fatal("the file is not in the body")
	}
	if _, err := conn.Write(body[:cut]); err != nil {
		t.Fatal(err)
	}
	c.rest = body[cut:]
	return c
}

// finish writes the held rest of the body.
func (c *rawCall) finish() {
	c.t.Helper()
	if _, err := c.conn.Write(c.rest); err != nil {
		c.t.Fatalf("writing the rest of the body: %v", err)
	}
}

// silent fails when the server answered or closed the connection.
func (c *rawCall) silent(what string) {
	c.t.Helper()
	_ = c.conn.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
	if _, err := c.br.Peek(1); err == nil || !isTimeout(err) {
		c.t.Fatalf("%s: the server answered or closed the connection (%v)", what, err)
	}
	_ = c.conn.SetReadDeadline(time.Time{})
}

// response reads the answer whole within the safety bound.
func (c *rawCall) response() (answer, *http.Response) {
	c.t.Helper()
	_ = c.conn.SetReadDeadline(time.Now().Add(30 * time.Second))
	resp, err := http.ReadResponse(c.br, nil)
	if err != nil {
		c.t.Fatalf("reading the answer: %v", err)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		c.t.Fatalf("reading the answer's body: %v", err)
	}
	return answer{status: resp.StatusCode, header: resp.Header, body: body}, resp
}

func isTimeout(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// baseWritePassed sends a request to the control route and waits until a
// write of its handler fails on the base write deadline.
func (s *listenerStand) baseWritePassed(t *testing.T) {
	t.Helper()
	conn, err := net.Dial("tcp", s.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if _, err := fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: %s\r\n\r\n", controlWritePath, s.addr); err != nil {
		t.Fatal(err)
	}
	go func() { _, _ = io.Copy(io.Discard, conn) }()
	select {
	case err := <-s.writeEdge:
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("the control write failed with %v, want the deadline", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the base write deadline of the control request never passed")
	}
}

// baseReadCut sends a slow JSON body to the control route and waits for the
// server to end it on the base read deadline: the answer comes before the
// body is complete. The rest of the body is written only after.
func (s *listenerStand) baseReadCut(t *testing.T) {
	t.Helper()
	conn, err := net.Dial("tcp", s.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	body := `{"slow":true}`
	if _, err := fmt.Fprintf(conn, "POST %s HTTP/1.1\r\nHost: %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s",
		controlReadPath, s.addr, len(body), body[:3]); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(20 * time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err == nil {
		_, _ = io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("the slow control body: %d, want 400 (the body could not be read)", resp.StatusCode)
		}
	} else if !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("the slow control body: %v, want an answer or the close", err)
	}
	// Written after the cut: the server no longer waits for it.
	_, _ = conn.Write([]byte(body[3:]))
}

// TestPublicImportListener_RouteDeadlines — row 104a (INV-27).
//   - The base write deadline passed while the body is open: after 100
//     Continue, a control request's write fails on the base write deadline
//     (its headers were read after the import's, so the import's base
//     deadline passed before); the import's connection was not refused
//     (the route's read limit holds); the body is then completed, the
//     executor held and the clock of ω moved past the window — a whole 202
//     reaches the client.
//   - A slow valid body: the body is completed after a slow control body of
//     an ordinary route was cut by the base ReadTimeout; the terminal answer
//     of the import is written whole.
//   - The read limit of the route: the client holds the file until an
//     answer comes — a whole named refusal, request_body_timeout; nothing
//     accepted, the slot released.
//   - The control on an ordinary route: a slow body of another route is cut
//     by the base deadline; the client completes it only after the cut.
//   - A slow JSON body of importIssues and of retryImport: read within the
//     base read timeout, not the route's multipart limit — while the client
//     holds the body, a whole 400 request_body_timeout with Connection:
//     close arrives before half of that limit; nothing admitted.
//
// Red when the write deadline is set after the body is read or not
// extended (the 202 does not arrive after the base passed), when the read
// limit of the route is the base one (the read is refused before the end of
// the body in the first case), when the refusal on the route's limit is
// cut without its whole body, or when a JSON body of an import route gets
// the multipart limit or a refusal other than request_body_timeout.
func TestPublicImportListener_RouteDeadlines(t *testing.T) {
	s := newListenerStand(t)

	t.Run("the base write deadline passed while the body is open", func(t *testing.T) {
		s.t, s.w.t = t, t
		importID := s.importID()
		exec := s.holdExecutor()
		c := s.startImport(t, s.key, s.manifest(importID))
		s.baseWritePassed(t)
		c.silent("after the base write deadline, the body open")
		c.finish()
		window := s.clock.next(t, "the window of the call")
		s.until("the executor of "+importID+" waiting", func() bool { return s.executorWaiting(importID, exec) })
		s.clock.set(window.at)
		a, _ := c.response()
		running(t, a, importID)
		exec.release()
	})

	t.Run("a slow valid body", func(t *testing.T) {
		s.t, s.w.t = t, t
		c := s.startImport(t, s.key, s.manifest(s.importID()))
		s.baseReadCut(t)
		c.silent("after the base read deadline, the body open")
		c.finish()
		s.clock.next(t, "the window of the call")
		a, _ := c.response()
		succeeded(t, a)
	})

	t.Run("the read limit of the route", func(t *testing.T) {
		s.t, s.w.t = t, t
		importID := s.importID()
		c := s.startImport(t, s.key, s.manifest(importID))
		a, _ := c.response()
		if a.status != http.StatusBadRequest || a.code() != "request_body_timeout" {
			t.Fatalf("%d %s, want 400 request_body_timeout", a.status, a.body)
		}
		var problem map[string]any
		if err := json.Unmarshal(a.body, &problem); err != nil {
			t.Fatalf("the refusal is not whole: %v (%s)", err, a.body)
		}
		if n := s.count(`SELECT count(*) FROM imports WHERE project_id = $1 AND import_id = $2`, s.project, importID); n != 0 {
			t.Errorf("%d records of the refused call", n)
		}
		s.until("the slot of the refused call released", func() bool {
			return s.count(`SELECT count(*) FROM import_report_slots WHERE user_id = $1 AND state = 'admitted'`, s.w.owner) == 0
		})
	})

	t.Run("the control on an ordinary route", func(t *testing.T) {
		s.t, s.w.t = t, t
		s.baseReadCut(t)
	})

	for _, c := range []struct{ name, path, body string }{
		{"a slow JSON body of importIssues", "/api/v1/imports", `{"uploadId":"` + uuid.NewString() + `"}`},
		{"a slow JSON body of retryImport", "/api/v1/imports/retry", `{"project":"` + s.project.String() + `","importId":"slow"}`},
		{"a slow JSON body of createImportUpload", "/api/v1/imports/uploads",
			`{"project":"` + s.project.String() + `","filename":"plan.json","sizeBytes":10}`},
	} {
		t.Run(c.name, func(t *testing.T) {
			s.t, s.w.t = t, t
			calls := `SELECT count(*) FROM import_file_calls WHERE user_id = $1`
			uploads := `SELECT count(*) FROM import_uploads WHERE created_by = $1`
			before, uploadsBefore := s.count(calls, s.w.owner), s.count(uploads, s.w.owner)
			a, closed := s.slowJSON(t, c.path, c.body)
			if a.status != http.StatusBadRequest || a.code() != "request_body_timeout" {
				t.Fatalf("%d %s, want 400 request_body_timeout", a.status, a.body)
			}
			var problem map[string]any
			if err := json.Unmarshal(a.body, &problem); err != nil {
				t.Fatalf("the refusal is not whole: %v (%s)", err, a.body)
			}
			if !closed {
				t.Error("the refusal of an unread body keeps the connection")
			}
			if n := s.count(calls, s.w.owner); n != before {
				t.Errorf("the refused call was admitted (%d calls logged)", n-before)
			}
			if n := s.count(uploads, s.w.owner); n != uploadsBefore {
				t.Errorf("the refused call permitted %d uploads", n-uploadsBefore)
			}
		})
	}
}

// slowJSON sends a JSON body to path with the first three bytes of body
// only, holding the rest, and reads the answer, which must arrive while the
// body is held and before half of the route's read limit of a multipart
// body (listenerReadLimit) has passed: a JSON body is read within the base
// read timeout. It returns the answer and whether the server closes the
// connection after it.
func (s *listenerStand) slowJSON(t *testing.T, path, body string) (answer, bool) {
	t.Helper()
	conn, err := net.Dial("tcp", s.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	start := time.Now()
	if _, err := fmt.Fprintf(conn, "POST %s HTTP/1.1\r\nHost: %s\r\n%s: %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s",
		path, s.addr, auth.HeaderAPIKey, s.key, len(body), body[:3]); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(start.Add(listenerReadLimit / 2))
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("no answer while the body is held, before the route's multipart read limit: %v", err)
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading the answer's body: %v", err)
	}
	return answer{status: resp.StatusCode, header: resp.Header, body: raw}, resp.Close
}

// TestPublicImportListener_EarlyRefusal — row 105 (OST-3-6). An HTTP/1
// client sends the headers and the part params and holds the part file. At
// the hourly limit the answer import_rate_limited with Connection: close
// arrives while the client still holds the part (the order on the client's
// channel): the server answered without reading the file. Red without
// EnableFullDuplex (the answer waits for the body).
func TestPublicImportListener_EarlyRefusal(t *testing.T) {
	s := newListenerStand(t)
	for i := 0; i < imports.HourlyFileCalls; i++ {
		if _, err := s.pool.Exec(context.Background(), `INSERT INTO import_file_calls (user_id) VALUES ($1)`, s.w.owner); err != nil {
			t.Fatalf("seed the hourly log: %v", err)
		}
	}
	importID := s.importID()
	c := s.startImport(t, s.key, s.manifest(importID))
	a, resp := c.response()
	if a.status != http.StatusUnprocessableEntity || a.code() != "import_rate_limited" {
		t.Fatalf("%d %s, want 422 import_rate_limited", a.status, a.body)
	}
	// http.ReadResponse moves a Connection: close header into Close.
	if !resp.Close {
		t.Error("the answer does not close the connection (no Connection: close)")
	}
	if a.header.Get("Retry-After") == "" {
		t.Error("no Retry-After")
	}
	if n := s.count(`SELECT count(*) FROM imports WHERE project_id = $1 AND import_id = $2`, s.project, importID); n != 0 {
		t.Errorf("%d records of the refused call", n)
	}
}

// TestPublicImportListener_EarlyRefusalWithoutExpect — rows 105 (OST-3-6)
// and the close of an unread body. A client without Expect: 100-continue
// sends the headers and the head of the body and holds the rest. Each
// refusal of an import route that comes before the body is read — the
// authentication (an unknown key), Idempotency-Key on importIssues and on
// retryImport, the hourly limit of a multipart call before its part file —
// arrives while the client still holds the body, whole, with
// Connection: close. Red when a layer answers an unread body without
// closing the connection, or waits for the body.
func TestPublicImportListener_EarlyRefusalWithoutExpect(t *testing.T) {
	s := newListenerStand(t)
	idem := auth.HeaderAPIKey + ": %s\r\n" + publicapi.IdempotencyKeyHeader + ": k-" + uuid.NewString() + "\r\n"
	for _, c := range []struct {
		name, path, code string
		status           int
		// headers is the key line (and the others) of the request, with %s
		// for the key.
		headers string
		key     string
		// multipart — the body is a multipart import; else a JSON body.
		multipart bool
		limited   bool
	}{
		{"an unknown key", "/api/v1/imports", "unauthenticated", http.StatusUnauthorized,
			auth.HeaderAPIKey + ": %s\r\n", "ska_" + strings.Repeat("0", 40), true, false},
		{"Idempotency-Key on importIssues", "/api/v1/imports", "idempotency_not_supported", http.StatusBadRequest,
			idem, s.key, true, false},
		{"Idempotency-Key on retryImport", "/api/v1/imports/retry", "idempotency_not_supported", http.StatusBadRequest,
			idem, s.key, false, false},
		{"the hourly limit before the part file", "/api/v1/imports", "import_rate_limited", http.StatusUnprocessableEntity,
			auth.HeaderAPIKey + ": %s\r\n", s.key, true, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			s.t, s.w.t = t, t
			if c.limited {
				if _, err := s.pool.Exec(context.Background(), `INSERT INTO import_file_calls (user_id)
 SELECT $1 FROM generate_series(1, $2)`, s.w.owner, imports.HourlyFileCalls); err != nil {
					t.Fatalf("seed the hourly log: %v", err)
				}
				t.Cleanup(func() {
					_, _ = s.pool.Exec(context.Background(), `DELETE FROM import_file_calls WHERE user_id = $1`, s.w.owner)
				})
			}
			ct, body := "application/json", []byte(`{"project":"`+s.project.String()+`","importId":"held"}`)
			held := len(body) - 3
			if c.multipart {
				ct, body = importMultipart(t, `{}`, s.manifest(s.importID()))
				held = bytes.Index(body, []byte(`{"schema"`))
				if held < 0 {
					t.Fatal("the file is not in the body")
				}
			}
			conn, err := net.Dial("tcp", s.addr)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = conn.Close() }()
			head := fmt.Sprintf("POST %s HTTP/1.1\r\nHost: %s\r\n"+c.headers+"Content-Type: %s\r\nContent-Length: %d\r\n\r\n",
				c.path, s.addr, c.key, ct, len(body))
			if _, err := io.WriteString(conn, head); err != nil {
				t.Fatal(err)
			}
			if _, err := conn.Write(body[:held]); err != nil {
				t.Fatal(err)
			}
			rc := &rawCall{t: t, conn: conn, br: bufio.NewReader(conn)}
			a, resp := rc.response()
			if a.status != c.status || a.code() != c.code {
				t.Fatalf("%d %s, want %d %s", a.status, a.body, c.status, c.code)
			}
			// http.ReadResponse moves a Connection: close header into Close.
			if !resp.Close {
				t.Error("the refusal of an unread body keeps the connection (no Connection: close)")
			}
		})
	}
}

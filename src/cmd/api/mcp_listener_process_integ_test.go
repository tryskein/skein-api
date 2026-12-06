package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"skein-api/internal/auth"
	"skein-api/internal/testsupport"
)

// processAdminEmail is the bootstrap admin of each process's database: with
// it the startup checks pass on an empty database (an admin is certain to
// appear for the common space).
const processAdminEmail = "admin@skein-process.test"

// streamEndBound is how soon after SIGTERM an open GET stream must end. The
// MCP listener's Shutdown deadline is shutdownTimeout minus
// mcpentry.HandlerExitGrace; a stream left to it ends only there, by Close.
const streamEndBound = 10 * time.Second

// buildAPIBinary compiles this package into a temporary directory.
func buildAPIBinary(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "skein-api")
	cmd := exec.Command("go", "build", "-o", bin, ".")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	return bin
}

// isolatedDatabase creates an empty database with the pg_trgm and vector
// extensions, dropped at cleanup, and returns its URL and a pool on it. The
// process migrates it itself; nothing is shared with other tests.
func isolatedDatabase(t *testing.T) (string, *pgxpool.Pool) {
	t.Helper()
	admin := testsupport.NewTestPool(t) // skips without TEST_DATABASE_URL
	name := "proctest_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:20]
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := admin.Exec(ctx, `CREATE DATABASE `+name+` TEMPLATE template0 ENCODING 'UTF8'`); err != nil {
		t.Fatalf("CREATE DATABASE %s: %v", name, err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if _, err := admin.Exec(ctx, `DROP DATABASE IF EXISTS `+name+` WITH (FORCE)`); err != nil {
			t.Errorf("cleanup: DROP DATABASE %s: %v", name, err)
		}
	})
	u, err := url.Parse(os.Getenv(testsupport.TestDatabaseURL))
	if err != nil {
		t.Fatalf("parsing %s: %v", testsupport.TestDatabaseURL, err)
	}
	u.Path = "/" + name
	pool, err := pgxpool.New(ctx, u.String())
	if err != nil {
		t.Fatalf("connect %s: %v", name, err)
	}
	t.Cleanup(pool.Close)
	for _, ext := range []string{"pg_trgm", "vector"} {
		if _, err := pool.Exec(ctx, `CREATE EXTENSION IF NOT EXISTS `+ext); err != nil {
			t.Fatalf("CREATE EXTENSION %s on %s: %v", ext, name, err)
		}
	}
	return u.String(), pool
}

// reservedPorts holds n TCP listeners at once, so their ports differ from
// each other whatever else is bound on the host.
func reservedPorts(t *testing.T, n int) ([]net.Listener, []string) {
	t.Helper()
	lns := make([]net.Listener, 0, n)
	ports := make([]string, 0, n)
	for range n {
		ln, err := net.Listen("tcp", ":0")
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		t.Cleanup(func() { _ = ln.Close() })
		_, port, _ := net.SplitHostPort(ln.Addr().String())
		lns, ports = append(lns, ln), append(ports, port)
	}
	return lns, ports
}

// apiProcess is a running skein-api binary.
type apiProcess struct {
	cmd    *exec.Cmd
	out    *lockedBuffer
	exited chan struct{}
	err    error
}

// startAPIProcess starts bin on the internal port port and the MCP port
// mcpPort, with the public API off; extraEnv comes last, so a variable in it
// overrides the same one set here.
func startAPIProcess(t *testing.T, bin, dbURL, port, mcpPort string, extraEnv ...string) *apiProcess {
	t.Helper()
	migrations, err := filepath.Abs(filepath.Join("..", "..", "migrations"))
	if err != nil {
		t.Fatal(err)
	}
	p := &apiProcess{cmd: exec.Command(bin), out: &lockedBuffer{}, exited: make(chan struct{})}
	p.cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + os.Getenv("HOME"),
		"DATABASE_URL=" + dbURL,
		"SKEIN_INTERNAL_SECRET=" + wiringInternalSecret,
		"SKEIN_AGENT_PUBLIC_URL=http://skein-process.test",
		"ENVIRONMENT=development",
		"PORT=" + port,
		"SKEIN_MCP_PORT=" + mcpPort,
		"SKEIN_PUBLIC_API_ENABLED=false",
		"MIGRATIONS_PATH=" + migrations,
		"SKEIN_INITIAL_ADMIN_EMAIL=" + processAdminEmail,
		"SKEIN_INITIAL_ADMIN_PASSWORD=process-test-password",
	}
	p.cmd.Env = append(p.cmd.Env, extraEnv...)
	p.cmd.Stdout, p.cmd.Stderr = p.out, p.out
	if err := p.cmd.Start(); err != nil {
		t.Fatalf("start skein-api: %v", err)
	}
	go func() { p.err = p.cmd.Wait(); close(p.exited) }()
	t.Cleanup(func() {
		select {
		case <-p.exited:
		default:
			_ = p.cmd.Process.Signal(syscall.SIGTERM)
			select {
			case <-p.exited:
			case <-time.After(40 * time.Second):
				_ = p.cmd.Process.Kill()
				<-p.exited
			}
		}
	})
	return p
}

// waitExit waits for the process to exit, at most d.
func (p *apiProcess) waitExit(t *testing.T, d time.Duration, what string) {
	t.Helper()
	select {
	case <-p.exited:
	case <-time.After(d):
		t.Fatalf("the process did not exit %s within %v; output:\n%s", what, d, p.out.take())
	}
}

func request(method, port, path string, body []byte, set func(http.Header)) int {
	req, err := http.NewRequest(method, "http://127.0.0.1:"+port+path, bytes.NewReader(body))
	if err != nil {
		return 0
	}
	if set != nil {
		set(req.Header)
	}
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		return 0
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

// mcpHeaders sets the key and the headers of a streamable HTTP POST.
func mcpHeaders(key, session string) func(http.Header) {
	return func(h http.Header) {
		h.Set(auth.HeaderAPIKey, key)
		h.Set("Content-Type", "application/json")
		h.Set("Accept", "application/json, text/event-stream")
		if session != "" {
			h.Set("Mcp-Session-Id", session)
		}
	}
}

// TestMCPListenerProcess_PortTakenOrServed — matrix row 27 (SC-009, INV-7,
// P-7) and the process side of row 24 (SC-007): the built binary, each run on
// a database of its own, with one reserved SKEIN_MCP_PORT that differs from
// the internal port. With that port taken the process exits non-zero with
// the Error of the bind. With the same port free, /healthz and /ready of the
// internal port succeed, the MCP port is the listener's (/mcp without a key
// is 401, /healthz there is 404), the internal port serves no /mcp and the
// public and operator API ports, enabled in this case, answer HTTP; then
// SIGTERM with an open GET stream ends the stream cleanly and quickly and the
// process exits 0. The order "no early readiness" is proven by
// TestStartServers_OrderAndOutcome, not here.
func TestMCPListenerProcess_PortTakenOrServed(t *testing.T) {
	testsupport.NewTestPool(t) // skips without TEST_DATABASE_URL
	bin := buildAPIBinary(t)
	lns, ports := reservedPorts(t, 5)
	mcpLn, mcpPort := lns[0], ports[0]
	takenCasePort, freeCasePort := ports[1], ports[2]
	publicPort, operatorPort := ports[3], ports[4]
	for _, ln := range lns[1:] {
		_ = ln.Close()
	}

	t.Run("port taken", func(t *testing.T) {
		dbURL, _ := isolatedDatabase(t)
		p := startAPIProcess(t, bin, dbURL, takenCasePort, mcpPort)
		p.waitExit(t, 2*time.Minute, "with its MCP port taken")
		output := p.out.take()
		if p.err == nil || p.cmd.ProcessState.ExitCode() == 0 {
			t.Errorf("exit = %v, want a non-zero code; output:\n%s", p.err, output)
		}
		found := false
		for line := range strings.SplitSeq(output, "\n") {
			var rec map[string]any
			if json.Unmarshal([]byte(line), &rec) != nil {
				continue
			}
			msg, _ := rec["msg"].(string)
			errText, _ := rec["error"].(string)
			if rec["level"] == "ERROR" && msg == "HTTP server error" &&
				strings.Contains(errText, "MCP listener") && strings.Contains(errText, mcpPort) {
				found = true
			}
		}
		if !found {
			t.Errorf("no Error line of the MCP bind on port %s; output:\n%s", mcpPort, output)
		}
	})

	if err := mcpLn.Close(); err != nil {
		t.Fatalf("release the MCP port: %v", err)
	}

	t.Run("port free, then SIGTERM with an open stream", func(t *testing.T) {
		dbURL, pool := isolatedDatabase(t)
		p := startAPIProcess(t, bin, dbURL, freeCasePort, mcpPort,
			"SKEIN_PUBLIC_API_ENABLED=true",
			"SKEIN_PUBLIC_API_PORT="+publicPort,
			"SKEIN_OPERATOR_API_ENABLED=true",
			"SKEIN_OPERATOR_API_PORT="+operatorPort,
			"SKEIN_OPERATOR_API_KEY=process-test-operator-key")
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		for request(http.MethodGet, freeCasePort, "/healthz", nil, nil) != http.StatusOK ||
			request(http.MethodGet, freeCasePort, "/ready", nil, nil) != http.StatusOK {
			select {
			case <-p.exited:
				t.Fatalf("the process exited (%v) before it was ready; output:\n%s", p.err, p.out.take())
			case <-ctx.Done():
				t.Fatalf("/healthz and /ready did not succeed; output:\n%s", p.out.take())
			case <-time.After(100 * time.Millisecond):
			}
		}
		initialize := []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18",` +
			`"capabilities":{},"clientInfo":{"name":"process-test","version":"1"}}}`)
		noKey := func(h http.Header) {
			h.Set("Content-Type", "application/json")
			h.Set("Accept", "application/json, text/event-stream")
		}
		if got := request(http.MethodPost, mcpPort, "/mcp", initialize, noKey); got != http.StatusUnauthorized {
			t.Errorf("POST /mcp without a key on the MCP port %s = %d, want the listener's 401", mcpPort, got)
		}
		if got := request(http.MethodGet, mcpPort, "/healthz", nil, nil); got != http.StatusNotFound {
			t.Errorf("GET /healthz on the MCP port %s = %d, want 404: the internal port answers there", mcpPort, got)
		}
		if got := request(http.MethodPost, freeCasePort, "/mcp", initialize, noKey); got != http.StatusNotFound {
			t.Errorf("POST /mcp on the internal port %s = %d, want 404", freeCasePort, got)
		}
		// The servers started beside the listener: each of their ports
		// answers HTTP once the internal port is ready.
		for _, srv := range []struct{ name, port string }{{"public API", publicPort}, {"operator API", operatorPort}} {
			if got := request(http.MethodGet, srv.port, "/", nil, nil); got == 0 {
				t.Errorf("the %s port %s does not answer HTTP; output:\n%s", srv.name, srv.port, p.out.take())
			}
		}

		var admin uuid.UUID
		if err := pool.QueryRow(ctx, `SELECT id FROM users WHERE email = $1`, processAdminEmail).Scan(&admin); err != nil {
			t.Fatalf("the bootstrap admin: %v; output:\n%s", err, p.out.take())
		}
		key, prefix, hash, err := auth.GenerateAPIKey(auth.MinBcryptCost)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := testsupport.CreateOwnerKey(ctx, pool, admin, "process test", prefix, hash); err != nil {
			t.Fatalf("create a key: %v", err)
		}

		mcpURL := "http://127.0.0.1:" + mcpPort + "/mcp"
		post := func(session string, body []byte) *http.Response {
			t.Helper()
			req, err := http.NewRequest(http.MethodPost, mcpURL, bytes.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			mcpHeaders(key, session)(req.Header)
			resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
			if err != nil {
				t.Fatalf("POST /mcp: %v", err)
			}
			_ = resp.Body.Close()
			return resp
		}
		init := post("", initialize)
		sid := init.Header.Get("Mcp-Session-Id")
		if init.StatusCode != http.StatusOK || sid == "" {
			t.Fatalf("initialize = %d, session %q; output:\n%s", init.StatusCode, sid, p.out.take())
		}
		post(sid, []byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`))

		req, err := http.NewRequest(http.MethodGet, mcpURL, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set(auth.HeaderAPIKey, key)
		req.Header.Set("Accept", "text/event-stream")
		req.Header.Set("Mcp-Session-Id", sid)
		tr := &http.Transport{}
		t.Cleanup(tr.CloseIdleConnections)
		stream, err := (&http.Client{Transport: tr}).Do(req)
		if err != nil {
			t.Fatalf("GET stream: %v", err)
		}
		t.Cleanup(func() { _ = stream.Body.Close() })
		if stream.StatusCode != http.StatusOK {
			t.Fatalf("GET stream = %d, want 200", stream.StatusCode)
		}
		streamEnd := make(chan error, 1)
		go func() {
			scanner := bufio.NewScanner(stream.Body)
			for scanner.Scan() {
			}
			streamEnd <- scanner.Err()
		}()

		if err := p.cmd.Process.Signal(syscall.SIGTERM); err != nil {
			t.Fatalf("SIGTERM: %v", err)
		}
		signalled := time.Now()
		select {
		case err := <-streamEnd:
			if err != nil {
				t.Errorf("the GET stream ended with a read error %v after SIGTERM, want a clean end of the body", err)
			}
		case <-time.After(streamEndBound):
			t.Errorf("the GET stream is still open %v after SIGTERM", streamEndBound)
		}
		p.waitExit(t, shutdownTimeout+15*time.Second, "after SIGTERM")
		if p.err != nil || p.cmd.ProcessState.ExitCode() != 0 {
			t.Errorf("exit after SIGTERM = %v (code %d, %v after the signal), want 0; output:\n%s",
				p.err, p.cmd.ProcessState.ExitCode(), time.Since(signalled), p.out.take())
		}
	})
}

package main

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"skein-api/internal/testsupport"
)

// defaultMCPPort is the default of SKEIN_MCP_PORT; the test's port is never it.
const defaultMCPPort = "5104"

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

// freeNonDefaultPort returns a TCP port free at the moment of the call, other than the
// default MCP port.
func freeNonDefaultPort(t *testing.T) string {
	t.Helper()
	for {
		ln, err := net.Listen("tcp", ":0")
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		_, port, _ := net.SplitHostPort(ln.Addr().String())
		_ = ln.Close()
		if port != defaultMCPPort {
			return port
		}
	}
}

// apiProcess is a running skein-api binary.
type apiProcess struct {
	cmd    *exec.Cmd
	out    *lockedBuffer
	exited chan struct{}
	err    error
}

func startAPIProcess(t *testing.T, bin, port, mcpPort string) *apiProcess {
	t.Helper()
	migrations, err := filepath.Abs(filepath.Join("..", "..", "migrations"))
	if err != nil {
		t.Fatal(err)
	}
	p := &apiProcess{cmd: exec.Command(bin), out: &lockedBuffer{}, exited: make(chan struct{})}
	p.cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + os.Getenv("HOME"),
		"DATABASE_URL=" + os.Getenv(testsupport.TestDatabaseURL),
		"SKEIN_INTERNAL_SECRET=" + wiringInternalSecret,
		"SKEIN_AGENT_PUBLIC_URL=http://skein-process.test",
		"ENVIRONMENT=development",
		"PORT=" + port,
		"SKEIN_MCP_PORT=" + mcpPort,
		"SKEIN_PUBLIC_API_ENABLED=false",
		"MIGRATIONS_PATH=" + migrations,
	}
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

func probe(port, path string) int {
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get("http://127.0.0.1:" + port + path)
	if err != nil {
		return 0
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

// TestMCPListenerProcess_PortTakenOrServed — matrix row 27 (SC-009, INV-7,
// P-7): the built binary with a non-default SKEIN_MCP_PORT. With that port
// taken the process exits non-zero with the Error of the bind and never
// answers /ready with success; with it free, /healthz and /ready succeed,
// that port accepts connections and the default one does not.
func TestMCPListenerProcess_PortTakenOrServed(t *testing.T) {
	testsupport.NewTestPool(t) // skips without TEST_DATABASE_URL
	bin := buildAPIBinary(t)

	t.Run("port taken", func(t *testing.T) {
		port, mcpPort := freeNonDefaultPort(t), freeNonDefaultPort(t)
		taken, err := net.Listen("tcp", ":"+mcpPort)
		if err != nil {
			t.Fatalf("take the MCP port: %v", err)
		}
		defer taken.Close()

		p := startAPIProcess(t, bin, port, mcpPort)
		readyOK := false
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
	wait:
		for {
			select {
			case <-p.exited:
				break wait
			case <-ctx.Done():
				t.Fatalf("the process did not exit with its MCP port taken; output:\n%s", p.out.take())
			case <-time.After(50 * time.Millisecond):
				if probe(port, "/ready") == http.StatusOK {
					readyOK = true
				}
			}
		}
		output := p.out.take()
		if p.err == nil || p.cmd.ProcessState.ExitCode() == 0 {
			t.Errorf("exit = %v, want a non-zero code; output:\n%s", p.err, output)
		}
		if readyOK {
			t.Errorf("/ready answered 200 although the MCP port was taken")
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

	t.Run("port free", func(t *testing.T) {
		port, mcpPort := freeNonDefaultPort(t), freeNonDefaultPort(t)
		p := startAPIProcess(t, bin, port, mcpPort)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		for probe(port, "/healthz") != http.StatusOK || probe(port, "/ready") != http.StatusOK {
			select {
			case <-p.exited:
				t.Fatalf("the process exited (%v) before it was ready; output:\n%s", p.err, p.out.take())
			case <-ctx.Done():
				t.Fatalf("/healthz and /ready did not succeed; output:\n%s", p.out.take())
			case <-time.After(100 * time.Millisecond):
			}
		}
		conn, err := net.DialTimeout("tcp", "127.0.0.1:"+mcpPort, 2*time.Second)
		if err != nil {
			t.Errorf("the MCP port %s accepts no connection: %v", mcpPort, err)
		} else {
			_ = conn.Close()
		}
		if conn, err := net.DialTimeout("tcp", "127.0.0.1:"+defaultMCPPort, 2*time.Second); err == nil {
			_ = conn.Close()
			t.Errorf("the default MCP port %s accepts connections; the listener ignored SKEIN_MCP_PORT=%s", defaultMCPPort, mcpPort)
		}
	})
}

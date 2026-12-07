package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"skein-api/internal/auth"
	"skein-api/internal/testsupport"
)

// TestInitialAPIKeyProcess — SKEIN_INITIAL_API_KEY in the built binary, the
// way an automated check starts a fresh server: an empty database, the
// initial admin and the key in the environment, and nobody to issue a key in
// the UI. The key must open /mcp at once — initialize and tools/list answer.
// A value of the wrong shape stops the process before it serves, and the
// output names the variable without carrying the value.
func TestInitialAPIKeyProcess(t *testing.T) {
	testsupport.NewTestPool(t) // skips without TEST_DATABASE_URL
	bin := buildAPIBinary(t)
	lns, ports := reservedPorts(t, 2)
	for _, ln := range lns {
		_ = ln.Close()
	}
	port, mcpPort := ports[0], ports[1]

	t.Run("empty database: the key opens /mcp", func(t *testing.T) {
		dbURL, _ := isolatedDatabase(t)
		key, _, _, err := auth.GenerateAPIKey(auth.MinBcryptCost)
		if err != nil {
			t.Fatal(err)
		}
		p := startAPIProcess(t, bin, dbURL, port, mcpPort, "SKEIN_INITIAL_API_KEY="+key)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		for request(http.MethodGet, port, "/ready", nil, nil) != http.StatusOK {
			select {
			case <-p.exited:
				t.Fatalf("the process exited (%v) before it was ready; output:\n%s", p.err, p.out.take())
			case <-ctx.Done():
				t.Fatalf("/ready did not succeed; output:\n%s", p.out.take())
			case <-time.After(100 * time.Millisecond):
			}
		}

		post := func(session string, body string) (*http.Response, []byte) {
			t.Helper()
			req, err := http.NewRequest(http.MethodPost, "http://127.0.0.1:"+mcpPort+"/mcp", bytes.NewReader([]byte(body)))
			if err != nil {
				t.Fatal(err)
			}
			mcpHeaders(key, session)(req.Header)
			resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
			if err != nil {
				t.Fatalf("POST /mcp: %v", err)
			}
			defer resp.Body.Close()
			raw, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatalf("read the /mcp answer: %v", err)
			}
			return resp, raw
		}
		init, raw := post("", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18",`+
			`"capabilities":{},"clientInfo":{"name":"initial-key-test","version":"1"}}}`)
		sid := init.Header.Get("Mcp-Session-Id")
		if init.StatusCode != http.StatusOK || sid == "" {
			t.Fatalf("initialize with the initial key = %d, session %q; body %s; output:\n%s",
				init.StatusCode, sid, raw, p.out.take())
		}
		post(sid, `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
		list, raw := post(sid, `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`)
		if list.StatusCode != http.StatusOK {
			t.Fatalf("tools/list with the initial key = %d; body %s", list.StatusCode, raw)
		}
		var answer struct {
			Error  any `json:"error"`
			Result struct {
				Tools []struct {
					Name string `json:"name"`
				} `json:"tools"`
			} `json:"result"`
		}
		if err := json.Unmarshal(raw, &answer); err != nil {
			t.Fatalf("tools/list answer is not JSON: %v\n%s", err, raw)
		}
		if answer.Error != nil || len(answer.Result.Tools) == 0 {
			t.Fatalf("tools/list: error %v, %d tools; want the tool list", answer.Error, len(answer.Result.Tools))
		}
		if body := key[len(auth.APIKeyTag):]; strings.Contains(p.out.take(), body) {
			t.Error("the process output carries the initial key")
		}
	})

	t.Run("malformed value stops startup", func(t *testing.T) {
		// "!" is outside base64url; the body must not reach the output.
		const malformed = "ska_ProcessSecretBody0123!"
		p := startAPIProcess(t, bin, "postgres://skein:unused@127.0.0.1:1/unused?sslmode=disable", port, mcpPort,
			"SKEIN_INITIAL_API_KEY="+malformed)
		p.waitExit(t, time.Minute, "with a malformed SKEIN_INITIAL_API_KEY")
		output := p.out.take()
		if p.err == nil || p.cmd.ProcessState.ExitCode() == 0 {
			t.Errorf("exit = %v, want a non-zero code; output:\n%s", p.err, output)
		}
		if !strings.Contains(output, "SKEIN_INITIAL_API_KEY") {
			t.Errorf("the output does not name SKEIN_INITIAL_API_KEY:\n%s", output)
		}
		if strings.Contains(output, "ProcessSecretBody") {
			t.Errorf("the output carries the value:\n%s", output)
		}
	})
}

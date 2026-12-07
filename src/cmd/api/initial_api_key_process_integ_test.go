package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"

	"skein-api/internal/apikeys"
	"skein-api/internal/auth"
	"skein-api/internal/testsupport"
)

// TestInitialAPIKeyProcess — SKEIN_INITIAL_API_KEY in the built binary, the
// way an automated check starts a fresh server: an empty database, the
// initial admin and the key in the environment, and nobody to issue a key in
// the UI. The key must open /mcp at once — initialize and tools/list answer.
// A value of the wrong shape stops the process before it serves, and the
// output names the variable without carrying the value. The key is an
// ordinary one: it takes the instance default lifetime and, once revoked,
// is not issued again by a restart with the same environment.
func TestInitialAPIKeyProcess(t *testing.T) {
	testsupport.NewTestPool(t) // skips without TEST_DATABASE_URL
	bin := buildAPIBinary(t)
	lns, ports := reservedPorts(t, 2)
	for _, ln := range lns {
		_ = ln.Close()
	}
	port, mcpPort := ports[0], ports[1]

	t.Run("empty database: the key opens /mcp", func(t *testing.T) {
		dbURL, pool := isolatedDatabase(t)
		key, _, _, err := auth.GenerateAPIKey(auth.MinBcryptCost)
		if err != nil {
			t.Fatal(err)
		}
		// Production, as the default ENVIRONMENT is, and an instance default
		// lifetime unlike the maximum: the key must take the default.
		const defaultTTL = 36 * time.Hour
		env := []string{
			"ENVIRONMENT=production", "SKEIN_AGENT_PUBLIC_URL=https://skein-process.test",
			"SKEIN_API_KEY_DEFAULT_TTL=36h", "SKEIN_INITIAL_API_KEY=" + key,
		}
		p := startAPIProcess(t, bin, dbURL, port, mcpPort, env...)
		waitReady(t, p, port)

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
		const initialize = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18",` +
			`"capabilities":{},"clientInfo":{"name":"initial-key-test","version":"1"}}}`
		init, raw := post("", initialize)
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

		// The key is an ordinary key of the admin: listed with the instance
		// default lifetime, and revocable.
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		var adminID uuid.UUID
		if err := pool.QueryRow(ctx, `SELECT id FROM users WHERE email = $1`, processAdminEmail).Scan(&adminID); err != nil {
			t.Fatalf("the initial admin: %v", err)
		}
		store := apikeys.New(pool)
		keys, err := store.ListByUser(ctx, adminID)
		if err != nil {
			t.Fatal(err)
		}
		if len(keys) != 1 || keys[0].Label != auth.InitialAPIKeyLabel || keys[0].Grant.ExpiresAt == nil {
			t.Fatalf("the admin's keys = %+v, want the one initial key with an expiry", keys)
		}
		if lifetime := keys[0].Grant.ExpiresAt.Sub(keys[0].CreatedAt); lifetime < defaultTTL-time.Minute || lifetime > defaultTTL+time.Minute {
			t.Errorf("the initial key lives %v, want the instance default %v", lifetime, defaultTTL)
		}
		if err := store.Revoke(ctx, adminID, keys[0].ID); err != nil {
			t.Fatalf("revoke the initial key: %v", err)
		}

		// A restart with the same environment does not issue the key again.
		if err := p.cmd.Process.Signal(syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
		p.waitExit(t, 40*time.Second, "after SIGTERM")
		output := p.out.take()
		restarted := startAPIProcess(t, bin, dbURL, port, mcpPort, env...)
		waitReady(t, restarted, port)
		if resp, raw := post("", initialize); resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("initialize with the revoked key after a restart = %d, want 401; body %s", resp.StatusCode, raw)
		}
		keys, err = store.ListByUser(ctx, adminID)
		if err != nil {
			t.Fatal(err)
		}
		if len(keys) != 1 || keys[0].RevokedAt == nil {
			t.Errorf("after the restart the admin's keys = %+v, want only the revoked initial key", keys)
		}
		output += restarted.out.take()
		if !strings.Contains(output, "SKEIN_INITIAL_API_KEY is ignored") {
			t.Errorf("the restart did not warn that SKEIN_INITIAL_API_KEY was ignored; output:\n%s", output)
		}
		if body := key[len(auth.APIKeyTag):]; strings.Contains(output, body) {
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

// waitReady waits until the process answers /ready, at most two minutes.
func waitReady(t *testing.T, p *apiProcess, port string) {
	t.Helper()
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
}

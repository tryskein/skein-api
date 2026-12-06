package main

// mcp_listener_integ_test.go — the MCP listener as buildRouter assembles it,
// over a real database (skipped without TEST_DATABASE_URL): the MCP session
// lifecycle with a key in either header (matrix row 12), the credential
// classification and its log lines (row 13), forged service headers (row 14)
// and the task-monitor routes (row 17). The DB-free rows of the listener and
// the log helpers are in mcp_listener_test.go.

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	mcpgo "github.com/mark3labs/mcp-go/mcp"

	"skein-api/internal/auth"
	"skein-api/internal/monitorcreds"
	"skein-api/internal/testsupport"
)

// listenerOAuthIssuer is the authorization server the DB-backed listener is
// configured with, so its 401 carries a challenge.
const listenerOAuthIssuer = "https://iden.test/realms/skein"

// listenerStack is the production build over a real database with OAuth
// discovery on, its service log captured, and a second owner with a key and a
// project of their own.
type listenerStack struct {
	*wiringStack
	logs         *lockedBuffer
	ownerName    string
	other        uuid.UUID
	otherName    string
	otherKey     string
	otherProject uuid.UUID
	challenge    string
}

func newListenerStack(t *testing.T) *listenerStack {
	t.Helper()
	t.Setenv("SKEIN_OAUTH_AUTHORIZATION_SERVERS", listenerOAuthIssuer)
	logs := captureServiceLog(t)
	ws := newWiringStack(t)
	ctx := context.Background()

	var ownerName string
	if err := ws.pool.QueryRow(ctx, `SELECT username FROM users WHERE id = $1`, ws.owner).Scan(&ownerName); err != nil {
		t.Fatalf("read the owner's username: %v", err)
	}
	other, otherName := testsupport.SeedUser(t, ws.pool, "user")
	otherProject, _ := testsupport.SeedProject(t, ws.pool, other, "mlo")
	plain, prefix, hash, err := auth.GenerateAPIKey(auth.MinBcryptCost)
	if err != nil {
		t.Fatalf("GenerateAPIKey: %v", err)
	}
	keyID, _, err := testsupport.CreateOwnerKey(ctx, ws.pool, other, "listener test", prefix, hash)
	if err != nil {
		t.Fatalf("create the second owner's key: %v", err)
	}
	t.Cleanup(func() {
		_, _ = ws.pool.Exec(context.Background(), `DELETE FROM api_keys WHERE id = $1`, keyID)
		_, _ = ws.pool.Exec(context.Background(), `DELETE FROM agents WHERE user_id = $1`, other)
	})
	logs.take()
	return &listenerStack{
		wiringStack: ws, logs: logs, ownerName: ownerName,
		other: other, otherName: otherName, otherKey: plain, otherProject: otherProject,
		challenge: `Bearer resource_metadata="http://skein-wiring.test/.well-known/oauth-protected-resource/mcp"`,
	}
}

// jsonRPC is the body of one JSON-RPC request.
func jsonRPC(t *testing.T, method string, params any) []byte {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return raw
}

func initializeParams(version string) map[string]any {
	return map[string]any{
		"protocolVersion": version,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "listener-test", "version": "1"},
	}
}

// send serves one request on the listener: method and path, the JSON-RPC
// body (nil for none), the headers set adds, and the session id when not
// empty.
func (s *listenerStack) send(method, path string, body []byte, session string, set func(http.Header)) *httptest.ResponseRecorder {
	s.t.Helper()
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json, text/event-stream")
	if session != "" {
		req.Header.Set("Mcp-Session-Id", session)
	}
	if set != nil {
		set(req.Header)
	}
	rec := httptest.NewRecorder()
	s.mcpRouter.ServeHTTP(rec, req)
	return rec
}

// rpcResult decodes a 200 JSON-RPC answer and fails on a JSON-RPC error.
func rpcResult(t *testing.T, rec *httptest.ResponseRecorder, what string) map[string]any {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("%s = %d, want 200; body %s", what, rec.Code, rec.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("%s: response is not JSON: %v\n%s", what, err, rec.Body.String())
	}
	if out["error"] != nil {
		t.Fatalf("%s: JSON-RPC error %v", what, out["error"])
	}
	result, _ := out["result"].(map[string]any)
	if result == nil {
		t.Fatalf("%s: no result: %v", what, out)
	}
	return result
}

// whoami is the result of skein_whoami in session, sent with the headers set
// adds: the caller's username and the sorted ids of the projects it sees.
type whoami struct {
	Username string
	Role     string
	IsAdmin  bool
	Projects []string
}

func (s *listenerStack) whoami(session string, set func(http.Header)) whoami {
	s.t.Helper()
	result := rpcResult(s.t, s.send(http.MethodPost, "/mcp",
		jsonRPC(s.t, "tools/call", map[string]any{"name": "skein_whoami", "arguments": map[string]any{}}),
		session, set), "skein_whoami")
	content, _ := result["content"].([]any)
	if len(content) == 0 {
		s.t.Fatalf("skein_whoami: no content: %v", result)
	}
	text, _ := content[0].(map[string]any)["text"].(string)
	var w struct {
		User struct {
			Username string `json:"username"`
			Role     string `json:"role"`
		} `json:"user"`
		IsAdmin  bool `json:"isAdmin"`
		Projects []struct {
			ID string `json:"id"`
		} `json:"projects"`
	}
	if err := json.Unmarshal([]byte(text), &w); err != nil {
		s.t.Fatalf("skein_whoami: %v\n%s", err, text)
	}
	out := whoami{Username: w.User.Username, Role: w.User.Role, IsAdmin: w.IsAdmin}
	for _, p := range w.Projects {
		out.Projects = append(out.Projects, p.ID)
	}
	sort.Strings(out.Projects)
	return out
}

// open sends initialize without a session id with the headers set adds and
// returns the issued session id.
func (s *listenerStack) open(set func(http.Header)) (string, map[string]any) {
	s.t.Helper()
	rec := s.send(http.MethodPost, "/mcp", jsonRPC(s.t, "initialize", initializeParams("2025-06-18")), "", set)
	result := rpcResult(s.t, rec, "initialize")
	sid := rec.Header().Get("Mcp-Session-Id")
	if sid == "" {
		s.t.Fatalf("initialize issued no Mcp-Session-Id")
	}
	return sid, result
}

func nativeKeyOf(key string) func(http.Header) {
	return func(h http.Header) { h.Set(auth.HeaderAPIKey, key) }
}

func bearerOf(key string) func(http.Header) {
	return func(h http.Header) { h.Set("Authorization", "Bearer "+key) }
}

// ---- row 12 -----------------------------------------------------------------

// TestMCPListener_SessionLifecycle — matrix row 12 (SC-001, US-1): on the
// assembled listener, with the key in X-Skein-Api-Key and separately in
// Authorization: Bearer, initialize → tools/list → a tool call → the GET
// stream → DELETE all work; the session id is issued and accepted, and
// initialize answers with the protocol revision Setup offers. After DELETE
// the same well-formed id is served again (D7: the id is not revoked) and a
// malformed id is 404.
func TestMCPListener_SessionLifecycle(t *testing.T) {
	s := newListenerStack(t)
	srv := httptest.NewServer(s.mcpRouter)
	t.Cleanup(srv.Close)

	do := func(method, session string, body []byte, accept string, set func(http.Header)) *http.Response {
		t.Helper()
		req, err := http.NewRequest(method, srv.URL+"/mcp", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		req.Header.Set("Accept", accept)
		if session != "" {
			req.Header.Set("Mcp-Session-Id", session)
		}
		set(req.Header)
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatalf("%s /mcp: %v", method, err)
		}
		return resp
	}
	decode := func(resp *http.Response, what string) map[string]any {
		t.Helper()
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s = %d, want 200", what, resp.StatusCode)
		}
		var out map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if out["error"] != nil {
			t.Fatalf("%s: JSON-RPC error %v", what, out["error"])
		}
		result, _ := out["result"].(map[string]any)
		return result
	}

	offered := mcpgo.LATEST_LEGACY_PROTOCOL_VERSION
	for _, cred := range []struct {
		name string
		set  func(http.Header)
	}{
		{"native header", nativeKeyOf(s.key)},
		{"bearer", bearerOf(s.key)},
	} {
		t.Run(cred.name, func(t *testing.T) {
			const accept = "application/json, text/event-stream"
			resp := do(http.MethodPost, "", jsonRPC(t, "initialize", initializeParams(offered)), accept, cred.set)
			sid := resp.Header.Get("Mcp-Session-Id")
			result := decode(resp, "initialize")
			if sid == "" {
				t.Fatalf("initialize issued no Mcp-Session-Id")
			}
			got, _ := result["protocolVersion"].(string)
			if got != offered || !slices.Contains(mcpgo.LegacyProtocolVersions(), got) {
				t.Errorf("initialize protocolVersion = %q, want %q (offered by Setup)", got, offered)
			}

			listed := decode(do(http.MethodPost, sid, jsonRPC(t, "tools/list", map[string]any{}), accept, cred.set), "tools/list")
			tools, _ := listed["tools"].([]any)
			var names []string
			for _, tool := range tools {
				name, _ := tool.(map[string]any)["name"].(string)
				names = append(names, name)
			}
			if !slices.Contains(names, "skein_whoami") {
				t.Errorf("tools/list lacks skein_whoami: %v", names)
			}

			called := decode(do(http.MethodPost, sid, jsonRPC(t, "tools/call",
				map[string]any{"name": "skein_whoami", "arguments": map[string]any{}}), accept, cred.set), "tools/call")
			content, _ := called["content"].([]any)
			if len(content) == 0 || !strings.Contains(content[0].(map[string]any)["text"].(string), `"`+s.ownerName+`"`) {
				t.Errorf("skein_whoami does not name the key's owner %s: %v", s.ownerName, called)
			}

			ctx, cancel := context.WithCancel(context.Background())
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/mcp", nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Accept", "text/event-stream")
			req.Header.Set("Mcp-Session-Id", sid)
			cred.set(req.Header)
			stream, err := srv.Client().Do(req)
			if err != nil {
				cancel()
				t.Fatalf("GET /mcp stream: %v", err)
			}
			if stream.StatusCode != http.StatusOK || !strings.HasPrefix(stream.Header.Get("Content-Type"), "text/event-stream") {
				t.Errorf("GET stream = %d %q, want 200 text/event-stream", stream.StatusCode, stream.Header.Get("Content-Type"))
			}
			cancel()
			_ = stream.Body.Close()

			deleted := do(http.MethodDelete, sid, nil, accept, cred.set)
			_ = deleted.Body.Close()
			if deleted.StatusCode != http.StatusOK {
				t.Errorf("DELETE /mcp = %d, want 200", deleted.StatusCode)
			}
			// DELETE releases the replica's state but revokes nothing (D7: only
			// the id's format is checked), so the same id is served again; a
			// malformed id is the 404 case.
			again := decode(do(http.MethodPost, sid, jsonRPC(t, "tools/list", map[string]any{}), accept, cred.set),
				"tools/list with the id after DELETE")
			if tools, _ := again["tools"].([]any); len(tools) == 0 {
				t.Errorf("tools/list with the id after DELETE lists no tools: %v", again)
			}
			malformed := do(http.MethodPost, "not-a-session-id", jsonRPC(t, "tools/list", map[string]any{}), accept, cred.set)
			_ = malformed.Body.Close()
			if malformed.StatusCode != http.StatusNotFound {
				t.Errorf("tools/list with a malformed Mcp-Session-Id = %d, want 404", malformed.StatusCode)
			}
		})
	}
}

// ---- row 13 -----------------------------------------------------------------

const (
	sessionOpeningMsg = "mcp session opening"
	authRefusedMsg    = "mcp auth refused"
)

// expectOneInfo checks that the records of one request hold exactly one line
// of level Info or above, that it is msg at Information with want, and that
// it carries no session id, no mask unless masked is set, and none of the
// values.
func expectOneInfo(t *testing.T, records []logRecord, msg string, want map[string]string, masked string, values []string) {
	t.Helper()
	lines := atOrAbove(records, "INFO")
	if len(lines) != 1 {
		t.Fatalf("want exactly one line of level Information or above, got %d: %v", len(lines), lines)
	}
	l := lines[0]
	w := map[string]string{"level": "INFO", "msg": msg}
	for k, v := range want {
		w[k] = v
	}
	expectAttrs(t, l, w)
	forbidden := []string{"sessionId"}
	if masked == "" {
		forbidden = append(forbidden, "masked")
	} else {
		expectAttrs(t, l, map[string]string{"masked": masked})
	}
	expectNoneOf(t, l, forbidden, values)
}

// minCredentialBytes is the length below which a sent value is not taken as a
// credential by sentCredentials: a value that short (such as "ska_", left of
// a Bearer of tabs once the tabs are trimmed) is the prefix every key mask
// carries, not a secret.
const minCredentialBytes = 8

// sentCredentials returns the credential values set puts on a request: every
// X-Skein-Api-Key and Authorization value, and the token after the
// Authorization scheme, each with SP/HTAB trimmed.
func sentCredentials(set func(http.Header)) []string {
	h := http.Header{}
	set(h)
	var out []string
	keep := func(v string) {
		if v = strings.Trim(v, " \t"); len(v) >= minCredentialBytes {
			out = append(out, v)
		}
	}
	for _, v := range h.Values(auth.HeaderAPIKey) {
		keep(v)
	}
	for _, v := range h.Values("Authorization") {
		keep(v)
		if _, token, ok := strings.Cut(strings.Trim(v, " \t"), " "); ok {
			keep(token)
		}
	}
	return out
}

// expectNoCredentials reports every record, at any level, that holds one of
// the values (INV-9).
func expectNoCredentials(t *testing.T, records []logRecord, values []string) {
	t.Helper()
	for _, r := range records {
		expectNoneOf(t, r, nil, values)
	}
}

// TestMCPListener_CredentialOutcomesAndLog — matrix row 13 (SC-002, SC-010):
// one table of requests on the assembled listener; for each, the answer and
// the log record of that request, with every contract field of the record.
func TestMCPListener_CredentialOutcomesAndLog(t *testing.T) {
	s := newListenerStack(t)
	keyA, keyB := s.key, s.otherKey
	foreignSession := "refusal-session-5d1c"
	values := []string{keyA, keyB, foreignSession}

	t.Run("successes", func(t *testing.T) {
		for _, tc := range []struct {
			name, outcome, dropped string
			set                    func(http.Header)
		}{
			{"bearer only", "bearer", "false", bearerOf(keyA)},
			{"both equal", "both_matching", "false", func(h http.Header) {
				h.Set(auth.HeaderAPIKey, keyA)
				h.Set("Authorization", "Bearer "+keyA)
			}},
			{"bearer in another case", "bearer", "false", func(h http.Header) { h.Set("Authorization", "bearer "+keyA) }},
			{"empty native and bearer", "bearer", "false", func(h http.Header) {
				h.Set(auth.HeaderAPIKey, "")
				h.Set("Authorization", "Bearer "+keyA)
			}},
			{"native only", "native_header", "false", nativeKeyOf(keyA)},
			{"another scheme with another owner's valid key", "native_header", "true", func(h http.Header) {
				h.Set(auth.HeaderAPIKey, keyA)
				h.Set("Authorization", "Basic "+keyB)
			}},
			{"repeated foreign and native", "native_header", "true", func(h http.Header) {
				h.Set(auth.HeaderAPIKey, keyA)
				h.Add("Authorization", "Basic "+keyB)
				h.Add("Authorization", "Token "+keyB)
			}},
			{"non-ASCII bearer of 4 letters and native", "native_header", "true", func(h http.Header) {
				h.Set(auth.HeaderAPIKey, keyA)
				h.Set("Authorization", "Bearer ska_éééé")
			}},
			{"non-ASCII bearer of 8 letters and native", "native_header", "true", func(h http.Header) {
				h.Set(auth.HeaderAPIKey, keyA)
				h.Set("Authorization", "Bearer ska_éééééééé")
			}},
			{"bearer of tabs and native", "native_header", "true", func(h http.Header) {
				h.Set(auth.HeaderAPIKey, keyA)
				h.Set("Authorization", "Bearer ska_\t\t\t\t\t\t\t\t")
			}},
			{"empty and non-empty native", "native_header", "false", func(h http.Header) {
				h.Add(auth.HeaderAPIKey, "")
				h.Add(auth.HeaderAPIKey, keyA)
			}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				s.logs.take()
				sid, _ := s.open(tc.set)
				records := parseLog(t, s.logs.take())
				expectOneInfo(t, records, sessionOpeningMsg, map[string]string{
					"method": http.MethodPost, "path": "/mcp", "status": "200",
					"authOutcome": tc.outcome, "foreignBearerDropped": tc.dropped,
				}, "", append(slices.Clone(values), sid))
				expectNoCredentials(t, records, append(sentCredentials(tc.set), keyA, keyB))
				if got := s.whoami(sid, tc.set); got.Username != s.ownerName {
					t.Errorf("skein_whoami in the session = %s, want the native/Bearer key's owner %s", got.Username, s.ownerName)
				}
			})
		}
	})

	t.Run("request with an issued session stays at Debug", func(t *testing.T) {
		sid, _ := s.open(nativeKeyOf(keyA))
		s.logs.take()
		rpcResult(t, s.send(http.MethodPost, "/mcp", jsonRPC(t, "tools/list", map[string]any{}), sid, nativeKeyOf(keyA)), "tools/list")
		records := parseLog(t, s.logs.take())
		if lines := atOrAbove(records, "INFO"); len(lines) != 0 {
			t.Errorf("tools/list in a session wrote lines of level Information or above: %v", lines)
		}
		expectNoCredentials(t, records, []string{keyA, keyB})
		for _, msg := range []string{"mcp request", "mcp request completed"} {
			got := withMsg(records, msg)
			if len(got) != 1 || got[0]["level"] != "DEBUG" {
				t.Errorf("%q: want one Debug line, got %v", msg, got)
			}
		}
	})

	t.Run("refusals 400", func(t *testing.T) {
		const (
			conflict       = "X-Skein-Api-Key and Authorization carry different credentials"
			authzRepeated  = "Authorization was sent more than once"
			nativeRepeated = "X-Skein-Api-Key was sent more than once"
		)
		for _, tc := range []struct {
			name, method, outcome, reason string
			set                           func(http.Header)
		}{
			{"two different valid keys", http.MethodPost, "conflict", conflict, func(h http.Header) {
				h.Set(auth.HeaderAPIKey, keyA)
				h.Set("Authorization", "Bearer "+keyB)
			}},
			{"bearer with an inner tab and another native", http.MethodPost, "conflict", conflict, func(h http.Header) {
				h.Set(auth.HeaderAPIKey, keyB)
				h.Set("Authorization", "Bearer ska_abcd\tefgh")
			}},
			{"Authorization repeated with a key", http.MethodPost, "authorization_repeated", authzRepeated, func(h http.Header) {
				h.Add("Authorization", "Bearer "+keyA)
				h.Add("Authorization", "Bearer "+keyA)
			}},
			{"equal natives", http.MethodPost, "native_header_repeated", nativeRepeated, func(h http.Header) {
				h.Add(auth.HeaderAPIKey, keyA)
				h.Add(auth.HeaderAPIKey, keyA)
			}},
			{"different natives", http.MethodPost, "native_header_repeated", nativeRepeated, func(h http.Header) {
				h.Add(auth.HeaderAPIKey, keyA)
				h.Add(auth.HeaderAPIKey, keyB)
			}},
			{"different natives and a bearer equal to one", http.MethodPost, "native_header_repeated", nativeRepeated, func(h http.Header) {
				h.Add(auth.HeaderAPIKey, keyA)
				h.Add(auth.HeaderAPIKey, keyB)
				h.Set("Authorization", "Bearer "+keyA)
			}},
			{"equal natives and an equal bearer", http.MethodPost, "native_header_repeated", nativeRepeated, func(h http.Header) {
				h.Add(auth.HeaderAPIKey, keyA)
				h.Add(auth.HeaderAPIKey, keyA)
				h.Set("Authorization", "Bearer "+keyA)
			}},
			{"both repeated", http.MethodPost, "authorization_repeated", authzRepeated, func(h http.Header) {
				h.Add(auth.HeaderAPIKey, keyA)
				h.Add(auth.HeaderAPIKey, keyB)
				h.Add("Authorization", "Bearer "+keyA)
				h.Add("Authorization", "Bearer "+keyB)
			}},
			{"PUT with a conflict", http.MethodPut, "conflict", conflict, func(h http.Header) {
				h.Set(auth.HeaderAPIKey, keyA)
				h.Set("Authorization", "Bearer "+keyB)
			}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				s.logs.take()
				rec := s.send(tc.method, "/mcp", jsonRPC(t, "initialize", initializeParams("2025-06-18")), foreignSession, tc.set)
				if rec.Code != http.StatusBadRequest {
					t.Fatalf("status = %d, want 400; body %s", rec.Code, rec.Body.String())
				}
				var body struct{ Error, Message string }
				if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.Error != "invalid_request" || body.Message != tc.reason {
					t.Errorf("body = %s, want invalid_request with %q", rec.Body.String(), tc.reason)
				}
				if got, want := rec.Header().Get("WWW-Authenticate"),
					`Bearer error="invalid_request", error_description="`+tc.reason+`"`; got != want {
					t.Errorf("WWW-Authenticate = %q, want %q", got, want)
				}
				records := parseLog(t, s.logs.take())
				expectOneInfo(t, records, authRefusedMsg, map[string]string{
					"method": tc.method, "path": "/mcp", "status": "400",
					"authOutcome": tc.outcome, "foreignBearerDropped": "false",
				}, "", values)
				expectNoCredentials(t, records, append(sentCredentials(tc.set), keyA, keyB))
			})
		}
	})

	t.Run("refusals 401", func(t *testing.T) {
		rejected, _, _, err := auth.GenerateAPIKey(auth.MinBcryptCost)
		if err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct {
			name, outcome, dropped, masked string
			set                            func(http.Header)
		}{
			{"no credentials", "none", "false", "", func(http.Header) {}},
			{"foreign bearer without native", "none", "true", "", func(h http.Header) {
				h.Set("Authorization", "Bearer eyJhbGciOiJSUzI1NiJ9.foreign.token")
			}},
			{"rejected key", "native_header", "false", "ska_xxxx…" + rejected[len(rejected)-4:], nativeKeyOf(rejected)},
		} {
			t.Run(tc.name, func(t *testing.T) {
				s.logs.take()
				rec := s.send(http.MethodPost, "/mcp", jsonRPC(t, "initialize", initializeParams("2025-06-18")), foreignSession, tc.set)
				if rec.Code != http.StatusUnauthorized {
					t.Fatalf("status = %d, want 401; body %s", rec.Code, rec.Body.String())
				}
				if got := strings.TrimSpace(rec.Body.String()); got != `{"error":"unauthenticated"}` {
					t.Errorf("body = %s, want {\"error\":\"unauthenticated\"}", got)
				}
				if got := rec.Header().Get("WWW-Authenticate"); got != s.challenge {
					t.Errorf("WWW-Authenticate = %q, want %q", got, s.challenge)
				}
				records := parseLog(t, s.logs.take())
				expectOneInfo(t, records, authRefusedMsg, map[string]string{
					"method": http.MethodPost, "path": "/mcp", "status": "401",
					"authOutcome": tc.outcome, "foreignBearerDropped": tc.dropped,
				}, tc.masked, append(slices.Clone(values), rejected))
				expectNoCredentials(t, records, append(sentCredentials(tc.set), keyA, keyB, rejected))
			})
		}
	})

	t.Run("SDK refusal after authentication keeps its Warn", func(t *testing.T) {
		sid, _ := s.open(nativeKeyOf(keyA))
		s.logs.take()
		rec := s.send(http.MethodPost, "/mcp", jsonRPC(t, "tools/list", map[string]any{}), sid, func(h http.Header) {
			h.Set(auth.HeaderAPIKey, keyA)
			h.Set("Content-Type", "text/plain")
		})
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("POST with text/plain = %d, want 400", rec.Code)
		}
		lines := atOrAbove(parseLog(t, s.logs.take()), "INFO")
		if len(lines) != 1 {
			t.Fatalf("want exactly one line of level Information or above, got %v", lines)
		}
		expectAttrs(t, lines[0], map[string]string{
			"level": "WARN", "msg": "mcp request failed", "status": "400", "sessionId": sid,
		})
	})

	t.Run("warm key keeps each identity", func(t *testing.T) {
		for i, tc := range []struct{ key, owner string }{
			{keyA, s.ownerName}, {keyA, s.ownerName}, {keyB, s.otherName}, {keyA, s.ownerName},
		} {
			sid, _ := s.open(nativeKeyOf(tc.key))
			if got := s.whoami(sid, nativeKeyOf(tc.key)); got.Username != tc.owner {
				t.Errorf("session %d: skein_whoami = %s, want %s", i+1, got.Username, tc.owner)
			}
		}
	})
}

// ---- row 14 -----------------------------------------------------------------

// TestMCPListener_ForgedServiceHeadersChangeNothing — matrix row 14 (SC-003,
// INV-2, US-3): forged identity headers, the channel secret, the surface
// marker, the client IP, the service-call marker, the session epoch and
// another user's browser Cookie change neither identity nor visibility of a
// key's session; without a key the same forgeries get 401; the key of an
// internal owner opens a session without any surface marker.
func TestMCPListener_ForgedServiceHeadersChangeNothing(t *testing.T) {
	s := newListenerStack(t)
	forge := func(h http.Header) {
		h.Set(auth.HeaderUserID, s.other.String())
		h.Set(auth.HeaderUsername, s.otherName)
		h.Set(auth.HeaderUserRole, "admin")
		h.Set(auth.HeaderUserIsExternal, "true")
		h.Set(auth.HeaderInternalSecret, wiringInternalSecret)
		h.Set("X-Skein-Surface", "internal")
		h.Set(auth.HeaderClientIP, "192.0.2.44")
		h.Set(auth.HeaderServiceCall, auth.ServiceCallMarker)
		h.Set(auth.HeaderSessionEpoch, "7")
		h.Set("Cookie", "skein_session=browser-session-of-another-user")
	}
	key := nativeKeyOf(s.key)
	forgedWithKey := func(h http.Header) { forge(h); key(h) }

	plainSID, _ := s.open(key)
	want := s.whoami(plainSID, key)
	if want.Username != s.ownerName || !slices.Contains(want.Projects, s.project.String()) {
		t.Fatalf("baseline whoami = %+v, want the owner %s seeing %s", want, s.ownerName, s.project)
	}
	if slices.Contains(want.Projects, s.otherProject.String()) {
		t.Fatalf("baseline: the owner sees the other owner's project; the comparison proves nothing")
	}

	forgedSID, _ := s.open(forgedWithKey)
	for _, sid := range []string{forgedSID, plainSID} {
		got := s.whoami(sid, forgedWithKey)
		if got.Username != want.Username || got.Role != want.Role || got.IsAdmin != want.IsAdmin ||
			!slices.Equal(got.Projects, want.Projects) {
			t.Errorf("forged headers changed the answer: got %+v, want %+v", got, want)
		}
	}

	rec := s.send(http.MethodPost, "/mcp", jsonRPC(t, "initialize", initializeParams("2025-06-18")), "", forge)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("the forgeries without a key = %d, want 401; body %s", rec.Code, rec.Body.String())
	}
	rec = s.send(http.MethodPost, "/mcp", jsonRPC(t, "tools/list", map[string]any{}), forgedSID, forge)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("the forgeries without a key in an open session = %d, want 401; body %s", rec.Code, rec.Body.String())
	}
}

// ---- row 17 -----------------------------------------------------------------

// randomMonitorToken is a well-formed monitor token that was never issued.
func randomMonitorToken(t *testing.T) string {
	t.Helper()
	b := make([]byte, monitorcreds.TokenRandomBytes)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return monitorcreds.TokenTag + base64.RawURLEncoding.EncodeToString(b)
}

// monitorMask is the mask of a monitor token in the log.
func monitorMask(token string) string {
	return "skm_xxxx…" + token[len(token)-4:]
}

// TestMCPListener_MonitorRoutes — matrix row 17 (SC-008, US-5, US-2, SC-010,
// P-2): the monitor routes of the assembled listener with a token minted by
// the MCP tool of the same listener.
func TestMCPListener_MonitorRoutes(t *testing.T) {
	s := newListenerStack(t)
	session := s.initialize()
	var minted struct {
		Token     string `json:"token"`
		Bootstrap string `json:"bootstrap"`
	}
	if err := json.Unmarshal([]byte(s.callTool(session, "skein_get_monitor_script",
		map[string]any{"id": s.root})[0]), &minted); err != nil {
		t.Fatalf("skein_get_monitor_script: %v", err)
	}
	token := minted.Token
	otherAudience, _, err := monitorcreds.New(s.pool, time.Hour).Mint(context.Background(), monitorcreds.MintParams{
		UserID: s.owner, MintedByAPIKeyID: s.keyID, Audience: "events:other", Capability: "read",
		ProjectID: s.project, ScopeIssueID: s.root, EventTypes: []string{"comment.created"},
	})
	if err != nil {
		t.Fatalf("mint a token of another audience: %v", err)
	}
	otherKey := s.otherKey

	get := func(path string, set func(http.Header)) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if set != nil {
			set(req.Header)
		}
		rec := httptest.NewRecorder()
		s.mcpRouter.ServeHTTP(rec, req)
		return rec
	}
	tokenOnly := nativeKeyOf(token)
	tokenAndEmpty := func(h http.Header) {
		h.Add(auth.HeaderAPIKey, token)
		h.Add(auth.HeaderAPIKey, "")
	}
	tokenAndBearer := func(h http.Header) {
		h.Set(auth.HeaderAPIKey, token)
		h.Set("Authorization", "Bearer "+otherKey)
	}
	repeated := func(h http.Header) {
		h.Add(auth.HeaderAPIKey, token)
		h.Add(auth.HeaderAPIKey, token)
	}

	// Before the token reaches a protected route: the loader with the minted
	// token answers the anonymous body and renews nothing.
	t.Run("loader with the minted token changes nothing", func(t *testing.T) {
		type snapshot struct {
			credentials, watches int
			lastUsed, expires    *time.Time
		}
		take := func() snapshot {
			t.Helper()
			ctx := context.Background()
			var sn snapshot
			if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM monitor_credentials WHERE user_id = $1`, s.owner).
				Scan(&sn.credentials); err != nil {
				t.Fatalf("count credentials: %v", err)
			}
			if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM issue_watchers WHERE user_id = $1`, s.owner).
				Scan(&sn.watches); err != nil {
				t.Fatalf("count watches: %v", err)
			}
			if err := s.pool.QueryRow(ctx, `SELECT last_used_at, expires_at FROM monitor_credentials
WHERE user_id = $1 AND audience <> 'events:other'`, s.owner).Scan(&sn.lastUsed, &sn.expires); err != nil {
				t.Fatalf("the minted credential: %v", err)
			}
			return sn
		}
		same := func(a, b *time.Time) bool { return (a == nil) == (b == nil) && (a == nil || a.Equal(*b)) }

		before := take()
		anonymous := get("/agent/v1/monitor-loader", nil)
		withToken := get("/agent/v1/monitor-loader", tokenOnly)
		if anonymous.Code != http.StatusOK || withToken.Code != http.StatusOK {
			t.Fatalf("loader = %d anonymous, %d with the token; want 200", anonymous.Code, withToken.Code)
		}
		if !bytes.Equal(withToken.Body.Bytes(), anonymous.Body.Bytes()) {
			t.Errorf("the loader with the minted token serves another body (%d bytes) than without it (%d bytes)",
				withToken.Body.Len(), anonymous.Body.Len())
		}
		after := take()
		if before.credentials != after.credentials || before.watches != after.watches {
			t.Errorf("rows changed: credentials %d -> %d, watches %d -> %d",
				before.credentials, after.credentials, before.watches, after.watches)
		}
		if !same(before.lastUsed, after.lastUsed) || !same(before.expires, after.expires) {
			t.Errorf("the token changed: last_used_at %v -> %v, expires_at %v -> %v",
				before.lastUsed, after.lastUsed, before.expires, after.expires)
		}
	})

	t.Run("loader is public and matches the minted command", func(t *testing.T) {
		for name, set := range map[string]func(http.Header){
			"no token":           nil,
			"repeated native":    repeated,
			"token and empty":    tokenAndEmpty,
			"token and bearer":   tokenAndBearer,
			"lone bearer of key": bearerOf(otherKey),
		} {
			rec := get("/agent/v1/monitor-loader", set)
			if rec.Code != http.StatusOK || rec.Header().Get("Location") != "" {
				t.Errorf("loader, %s = %d (Location %q), want 200 without a redirect", name, rec.Code, rec.Header().Get("Location"))
			}
		}
		digest := func(name string) string {
			m := regexp.MustCompile(name + `='([0-9a-f]{64})'`).FindStringSubmatch(minted.Bootstrap)
			if m == nil {
				t.Fatalf("the bootstrap carries no %s", name)
			}
			return m[1]
		}
		sum := func(rec *httptest.ResponseRecorder) string {
			h := sha256.Sum256(rec.Body.Bytes())
			return hex.EncodeToString(h[:])
		}
		if got := sum(get("/agent/v1/monitor-loader", nil)); got != digest("SKEIN_LOADER_SHA256") {
			t.Errorf("served loader %s, the command names %s", got, digest("SKEIN_LOADER_SHA256"))
		}
		runner := get("/agent/v1/monitor-script", tokenOnly)
		if runner.Code != http.StatusOK {
			t.Fatalf("script with the minted token = %d", runner.Code)
		}
		if got := sum(runner); got != digest("SKEIN_RUNNER_SHA256") {
			t.Errorf("served runner %s, the command names %s", got, digest("SKEIN_RUNNER_SHA256"))
		}
	})

	for _, path := range []string{"/agent/v1/monitor-script", "/agent/v1/notifications/poll"} {
		t.Run(path, func(t *testing.T) {
			for _, tc := range []struct {
				name string
				set  func(http.Header)
				want int
			}{
				{"minted token", tokenOnly, http.StatusOK},
				{"token and an empty native", tokenAndEmpty, http.StatusOK},
				{"token and a Bearer with another key", tokenAndBearer, http.StatusOK},
				{"no token", nil, http.StatusUnauthorized},
				{"API key in the native header", nativeKeyOf(s.key), http.StatusUnauthorized},
				{"lone Bearer with a key", bearerOf(otherKey), http.StatusUnauthorized},
				{"token of another audience", nativeKeyOf(otherAudience), http.StatusUnauthorized},
			} {
				t.Run(tc.name, func(t *testing.T) {
					rec := get(path, tc.set)
					if rec.Code != tc.want {
						t.Fatalf("status = %d, want %d; body %s", rec.Code, tc.want, rec.Body.String())
					}
					if tc.want == http.StatusUnauthorized && len(rec.Header().Values("WWW-Authenticate")) != 0 {
						t.Errorf("401 carries WWW-Authenticate %q", rec.Header().Values("WWW-Authenticate"))
					}
				})
			}

			t.Run("repeated native header", func(t *testing.T) {
				s.logs.take()
				rec := get(path, repeated)
				if rec.Code != http.StatusUnauthorized {
					t.Fatalf("status = %d, want 401", rec.Code)
				}
				lines := atOrAbove(parseLog(t, s.logs.take()), "INFO")
				if len(lines) != 1 {
					t.Fatalf("want exactly one line, got %v", lines)
				}
				expectAttrs(t, lines[0], map[string]string{
					"level": "WARN", "msg": "monitor auth failed: X-Skein-Api-Key sent more than once", "path": path,
				})
				expectNoneOf(t, lines[0], []string{"masked"}, []string{token, token[len(token)-4:]})
			})

			t.Run("invalid token", func(t *testing.T) {
				bogus := randomMonitorToken(t)
				s.logs.take()
				rec := get(path, nativeKeyOf(bogus))
				if rec.Code != http.StatusUnauthorized {
					t.Fatalf("status = %d, want 401", rec.Code)
				}
				lines := withMsg(atOrAbove(parseLog(t, s.logs.take()), "WARN"), "monitor auth failed: invalid credential")
				if len(lines) != 1 {
					t.Fatalf("want one Warn of the invalid credential, got %v", lines)
				}
				expectAttrs(t, lines[0], map[string]string{"level": "WARN", "masked": monitorMask(bogus)})
			})
		})
	}

	t.Run("poll query reaches the handler", func(t *testing.T) {
		since := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
		q := url.Values{"since_ts": {since.Format(time.RFC3339Nano)}, "since_id": {"42"}}
		rec := get("/agent/v1/notifications/poll?"+q.Encode(), tokenOnly)
		if rec.Code != http.StatusOK {
			t.Fatalf("poll with a cursor = %d; body %s", rec.Code, rec.Body.String())
		}
		var body struct {
			Cursor struct {
				TS time.Time `json:"ts"`
				ID int64     `json:"id"`
			} `json:"cursor"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if body.Cursor.ID != 42 || !body.Cursor.TS.Equal(since) {
			t.Errorf("cursor = %v/%d, want the cursor sent %v/42", body.Cursor.TS, body.Cursor.ID, since)
		}
	})

	t.Run("poll 400s write no log line", func(t *testing.T) {
		for _, tc := range []struct{ query, wantError string }{
			{"since_ts=not-a-time&since_id=1", "invalid_cursor"},
			{"since_id=42", "invalid_cursor"},
			{"limit=0", "invalid_limit"},
		} {
			s.logs.take()
			rec := get("/agent/v1/notifications/poll?"+tc.query, tokenOnly)
			if rec.Code != http.StatusBadRequest {
				t.Errorf("%s: status = %d, want 400", tc.query, rec.Code)
				continue
			}
			var body struct{ Error string }
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.Error != tc.wantError {
				t.Errorf("%s: body %s, want error %s", tc.query, rec.Body.String(), tc.wantError)
			}
			if lines := parseLog(t, s.logs.take()); len(lines) != 0 {
				t.Errorf("%s: the 400 wrote log lines: %v", tc.query, lines)
			}
		}
	})

	t.Run("lost visibility is 403", func(t *testing.T) {
		s.exec(`DELETE FROM project_members WHERE project_id = $1 AND user_id = $2`, s.project, s.owner)
		rec := get("/agent/v1/notifications/poll", tokenOnly)
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), `"visibility_lost"`) {
			t.Errorf("poll after losing the project = %d %s, want 403 visibility_lost", rec.Code, rec.Body.String())
		}
	})

	t.Run("non-GET is refused", func(t *testing.T) {
		for _, path := range []string{"/agent/v1/monitor-loader", "/agent/v1/monitor-script", "/agent/v1/notifications/poll"} {
			req := httptest.NewRequest(http.MethodPost, path, nil)
			tokenOnly(req.Header)
			rec := httptest.NewRecorder()
			s.mcpRouter.ServeHTTP(rec, req)
			if rec.Code != http.StatusMethodNotAllowed {
				t.Errorf("POST %s = %d, want 405", path, rec.Code)
			}
		}
	})
}

// TestMCPListener_MonitorValidateFailureIs500 — matrix row 17: when the token
// check cannot read the store (a listener built over a pool closed after the
// build), script and poll answer 500, not 401 or 403, and log the Error with
// the token's mask.
func TestMCPListener_MonitorValidateFailureIs500(t *testing.T) {
	logs := captureServiceLog(t)
	pool := lazyPool(t)
	r := buildListenerRouters(t, pool, "https://skein-mcp.test", nil).mcp
	pool.Close()
	token := randomMonitorToken(t)
	for _, path := range []string{"/agent/v1/monitor-script", "/agent/v1/notifications/poll"} {
		logs.take()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set(auth.HeaderAPIKey, token)
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if rec.Code != http.StatusInternalServerError {
			t.Errorf("GET %s over a closed store = %d, want 500", path, rec.Code)
			continue
		}
		lines := withMsg(atOrAbove(parseLog(t, logs.take()), "ERROR"), "monitor auth failed: validate error")
		if len(lines) != 1 {
			t.Errorf("GET %s: want one Error of the failed validation, got %v", path, lines)
			continue
		}
		expectAttrs(t, lines[0], map[string]string{"masked": monitorMask(token), "path": path})
	}
}

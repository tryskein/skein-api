package main

// public_response_headers_test.go — the headers every answer of the product
// public server carries, with the product logger at level Debug:
//
//   - row 13: an answer to a request the request limit of the key counted
//     carries X-Request-Id and RateLimit-Limit/Remaining/Reset, whatever its
//     class; an answer to a request it did not count carries X-Request-Id
//     only; every problem carries the requestId of its header; every log
//     line written while a request was served carries that request's id;
//   - row 14: a repeat under the same Idempotency-Key carries the
//     RateLimit headers of its own count and its own request id;
//   - row 110: the OpenAPI document the server gives out declares them.

import (
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"

	"skein-api/internal/apikeys"
	"skein-api/internal/config"
	"skein-api/internal/publicapi"
)

// headersWorld is a class world with the product logger and a failure
// limit of three per address.
func headersWorld(t *testing.T) (*classWorld, *logSink) {
	t.Helper()
	t.Setenv("SKEIN_PUBLIC_API_RATE_LIMIT_PER_MINUTE", "1000")
	t.Setenv("SKEIN_PUBLIC_API_AUTH_FAILURES_PER_MINUTE", "3")
	w := newClassWorld(t)
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	return w, useProductLogger(t, cfg)
}

// served sends one request and returns its answer and the log lines
// written while it was served.
func served(w *classWorld, sink *logSink, key string, c opCall, query string, headers map[string]string) (answer, []requestLogLine) {
	w.t.Helper()
	before := len(sink.records(w.t))
	a := w.do(key, c, query, headers)
	return a, sink.records(w.t)[before:]
}

// wantRequestHeaders checks the request id of an answer, its problem's
// requestId and the log lines of the request, and whether the answer
// carries the RateLimit headers.
func wantRequestHeaders(t *testing.T, what string, a answer, lines []requestLogLine, counted bool) {
	t.Helper()
	id := a.header.Get(publicapi.RequestIDHeader)
	if id == "" {
		t.Errorf("%s: %d without X-Request-Id", what, a.status)
	}
	if a.status >= 400 && strings.HasPrefix(a.header.Get("Content-Type"), "application/problem+json") {
		if got := a.object(t)["requestId"]; got != id {
			t.Errorf("%s: requestId %v of the problem, X-Request-Id %q", what, got, id)
		}
	}
	for _, line := range lines {
		if line["requestId"] != id {
			t.Errorf("%s: a log line of the request carries requestId %q, want %q: %v", what, line["requestId"], id, line)
		}
	}
	for _, name := range []string{"RateLimit-Limit", "RateLimit-Remaining", "RateLimit-Reset"} {
		if present := a.header.Get(name) != ""; present != counted {
			t.Errorf("%s: %d carries %s %q, want present=%v", what, a.status, name, a.header.Get(name), counted)
		}
	}
}

// TestPublicResponseHeaders_ByClass — row 13.
func TestPublicResponseHeaders_ByClass(t *testing.T) {
	w, sink := headersWorld(t)
	w.importInto = w.p
	read := w.key(w.owner, levelKey(apikeys.LevelRead))
	write := w.key(w.owner, levelKey(apikeys.LevelWrite))
	proj := "/api/v1/projects/" + w.p.String()
	closeID := w.freshIssue(w.p)
	revoked := w.key(w.owner, levelKey(apikeys.LevelRead))
	w.exec(`UPDATE api_keys SET revoked_at = now() WHERE id = $1`, w.keyIDOf(t, revoked))

	counted := []struct {
		name   string
		key    string
		call   opCall
		query  string
		hdr    map[string]string
		status int
	}{
		{"200 of a read", read, opCall{http.MethodGet, proj, nil, nil}, "", nil, http.StatusOK},
		{"400 of an unknown parameter", read, opCall{http.MethodGet, proj, nil, nil}, "force=true", nil, http.StatusBadRequest},
		{"403 insufficient_scope", read, opCall{http.MethodPost, proj + "/issues", map[string]any{"title": w.fresh("hdr"), "type": "task"}, nil},
			"", nil, http.StatusForbidden},
		{"404 of an object", read, opCall{http.MethodGet, "/api/v1/projects/" + uuid.NewString(), nil, nil}, "", nil, http.StatusNotFound},
		{"412", write, opCall{http.MethodPost, "/api/v1/issues/" + closeID + "/close", map[string]any{"reason": "done", "closeOutcome": "done"},
			map[string]string{"If-Match": `"999"`}}, "", nil, http.StatusPreconditionFailed},
		{"415", write, opCall{http.MethodPost, proj + "/issues", map[string]any{"title": w.fresh("hdr"), "type": "task"},
			map[string]string{"Content-Type": "text/plain"}}, "", nil, http.StatusUnsupportedMediaType},
		{"422", write, opCall{http.MethodPost, proj + "/issues", map[string]any{"title": w.fresh("hdr"), "type": "nonsense"}, nil},
			"", nil, http.StatusUnprocessableEntity},
		{"an import refused before its body", write, opCall{http.MethodPost, "/api/v1/imports", map[string]any{}, nil},
			"", map[string]string{"Idempotency-Key": "k-" + uuid.NewString()}, 0},
		{"an import refused after its body", write, opCall{http.MethodPost, "/api/v1/imports", map[string]any{"uploadId": uuid.NewString()}, nil},
			"", nil, 0},
	}
	for _, c := range counted {
		t.Run(c.name, func(t *testing.T) {
			w.t = t
			a, lines := served(w, sink, c.key, c.call, c.query, c.hdr)
			if c.status != 0 && a.status != c.status || c.status == 0 && a.status < 400 {
				t.Fatalf("%d %s, want %d", a.status, a.body, c.status)
			}
			wantRequestHeaders(t, c.name, a, lines, true)
		})
	}

	// Requests the limit of a key did not count. The three 401s stay within
	// the failure limit of the address (three); the 429 of failures has a
	// world of its own below.
	w.t = t
	uncounted := []struct {
		name   string
		key    string
		call   opCall
		status int
		logged string
	}{
		{"404 of an unknown path", read, opCall{http.MethodGet, "/api/v1/nowhere", nil, nil}, http.StatusNotFound, ""},
		{"405 of a wrong method", read, opCall{http.MethodPut, proj, nil, nil}, http.StatusMethodNotAllowed, ""},
		{"getOpenApi", "", opCall{http.MethodGet, publicapi.OpenAPIPath, nil, nil}, http.StatusOK, ""},
		{"401 without a key", "", opCall{http.MethodGet, proj, nil, nil}, http.StatusUnauthorized, "public API auth failed"},
		{"401 of a revoked key", revoked, opCall{http.MethodGet, proj, nil, nil}, http.StatusUnauthorized, "public API auth failed"},
		{"401 of an unknown key", "ska_" + w.sfx + strings.Repeat("x", 35), opCall{http.MethodGet, proj, nil, nil},
			http.StatusUnauthorized, "public API auth failed"},
	}
	for _, c := range uncounted {
		t.Run(c.name, func(t *testing.T) {
			w.t = t
			a, lines := served(w, sink, c.key, c.call, "", nil)
			if a.status != c.status {
				t.Fatalf("%d %s, want %d", a.status, a.body, c.status)
			}
			if c.logged != "" {
				found := false
				for _, line := range lines {
					found = found || line["msg"] == c.logged
				}
				if !found {
					t.Errorf("no log line %q of the request; its lines: %v", c.logged, lines)
				}
			}
			wantRequestHeaders(t, c.name, a, lines, false)
		})
	}
	w.t = t

	// The 429 of failed authentications: a world of its own, whose address
	// has failed exactly the limit (three) before, whatever ran above.
	t.Run("429 of failed authentications", func(t *testing.T) {
		own, ownSink := headersWorld(t)
		ownProj := opCall{http.MethodGet, "/api/v1/projects/" + own.p.String(), nil, nil}
		for i := range 3 {
			if a := own.do("ska_"+own.sfx+strings.Repeat("z", 35), ownProj, "", nil); a.status != http.StatusUnauthorized {
				t.Fatalf("failure %d: %d %s, want 401", i+1, a.status, a.body)
			}
		}
		a, lines := served(own, ownSink, "ska_"+own.sfx+strings.Repeat("y", 35), ownProj, "", nil)
		if a.status != http.StatusTooManyRequests {
			t.Fatalf("%d %s, want 429", a.status, a.body)
		}
		if got := a.object(t)["limit"]; got != "auth_failures" {
			t.Errorf("limit %v, want auth_failures", got)
		}
		wantRequestHeaders(t, "429 of failed authentications", a, lines, false)
	})
}

// wantRepeatLimit checks the RateLimit headers of a first answer and its
// repeat under a limit of 1000 a minute: the limit, a reset within the
// window, and the repeat counted right after the first.
func wantRepeatLimit(t *testing.T, first, again answer) {
	t.Helper()
	read := func(what string, a answer) (limit, remaining, reset int) {
		values := [3]int{}
		for i, name := range []string{"RateLimit-Limit", "RateLimit-Remaining", "RateLimit-Reset"} {
			v, err := strconv.Atoi(a.header.Get(name))
			if err != nil {
				t.Errorf("%s: %s %q is not a number", what, name, a.header.Get(name))
			}
			values[i] = v
		}
		return values[0], values[1], values[2]
	}
	l1, r1, s1 := read("the first answer", first)
	l2, r2, s2 := read("the repeat", again)
	if l1 != 1000 || l2 != 1000 {
		t.Errorf("RateLimit-Limit %d and %d, want 1000", l1, l2)
	}
	for _, s := range []int{s1, s2} {
		if s < 1 || s > 60 {
			t.Errorf("RateLimit-Reset %d, want 1..60", s)
		}
	}
	if r2 != r1-1 {
		t.Errorf("RateLimit-Remaining of the first answer %d, of the repeat %d; want one less", r1, r2)
	}
}

// TestPublicResponseHeaders_Repeat — row 14: the repeat of createIssue
// under the same Idempotency-Key, and the repeat of a kept 422, carry the
// RateLimit headers of their own count (a lower remaining count than the
// first answer's) and their own request id, not the first request's.
func TestPublicResponseHeaders_Repeat(t *testing.T) {
	w, _ := headersWorld(t)
	key := w.key(w.owner, levelKey(apikeys.LevelWrite))
	proj := "/api/v1/projects/" + w.p.String()
	for _, c := range []struct {
		name   string
		body   map[string]any
		status int
	}{
		{"createIssue", map[string]any{"title": w.fresh("rep"), "type": "task", "force": true}, http.StatusCreated},
		{"a kept 422", map[string]any{"title": w.fresh("rep"), "type": "nonsense"}, http.StatusUnprocessableEntity},
	} {
		t.Run(c.name, func(t *testing.T) {
			w.t = t
			call := opCall{http.MethodPost, proj + "/issues", c.body, nil}
			h := map[string]string{"Idempotency-Key": "k-" + uuid.NewString()}
			first := w.do(key, call, "", h)
			again := w.do(key, call, "", h)
			for name, a := range map[string]answer{"first": first, "repeat": again} {
				if a.status != c.status {
					t.Fatalf("%s: %d %s, want %d", name, a.status, a.body, c.status)
				}
			}
			if c.status == http.StatusUnprocessableEntity && w.stored(h["Idempotency-Key"]) != http.StatusUnprocessableEntity {
				t.Fatal("the 422 is not kept")
			}
			wantRepeatLimit(t, first, again)
			id1, id2 := first.header.Get(publicapi.RequestIDHeader), again.header.Get(publicapi.RequestIDHeader)
			if id1 == "" || id2 == "" || id1 == id2 {
				t.Errorf("X-Request-Id of the first answer %q, of the repeat %q; want two ids", id1, id2)
			}
			if c.status == http.StatusUnprocessableEntity {
				if got := again.object(t)["requestId"]; got != id2 {
					t.Errorf("requestId of the repeat %v, want its X-Request-Id %q (the first was %q)", got, id2, id1)
				}
			}
		})
	}
}

// TestPublicResponseHeaders_OpenAPI — row 110: the document getOpenApi
// gives out declares X-Request-Id on every response of every operation,
// getOpenApi's included, and RateLimit-Limit/Remaining/Reset on every
// response of an operation with a key except 401, none on getOpenApi; the
// problem schema has requestId and limit (requests, auth_failures).
func TestPublicResponseHeaders_OpenAPI(t *testing.T) {
	w, _ := headersWorld(t)
	a := w.do("", opCall{http.MethodGet, publicapi.OpenAPIPath, nil, nil}, "", nil)
	if a.status != http.StatusOK {
		t.Fatalf("getOpenApi: %d %s", a.status, a.body)
	}
	var doc struct {
		Paths map[string]map[string]struct {
			OperationID string                    `json:"operationId"`
			Security    []map[string][]string     `json:"security"`
			Responses   map[string]map[string]any `json:"responses"`
		} `json:"paths"`
		Components struct {
			Headers map[string]any `json:"headers"`
			Schemas map[string]struct {
				Properties map[string]map[string]any `json:"properties"`
			} `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(a.body, &doc); err != nil {
		t.Fatalf("decode the document: %v", err)
	}
	for _, name := range []string{"X-Request-Id", "RateLimit-Limit", "RateLimit-Remaining", "RateLimit-Reset"} {
		if doc.Components.Headers[name] == nil {
			t.Errorf("components.headers has no %s", name)
		}
	}
	ops := 0
	for path, methods := range doc.Paths {
		for method, op := range methods {
			ops++
			withKey := slices.ContainsFunc(op.Security, func(r map[string][]string) bool { return len(r) > 0 })
			if op.OperationID == "getOpenApi" && withKey {
				t.Errorf("getOpenApi declares a key")
			}
			for status, response := range op.Responses {
				headers, _ := response["headers"].(map[string]any)
				if headers["X-Request-Id"] == nil {
					t.Errorf("%s %s %s: no X-Request-Id", method, path, status)
				}
				wantLimit := withKey && status != "401"
				for _, name := range []string{"RateLimit-Limit", "RateLimit-Remaining", "RateLimit-Reset"} {
					if (headers[name] != nil) != wantLimit {
						t.Errorf("%s %s %s (%s): %s declared %v, want %v", method, path, status, op.OperationID, name, headers[name] != nil, wantLimit)
					}
				}
			}
		}
	}
	if ops == 0 {
		t.Fatal("the document has no operations")
	}
	problem := doc.Components.Schemas["publicapi.ProblemDocument"].Properties
	if problem["requestId"] == nil {
		t.Error("the problem schema has no requestId")
	}
	limit := problem["limit"]
	if limit == nil {
		t.Fatal("the problem schema has no limit")
	}
	if enum, _ := limit["enum"].([]any); !slices.Equal(enum, []any{"requests", "auth_failures"}) {
		t.Errorf("limit enum %v, want [requests auth_failures]", limit["enum"])
	}
}

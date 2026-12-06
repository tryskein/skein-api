package main

// mcp_listener_test.go — the MCP listener as buildRouter assembles it, without
// a database: the OAuth protected-resource documents and the 401 challenge
// that points at them (matrix row 16) and the listener's request metrics
// (matrix row 19). The DB-backed rows of the listener are in
// mcp_listener_integ_test.go; the log helpers below serve both files.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"skein-api/internal/auth"
	"skein-api/internal/config"
	"skein-api/internal/oauthmeta"
	"skein-api/internal/search"
)

// ---- log capture -----------------------------------------------------------

// lockedBuffer is a bytes.Buffer safe for the concurrent writes of a request
// served on another goroutine (a GET stream).
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

// take returns what was written since the previous take and empties the
// buffer.
func (b *lockedBuffer) take() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.buf.String()
	b.buf.Reset()
	return s
}

// captureServiceLog makes the service's own logger (newLogger: the
// DualHandler with its sanitizer and the sessionId context attribute) the
// default for the test, at Debug, writing into the returned buffer.
func captureServiceLog(t *testing.T) *lockedBuffer {
	t.Helper()
	buf := &lockedBuffer{}
	prev := slog.Default()
	slog.SetDefault(newLogger(&config.Config{ServiceName: "skein-api", InstanceName: routerTestInstance},
		buf, slog.LevelDebug))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return buf
}

// logRecord is one written log line as attribute name → value, with the
// level under "level" and the message under "msg".
type logRecord map[string]string

var textAttrPattern = regexp.MustCompile(`([A-Za-z0-9_.]+)=("(?:[^"\\]|\\.)*"|\S*)`)

// parseLog splits the service log into records: text lines (below Error)
// and JSON lines (Error and above).
func parseLog(t *testing.T, raw string) []logRecord {
	t.Helper()
	var out []logRecord
	for line := range strings.SplitSeq(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		rec := logRecord{}
		if strings.HasPrefix(line, "{") {
			var m map[string]any
			if err := json.Unmarshal([]byte(line), &m); err != nil {
				t.Fatalf("unparseable JSON log line %q: %v", line, err)
			}
			for k, v := range m {
				rec[k] = fmt.Sprint(v)
			}
			out = append(out, rec)
			continue
		}
		for _, m := range textAttrPattern.FindAllStringSubmatch(line, -1) {
			v := m[2]
			if strings.HasPrefix(v, `"`) {
				u, err := strconv.Unquote(v)
				if err != nil {
					t.Fatalf("unparseable quoted value %s in %q: %v", v, line, err)
				}
				v = u
			}
			rec[m[1]] = v
		}
		out = append(out, rec)
	}
	return out
}

// atOrAbove returns the records of level Info and above.
func atOrAbove(records []logRecord, level string) []logRecord {
	rank := map[string]int{"DEBUG": 0, "INFO": 1, "WARN": 2, "ERROR": 3}
	var out []logRecord
	for _, r := range records {
		if rank[r["level"]] >= rank[level] {
			out = append(out, r)
		}
	}
	return out
}

// withMsg returns the records whose message is msg.
func withMsg(records []logRecord, msg string) []logRecord {
	var out []logRecord
	for _, r := range records {
		if r["msg"] == msg {
			out = append(out, r)
		}
	}
	return out
}

// expectAttrs reports every attribute of want that r does not carry with that
// value.
func expectAttrs(t *testing.T, r logRecord, want map[string]string) {
	t.Helper()
	for k, v := range want {
		if got, ok := r[k]; !ok || got != v {
			t.Errorf("log line %q: %s = %q (present %v), want %q; line %v", r["msg"], k, got, ok, v, r)
		}
	}
}

// expectNoneOf reports a record that carries any of the given attribute
// names, or holds any of the given values anywhere.
func expectNoneOf(t *testing.T, r logRecord, names []string, values []string) {
	t.Helper()
	for _, n := range names {
		if _, ok := r[n]; ok {
			t.Errorf("log line %q carries %s: %v", r["msg"], n, r)
		}
	}
	for _, v := range values {
		if v == "" {
			continue
		}
		for k, got := range r {
			if strings.Contains(got, v) {
				t.Errorf("log line %q: %s holds a credential value", r["msg"], k)
			}
		}
	}
}

// ---- router build ----------------------------------------------------------

// buildListenerRouters is the production build (buildRouter) on the given pool
// with the public agent URL and OAuth servers the test names. Every handler
// dependency is nil, as in newRoutersWithOAuthServers.
func buildListenerRouters(t *testing.T, pool *pgxpool.Pool, publicURL string, oauthServers []string) servingRouters {
	t.Helper()
	searchSvc, err := search.NewService(nil, nil, 0)
	if err != nil {
		t.Fatalf("search.NewService: %v", err)
	}
	return buildRouter(
		pool,
		&config.Config{
			InternalSecret:            "router-test-internal-secret",
			AgentPublicURL:            publicURL,
			OAuthAuthorizationServers: oauthServers,
			InstanceName:              routerTestInstance,
		},
		nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, // authH…dashboardH
		nil, nil, nil, nil, nil, nil, // usersStore…remindersStore
		searchSvc,
		nil,                                         // s3Client
		nil, nil, nil, nil, nil, nil, nil, nil, nil, // attachmentsH…pushH
	)
}

// lazyPool is a pool that never connects: no request of the unit tests
// reaches the key lookup.
func lazyPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool, err := pgxpool.New(context.Background(),
		"postgres://listener-test:listener-test@127.0.0.1:1/listener-test?sslmode=disable")
	if err != nil {
		t.Fatalf("pgxpool.New: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func newAPIKeyValue(t *testing.T) string {
	t.Helper()
	plain, _, _, err := auth.GenerateAPIKey(auth.MinBcryptCost)
	if err != nil {
		t.Fatalf("GenerateAPIKey: %v", err)
	}
	return plain
}

// ---- row 16: the OAuth documents --------------------------------------------

var listenerOAuthServers = []string{"https://iden.test/realms/skein", "https://iden2.test/realms/other"}

// fetchDocument GETs target (an absolute URL or a path) on the listener and
// checks the answer is the document of publicURL.
func fetchDocument(t *testing.T, r http.Handler, target, publicURL string, set func(http.Header)) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, target, nil)
	if set != nil {
		set(req.Header)
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s = %d, want 200; body %s", target, rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("GET %s: Content-Type = %q, want application/json", target, ct)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("GET %s: Cache-Control = %q, want no-store", target, cc)
	}
	var doc struct {
		Resource             string   `json:"resource"`
		AuthorizationServers []string `json:"authorization_servers"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatalf("GET %s: document: %v; body %s", target, err, rec.Body.String())
	}
	if want := publicURL + "/mcp"; doc.Resource != want {
		t.Errorf("GET %s: resource = %q, want %q", target, doc.Resource, want)
	}
	if !slices.Equal(doc.AuthorizationServers, listenerOAuthServers) {
		t.Errorf("GET %s: authorization_servers = %v, want %v", target, doc.AuthorizationServers, listenerOAuthServers)
	}
}

// TestListenerOAuth_ChallengeLeadsToTheDocument — matrix row 16 (SC-004,
// US-6): a POST /mcp without credentials gets 401 whose challenge names the
// metadata URL; a GET of the URL taken from that challenge is the document,
// and so is the root document. With a base path the challenge names the
// computed path and the build logs the Warn with it. The root and computed
// document paths are 200; the fixed /.well-known/oauth-protected-resource/mcp
// is 200 only where it is the computed path, and 404 with a base path.
func TestListenerOAuth_ChallengeLeadsToTheDocument(t *testing.T) {
	for _, tc := range []struct {
		name, publicURL, wantMetadataURL string
		basePath                         bool
	}{
		{"root public URL", "https://skein-mcp.test",
			"https://skein-mcp.test/.well-known/oauth-protected-resource/mcp", false},
		{"base path", "https://skein-mcp.test/edge/gw",
			"https://skein-mcp.test/.well-known/oauth-protected-resource/edge/gw/mcp", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureServiceLog(t)
			r := buildListenerRouters(t, lazyPool(t), tc.publicURL, listenerOAuthServers).mcp

			var buildWarns []logRecord
			for _, l := range atOrAbove(parseLog(t, logs.take()), "WARN") {
				if strings.HasPrefix(l["msg"], basePathWarnPrefix) {
					buildWarns = append(buildWarns, l)
				}
			}
			switch {
			case !tc.basePath && len(buildWarns) != 0:
				t.Errorf("a root public URL logged the base-path Warn: %v", buildWarns)
			case tc.basePath && len(buildWarns) != 1:
				t.Errorf("the build logged %d base-path Warns, want 1", len(buildWarns))
			case tc.basePath:
				metadata, err := url.Parse(tc.wantMetadataURL)
				if err != nil {
					t.Fatal(err)
				}
				expectAttrs(t, buildWarns[0], map[string]string{
					"level": "WARN", "wellKnownPath": metadata.Path,
				})
			}

			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/mcp", nil))
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("POST /mcp without credentials = %d, want 401; body %s", rec.Code, rec.Body.String())
			}
			challenge := rec.Header().Get("WWW-Authenticate")
			if want := `Bearer resource_metadata="` + tc.wantMetadataURL + `"`; challenge != want {
				t.Fatalf("challenge = %q, want %q", challenge, want)
			}
			m := regexp.MustCompile(`resource_metadata="([^"]+)"`).FindStringSubmatch(challenge)
			fetchDocument(t, r, m[1], tc.publicURL, nil)
			fetchDocument(t, r, oauthmeta.WellKnownRootPath, tc.publicURL, nil)

			// The three document paths, each with its status: the fixed
			// /mcp path is the computed one only without a base path.
			metadata, err := url.Parse(tc.wantMetadataURL)
			if err != nil {
				t.Fatal(err)
			}
			fixed := http.StatusOK
			if tc.basePath {
				fixed = http.StatusNotFound
			}
			for path, want := range map[string]int{
				oauthmeta.WellKnownRootPath: http.StatusOK,
				metadata.Path:               http.StatusOK,
				oauthmeta.WellKnownMCPPath:  fixed,
			} {
				rec := httptest.NewRecorder()
				r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
				if rec.Code != want {
					t.Errorf("GET %s = %d, want %d", path, rec.Code, want)
				}
			}
		})
	}
}

// basePathWarnPrefix opens the Warn buildRouter logs when the public agent
// URL carries a base path.
const basePathWarnPrefix = "oauth metadata well-known URI is not the default path"

// documentServedMsg is the Information line of a served OAuth document.
const documentServedMsg = "oauth protected resource metadata served"

// TestListenerOAuth_DocumentIsPublicAndLogsTheOutcome — matrix row 16 (US-2:
// the documents are a mode of their own; SC-002, last sentence; SC-010): on
// both paths of the document, and for a root and a base-path public URL, a
// request without credentials, with a foreign Authorization, with a conflict
// and with either repeat gets the document — 200, never the 400 of /mcp —
// and writes exactly one Information line with the request's method, path and
// status, the classification outcome and the dropped-foreign flag, and with
// no session id, credential value or key mask.
func TestListenerOAuth_DocumentIsPublicAndLogsTheOutcome(t *testing.T) {
	keyA, keyB := newAPIKeyValue(t), newAPIKeyValue(t)
	cases := []struct {
		name, outcome, dropped string
		set                    func(http.Header)
	}{
		{"no credentials", "none", "false", func(http.Header) {}},
		{"native and a foreign scheme", "native_header", "true", func(h http.Header) {
			h.Set(auth.HeaderAPIKey, keyA)
			h.Set("Authorization", "Basic "+keyB)
		}},
		{"native and Bearer differ", "conflict", "false", func(h http.Header) {
			h.Set(auth.HeaderAPIKey, keyA)
			h.Set("Authorization", "Bearer "+keyB)
		}},
		{"Authorization repeated", "authorization_repeated", "false", func(h http.Header) {
			h.Add("Authorization", "Bearer "+keyA)
			h.Add("Authorization", "Bearer "+keyA)
		}},
		{"native repeated", "native_header_repeated", "false", func(h http.Header) {
			h.Add(auth.HeaderAPIKey, keyA)
			h.Add(auth.HeaderAPIKey, keyB)
		}},
	}
	const sessionID = "listener-doc-session"
	for _, cfg := range []struct{ name, publicURL string }{
		{"root public URL", "https://skein-mcp.test"},
		{"base path", "https://skein-mcp.test/edge/gw"},
	} {
		t.Run(cfg.name, func(t *testing.T) {
			desc, err := oauthmeta.Describe(cfg.publicURL, listenerOAuthServers)
			if err != nil {
				t.Fatal(err)
			}
			logs := captureServiceLog(t)
			r := buildListenerRouters(t, lazyPool(t), cfg.publicURL, listenerOAuthServers).mcp
			for _, path := range []string{oauthmeta.WellKnownRootPath, desc.WellKnownPath} {
				for _, tc := range cases {
					t.Run(path+"/"+tc.name, func(t *testing.T) {
						logs.take()
						fetchDocument(t, r, path, cfg.publicURL, func(h http.Header) {
							h.Set("Mcp-Session-Id", sessionID)
							tc.set(h)
						})
						lines := atOrAbove(parseLog(t, logs.take()), "INFO")
						if len(lines) != 1 {
							t.Fatalf("want exactly one Information line, got %d: %v", len(lines), lines)
						}
						expectAttrs(t, lines[0], map[string]string{
							"level": "INFO", "msg": documentServedMsg,
							"method": http.MethodGet, "path": path, "status": "200",
							"authOutcome": tc.outcome, "foreignBearerDropped": tc.dropped,
						})
						expectNoneOf(t, lines[0], []string{"sessionId", "masked"},
							[]string{keyA, keyB, sessionID, "ska_xxxx"})
					})
				}
			}
		})
	}
}

// TestListenerOAuth_DiscoveryOff — matrix row 16: without authorization
// servers the listener serves neither document (404) and its 401 carries no
// challenge.
func TestListenerOAuth_DiscoveryOff(t *testing.T) {
	r := buildListenerRouters(t, lazyPool(t), "https://skein-mcp.test", nil).mcp
	for _, path := range []string{oauthmeta.WellKnownRootPath, oauthmeta.WellKnownMCPPath} {
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET %s with discovery off = %d, want 404", path, rec.Code)
		}
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/mcp", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("POST /mcp without credentials = %d, want 401", rec.Code)
	}
	if v := rec.Header().Values("WWW-Authenticate"); len(v) != 0 {
		t.Errorf("401 with discovery off carries WWW-Authenticate %q", v)
	}
}

// ---- row 19: the listener's metrics -----------------------------------------

// sumSeries scrapes /metrics of r and returns the sum of every sample whose
// series starts with prefix, and the whole exposition.
func sumSeries(t *testing.T, r http.Handler, prefix string) (float64, string) {
	t.Helper()
	body := scrapeExposition(t, r)
	var sum float64
	for line := range strings.SplitSeq(body, "\n") {
		if !strings.HasPrefix(line, prefix) {
			continue
		}
		i := strings.LastIndex(line, " ")
		v, err := strconv.ParseFloat(line[i+1:], 64)
		if err != nil {
			t.Fatalf("unparseable sample %q: %v", line, err)
		}
		sum += v
	}
	return sum, body
}

// scrapeExposition returns the exposition r serves on /metrics.
func scrapeExposition(t *testing.T, r http.Handler) string {
	t.Helper()
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /metrics = %d", rec.Code)
	}
	return rec.Body.String()
}

// TestListenerMetrics_EntryMCP — matrix row 19 (SC-011, D9, INV-9): a request
// to the listener moves both http_requests_total and
// http_request_duration_seconds under entry="mcp" with the route's own path
// label, /mcp and /mcp/ apart, as the internal port's /metrics shows; the
// probe and scrape paths are 404 there and counted under entry="mcp"; none of
// it is counted under entry="internal"; no label value holds the key or the
// session id the requests carried.
func TestListenerMetrics_EntryMCP(t *testing.T) {
	routers := buildListenerRouters(t, lazyPool(t), "https://skein-mcp.test", []string{"https://iden.test/realms/skein"})
	internal, listener := routers.internal, routers.mcp
	key := newAPIKeyValue(t)
	const sessionID = "listener-metrics-session-7f3a"

	series := func(name, labels string) string {
		return name + `{` + labels + `,skein_instance="` + routerTestInstance + `"`
	}
	read := func(s string) float64 {
		v, _ := sumSeries(t, internal, s+"}")
		return v
	}
	counter := func(method, path, status string) string {
		return series("http_requests_total", `entry="mcp",method="`+method+`",path="`+path+`"`) + `,status="` + status + `"`
	}
	duration := func(method, path string) string {
		return series("http_request_duration_seconds_count", `entry="mcp",method="`+method+`",path="`+path+`"`)
	}
	internalTotal := func() float64 {
		v, _ := sumSeries(t, internal, `http_requests_total{entry="internal"`)
		return v
	}

	beforeInternal := internalTotal()
	for _, path := range []string{"/mcp", "/mcp/"} {
		beforeCount, beforeDur := read(counter("POST", path, "401")), read(duration("POST", path))
		req := httptest.NewRequest(http.MethodPost, path, nil)
		// A foreign scheme: dropped by the classification, so the request is
		// a 401 without a key lookup, yet the key's text is on the request.
		req.Header.Set("Authorization", "Basic "+key)
		req.Header.Set("Mcp-Session-Id", sessionID)
		rec := httptest.NewRecorder()
		listener.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("POST %s = %d, want 401", path, rec.Code)
		}
		if got := read(counter("POST", path, "401")) - beforeCount; got != 1 {
			t.Errorf("http_requests_total{entry=mcp,path=%s,status=401} moved by %v, want 1", path, got)
		}
		if got := read(duration("POST", path)) - beforeDur; got != 1 {
			t.Errorf("http_request_duration_seconds_count{entry=mcp,path=%s} moved by %v, want 1", path, got)
		}
	}

	beforeUnmatched := read(counter("GET", "unmatched", "404"))
	beforeUnmatchedDur := read(duration("GET", "unmatched"))
	for _, path := range []string{"/healthz", "/ready", "/metrics"} {
		rec := httptest.NewRecorder()
		listener.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET %s on the listener = %d, want 404", path, rec.Code)
		}
	}
	if got := read(counter("GET", "unmatched", "404")) - beforeUnmatched; got != 3 {
		t.Errorf("the listener's probe and scrape paths counted %v times under entry=mcp, want 3", got)
	}
	if got := read(duration("GET", "unmatched")) - beforeUnmatchedDur; got != 3 {
		t.Errorf("the listener's probe and scrape paths observed %v times in the duration under entry=mcp, want 3", got)
	}

	if got := internalTotal() - beforeInternal; got != 0 {
		t.Errorf("the listener's requests moved entry=internal by %v, want 0", got)
	}
	exposition := scrapeExposition(t, internal)
	for _, secret := range []string{key, sessionID} {
		if strings.Contains(exposition, secret) {
			t.Errorf("/metrics holds a value the requests carried: %q", secret)
		}
	}
}

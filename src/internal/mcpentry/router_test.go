package mcpentry

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/go-chi/chi/v5/middleware"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"skein-api/internal/auth"
	"skein-api/internal/handler"
	"skein-api/internal/oauthmeta"
)

// tableBase is the public base URL of the table tests: a base path, so the
// computed document path differs from both fixed ones.
const tableBase = "https://edge.test/gw"

// countingHandler is a receiving handler of Deps that counts its calls.
type countingHandler struct {
	mu    sync.Mutex
	calls int
}

func (h *countingHandler) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	h.mu.Lock()
	h.calls++
	h.mu.Unlock()
	w.WriteHeader(http.StatusOK)
}

func (h *countingHandler) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.calls
}

// tableRig is the listener's router over a closed pool, with counting
// receivers behind every route and the production document handler behind a
// counting wrapper.
type tableRig struct {
	router                         http.Handler
	mcp, loader, script, poll, doc *countingHandler
	monitorToken                   *countingHandler
	importUpload, importResult     *countingHandler
	computedPath                   string
}

func newTableRig(t *testing.T) *tableRig {
	t.Helper()
	return newTableRigAt(t, tableBase)
}

// newTableRigAt is newTableRig for the public base URL base.
func newTableRigAt(t *testing.T, base string) *tableRig {
	t.Helper()
	pool, err := pgxpool.New(context.Background(),
		"postgres://mcpentry-test:mcpentry-test@127.0.0.1:1/mcpentry-test?sslmode=disable")
	if err != nil {
		t.Fatalf("pgxpool.New: %v", err)
	}
	pool.Close()
	desc, err := oauthmeta.Describe(base, []string{"https://iden.test/realms/skein"})
	if err != nil {
		t.Fatal(err)
	}
	rig := &tableRig{
		mcp: &countingHandler{}, loader: &countingHandler{}, script: &countingHandler{},
		poll: &countingHandler{}, doc: &countingHandler{}, monitorToken: &countingHandler{},
		importUpload: &countingHandler{}, importResult: &countingHandler{},
		computedPath: desc.WellKnownPath,
	}
	document := handler.ProtectedResourceMetadata(desc)
	rig.router = NewRouter(Deps{
		Pool:       pool,
		BcryptCost: auth.MinBcryptCost,
		MCP:        rig.mcp,
		MonitorToken: func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				rig.monitorToken.ServeHTTP(httptest.NewRecorder(), r)
				next.ServeHTTP(w, r)
			})
		},
		MonitorLoader: rig.loader,
		MonitorScript: rig.script,
		MonitorPoll:   rig.poll,
		ImportUpload:  rig.importUpload,
		ImportResult:  rig.importResult,
		OAuth:         desc,
		OAuthDocument: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rig.doc.ServeHTTP(httptest.NewRecorder(), r)
			document.ServeHTTP(w, r)
		}),
		Inflight: NewInflight(),
	})
	return rig
}

func (s *tableRig) serve(method, path string, set func(http.Header)) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	if set != nil {
		set(req.Header)
	}
	rec := httptest.NewRecorder()
	s.router.ServeHTTP(rec, req)
	return rec
}

// received is the total number of calls of every receiver and of the monitor
// token check.
func (s *tableRig) received() int {
	return s.mcp.count() + s.loader.count() + s.script.count() + s.poll.count() + s.doc.count() + s.monitorToken.count() +
		s.importUpload.count() + s.importResult.count()
}

// captureJSONLog makes a JSON logger at Debug the default for the test.
func captureJSONLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

func jsonLogLines(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()
	var out []map[string]any
	for line := range strings.SplitSeq(buf.String(), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("log line %q: %v", line, err)
		}
		out = append(out, m)
	}
	buf.Reset()
	return out
}

// scrapeSeries returns the value of one exact series of the process's
// default registry, 0 when absent.
func scrapeSeries(t *testing.T, series string) float64 {
	t.Helper()
	rec := httptest.NewRecorder()
	promhttp.HandlerFor(prometheus.DefaultGatherer, promhttp.HandlerOpts{}).
		ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	for line := range strings.SplitSeq(rec.Body.String(), "\n") {
		if v, ok := strings.CutPrefix(line, series+" "); ok {
			f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
			if err != nil {
				t.Fatalf("series %s: %v", series, err)
			}
			return f
		}
	}
	return 0
}

func twoKeys(t *testing.T) (string, string) {
	t.Helper()
	a, _, _, err := auth.GenerateAPIKey(auth.MinBcryptCost)
	if err != nil {
		t.Fatal(err)
	}
	b, _, _, err := auth.GenerateAPIKey(auth.MinBcryptCost)
	if err != nil {
		t.Fatal(err)
	}
	return a, b
}

const conflictReason = "X-Skein-Api-Key and Authorization carry different credentials"

// TestRouterTable_PathsOutsideTheTableAre404 — matrix row 20 (INV-1, SC-005
// on the listener): sub-paths of /mcp, /agent/v1 itself and an unknown path
// under it, the internal API, the probes, the scrape path, the public API and
// an unknown path are 404, and no receiver is reached.
func TestRouterTable_PathsOutsideTheTableAre404(t *testing.T) {
	s := newTableRig(t)
	for _, path := range []string{
		"/mcp/x", "/mcp/sub/path", "/ui/v1/projects", "/metrics", "/healthz", "/ready",
		"/api/v1/issues", "/unknown",
		// the monitor routes are exact: no prefix route under /agent/v1.
		"/agent/v1", "/agent/v1/", "/agent/v1/other",
		// dot segments are not cleaned: no monitor route matches.
		"/agent/v1/../v1/monitor-loader", "/agent/v1/./monitor-script", "/agent/v1/notifications/../notifications/poll",
	} {
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			if rec := s.serve(method, path, nil); rec.Code != http.StatusNotFound {
				t.Errorf("%s %s = %d, want 404", method, path, rec.Code)
			}
		}
	}
	if n := s.received(); n != 0 {
		t.Errorf("receivers were reached %d times", n)
	}
}

// TestRouterTable_MonitorRoutesAreGETOnly — matrix row 20: the monitor routes
// answer 405 with Allow: GET to POST, PUT, DELETE and HEAD, before the token
// check; the OAuth documents answer 404 to a method other than GET. Rows 95
// and 95b: the upload form, the result file and the upload helper of the
// import answer the same 405, before their handlers.
func TestRouterTable_MonitorRoutesAreGETOnly(t *testing.T) {
	s := newTableRig(t)
	for _, path := range []string{PathMonitorLoader, PathMonitorScript, PathNotificationsPoll,
		// Rows 95 and 95b: the routes of the import, with their handlers
		// counted like the others.
		PathImportUpload, PathImportResult, PathImportHelper} {
		for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodHead} {
			rec := s.serve(method, path, nil)
			if rec.Code != http.StatusMethodNotAllowed {
				t.Errorf("%s %s = %d, want 405", method, path, rec.Code)
			}
			if allow := rec.Header().Get("Allow"); !strings.Contains(allow, http.MethodGet) {
				t.Errorf("%s %s: Allow = %q, want GET in it", method, path, allow)
			}
		}
	}
	for _, path := range []string{oauthmeta.WellKnownRootPath, s.computedPath} {
		for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
			if rec := s.serve(method, path, nil); rec.Code != http.StatusNotFound {
				t.Errorf("%s %s = %d, want 404", method, path, rec.Code)
			}
		}
	}
	if n := s.received(); n != 0 {
		t.Errorf("receivers or the token check were reached %d times", n)
	}
}

// TestRouterTable_MethodOutsideChiPassesTheCommonLayer — matrix row 20
// (US-8, P-9): a method chi does not route goes through the common layer.
// On /mcp and /mcp/ it gets the key check — 401 with the Information line of
// outcome "none" without credentials, 400 with the conflict literal for two
// different keys — and is counted under entry="mcp", path="unmatched"; on a
// monitor route it is 405, on an OAuth document and an unknown path 404; no
// receiver is reached.
func TestRouterTable_MethodOutsideChiPassesTheCommonLayer(t *testing.T) {
	s := newTableRig(t)
	logs := captureJSONLog(t)
	keyA, keyB := twoKeys(t)
	conflict := func(h http.Header) {
		h.Set(auth.HeaderAPIKey, keyA)
		h.Set("Authorization", "Bearer "+keyB)
	}
	const method = "PROPFIND"
	series := func(status string) string {
		return `http_requests_total{entry="mcp",method="other",path="unmatched",status="` + status + `"}`
	}

	for _, path := range []string{PathMCP, PathMCPSlash} {
		t.Run(path, func(t *testing.T) {
			before401, before400 := scrapeSeries(t, series("401")), scrapeSeries(t, series("400"))
			jsonLogLines(t, logs)

			rec := s.serve(method, path, nil)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("%s %s without a key = %d, want 401", method, path, rec.Code)
			}
			var refused []map[string]any
			for _, l := range jsonLogLines(t, logs) {
				if l["msg"] == "mcp auth refused" {
					refused = append(refused, l)
				}
			}
			if len(refused) != 1 || refused[0]["level"] != "INFO" || refused[0]["authOutcome"] != "none" ||
				refused[0]["method"] != method || refused[0]["path"] != path {
				t.Errorf("want one Information line of outcome none for %s %s, got %v", method, path, refused)
			}

			rec = s.serve(method, path, conflict)
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), conflictReason) {
				t.Errorf("%s %s with two different keys = %d %s, want 400 with the conflict literal",
					method, path, rec.Code, rec.Body.String())
			}

			if got := scrapeSeries(t, series("401")) - before401; got != 1 {
				t.Errorf("entry=mcp path=unmatched status=401 moved by %v, want 1", got)
			}
			if got := scrapeSeries(t, series("400")) - before400; got != 1 {
				t.Errorf("entry=mcp path=unmatched status=400 moved by %v, want 1", got)
			}
		})
	}
	for _, path := range []string{PathMonitorLoader, PathMonitorScript, PathNotificationsPoll} {
		rec := s.serve(method, path, nil)
		if rec.Code != http.StatusMethodNotAllowed {
			t.Errorf("%s %s = %d, want 405", method, path, rec.Code)
		}
		if allow := rec.Header().Get("Allow"); !strings.Contains(allow, http.MethodGet) {
			t.Errorf("%s %s: Allow = %q, want GET in it", method, path, allow)
		}
	}
	// The computed document is matched outside chi and labelled with its own
	// path; the root document and an unknown path are chi's, which found no
	// route for this method: "unmatched".
	for _, c := range []struct{ path, label string }{
		{oauthmeta.WellKnownRootPath, "unmatched"},
		{s.computedPath, s.computedPath},
		{"/unknown", "unmatched"},
	} {
		notFound := `http_requests_total{entry="mcp",method="other",path="` + c.label + `",status="404"}`
		before := scrapeSeries(t, notFound)
		if rec := s.serve(method, c.path, nil); rec.Code != http.StatusNotFound {
			t.Errorf("%s %s = %d, want 404", method, c.path, rec.Code)
		}
		if got := scrapeSeries(t, notFound) - before; got != 1 {
			t.Errorf("%s %s: %s moved by %v, want 1", method, c.path, notFound, got)
		}
	}
	if n := s.received(); n != 0 {
		t.Errorf("receivers or the token check were reached %d times", n)
	}

	// Without a base path the document lives at the root path only: it is
	// chi's route, so this method on it is "unmatched" too.
	t.Run("root document only", func(t *testing.T) {
		root := newTableRigAt(t, "https://edge.test")
		notFound := `http_requests_total{entry="mcp",method="other",path="unmatched",status="404"}`
		before := scrapeSeries(t, notFound)
		if rec := root.serve(method, oauthmeta.WellKnownRootPath, nil); rec.Code != http.StatusNotFound {
			t.Errorf("%s %s = %d, want 404", method, oauthmeta.WellKnownRootPath, rec.Code)
		}
		if got := scrapeSeries(t, notFound) - before; got != 1 {
			t.Errorf("%s %s: %s moved by %v, want 1", method, oauthmeta.WellKnownRootPath, notFound, got)
		}
	})
}

// TestRouterTable_PutAndPatchOnMCPAreClassified — matrix row 20 (US-8): PUT
// and PATCH on /mcp get the same key check as POST: 401 without a key, 400
// for a conflict.
func TestRouterTable_PutAndPatchOnMCPAreClassified(t *testing.T) {
	s := newTableRig(t)
	keyA, keyB := twoKeys(t)
	for _, method := range []string{http.MethodPut, http.MethodPatch} {
		if rec := s.serve(method, PathMCP, nil); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s /mcp without a key = %d, want 401", method, rec.Code)
		}
		rec := s.serve(method, PathMCP, func(h http.Header) {
			h.Set(auth.HeaderAPIKey, keyA)
			h.Set("Authorization", "Bearer "+keyB)
		})
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), conflictReason) {
			t.Errorf("%s /mcp with a conflict = %d %s, want 400 with the conflict literal", method, rec.Code, rec.Body.String())
		}
	}
	if n := s.mcp.count(); n != 0 {
		t.Errorf("the MCP receiver was reached %d times", n)
	}
}

// TestRouterTable_HandlersGetARequestIDAndAPanicIs500 — the root's common
// layer as NewRouter documents it: a receiving handler finds a request id in
// its context (the MCP server joins its log lines by it), and a handler that
// panics is answered 500 by the listener's recovery, observed by the metrics
// with that status.
func TestRouterTable_HandlersGetARequestIDAndAPanicIs500(t *testing.T) {
	deps := stubDeps(t, "")
	var requestID string
	deps.MonitorLoader = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestID = middleware.GetReqID(r.Context())
		w.WriteHeader(http.StatusOK)
	})
	r := NewRouter(deps)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, PathMonitorLoader, nil))
	if rec.Code != http.StatusOK || requestID == "" {
		t.Errorf("GET %s = %d, request id at the handler %q; want 200 and a request id", PathMonitorLoader, rec.Code, requestID)
	}

	deps.MonitorLoader = http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic("monitor loader failed")
	})
	r = NewRouter(deps)
	serverError := `http_requests_total{entry="mcp",method="GET",path="` + PathMonitorLoader + `",status="500"}`
	before := scrapeSeries(t, serverError)
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, PathMonitorLoader, nil))
	if rec.Code != http.StatusInternalServerError {
		t.Errorf("GET %s with a panicking handler = %d, want 500", PathMonitorLoader, rec.Code)
	}
	if got := scrapeSeries(t, serverError) - before; got != 1 {
		t.Errorf("%s moved by %v, want 1", serverError, got)
	}
}

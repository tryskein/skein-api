package mcpentry

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"skein-api/internal/auth"
	"skein-api/internal/imports"
	"skein-api/internal/monitorcreds"
	"skein-api/internal/oauthmeta"
	"skein-api/internal/testsupport"
)

// pollAudience is the audience of the monitor token the listener's script
// and poll routes accept (the audience main.go gives auth.RequireMonitorToken).
const pollAudience = "notifications:poll"

// headerRecorder is a receiving handler of the listener's Deps: it answers
// 200 and keeps the headers, the method and the body of the last request it
// got.
type headerRecorder struct {
	mu     sync.Mutex
	got    http.Header
	method string
	body   []byte
	hits   int
}

func (h *headerRecorder) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	h.mu.Lock()
	h.got = r.Header.Clone()
	h.method = r.Method
	h.body = body
	h.hits++
	h.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{}`))
}

// take returns the headers of the last request and how many requests came
// since the previous take.
func (h *headerRecorder) take() (http.Header, int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	got, hits := h.got, h.hits
	h.got, h.hits = nil, 0
	return got, hits
}

// stripRig is the listener's router over a real database: a real key check
// on /mcp, a real monitor token check on script and poll, and recording
// handlers behind every route.
type stripRig struct {
	router                    http.Handler
	mcp, loader, script, poll *headerRecorder
	doc                       *headerRecorder
	importUpload, importRes   *headerRecorder
	key, token                string
	wellKnownPath, publicBase string
}

func newStripRig(t *testing.T, publicBase string) *stripRig {
	t.Helper()
	pool := testsupport.NewTestPool(t)
	ctx := context.Background()

	owner, _ := testsupport.SeedUser(t, pool, "user")
	project, prefix := testsupport.SeedProject(t, pool, owner, "mes")
	issue := testsupport.SeedIssue(t, pool, project, owner, prefix+"-1", "strip", "open", 2)

	plain, keyPrefix, hash, err := auth.GenerateAPIKey(auth.MinBcryptCost)
	if err != nil {
		t.Fatalf("GenerateAPIKey: %v", err)
	}
	keyID, _, err := testsupport.CreateOwnerKey(ctx, pool, owner, "strip test", keyPrefix, hash)
	if err != nil {
		t.Fatalf("create api key: %v", err)
	}
	// Registered after the user and the project, so it runs first; the
	// monitor credentials the key minted go with it (ON DELETE CASCADE).
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM api_keys WHERE id = $1`, keyID)
	})

	store := monitorcreds.New(pool, time.Hour)
	token, _, err := store.Mint(ctx, monitorcreds.MintParams{
		UserID:           owner,
		MintedByAPIKeyID: keyID,
		Audience:         pollAudience,
		Capability:       "read",
		ProjectID:        project,
		ScopeIssueID:     issue,
		EventTypes:       []string{"comment.created"},
	})
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}

	desc, err := oauthmeta.Describe(publicBase, []string{"https://iden.test/realms/skein"})
	if err != nil {
		t.Fatalf("oauthmeta.Describe(%q): %v", publicBase, err)
	}
	rig := &stripRig{
		mcp: &headerRecorder{}, loader: &headerRecorder{}, script: &headerRecorder{},
		poll: &headerRecorder{}, doc: &headerRecorder{},
		importUpload: &headerRecorder{}, importRes: &headerRecorder{},
		key: plain, token: token, wellKnownPath: desc.WellKnownPath, publicBase: publicBase,
	}
	rig.router = NewRouter(Deps{
		Pool:          pool,
		BcryptCost:    auth.MinBcryptCost,
		MCP:           rig.mcp,
		MonitorToken:  auth.RequireMonitorToken(store, pollAudience),
		MonitorLoader: rig.loader,
		MonitorScript: rig.script,
		MonitorPoll:   rig.poll,
		ImportUpload:  rig.importUpload,
		ImportResult:  rig.importRes,
		OAuth:         desc,
		OAuthDocument: rig.doc,
		Inflight:      NewInflight(),
	})
	return rig
}

// importTokenValue is the value of the import token header every request of
// these tests carries; only the two import token routes may receive it.
const importTokenValue = "sku_forged-import-token"

// forgedHeaders are the headers a direct client of the listener can send
// that must not reach a handler: every X-Skein-* of skein-api's own channels
// (one of them under a non-canonical key), a header named by the bare prefix,
// the import token header (which reaches the two import token routes only)
// and a browser Cookie.
var forgedHeaders = map[string]string{
	imports.TokenHeader:       importTokenValue,
	"X-Skein-":                "forged-bare-prefix",
	auth.HeaderInternalSecret: "forged-internal-secret",
	auth.HeaderUserID:         "00000000-0000-4000-8000-000000000001",
	auth.HeaderUserRole:       "admin",
	auth.HeaderUserIsExternal: "false",
	auth.HeaderUsername:       "forged",
	auth.HeaderClientIP:       "192.0.2.77",
	auth.HeaderSessionEpoch:   "9",
	auth.HeaderServiceCall:    auth.ServiceCallMarker,
	"X-Skein-Surface":         "internal",
	"Cookie":                  "skein_session=forged-browser-session",
}

// nonCanonicalSkeinHeader is set straight into the header map, bypassing
// canonicalisation, as a hand-built request can.
const nonCanonicalSkeinHeader = "x-skein-user-email"

// passedHeaders are the protocol headers every route must pass on.
var passedHeaders = map[string]string{
	"Mcp-Session-Id":       "strip-session-1",
	"X-Correlation-Id":     "strip-correlation-1",
	"Mcp-Protocol-Version": "2025-06-18",
}

// request builds a GET (POST for /mcp) to path with credential in
// X-Skein-Api-Key, a foreign Authorization, the forged headers and the
// protocol headers.
func (s *stripRig) request(method, path, credential string) *http.Request {
	req := httptest.NewRequest(method, path, nil)
	for name, v := range forgedHeaders {
		req.Header.Set(name, v)
	}
	req.Header[nonCanonicalSkeinHeader] = []string{"forged@test.local"}
	for name, v := range passedHeaders {
		req.Header.Set(name, v)
	}
	// Another scheme: a foreign Authorization the MCP classification drops,
	// so the native key decides and the request reaches the handler.
	req.Header.Set("Authorization", "Basic Zm9yZ2VkOmZvcmdlZA==")
	if credential != "" {
		req.Header.Set(auth.HeaderAPIKey, credential)
	}
	return req
}

// TestListenerStrip_HandlersGetNoCookieAuthorizationOrServiceHeaders — matrix
// row 15 (INV-12, INV-2, P-6): on every route of the listener's table the
// receiving handler gets neither Cookie nor Authorization nor any X-Skein-*
// header other than X-Skein-Api-Key, and does get Mcp-Session-Id,
// X-Correlation-Id and MCP-Protocol-Version. Matrix row 91 (INV-21): the
// import token header is the one exception, and only on import-upload and
// import-result, which get it unchanged. The OAuth document is checked at
// the root path, at the path-aware /mcp one and, with a base path, at the
// computed one.
func TestListenerStrip_HandlersGetNoCookieAuthorizationOrServiceHeaders(t *testing.T) {
	for _, base := range []string{"https://edge.test", "https://edge.test/agent/gw"} {
		t.Run(base, func(t *testing.T) {
			s := newStripRig(t, base)
			type route struct {
				name, method, path, credential string
				recv                           *headerRecorder
				// importToken: the route reads the import token header,
				// which must reach it unchanged.
				importToken bool
			}
			routes := []route{
				{"mcp", http.MethodPost, PathMCP, s.key, s.mcp, false},
				{"mcp slash", http.MethodPost, PathMCPSlash, s.key, s.mcp, false},
				{"loader", http.MethodGet, PathMonitorLoader, s.token, s.loader, false},
				{"script", http.MethodGet, PathMonitorScript, s.token, s.script, false},
				{"poll", http.MethodGet, PathNotificationsPoll, s.token, s.poll, false},
				{"root document", http.MethodGet, oauthmeta.WellKnownRootPath, s.key, s.doc, false},
				{"computed document", http.MethodGet, s.wellKnownPath, s.key, s.doc, false},
				{"import upload", http.MethodGet, PathImportUpload, s.key, s.importUpload, true},
				{"import result", http.MethodGet, PathImportResult, s.key, s.importRes, true},
			}
			for _, rt := range routes {
				t.Run(rt.name, func(t *testing.T) {
					rec := httptest.NewRecorder()
					s.router.ServeHTTP(rec, s.request(rt.method, rt.path, rt.credential))
					if rec.Code != http.StatusOK {
						t.Fatalf("%s %s = %d, want 200 (the handler must be reached); body %s",
							rt.method, rt.path, rec.Code, rec.Body.String())
					}
					got, hits := rt.recv.take()
					if hits != 1 {
						t.Fatalf("%s reached its handler %d times, want 1", rt.path, hits)
					}
					for name := range got {
						lower := strings.ToLower(name)
						switch {
						case lower == "cookie":
							t.Errorf("Cookie reached the handler: %q", got.Values(name))
						case lower == "authorization":
							t.Errorf("Authorization reached the handler: %q", got.Values(name))
						case rt.importToken && lower == strings.ToLower(imports.TokenHeader):
						case strings.HasPrefix(lower, "x-skein-") && lower != strings.ToLower(auth.HeaderAPIKey):
							t.Errorf("%s reached the handler", name)
						}
					}
					if rt.importToken {
						if v := got.Get(imports.TokenHeader); v != importTokenValue {
							t.Errorf("%s at the import token route = %q, want the token sent", imports.TokenHeader, v)
						}
					}
					if v := got.Get(auth.HeaderAPIKey); v != rt.credential {
						t.Errorf("X-Skein-Api-Key at the handler = %q, want the credential sent", v)
					}
					for name, want := range passedHeaders {
						if v := got.Get(name); v != want {
							t.Errorf("%s at the handler = %q, want %q", name, v, want)
						}
					}
				})
			}
		})
	}
}

// TestListenerStrip_MonitorTokenInBearerDoesNotAuthenticate — matrix row 15:
// on /agent/v1 the monitor token is a credential only in X-Skein-Api-Key; in
// Authorization: Bearer it authenticates nothing, and the handler is not
// reached.
func TestListenerStrip_MonitorTokenInBearerDoesNotAuthenticate(t *testing.T) {
	s := newStripRig(t, "https://edge.test")
	for _, rt := range []struct {
		path string
		recv *headerRecorder
	}{
		{PathMonitorScript, s.script},
		{PathNotificationsPoll, s.poll},
	} {
		t.Run(rt.path, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, rt.path, nil)
			req.Header.Set("Authorization", "Bearer "+s.token)
			rec := httptest.NewRecorder()
			s.router.ServeHTTP(rec, req)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("GET %s with the token in Bearer = %d, want 401; body %s", rt.path, rec.Code, rec.Body.String())
			}
			if _, hits := rt.recv.take(); hits != 0 {
				t.Errorf("the handler of %s was reached %d times", rt.path, hits)
			}
		})
	}
}

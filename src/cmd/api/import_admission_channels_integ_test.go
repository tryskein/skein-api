package main

// import_admission_channels_integ_test.go — matrix row 105a (INV-25): the
// hourly limit of import calls with a file is one budget of a user across
// the two channels of one stand — one pool, one config.Load, one import
// service. MCP is the authenticated /mcp of the production listener
// (buildRouter(…).mcp: mcpentry.NewRouter → auth.RequireMCPKey → mcp.Setup
// → the tools); REST is publicAPIServer over the same import service. A user
// U holds two real API keys: K1 for /mcp and K2 for REST.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"skein-api/internal/apikeys"
	"skein-api/internal/auth"
	"skein-api/internal/config"
	"skein-api/internal/dependencies"
	"skein-api/internal/handler"
	"skein-api/internal/imports"
	"skein-api/internal/issues"
	"skein-api/internal/notifications"
	"skein-api/internal/projects"
	"skein-api/internal/search"
	"skein-api/internal/storage"
	"skein-api/internal/testsupport"
	"skein-api/internal/users"
)

// channelStand is the stand of row 105a: the production MCP listener served
// over HTTP and the public REST server, both over one pool, one
// configuration and one import service.
type channelStand struct {
	t       *testing.T
	pool    *pgxpool.Pool
	s3      *s3Stub
	agent   *httptest.Server
	routers servingRouters
	rest    http.Handler
}

func newChannelStand(t *testing.T) *channelStand {
	t.Helper()
	pool := testsupport.NewTestPool(t)
	ctx := context.Background()
	stub := newS3Stub(t)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	agent := &httptest.Server{Listener: ln, Config: &http.Server{}}
	t.Setenv("DATABASE_URL", os.Getenv(testsupport.TestDatabaseURL))
	t.Setenv("SKEIN_INTERNAL_SECRET", wiringInternalSecret)
	t.Setenv("ENVIRONMENT", "development")
	t.Setenv("SKEIN_AGENT_PUBLIC_URL", "http://"+ln.Addr().String())
	for _, kv := range s3StubEnv(stub) {
		k, v, _ := strings.Cut(kv, "=")
		t.Setenv(k, v)
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	s3Client, err := storage.NewS3Client(ctx, storage.S3Config{Endpoint: cfg.S3URL, AccessKey: cfg.S3AccessKey,
		SecretKey: cfg.S3SecretKey, Bucket: cfg.S3Bucket, Region: cfg.S3Region})
	if err != nil {
		t.Fatalf("S3 client on the stub: %v", err)
	}

	issuesStore := issues.NewStore(pool)
	depsStore := dependencies.NewStore(pool)
	projectsStore := projects.NewStore(pool)
	searchSvc, err := search.NewService(search.NewStore(pool), nil, 0)
	if err != nil {
		t.Fatalf("search.NewService: %v", err)
	}
	routers := buildRouter(
		pool, cfg,
		nil, handler.NewProjectsHandler(pool, nil), nil,
		handler.NewIssuesHandler(pool, projectsStore, depsStore),
		handler.NewDependenciesHandler(pool, depsStore, issuesStore),
		handler.NewReadyHandler(pool, depsStore),
		handler.NewSearchHandler(searchSvc),
		nil, handler.NewBulkHandler(pool, issuesStore),
		nil, nil, nil,
		handler.NewIssuesAllHandler(pool, issuesStore, nil),
		nil, nil,
		users.NewStore(pool, auth.MinBcryptCost, apikeys.New(pool), "local", "", nil),
		issuesStore, depsStore, projectsStore, notifications.NewStore(pool), nil, searchSvc,
		s3Client,
		nil, nil, nil, nil, nil, nil, nil, nil, nil,
	)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := routers.imports.Executor.Stop(ctx); err != nil {
			t.Errorf("stopping the import executor: %v", err)
		}
	})
	agent.Config.Handler = routers.mcp
	agent.Start()
	t.Cleanup(agent.Close)

	// REST over the very import service /mcp runs on.
	deps := classDeps(pool)
	deps.Imports = publicImportDeps(cfg, routers.imports)
	srv, err := publicAPIServer(cfg, pool, deps, slog.New(&recordingHandler{}))
	if err != nil || srv == nil {
		t.Fatalf("publicAPIServer: %v %v", srv, err)
	}
	return &channelStand{t: t, pool: pool, s3: stub, agent: agent, routers: routers, rest: srv.Handler}
}

// channelUser is a user of the stand with a project and two real API keys:
// k1 goes to /mcp (through mcp, an importStack bound to k1 and its
// session), k2 to the public REST API.
type channelUser struct {
	st      *channelStand
	id      uuid.UUID
	project uuid.UUID
	k2      string
	mcp     *importStack
	n       int
}

// user seeds a user with a project, creates K1 and K2, and opens an MCP
// session with K1.
func (st *channelStand) user(name string) *channelUser {
	t := st.t
	t.Helper()
	id, _ := testsupport.SeedUser(t, st.pool, "user")
	project, prefix := testsupport.SeedProject(t, st.pool, id, name)
	t.Cleanup(func() {
		for _, q := range []string{
			`DELETE FROM import_attempts WHERE project_id = $1 OR owner_project_id = $1`,
			`DELETE FROM imports WHERE project_id = $1`,
			`DELETE FROM import_uploads WHERE project_id = $1`,
		} {
			if _, err := st.pool.Exec(context.Background(), q, project); err != nil {
				t.Errorf("removing the imports of the test project: %v", err)
			}
		}
	})
	key := func(label string) string {
		plain, keyPrefix, hash, err := auth.GenerateAPIKey(auth.MinBcryptCost)
		if err != nil {
			t.Fatal(err)
		}
		keyID, _, err := testsupport.CreateOwnerKey(context.Background(), st.pool, id, label, keyPrefix, hash)
		if err != nil {
			t.Fatalf("create a key: %v", err)
		}
		t.Cleanup(func() {
			_, _ = st.pool.Exec(context.Background(), `DELETE FROM agents WHERE api_key_id = $1`, keyID)
			_, _ = st.pool.Exec(context.Background(), `DELETE FROM api_keys WHERE id = $1`, keyID)
		})
		return plain
	}
	k1, k2 := key("channels mcp"), key("channels rest")
	m := &importStack{t: t, pool: st.pool, s3: st.s3, agent: st.agent, routers: st.routers,
		user: id, key: k1, project: project, prefix: prefix}
	m.session = m.initialize()
	return &channelUser{st: st, id: id, project: project, k2: k2, mcp: m}
}

// manifest is a fresh one-item manifest of the user's project.
func (u *channelUser) manifest() []byte {
	u.n++
	importID := fmt.Sprintf("channels-%s-%d", u.id.String()[:8], u.n)
	return []byte(`{"schema":"` + imports.SchemaV1 + `","importId":"` + importID + `","project":"` + u.project.String() +
		`","items":[{"key":"a","type":"task","title":"Channel import ` + importID + `"}]}`)
}

// overMCP makes a call with a file through /mcp with K1: an upload of a
// fresh manifest, then skein_import on it. It returns the error code of a
// refusal, "" for an import that succeeded.
func (u *channelUser) overMCP() string {
	t := u.st.t
	t.Helper()
	upload := u.mcp.upload(u.manifest())
	res := u.mcp.tool(map[string]any{"action": "import", "uploadId": upload, "kind": "directed"})
	a := decodeAnswer(t, res)
	if res.isError {
		return a.Error
	}
	if a.State != "succeeded" {
		t.Fatalf("an MCP import answered %s", res.text)
	}
	return ""
}

// overREST makes a call with a file through REST with K2: a multipart
// import of a fresh manifest. It returns the code of a refusal, "" for an
// import that succeeded.
func (u *channelUser) overREST() string {
	t := u.st.t
	t.Helper()
	ct, body := importMultipart(t, `{"kind":"directed"}`, u.manifest())
	req := httptest.NewRequest(http.MethodPost, "/api/v1/imports", bytes.NewReader(body))
	req.Header.Set("Content-Type", ct)
	req.Header.Set(auth.HeaderAPIKey, u.k2)
	rec := httptest.NewRecorder()
	u.st.rest.ServeHTTP(rec, req)
	var answer struct {
		Code  string `json:"code"`
		State string `json:"state"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &answer); err != nil {
		t.Fatalf("a REST import answered %d, not JSON: %s", rec.Code, rec.Body.Bytes())
	}
	if rec.Code == http.StatusOK && answer.State == "succeeded" {
		return ""
	}
	if rec.Code != http.StatusUnprocessableEntity || answer.Code == "" {
		t.Fatalf("a REST import answered %d %s", rec.Code, rec.Body.Bytes())
	}
	return answer.Code
}

// logged is the number of calls with a file logged for the user in the
// last hour.
func (u *channelUser) logged() int {
	return u.mcp.count(`SELECT count(*) FROM import_file_calls WHERE user_id = $1 AND called_at > now() - interval '1 hour'`, u.id)
}

// fill makes imports.HourlyFileCalls admitted calls with a file, MCP and
// REST in turn, and checks every one of them is logged under the user.
func (u *channelUser) fill() {
	t := u.st.t
	t.Helper()
	for i := 0; i < imports.HourlyFileCalls; i++ {
		channel, call := "MCP", u.overMCP
		if i%2 == 1 {
			channel, call = "REST", u.overREST
		}
		if code := call(); code != "" {
			t.Fatalf("call %d of %d through %s refused with %s", i+1, imports.HourlyFileCalls, channel, code)
		}
	}
	if got := u.logged(); got != imports.HourlyFileCalls {
		t.Fatalf("%d calls logged for the user, want %d: a channel logs under another user", got, imports.HourlyFileCalls)
	}
}

// refused asserts the answer of call is import_rate_limited and that it
// logged nothing.
func (u *channelUser) refused(channel string, call func() string) {
	t := u.st.t
	t.Helper()
	before := u.logged()
	if code := call(); code != "import_rate_limited" {
		t.Fatalf("over the limit through %s: %q, want import_rate_limited", channel, code)
	}
	if got := u.logged(); got != before {
		t.Errorf("a refused call through %s was logged (%d → %d)", channel, before, got)
	}
}

// control is the user V of the same hour: admitted on both channels while
// U is over the limit.
func (st *channelStand) control(name string) {
	t := st.t
	t.Helper()
	v := st.user(name)
	if code := v.overMCP(); code != "" {
		t.Errorf("V through MCP: %s, want admitted", code)
	}
	if code := v.overREST(); code != "" {
		t.Errorf("V through REST: %s, want admitted", code)
	}
}

// TestImportAdmission_ChannelsShareTheHour — row 105a: (a) after N =
// imports.HourlyFileCalls admitted calls with a file, MCP and REST in turn,
// the next call through /mcp with K1 is import_rate_limited; (b) the same
// with the next call through REST with K2; (c) once the oldest call of the
// hourly log is moved past the hour, exactly one more call is admitted and
// the one after it is import_rate_limited again. Each subcase has its own
// user U; a user V of the same hour is admitted on both channels. Red when
// the channels keep separate budgets, when the budget is keyed by the API
// key, or when K1 through the real entry resolves to someone else than U.
func TestImportAdmission_ChannelsShareTheHour(t *testing.T) {
	t.Run("the next call through MCP", func(t *testing.T) {
		st := newChannelStand(t)
		u := st.user("chmcp")
		u.fill()
		u.refused("MCP", u.overMCP)
		st.control("chvm")
	})
	t.Run("the next call through REST", func(t *testing.T) {
		st := newChannelStand(t)
		u := st.user("chrest")
		u.fill()
		u.refused("REST", u.overREST)
		st.control("chvr")
	})
	t.Run("the oldest call leaves the hour", func(t *testing.T) {
		st := newChannelStand(t)
		u := st.user("chslide")
		u.fill()
		u.refused("REST", u.overREST)
		if _, err := st.pool.Exec(context.Background(), `
UPDATE import_file_calls SET called_at = now() - interval '61 minutes'
 WHERE id = (SELECT id FROM import_file_calls WHERE user_id = $1 ORDER BY called_at, id LIMIT 1)`, u.id); err != nil {
			t.Fatalf("moving the oldest call out of the hour: %v", err)
		}
		if code := u.overMCP(); code != "" {
			t.Fatalf("the one call the freed place admits: %s, want admitted", code)
		}
		u.refused("REST", u.overREST)
		u.refused("MCP", u.overMCP)
		st.control("chvs")
	})
}

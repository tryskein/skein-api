package mcpentry

import (
	"context"
	"net/http"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"skein-api/internal/handler"
	"skein-api/internal/oauthmeta"
)

// stubDeps returns Deps of the listener's router whose handlers answer 200
// with the route's name and whose monitor token check passes every request.
// The pool connects lazily and is never used: no request of these tests
// reaches the key lookup. With publicBaseURL non-empty, OAuth discovery is on
// for that base URL and the documents are served by the production handler.
func stubDeps(t *testing.T, publicBaseURL string) Deps {
	t.Helper()
	pool, err := pgxpool.New(context.Background(),
		"postgres://mcpentry-test:mcpentry-test@127.0.0.1:1/mcpentry-test?sslmode=disable")
	if err != nil {
		t.Fatalf("pgxpool.New: %v", err)
	}
	t.Cleanup(pool.Close)

	named := func(name string) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(name))
		})
	}
	d := Deps{
		Pool:          pool,
		BcryptCost:    4,
		MCP:           named("mcp"),
		MonitorToken:  func(next http.Handler) http.Handler { return next },
		MonitorLoader: named("loader"),
		MonitorScript: named("script"),
		MonitorPoll:   named("poll"),
		ImportUpload:  named("import-upload"),
		ImportResult:  named("import-result"),
		Inflight:      NewInflight(),
	}
	if publicBaseURL != "" {
		desc, err := oauthmeta.Describe(publicBaseURL, []string{"https://iden.test/realms/skein"})
		if err != nil {
			t.Fatalf("oauthmeta.Describe(%q): %v", publicBaseURL, err)
		}
		d.OAuth = desc
		d.OAuthDocument = handler.ProtectedResourceMetadata(desc)
	}
	return d
}

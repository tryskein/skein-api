package publicapi_test

// issues_count_rig_test.go — the REST channel with the count of issues:
// the product routes plus CountIssuesRoute, under the rig's chain. While the
// count is not published it is not among ProductRoutes; this rig is how its
// tests and its measurement reach it.

import (
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"skein-api/internal/apikeys"
	"skein-api/internal/auth"
	"skein-api/internal/dependencies"
	"skein-api/internal/idempotency"
	"skein-api/internal/imports"
	"skein-api/internal/issues"
	"skein-api/internal/projects"
	"skein-api/internal/publicapi"
	"skein-api/internal/search"
	"skein-api/internal/spaces"
	"skein-api/internal/users"
)

// newCountRig is a REST-only rig whose router serves the product routes and
// the count of issues.
func newCountRig(t *testing.T, pool *pgxpool.Pool) *resourceRig {
	t.Helper()
	issuesStore := issues.NewStore(pool)
	searchSvc, err := search.NewService(search.NewStore(pool), nil, 0)
	if err != nil {
		t.Fatalf("search.NewService: %v", err)
	}
	doc, err := publicapi.NewOpenAPIDocument("")
	if err != nil {
		t.Fatalf("NewOpenAPIDocument: %v", err)
	}
	d := publicapi.Deps{
		Doc: doc, Pool: pool, Projects: projects.NewStore(pool),
		Users:             users.NewStore(pool, auth.MinBcryptCost, apikeys.New(pool), "local", "", nil),
		DefaultVisibility: spaces.VisibilityMembers,
		Issues:            issuesStore, Dependencies: dependencies.NewStore(pool), Search: searchSvc,
		Outcomes: idempotency.Hooks{},
		Spaces:   spaces.NewService(pool, spaces.Options{Creation: spaces.CreationAll}),
	}
	routes := append(publicapi.ProductRoutes(d), publicapi.CountIssuesRoute(d))
	rest := publicapi.NewRouter(publicapi.RouterOptions{OperationTimeout: 30 * time.Second, Chain: rigChain(pool),
		ImportReadLimit: imports.MultipartReadLimit, ReadTimeout: publicapi.ReadTimeout,
		Versions: publicapi.IssueVersions{Pool: pool, Issues: issuesStore}, Idempotency: idempotency.NewMiddleware(pool, 30*time.Second)},
		routes)
	return &resourceRig{t: t, pool: pool, restH: rest, sessions: map[string]string{}}
}

# skein-api

Go backend of Skein. It serves these ports (the operator API, off by default,
opens one more: `SKEIN_OPERATOR_API_PORT`, package `internal/operator`):

- the internal port (`PORT`): the REST API of the web UI `/ui/v1`, reached only
  through skein-web, which authenticates itself with `SKEIN_INTERNAL_SECRET`;
- the MCP listener (`SKEIN_MCP_PORT`, default `5104`, package
  `internal/mcpentry`): the MCP server `/mcp`, the agent task-monitor API
  `/agent/v1` and the OAuth protected-resource documents. Agents reach it
  through the public edge directly, with an API key or a monitor token;
  skein-web is not on this path and no internal secret is involved. Which
  credential each route takes (API key, monitor token or none) is stated by the
  listener's API document: its security schemes and `/mcp` in
  `src/internal/mcpentry/doc.go`, the routes of `/agent/v1` and the OAuth
  documents in the swag annotations of `src/internal/handler/agent_*.go` and
  `src/internal/handler/oauth_metadata.go`;
- the public REST API `/api/v1`, authenticated by an API key, on a port of its
  own (`SKEIN_PUBLIC_API_PORT`, package `internal/publicapi`). Read
  `docs/public-api.md` before changing the public API: rights, `force`,
  Idempotency-Key, limits and compatibility rules live there.

Background workers run in the same process.

This repository is cloned into `skein/projects/skein-api/` of the umbrella
workspace ([tryskein/skein](https://github.com/tryskein/skein)). The umbrella
`AGENTS.md` at the top of `skein/` holds the cross-service rules (no invention,
no hacks, one repository per change, 422 for business errors, `/healthz` and
`/ready`, `PORT`, no fallbacks for addresses and keys, logging, git tags, API
docs in the same commit). They are not repeated here.

## Stack

Go (version in `src/go.mod`), chi v5, `caarlos0/env/v11`, `log/slog`, pgx v5 +
pgxpool, pgvector-go, golang-migrate v4, sqlc, `mark3labs/mcp-go`, nats.go,
minio-go v7, webpush-go, prometheus/client_golang, swaggo/swag.

## Layout

```
src/
  cmd/api/                 main.go — config, pool, migrations, router (buildRouter), workers
                           mcp_tools.go — MCP tool registration
  internal/
    config/                env loading + validation (config.Load)
    handler/               REST, health, agent API, OAuth metadata handlers
    mcp/                   MCP server: tools, agent instructions, transport
    mcpentry/              MCP listener: its router (NewRouter), server, bind and stop
    storage/               pgxpool, S3 client, queries/ (sqlc input), generated/ (sqlc output, committed)
    operator/              separate operator API (own port, own OpenAPI document)
    publicapi/             public REST API: own server and port, route table routes.go, committed openapi/openapi.json
    <domain>/              one package per business domain (issues, projects, users, …)
  migrations/              golang-migrate SQL, 000NNN_name.{up,down}.sql
infra/postgres/            Postgres image used by the umbrella stacks (pgvector + pg_trgm, vector)
infra/test-runner/         Go + python3 image for the integration harness
docs/env-reference.md      every environment variable
docs/public-api.md         reference of the public API: rights, force, Idempotency-Key, limits, compatibility
scripts/measure-*.sh       size of MCP tools/list and of tool responses
scripts/generate-public-openapi.sh  regenerates the committed public OpenAPI 3.1 document
```

## Build and run

Inside the umbrella stack (from the top of `skein/`):

```bash
docker compose --env-file versions.env -f docker-compose.local.yml \
  -f docker-compose.local.build.yml up -d --build postgres skein-api
```

Standalone, against a Postgres that has the `pg_trgm` and `vector` extensions:

```bash
cd src && go build ./... && go vet ./...
DATABASE_URL='postgres://…' SKEIN_INTERNAL_SECRET='<16+ chars>' \
SKEIN_AGENT_PUBLIC_URL='http://localhost:5104' go run ./cmd/api/
```

Those three variables are required; the full list is in `docs/env-reference.md`.

## Rules for this repository

- **Migrations** are applied in-process at startup, before the router is built;
  a failed migration stops the process. Never edit a released migration — add
  the next `000NNN_name.{up,down}.sql`. Start each `.down.sql` with a header
  comment saying what the rollback drops: release planning relies on it (umbrella
  `DEPLOYMENT-NOTES.md`, section 2).
- **sqlc**: `src/internal/storage/generated/` is committed. After changing
  `src/migrations/*.up.sql` or `src/internal/storage/queries/*.sql`, run
  `cd src && sqlc generate` with sqlc 1.31.1 (the version in the headers of the
  generated files) and commit the result.
- **Configuration**: `docs/env-reference.md` is the only list of variables. Adding,
  renaming or removing a variable updates that file in the same commit.
- **API docs**: swag annotations on every handler. `go.mod` declares two swag
  tools, so `go tool swag` is ambiguous: always call a tool by its full package
  path.
  - Internal API, MCP listener and operator API — swag v1 (Swagger 2.0), output
    git-ignored. The internal API and the MCP listener are parsed from the same
    tree and told apart by tags: the listener's operations carry
    `mcp-transport`, `agent-monitor`, `agent-import` or `oauth-metadata`.
    `cd src && go tool github.com/swaggo/swag/cmd/swag init -g cmd/api/main.go -o docs/ --exclude internal/operator,internal/publicapi --tags '!mcp-transport,!agent-monitor,!agent-import,!oauth-metadata'`,
    `cd src && go tool github.com/swaggo/swag/cmd/swag init -g internal/mcpentry/doc.go -o docs/mcp --instanceName mcp --exclude internal/operator,internal/publicapi --tags mcp-transport,agent-monitor,agent-import,oauth-metadata`
    and `cd src && go tool github.com/swaggo/swag/cmd/swag init -g server.go -d internal/operator --instanceName operator -o docs/operator`.
    The `tool github.com/swaggo/swag/cmd/swag` line in `go.mod` keeps the module
    requirement that the generated `src/docs/docs.go` needs; do not drop it.
  - Public API (`internal/publicapi`) — swag v2 (`github.com/swaggo/swag/v2/cmd/swag`,
    OpenAPI 3.1): `scripts/generate-public-openapi.sh`. It writes
    `src/internal/publicapi/openapi/openapi.json`, which is committed; after
    changing an annotation in `internal/publicapi`, run it and commit the result.
- **Route list**: `buildRouter` in `src/cmd/api/main.go` is the authoritative
  list of routes of the internal port; `mcpentry.NewRouter` in
  `src/internal/mcpentry/router.go` is the one list of routes of the MCP
  listener (`/mcp`, `/agent/v1`, the OAuth documents), and none of them is
  registered on the internal port; `ProductRoutes` in
  `src/internal/publicapi/routes.go` is the one list of the public API.
- **Service routes**: a route of the internal API (`/ui/v1`, transitional
  `/api/v1`) that does not need a user is registered only in the service group
  (`mountServiceGroup` in `src/cmd/api/main.go`), which requires the marker
  `X-Skein-Service-Call: 1` and answers 403 `service_call_required` without
  it. Its path lies under `auth/` (except `GET auth/me`), `hub/` or
  `internal/` — the paths skein-web refuses to proxy for a browser; a route
  that needs another path extends that class in skein-web first.
- **Theme mirrors**: `internal/themes/schema.go#TokenSchema` mirrors
  `TOKEN_SECTIONS` in skein-frontend `src/lib/themeTokens.ts`;
  `internal/themes/roles.go#RetiredRoles` mirrors `LEGACY_TO_NEW` in
  `src/lib/themeMigration.ts`. After changing either side: update the mirror,
  regenerate the goldens deliberately
  (`SKEIN_UPDATE_TOKEN_CATALOGUE=1 go test ./internal/themes/ -run TestCatalogueGolden`,
  `SKEIN_UPDATE_RETIRED_ROLES=1 go test ./internal/themes/ -run TestRetiredRolesGolden`),
  re-check the role summary in `internal/mcp/tools/theme_instructions.md`, and run
  `./scripts/check-theme-mirror.sh` from the top of `skein/`. This repository's
  own CI cannot compare the two sides.

### Cost of MCP responses

An agent pays for every byte of an MCP tool response for the rest of its
session — the response stays in the transcript.

- Changing a tool's response or description: estimate the bytes an agent gets
  per call and per hour of normal work, including periodic fields and fields
  added by middleware. Measure with `scripts/measure-tools-list.sh [tool…]`
  (descriptors) and `scripts/measure-tool-responses.sh [tool…]` (responses; needs
  `TEST_DATABASE_URL`).
- A field the agent cannot turn into an action does not go into the response.
- Large texts (scripts, guides) are served by a separate tool on request, not
  embedded in responses.

## Testing

### Kinds

| Kind | Status | What it is here | Local command | Narrowed run | Where |
|---|---|---|---|---|---|
| unit | on | Go tests without a database (DB-backed tests `t.Skip` without `TEST_DATABASE_URL`) + stdlib `unittest` tests of the served monitor runner | `cd src && go test -count=1 ./...` and the Python loop below | `cd src && go test -count=1 -run '<regexp>' ./internal/<pkg>/...`; `python3 src/<path>_test.py` | `src/**/*_test.go`, `src/**/*_test.py` |
| integration | on | store, handler and MCP tests against the real migrated schema; NATS in-process, S3 stubbed | from the top of `skein/`: `./scripts/integration-test.sh` | `./scripts/integration-test.sh -p 1 ./internal/<pkg>/...` (add `-run '<regexp>'`) | same suite, gated by `TEST_DATABASE_URL` |
| e2e | via skein-frontend | none of its own; the product e2e suite of skein-frontend runs against a live stack built with this image | from the top of `skein/`: `./scripts/e2e-test.sh` | `./scripts/e2e-test.sh -- -g '<title>'` | `skein-frontend/browser/e2e/` |
| smoke (image contract) | not used | — | — | — | — |
| mutation | on (progon) | gomutants for Go, mutmut for the Python runner and the upload helper of the import (only they are mutated; the loader is copied for its tests); one run on the diff of a whole piece of work, not per change | `progon api mutation --since <base>`; `progon api pymutation <mutant pattern>` | the targets (below) | `.progon/api.toml`; mutmut configuration in `src/setup.cfg` |
| source-reading checks | two permitted | (1) routes of the **assembled** router under `/agent/v1` are GET/HEAD only; needed until it is decided that `/agent/v1` gets a write route. (2) routes of the **assembled** public router (`chi.Walk`) ↔ paths and methods of the embedded public OpenAPI document, both ways, with the operationId, the key right and the `force` query parameter (exactly on the guarded operations) of each operation as `routes.go` declares them; permitted by the owner because the public spec is declared apart from the routes, needed while that stays so | part of unit | (1) `cd src && go test -count=1 -run TestAgentRoutes_ReadOnly ./cmd/api/`; (2) `cd src && go test -count=1 -run TestPublicRoutesMatchOpenAPI ./cmd/api/` | (1) `src/cmd/api/agent_routes_readonly_test.go`; (2) `src/cmd/api/public_routes_spec_test.go` |
| artifact contract | not used | — | — | — | — |

Python runner tests (from the repository root):

```bash
(cd src && find . -name '*_test.py' | sort | while IFS= read -r f; do python3 "$f" || exit 1; done)
```

### Running on the test VMs (progon)

The profile is `.progon/api.toml`; run from the repository root:

| Kind | Command | Narrowed run |
|---|---|---|
| unit | `progon api unit` | `progon api unit ./internal/<pkg>/ -run '<regexp>'` |
| integ | `progon api integ` | `progon api integ ./internal/<pkg>/ -run '<regexp>'` |
| mutation | `progon api mutation ./internal/<pkg>/` | the package patterns are the targets; `--since <ref>` limits it to changed lines |
| pyunit | `progon api pyunit` | `progon api pyunit <file>` — a path relative to `src`, e.g. `internal/handler/assets/runner_tests/monitor_runner_test.py` |
| pyunit36 | `progon api pyunit36` | `progon api pyunit36 <file>` — only `*_py36_test.py` files (stdlib of Python 3.6), run on a Python 3.6 image: the lowest Python of POSIX the runner, the loader and the starter support |
| pymutation | `progon api pymutation <mutant pattern>` | the targets are mutmut mutant name patterns, named by the module of a part's file: `'internal.monitorassets.runner.*'` (every part), `'internal.monitorassets.runner.<part>.*'` (one part), `'internal.monitorassets.runner.core.x_build_url*'` (one function), `'internal.imports.assets.helper.skein-import-upload.*'` (the upload helper of the import); no `--since` (mutmut has no diff mode) |
| py27 | `progon api py27` | none: one script, `scripts/progon/starter-py27.sh`; it runs both modes of the monitor starter (`src/internal/mcp/tools/assets/monitor_starter.py`) with Python 2.7 and prints TAP: an old interpreter gets the stop line `config_invalid`, not a SyntaxError |
| measure | `progon api measure` | none: one script, `scripts/progon/measure.sh`; it prints `MEASURE_*` lines of `scripts/measure-tools-list.sh` and `scripts/measure-tool-responses.sh` against the same Postgres fixture and migrations as `integ` |

`integ` starts a `pgvector/pgvector:0.8.7-pg18` fixture (pinned by digest) with `pg_trgm` and `vector`,
applies `src/migrations` with golang-migrate and runs the packages serially
(`-p 1`, set in the profile). `mutation` runs gomutants with one worker and
`GOFLAGS=-p=1` against the same Postgres fixture and migrations as `integ`, so
DB-backed tests take part; a full run takes hours, so name packages or use
`--since`.
`pyunit` runs every `*_test.py` under `src` on its own (`python3 <file> -v`) in a
Python image. `pymutation` runs mutmut over the paths named in the `[mutmut]`
section of `src/setup.cfg`; the tests it drives are the same `*_test.py` files,
collected by pytest. The Go kinds `unit` and `integ` install `python3` on top of
the Go image.
`pymutation` measures only what the tests run in process: the harness
(`runner_tests/harness.py#load_runner`) runs each part under the module of its
file (`PART_MODULE_PREFIX` and the part's name), which mutmut's trampoline keys
match. A test that starts the runner (or the loader) as a subprocess runs it as
`__main__`, so the mutants it would kill are not attributed to it and can show
as survived. Read a survivor on a line only subprocess tests reach as not
measured, not as a gap of the suite. The test files that run the runner, the
loader, the starter or prepare only as subprocesses are left out of mutmut's
collection (`--ignore` in the `[mutmut]` section of `src/setup.cfg`); in the
other files such a test carries `harness.subprocess_runner`, and a test that
measures the size of the parts' text carries `harness.source_size`: both skip
it under mutmut only (`harness.py#UNDER_MUTMUT`), and the pyunit kinds run it.
Its stats step runs the whole collection in one process (the profile gives the
kind 16 GiB: 6 GiB is killed by OOM). Each run repeats generation, stats and
clean tests before its first mutant and needs time to collect results after
its last mutant. For a large measurement, use separate `--keep` runs with
quoted function or mutant-name patterns sized to finish comfortably inside
the timeout. Use completed runs to estimate setup, mutation and report time.
`--split` balances the count of named targets, so a whole module and a small
function pattern both count as one target. Split slow functions by mutant
name if needed.

For example, from the repository root:

```bash
progon api pymutation --keep 'internal.monitorassets.runner.text.x_plain_text*'
progon show <run> --json
```

Check the named mutant statuses in the report. A timeout can end the runner
before `mutmut results` writes them, even with `--keep`. If that happens,
rerun smaller selections. Pending and unmeasured mutants still need a run.

To instrument a single part, copy `.progon/api.toml` to a temporary directory
as `api.toml` and set its `root` to the absolute repository path. Add a
`prepare` entry under `[kind.pymutation]` in the copy, then use
`--profile <copied-api.toml> --keep` with patterns from that part:

```toml
prepare = ['''printf '\nonly_mutate = internal/monitorassets/runner/text.py\n' >> setup.cfg''']
```

This modifies the VM snapshot's mutmut configuration. Mutmut copies the
other parts and collects the full test suite.

To confirm individual kills with the tests that just changed, set
`PYTEST_ADDOPTS` in the copied profile's `[kind.pymutation.env]` to a
pytest `-k` filter for those test files. A kill by the selected tests
confirms the kill. To classify a survivor or a mutant without coverage,
remove that `PYTEST_ADDOPTS` filter from the temporary profile and rerun
with the full collection. Keep `only_mutate` set to the same part.

### Project specifics

- Unit and integration are one suite; `TEST_DATABASE_URL` separates them, not
  build tags.
- No source-reading checks are added beyond the two in the table. Existing
  structural guards (users of `internal/astguard`) are left as they are —
  neither removed nor extended.
- Checks that are not tests but must stay green: `cd src && go vet ./...`,
  `cd src && gofmt -l .` (empty output), the sqlc check
  `cd src && sqlc generate && git status --porcelain --untracked-files=all -- internal/storage/generated`
  (empty output), the public OpenAPI check
  `scripts/generate-public-openapi.sh && git status --porcelain --untracked-files=all -- src/internal/publicapi/openapi`
  (empty output; `ci.yml` job `public-openapi`), and the linter of that
  document, vacuum (version `VACUUM_VERSION` in `ci.yml`):
  `vacuum lint --errors --fail-severity error --min-score 0 src/internal/publicapi/openapi/openapi.json`
  (exit code 0; a finding of severity error is red, warnings are not).

### Prerequisites

- `TEST_DATABASE_URL` — without it DB-backed tests skip. The harness sets it.
  To use your own database instead of the harness, migrate it with
  `migrate -path src/migrations -database "$TEST_DATABASE_URL" up` (extensions
  `pg_trgm` and `vector` created first), then `cd src && go test -p 1 -count=1 ./...`.
- docker — needed for integration and e2e (the harnesses start the stack), not
  for unit.
- `python3` (stdlib only) — for the Python runner tests and for Go tests that
  execute the served runner; without it those parts skip. The progon kinds
  `unit` and `integ` have `python3`, so a skip of those Go tests there is a
  defect of the run, not the norm.
- No secrets. The dev password `qwerty12` exists only in the local/test compose
  files.

### When what runs

| Event | unit | integration | e2e | smoke | mutation | other |
|---|---|---|---|---|---|---|
| pull request | `ci.yml` job `unit` | `ci.yml` job `integration` | not run | not used | not run | `ci.yml` jobs `lint`, `sqlc-generated`, `public-openapi`; `theme-mirror.yml` when `src/internal/themes/**` changes |
| push to `main` | same as pull request | same | not run | not used | not run | same |
| release tag `X.Y.Z` | `ci.yml`, called by `release.yml` | same | not run | not used | not run | `release.yml` publishes `ghcr.io/tryskein/skein-api` |
| tag `X.Y.Z-rc.N` | nothing | nothing | nothing | nothing | nothing | nothing is published |

Workflows live in `.github/workflows/`. `ci.yml` also runs on `workflow_call`.
`integration` uses a `pgvector/pgvector:0.8.7-pg18` service container (pinned by digest), creates
`pg_trgm` and `vector`, applies `src/migrations` with golang-migrate and runs
`go test -v -p 1 -count=1 ./...`; a run with zero passed tests is red.
`public-openapi` runs `scripts/generate-public-openapi.sh` and is red when
`src/internal/publicapi/openapi` differs from the committed document or when
vacuum finds an error in it.
`release.yml` starts only for a tag matching `X.Y.Z`, checks that the tagged
commit is on `main`, runs `ci.yml`, builds `linux/amd64` and `linux/arm64`
natively, publishes the manifest (`X.Y.Z` and `latest`) from jobs bound to the
`release` environment, then creates the GitHub Release. `theme-mirror.yml`
checks out `tryskein/skein` and `tryskein/skein-frontend` (`main`) next to this
repository and runs `scripts/check-theme-mirror.sh` of the umbrella; it is not
part of the release.

### Pitfalls

- **`-p 1` is mandatory for integration.** The database is shared, and the
  `migrations` package rewinds the schema (`Dirty database version …`); without
  it other packages fail with `SQLSTATE 40001`. Any argument passed to the
  harness replaces its default `-p 1 ./...` entirely, so a narrowed run is always
  `./scripts/integration-test.sh -p 1 <packages>`.
- **`HOST_WORKSPACE` inside a devcontainer**: the daemon-side path of the
  `skein` directory (the test compose mounts `projects/skein-api/src` and
  `src/migrations` from there). Without it the migrate step fails with
  `error: first .: file does not exist`:
  `HOST_WORKSPACE=<daemon-side path of skein> ./scripts/integration-test.sh -p 1 <packages>`.
- The harness forces `-count=1` and `-v`; the go test cache does not see the
  database contents.
- A run in which zero top-level tests reached `--- PASS:` is red (`ZERO tests
  executed`). A partly skipped run is not caught — read the skip count it prints.
- Every harness run has its own compose project `skein-itest-<run id>` and
  network, so parallel runs do not collide. `docker-compose.test.yml` cannot be
  started without the script (it needs `SKEIN_ITEST_NETWORK`). A run killed with
  `kill -9` leaves its `skein-itest-*` project behind (`docker compose ls -a`);
  remove it only after making sure it is not someone else's live run.
- `SKEIN_TEST_PARALLEL_PKGS` does **not** control `-p`: it makes the
  `requireSerialPackages` guards skip their tests, losing coverage. Do not set
  it without a reason.
- `internal/outbox`: `resetOutbox()` is global. A red outbox test under `-p 1`
  is a real bug, not a flake.
- Python runner tests: each `*_test.py` runs on its own with `python3 <file>`
  (`unittest`, no pytest). A file counts only if it prints `Ran N tests` and N
  minus the `skipped=` count is at least 1. `-run` narrows only Go. The suite starts a fake
  HTTP server and the runner as subprocesses and takes tens of seconds.
- `scripts/measure-tool-responses.sh` needs a migrated database in
  `TEST_DATABASE_URL`; the integration harness does not forward its measurement
  switch, so the harness is not a way to run it. `progon api measure` runs it
  on a test VM.

### Kinds without automatic runs

- e2e and mutation are not run by the workflows.
- e2e for this image runs only through `./scripts/e2e-test.sh` from the top of
  `skein/`.

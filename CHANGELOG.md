# Changelog

All notable changes to **skein-api** (Go REST + MCP backend).

## [2.8.0] - 2026-12-24

- The task monitor no longer stops silently when its token runs out: every poll reports the token's deadline, and the agent gets a `token_expiring` warning through its usual channel at most 50 minutes before the 12-hour cap, with the command to start a new monitor (sk-1265).
- When the monitor stops because its token expired or the issue is no longer visible, the agent gets a final message by every delivery method (stream, exit-on-event, detached channels, journal) with the reason, the time and the command to start a new monitor (sk-1265).
- A monitor poll without a cursor reads from the moment the token was minted instead of from now, so a monitor that lost its position does not miss events since its start (sk-1265).
- The monitor guide and the delivery instructions of every agent say which stop lines a `token_expiring` warning outranks (sk-1265).

### Upgrade notes

- No migrations and no new environment variables.
- Monitor commands issued before the upgrade stop with `runner_mismatch`: ask `skein_get_monitor_script` for a new command (sk-1265).
- A monitor poll without a cursor may now return events from up to 12 hours back, since the token was minted; a cursor older than the mint is still raised to it (sk-1265).

## [2.7.0] - 2026-12-17

- Public REST API, step 2, closer to the MCP tools: a start-of-work summary (`/me/agenda`), issue counts (`/issues/count`), the history of an issue, a project and the caller (`activity`), watchers, project labels, people, and the caller's themes (list, create, change, preview, guide); `getIssue` takes `include=depsCounts`, `listComments` takes `since` (sk-907.1).
- Issue lists support keeping an outside copy in sync: filters by change time, ascending order and counts; the cycle is described in docs/public-api.md (sk-907.1).
- Every public API answer carries a request id (`X-Request-Id`, also in error bodies and logs); counted requests get `RateLimit-*` headers, and a 429 names the limit it hit. MCP session errors carry the request id too (sk-907.1, sk-1178).
- Cross-project search pages its results without losing or repeating rows; a cursor it cannot continue is refused with 400 instead of a 500, and an unavailable semantic layer is reported as `semantic_search_unavailable` (sk-1087, sk-1227).
- Filtered semantic search on pgvector 0.8 or later no longer comes back short when the filter is narrow (sk-674.3).
- File import fixes: repeated hash id collisions are refused cleanly, an accepted import reports its id at once, and refusal reports name the right project (sk-1216, sk-1218, sk-1220, sk-1223, sk-1244).

### Upgrade notes

- No migrations and no new environment variables.
- Stricter cursors: a search continued with a cursor of a plain list, or a list cursor without its time, is now refused with 400 (sk-1227, sk-1243).
- pgvector 0.8 or later is recommended for filtered semantic search; older versions work as before (sk-674.3).
- A reverse proxy in front of skein-api may replace `X-Request-Id`; see docs/public-api.md (sk-1249).

## [2.6.0] - 2026-12-10

- Import a whole issue tree from one JSON manifest in one operation: MCP tool `skein_import` and REST `/api/v1/imports`. The file goes from disk straight to storage, the tree with its edges and statuses is created all or nothing, a repeat never duplicates, every error of a bad file is reported at once. The MCP answer stays a few hundred bytes whatever the size of the tree; the id map and details come as a result file. The manifest schema, an example and the error codes are published on the MCP listener (sk-720).
- Several agents creating children of one parent at the same time no longer occasionally get a serialization error on one of them (sk-1189).
- Security: mcp-go and other Go dependencies updated, including mcp-go past GO-2026-6911; the runtime image moves to Alpine 3.25 with current system packages (sk-1172.2, sk-1171).
- skein-api can run as a stdio MCP server for catalogue checks such as Glama (sk-931.7.2.1).

### Upgrade notes

- Size PostgreSQL connections anew: a skein-api process now opens up to 2 × `DATABASE_MAX_CONNS` + 1 connections (a counter-lock pool of the same size beside the main pool, and the import janitor). Plan `max_connections` ≥ (replicas + rollout surge) × that, with headroom, or lower `DATABASE_MAX_CONNS`; see env-reference (sk-720).
- Migrations 000093–000095 add the import tables; they apply at start-up (sk-720).

## [2.5.0] - 2026-12-08

- New optional `SKEIN_INITIAL_API_KEY`: on a fresh database the first administrator gets this API key along with the account, so an automatically started server (a compose demo, CI, an MCP catalogue check) is usable by an agent at once. It is an ordinary write key and can be revoked in the UI; see env-reference (sk-931.7.1).
- The cross-project issue list (MCP `skein_list` with `crossProject`, the public API list without a project) now applies the labels, priority, pinned, source and parent filters instead of ignoring them (sk-807).
- The epic subtree of the tree view follows only the parent–child hierarchy; other links show as single rows under their issue. An epic without children no longer reports that its subtree exceeds 1,000 nodes, and the error says whether the subtree or its links went over the limit (sk-966).
- A subscription to `issue.closed` is still refused, but the refusal now names `issue.status_changed` as the event that carries closes (sk-809).
- The `skein_remind` description says where a reminder rings: in the ringing list and as a push, not in the notification inbox (sk-810).
- Security: an external user deactivated by the removal from their last project keeps no session; sessions issued before a deactivation do not come back after a reactivation (sk-1046).
- Security: the first administrator's password follows the same length policy as every other password (sk-1068).
- Two administrators demoted or removed at the same moment no longer fail with a spurious concurrency error; the last administrator stays protected (sk-1144).

### Upgrade notes

- A new installation whose `SKEIN_INITIAL_ADMIN_PASSWORD` is shorter than 12 characters or longer than 72 bytes no longer starts. Installed instances are not affected: the password is checked only when the users table is empty (sk-1068).
- The cross-project issue list refuses the title filter `text` with `validation_error` instead of ignoring it; use the full-text `q` there (sk-807).

## [2.4.1] - 2026-12-07

- The task monitor identifies itself with the User-Agent `skein-monitor/1` on every request, so a CDN or web firewall in front of Skein can let it through instead of blocking it as an unknown script (sk-1140).
- A 403 on the monitor poll stops the monitor for good only when Skein itself reports that the issue is no longer visible; any other 403, for example from a proxy or a firewall, pauses the monitor and keeps its token and position, so no notification is lost (sk-1140).
- The monitor loaders treat any 403 on download as an unreachable server and leave every local file in place (sk-1140).

### Upgrade notes

- Monitor commands issued before the upgrade stop with `runner_mismatch`: ask `skein_get_monitor_script` for a new command (sk-1140).
- Behind Cloudflare or a similar edge that challenges scripts, allow the User-Agent `skein-monitor/1` (or the paths `/mcp`, `/agent/v1`) to pass without a browser check (sk-1140).

## [2.4.0] - 2026-12-06

- skein-api serves MCP (`/mcp`), the task monitor (`/agent/v1`) and the OAuth protected-resource documents itself, on a listener of its own: `SKEIN_MCP_PORT`, default 5104. Agents no longer pass through skein-web: one hop less, and a skein-web release no longer touches them. Public addresses, MCP tools and issued monitor commands are unchanged (sk-907.3).
- The API key is accepted in `X-Skein-Api-Key` or as `Authorization: Bearer ska_…`, as before; the listener serves only these paths and answers 404 to everything else (sk-907.3).
- Long MCP streams are not cut by a server write timeout, and stopping skein-api closes them cleanly (sk-907.3).
- The log has a line for every new MCP session and every refused credential, without the credential itself (sk-907.3).
- HTTP metrics of the listener carry `entry="mcp"` (sk-907.3).

### Upgrade notes

- **Kubernetes or your own ingress:** route `/mcp`, `/agent/v1` and `/.well-known/oauth-protected-resource*` to skein-api port 5104, add the port to the skein-api Service and, with a default-deny NetworkPolicy, let the ingress (and skein-frontend) reach it. Order, window and rollback: umbrella `DEPLOYMENT-NOTES.md`, section 6; example: `deploy/kubernetes` (sk-907.3).
- **docker compose:** updating the images is enough; the nginx of skein-frontend switches the routes itself (sk-907.3).
- Upgrade skein-api 2.4.0, skein-web 2.2.0 and skein-frontend 2.3.0 together: any mix with older versions breaks MCP and the monitors (sk-907.3).
- `/mcp`, `/agent/v1` and the OAuth documents are no longer served on the internal port (`PORT`) (sk-907.3).
- Open MCP sessions are cut once; clients reconnect at the same address. Monitor commands issued before the upgrade keep working (sk-907.3).
- The 504 with `outcome:"unknown"` from the skein-web proxy is gone: a call that outlives your edge's timeout gets the edge's error (sk-907.3).
- No host check on the MCP listener: skein-web's `SKEIN_ALLOWED_HOSTS` no longer covers `/mcp` and `/agent/v1`; decide at the edge which hosts reach them (sk-907.3).
- Do not name a Kubernetes Service `skein-mcp`: its service link variable `SKEIN_MCP_PORT=tcp://…` stops skein-api from starting (sk-907.3).

## [2.3.1] - 2026-12-01

- The monitor journal records the cursor the server actually refused, not the one sent before it (sk-1117.11).
- A settings key that starts with `...` is read as a key, not as the end of a YAML document (sk-1117.15).
- On Windows with an older Python, a poll answer that arrives at the request deadline is refused as late (sk-1117.15).
- Registry and settings checks refuse a duplicate key inside a raw JSON value, a comparison of a plain value with a JSON object or list, and a regex repeat count with a leading zero (sk-1117.16).

## [2.3.0] - 2026-11-29

- The task monitor wakes agents other than Claude Code: `skein_get_monitor_script`
  takes `client` and `platform`, a preflight picks the way to reach that agent
  (its own stream or queue, exit on event, a host such as Zavod, Paseo or Orca,
  a terminal channel such as tmux) and the response describes only that way.
  The supported agents and environments are listed in the umbrella
  `docs/agent-monitor.md` (sk-1103, sk-1112).
- The monitor runs on Windows (`platform="windows"` with `tokenDir`): the token
  and the monitor state live in private directories of the user (sk-1103).
- The start command is a short starter: the loader is downloaded from the
  server and checked against the digest in the command, so an agent no longer
  copies the whole loader through its context (sk-1103).
- Notifications that reach the agent are shorter: no issue title, no
  notification id and no per-event echo instruction; the runner drops the
  agent's own echo itself (sk-1121).
- Two detached monitors of one agent on a machine do not wake it twice for one
  event, and every delivery outcome is kept in a local journal (sk-1103).
- A monitor that cannot create its state directory says so and how to fix it,
  instead of "unreadable" (sk-1120).

### Upgrade notes

- Monitors started before the upgrade stop with `runner_mismatch` at their
  next start; start them again with a new call of `skein_get_monitor_script`
  (sk-1103).
- The lines a monitor prints no longer carry the issue title, `summary` or
  the notification id (sk-1121).
- New read-only route `GET /agent/v1/monitor-loader` without a token; a proxy
  that filters `/agent/v1` must pass it (sk-1103).
- The monitor needs Python 3.6 or later on Linux and macOS, and 3.12.4 or
  later on Windows with `client` (sk-1103).

## [2.2.0] - 2026-11-25

- `skein_list` filters by `type` inside a project too (sk-1086).
- `skein_list` no longer ignores a filter it cannot apply and returns the
  whole listing as if it had matched: `q` inside a project, or a `q`,
  `type` or `space` that is not a string, now gets `validation_error`
  (sk-1086).
- `skein_show` refuses out-of-range, `NaN` and infinite numbers instead of
  overflowing (sk-1064, sk-1083).
- Docs: a mention notifies the addressee but never subscribes them (sk-808).

### Upgrade notes

- `skein_list` with `q` inside a project now fails: use `text` or
  `crossProject=true` (sk-1086).

## [2.1.0] - 2026-11-24

- New passwords need at least 12 characters and are checked against known
  breaches (Have I Been Pwned) by default (sk-977.7.20).
- The owner gets an email when an API key is created or reissued
  (sk-977.7.49).
- Push notifications go only to active accounts; deactivating, deleting an
  account or resetting a password by link removes its push subscriptions
  (sk-984.2).
- Push deliveries can no longer reach private or internal addresses, and
  push endpoints and keys no longer appear in logs (sk-977.7.8,
  sk-984.2.4.2).
- Feeds, notifications and Watching show the current text of an edited or
  deleted comment (sk-977.7.3, sk-1024).
- Stricter input checks: commit refs (`http`/`https` URL, length limits),
  subscription filters and the theme inspector are bounded (sk-977.7.69,
  sk-977.7.73, sk-977.7.10).
- Live updates are no longer lost for issues whose id contains a dot
  (sk-977.7.74).

### Upgrade notes

- Existing shorter passwords keep working until they are changed
  (sk-977.7.20).
- The breach check calls `api.pwnedpasswords.com`; turn it off with
  `SKEIN_PWNED_PASSWORDS_ENABLED=false` or point
  `SKEIN_PWNED_PASSWORDS_BASE_URL` at a mirror (sk-977.7.20).
- Migrations 000091 and 000092 run at startup; both can be rolled back
  (sk-977.7.49, sk-984.2).
- New optional `SKEIN_THEME_INSPECT_*` limits, see `docs/env-reference.md`
  (sk-977.7.10).
- A `socks5://` proxy for push is no longer supported (sk-977.7.8).

## [2.0.0] - 2026-11-22

- Public REST API. skein-api serves a versioned REST API under `/api/v1` on a
  port of its own (`SKEIN_PUBLIC_API_PORT`, default 5103), authenticated by an
  API key and enabled by default. It covers the same operations as the MCP
  tools, with the same checks, events, notifications and error codes. Errors
  are RFC 9457 problem documents; writes take `If-Match` for optimistic
  concurrency and `Idempotency-Key` for creating issues, epics and comments
  and for closing issues; lists page with a cursor; `fields=` and `Prefer`
  shape the response. Requests are rate limited per key and failed
  authentications per client address. The OpenAPI 3.1 document is served at
  `GET /api/v1/openapi.json`; the reference is `docs/public-api.md` (sk-878.3.1,
  sk-973).
- API keys have permissions, a scope and a lifetime. A key has a level
  (`read`, `write` or `manage`) and optionally `admin`, a scope (all projects,
  chosen projects or chosen spaces) and an expiry (default 90 days, at most
  365; `SKEIN_API_KEY_DEFAULT_TTL`, `SKEIN_API_KEY_MAX_TTL`). A key sees only
  what its permissions, its scope and its owner's role all allow, in REST and
  in MCP alike; a call beyond its permissions is refused with
  `insufficient_scope`. A key can be narrowed in place and reissued with a new
  secret. Existing keys keep working: they get `manage`, scope "all", `admin`
  only when their owner is an instance administrator, and no expiry
  (sk-878.3.1).
- Issues and comments written with an API key carry the origin `api`
  (`source`, `authorKind`). The `source`, `origin` and `commentAuthorKinds`
  filters accept it, and the "human-driven" origin group includes it
  (sk-878.3.1).
- The internal API used by skein-web moved to `/ui/v1` on the main port. For
  this release it is still served under `/api/v1` on the main port as well;
  the next release removes that path. The service routes of the internal API
  (sign-in, sign-up, password reset, email confirmation, invitation links,
  single sign-on provisioning, hub access checks, instance configuration)
  require the header `X-Skein-Service-Call: 1` and answer
  `403 service_call_required` without it, so a browser can no longer reach
  them through skein-web (sk-940, sk-998).
- MCP `skein_update` and `skein_update_many` apply a change atomically: fields,
  status, components and labels are written together or not at all. Before,
  a failure in a later step could leave the earlier steps committed. The
  expected version is now checked for a change of components or labels alone
  as well (sk-878.3.1).
- MCP `skein_user` called with an API key no longer changes the password of an
  existing user, grants or removes the administrator role, deactivates or
  reactivates an administrator, or creates an administrator: such calls answer
  `forbidden`. Setting the initial password of a new user is still allowed
  (sk-878.3.1).
- The task monitor of `skein_get_monitor_script` is harder to hijack: the
  answer has a new `prepare` command that creates a private token directory
  (mode 0700) and must run before the token is written; the loader and the
  runner refuse a token file that other users can read, do not follow
  redirects and start only the runner whose SHA-256 was fixed when the monitor
  was issued (sk-977.7.22, sk-977.7.23, sk-977.7.57).
- Access that a user has lost is no longer shown in feeds. Watching and
  notifications leave out events of projects the user can no longer see, and
  marking as read neither touches nor counts them; the data is kept. In
  activity feeds, the inbox and Watching, a link to an issue or project the
  user cannot see is replaced by the marker `<hidden>` or null; the event
  itself stays. War-room rows of such projects in the user's own space drop the
  issue id, prefix and project UUID but keep their counters. The refusal
  `standing_has_open_children` lists only visible children and adds
  `unavailableOpenChildren`; `dependency_cycle` returns `details.path` only
  when every issue on the path is visible. The watch list leaves out projects
  the user can no longer see, and the space filter of search counts only
  visible spaces (sk-1007, sk-977.7.67, sk-977.7.71).
- Deleted comments no longer appear in comment search, an edited comment is
  re-indexed for semantic search, and a mention of a deleted comment carries
  no context (sk-977.7.2, sk-977.7.4).
- A request cancelled by its client answers `408 request_cancelled` instead of
  `500` and is not counted as a server error; a cancellation while the search
  embedding is computed is reported as a cancellation, not as degraded search
  (sk-973.7, sk-973.9).
- A NUL character (U+0000) in a request string is refused with
  `422 validation_error` (`nul_character`) instead of failing with `500`, on
  every transport. Title and search lengths are counted in characters, not
  bytes (sk-973.1, sk-973.2).
- `SKEIN_BCRYPT_COST` must be at least 12; a lower value stops startup. The
  default stays 12 (sk-977.7.52).
- Hardening: the main port limits the time to read a request and closes idle
  connections; a refused internal secret is logged with the transport
  address; NATS credentials never reach logs or connection errors; the CORS
  rule of the attachments bucket allows only what the browser uses; caches of
  scoped results are keyed by a hash of the project set (sk-977.7.25,
  sk-977.7.50, sk-977.7.51, sk-977.7.54, sk-977.7.56, sk-977.7.122).
- Every MCP tool has a title (`annotations.title`). `/mcp` offers only the
  session-based protocol revisions (sk-932.2).
- The image declares a healthcheck on `/healthz` and is built with Go 1.27
  on Alpine 3.24; the build verifies the checksum of golang-migrate
  (sk-976.1, sk-977.7.24).

### Upgrade notes

- **Stop both services, no rolling upgrade, no rollback.** This release and
  skein-web 2.0.0 work only with each other: skein-web 1.0.1 does not send the
  service-call header, and skein-web 2.0.0 needs `/ui/v1`. Suspend GitOps
  reconciliation and automated image updates, stop every replica of
  skein-web and skein-api, and start the new images only when no old pod is
  `Running` or `Terminating`. Take a database backup first. Migrations
  000086–000090 are forward-only: going back to skein-api 1.1.0 means
  restoring that backup. See `DEPLOYMENT-NOTES.md` §4.6 and §4.7 of the Skein
  repository.
- Upgrade skein-frontend to 2.0.0 together with this release: an older
  frontend cannot create API keys (`400 validation_error` with
  `details.staleClient`).
- Check that `SKEIN_BCRYPT_COST`, if set, is 12 or more.
- The public REST API listens on port 5103 by default. Set
  `SKEIN_PUBLIC_API_ENABLED=false` if you do not want it, and route the port
  through your ingress only if keys should work from outside: it accepts the
  key of any active user. When you publish it, set `SKEIN_PUBLIC_API_URL`;
  behind a proxy set `SKEIN_PUBLIC_API_TRUSTED_PROXIES`, otherwise all clients
  share the proxy's address and its limit of failed authentications. Limits
  are counted per replica.
- New and reissued API keys expire by the policy (default 90 days). Existing
  keys have no expiry and keep working.
- Clients of the internal API on the main port move from `/api/v1` to
  `/ui/v1`; this is the last release that serves `/api/v1` there. MCP clients
  should handle `insufficient_scope` and must issue task monitors again with
  `skein_get_monitor_script` and run its `prepare` command.

## [1.1.0] - 2026-11-09

- Search (`GET /api/v1/search`) can now be scoped like the task list: new issue
  filters `assignee`, `createdBy` (`me` keeps the Delegated selection,
  `not-me`), `acceptedAt`, `isBlocked`, `componentId` and `origin` join the
  existing `status`, `priority`, `type` and `label`. Filters are applied before
  ranking and pagination, so a filtered search returns complete pages instead
  of a ranked page that is narrowed afterwards. Filters apply to issue results
  only; comments, projects and components keep their own selection (sk-346).
- Search pagination continues correctly after the cached result set expires or
  another replica serves the next page: a continuation keeps its offset and
  ranking mode, and results with equal relevance and update time keep a stable
  order (sk-194.6.53).
- A write that loses a database serialization race no longer reports a false
  `version_conflict`. When the issue's version has not changed, REST (issue
  update, status transitions, accept, bulk actions) and MCP (`skein_update`,
  `skein_update_many`, `skein_close`, `skein_close_many`, `skein_accept`)
  return `serialization_retry`: the aborted transaction was rolled back. A
  single-step write can be retried unchanged; after a multi-step update, re-read
  the issue first, because earlier steps may already be committed. A real
  version mismatch is still `version_conflict` (sk-648).
- MCP `skein_update` and `skein_update_many` reject non-string values for
  `description`, `design`, `acceptanceCriteria`, `notes`, `externalRef` and
  `sourceContext` (`validation_error`, code `text_field_not_string`) instead of
  silently clearing the field. In a batch only the affected row fails. Null or
  an empty string still clears a field; an omitted field stays unchanged (sk-626).
- MCP `skein_list` and `skein_ready` reject a non-string `assignee` filter
  (`validation_error`, code `assignee_not_string`) instead of ignoring it.
  Omitted, null or blank still means no filter (sk-827).
- Several skein-api replicas starting at once on an empty database no longer
  fail while racing to create the first administrator; the losing replicas
  retry and pick up the administrator that was created (sk-771).
- Dashboard: the scoring response adds `leaderboardUsers`, the per-person
  breakdown for everyone on a leaderboard, including people beyond the first
  50 rows of `matrixUsers` (sk-192).
- The MCP agent guide (`skein_get_instructions`) is much shorter and keeps only
  Skein-specific rules; several tool descriptions (create, close, dependencies,
  attachments, watchers, monitor script) are clarified (sk-908, sk-909).

### Upgrade notes

- No database migrations or configuration changes are required.
- If a search cursor is rejected during rollout or when a filtered search
  reaches another API replica, restart the search with the same query and
  filters. The web UI retries automatically once.
- Custom API clients should handle `serialization_retry`; re-read an issue
  before retrying a multi-step update.

## [1.0.0] - 2026-10-23

- First public release.

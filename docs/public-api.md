# Public REST API

The public API is the REST interface of Skein for scripts, CI jobs and other
programs. It authenticates with an API key and offers the operations of the
MCP server as resources: the same checks, events, notifications and error
codes as the matching MCP tool.

This page is the reference for what the OpenAPI document cannot say on its
own: the rights model, the privileged `force` mode, retries, limits and the
compatibility policy. Operations, parameters and response schemas are in the
document itself.

Code anchors below are written `file#Name` (paths under `src/`); the name is a
literal of that file.

## Where it listens

- A separate HTTP server of skein-api, on its own port, serving only paths
  under `/api/v1/` (`internal/publicapi/routes.go#PathPrefix`). The internal
  API of the web UI (`/ui/v1`), `/mcp`, `/agent/v1`, `/metrics` and the health
  probes are not served there.
- On by default; `SKEIN_PUBLIC_API_ENABLED=false` turns it off, and then
  nothing listens on its port. Port: `SKEIN_PUBLIC_API_PORT` (default `5103`).
  The external address clients use is `SKEIN_PUBLIC_API_URL`. All variables are
  in [`env-reference.md`](env-reference.md).
- Who can reach the port is decided by your ingress or firewall, not by
  skein-api: any user of the instance with an API key can call the API.
- No CORS headers are sent; browser requests from other origins are not
  supported.
- Every response carries `Cache-Control: no-store` and
  `X-Content-Type-Options: nosniff`: answers hold the key owner's data and must
  not be kept by a cache.

## The OpenAPI document

`GET /api/v1/openapi.json` (operation `getOpenApi`, no key) returns the
OpenAPI 3.1 document of the instance: every operation, the key right it
requires (the scope of the `SkeinApiKey` security requirement) and the key's
security scheme. With `SKEIN_PUBLIC_API_URL` set, `servers[0].url` is that
address; without it the document has no `servers`
(`internal/publicapi/openapi.go#NewOpenAPIDocument`).

The document is generated from the handler annotations by
`scripts/generate-public-openapi.sh` and committed as
`src/internal/publicapi/openapi/openapi.json`. It is a separate document from
the one of the internal API (swag v1, `/ui/v1`): when you publish API documents
to a registry, publish the two under different names, and publish the public
one only from a merged revision.

## Authentication

Send the key in the header `X-Skein-Api-Key` (`internal/auth/headers.go#HeaderAPIKey`).
A missing, malformed, unknown, revoked or expired key, and a key whose owner
is inactive, all get the same 401 `unauthenticated`. The rights, scope and
expiry of the key and the status of its owner are read again on every
request: a revoked or narrowed key loses its access on its next request.

The public port trusts no identity header. `X-Skein-User-*`,
`X-Skein-Surface` and `Mcp-Session-Id` are ignored there; the caller is always
the owner of the key (`internal/publicapi/auth.go`).

## Rights

### The model

A key has a level and an independent `admin` flag
(`internal/apikeys/grant.go#Grant`):

- level `read` ⊂ `write` ⊂ `manage` — a higher level includes the lower ones;
- `admin` — the user operations; a key may hold `admin` without a level, and
  only with the scope «all» (`internal/apikeys/grant.go#ErrAdminNeedsAll`).

A key never grants more than its owner can do now: what a call may do is the
right of the key ∩ the role of the owner ∩ the scope of the key. A missing key
right is 403 `insufficient_scope`, naming `requiredRight` and `operationId`; it
is checked before any object is looked up, so it never reveals whether the
object exists. A missing role of the owner is 403 with the code of the role
(`forbidden`, `not_admin`, …), whatever the key holds. An object outside the
key's scope behaves as an object of a project the owner cannot see: 404 when
the path names it, absent from every list, search and count.

`getMe` describes the key of the request in `key`
(`internal/publicapi/projects.go#MeKey`): its id, label and prefix, the rights
it holds now under the names `requiredRight` uses (`unavailableRights` lists
an `admin` its owner no longer has), the scope (the projects with id and
prefix, or the spaces by short id) and `createdAt`, `expiresAt`, `lastUsedAt`.
Never the secret or its hash. MCP `skein_whoami` answers the same identity
without `key`.

The scope holds for writes as well: a write by key changes only objects
inside it. `markAllNotificationsRead` and `markWatchingCardRead` mark only the
notifications of issues inside the scope, the others stay unread; a
subscription filter over a project outside the scope is neither listed nor
deleted (404 `watch_filter_not_found`), and a filter over any project (no
project list) needs a key of scope all (otherwise 403 `forbidden`).

### The matrix

The right of each operation is the scope of its security requirement in the
OpenAPI document; the table of the routes is
`internal/publicapi/routes.go#ProductRoutes`.

| What | Key right |
|---|---|
| Every read | `read` |
| Writes to issues, comments, dependencies, attachments, and the caller's own state (notifications, watching, reminders) | `write` |
| Project settings, components, project members | `manage` |
| Creating a project | `manage`, and a key scope of spaces or all; a key limited to spaces creates projects only inside them |
| User operations (`listUsers`, `createUser`, `updateUser`, `addSpaceMember`) | `admin` |
| `getMe` | any valid key |
| `getAgenda` | `read` |
| `countIssues` | `read` |
| `listIssueActivity`, `listProjectActivity`, `listMyActivity` | `read` |
| `getThemeGuide`, `describeThemes` | `read` |
| `listProjectLabels` | `read` |
| `listIssueWatchers`, `listProjectWatchers` | `read`; the key's scope bounds the issue or project, never its watchers |
| `listPeople` | `read`; the people the user sees, never narrowed by the key's scope |
| `forkTheme`, `updateThemeVariables`, `previewThemeVariables`, `clearInspectSelections` | `write` |
| `getOpenApi` | no key |

Owner roles a few operations need on top of the key right
(`internal/authz/actions.go`):

| Operation | Role of the owner |
|---|---|
| `releaseIssueLock` on a lock held by another user | `force_unlock` (`ActionForceUnlock`) |
| `force=true` on a guarded operation (below) | `force_unlock` |
| `deleteComment` of another user's comment | `delete_any_comment` (`ActionDeleteAnyComment`) |
| `updateComment` | the author of the comment only; anyone else, an owner or an administrator included, gets 403 `forbidden` |
| `getIssueMovePlan` | write roles in both the source and the target project, and both in one space (a target in another space answers as a missing project) |
| User operations | instance administrator |

### The `force=true` mode

Seven operations are guarded by the issue lock
(`internal/publicapi/routes.go#Route`, field `Guarded`): `updateIssue`,
`closeIssue`, `unclaimIssue`, `attachCommits`, `detachCommit`,
`bulkUpdateIssues`, `bulkCloseIssues`. An ordinary call of them needs `write`
and works only for the lock holder. Their privileged mode is the query
parameter `force=true`: one call bypasses another holder's lock, the version
check and the pin. It needs the key right `manage` and the owner's role
`force_unlock` on the issue's project
(`internal/publicapi/routes.go#KeyRequirement`,
`internal/publicapi/routes.go#EffectiveActions`). The right is checked
before the body is read.

- `force` takes `true` or `false`; absent means `false`. Any other value, a
  repeated parameter, or `force` on an operation that is not guarded is 400
  `validation_error`.
- To take over a lock without bypassing the version, use `releaseIssueLock`
  instead: `write`, no role for a lock the owner holds through any of his keys,
  executors or MCP sessions, `force_unlock` for another user's lock. It raises
  the issue version.
- `force` of `createIssue` is a different thing: a body field next to
  `duplicateOf` that skips the duplicate gate. It needs only `write`.
- A batch with `force=true`: an item whose project the owner lacks
  `force_unlock` on is refused with `force_unlock_forbidden` (`internal/errcode/codes.go#ForceUnlockForbidden`);
  the other items run.
- **A batch with `force=true` repeated applies its changes again**: the mode
  bypasses the version check, and batches do not accept `Idempotency-Key`.
  Re-read the issues before repeating such a batch.

### What a key with `admin` can do

A key with `admin` whose owner is an instance administrator creates users
with an initial password (`createUser`). Whoever knows that password can sign
in to the web UI as the new user — as an ordinary user: a key never creates an
administrator. Treat an `admin` key as a credential that can create sign-ins.

Through a key no password of an existing user is changed, the administrator
role is neither given nor taken, and an administrator is not deactivated; that
is done only in the UI. Deactivating a user (`updateUser`) revokes all his API
keys; reactivating him does not bring them back. No operation by key creates,
reissues or revokes a key directly.

### Attachment links outlive the key

`createAttachmentUpload` and `getAttachmentDownloadUrl` answer presigned object
storage URLs. A URL handed out before the key was revoked or its scope
narrowed stays valid until it expires: `SKEIN_ATTACHMENT_URL_TTL_SECONDS`
(default 600 seconds). Keep that lifetime short if a revoked key must lose
access to files at once.

## Executors and locks

A lock taken by a request belongs to its executor: the key itself, or the
executor named by `X-Skein-Worker-Id` within the key
(`internal/publicapi/auth.go#WorkerIDHeader`). The value is 1–64 characters of
`A-Z a-z 0-9 . _ -` (`internal/agents/store.go#RESTHolder`); another value or a
repeated header is 400 `validation_error`. Several processes sharing one key
send different worker ids, so they never hold each other's locks. A second
claim of a held issue is 422 `already_claimed`; a change or a close by a
non-holder is 422 `locked_by_other`. So an issue claimed with a worker id is
changed, closed, unclaimed and given commits with the same header — a request
without it is the key itself, another executor; the OpenAPI document lists the
header on every operation that checks the holder. A REST executor and an MCP session are
never the same holder.

The worker id is not a secret and grants nothing: it is shown to everyone
who can read the issue, as part of the lock holder (`api:<keyId>:<workerId>`).
Do not put credentials or personal data in it.

Each request refreshes the activity of its own executor only. The stale-lock
reaper releases a lock once it is older than `SKEIN_STALE_LOCK_THRESHOLD` and
its holder has been silent for `SKEIN_STALE_LOCK_AGENT_IDLE` (both 30 minutes
by default; `internal/issues/lockreap/reaper.go#Reaper`). A lock held through
a key that is revoked or expired, has no `write`, or no longer covers the
issue's project is not kept alive by any activity. The owner of the key may
also release such a lock at once with `releaseIssueLock` from another of his
keys.

## Versions

- `getIssue` and `getComment` answer `ETag` = the version. `updateIssue`,
  `closeIssue`, `reparentIssue` and `updateComment` require `If-Match`: without
  it 428 `precondition_required`, with a stale one 412 `version_conflict`;
  nothing is written. `acceptIssue` checks `If-Match` when it is sent;
  `unclaimIssue` does not check it. A write answers the current `ETag`.
- `ETag` validates the version, not the representation: some fields (labels,
  the review flag, counters) change without a new version, and no 304 is ever
  answered.
- Projects and components have no version: `updateProject`,
  `updateComponent` and `archiveComponent` take no `If-Match`, and the last
  write wins. Read the resource again before changing it if another client
  may write it too.
- `getIssue?include=depsCounts` adds the counters of `skein_show`:
  `depsCounts`, `childrenCount` and `unclosedChildrenCount`, within the
  owner's reach narrowed by the key's scope. They are computed only on
  request: without `include` the body and the `ETag` are unchanged, and with
  it the `ETag` is still the version. `include` is given once, as a
  comma-separated list of known values; a repeat, an empty element or an
  unknown value is 400 with `field: "include"`. `fields=` may name a counter
  only together with `include=depsCounts`.
- Batches carry the expected version in each item; a conflict is that item's
  `version_conflict` in the 207 answer.

## Repeating a request: `Idempotency-Key`

`createIssue`, `createEpic`, `createComment`, `closeIssue` and `forkTheme`
accept the optional header `Idempotency-Key` (at most 255 characters) — the routes with
`Idempotent` in `internal/publicapi/routes.go#ProductRoutes`. Any other
operation answers 400 `idempotency_not_supported` to it, batches included.

- **Identity.** A request is the same request when it has the same key, the
  same operation, the same target of the path, the same body (by fingerprint),
  the same `Prefer` and the same `force` mode. The same `Idempotency-Key` with
  any other request is 422 `idempotency_key_reused` and runs nothing.
- **Window.** An outcome is kept for 24 hours
  (`internal/idempotency/store.go#Retention`); after that the key is forgotten.
- **What is kept** (`internal/idempotency/middleware.go#Storable`): successes
  (2xx) and business refusals (422) that are not transient. Not kept — the
  repeat runs again: 400, 401, 403, 404, 409, 412, 428, 429, 5xx, and every
  422 with `retryable: true`.
- **A repeat** is authenticated and checked as a new request first — the key,
  its right and scope, the current role of the owner and the visibility of
  every object of the stored answer. If that fails, the ordinary refusal is
  answered, not the stored one. Then the stored answer is returned without
  re-checking business preconditions (`If-Match`, the duplicate gate); no new
  object, event or notification is created. The repeat carries the status,
  the body and the headers of the first answer: `ETag`, the `Location` of a
  creation (`internal/publicapi/routes.go#Route`, its `Location`),
  `Content-Type`, `Preference-Applied`. `X-Request-Id`, and `requestId` of a
  stored refusal, are those of the repeat.
- **Stored refusals that name other issues** (`internal/idempotency/narrow.go`):
  a repeated `dependency_cycle` or `standing_has_open_children` is not run
  again and keeps its status and code, but its body is narrowed by what the
  key's owner sees at the repeat, within the key's scope. `path` is kept only
  when every issue on it is visible, otherwise it is removed; `childIds` keeps
  only the visible children and `unavailableOpenChildren` is the stored number
  (0 when absent) plus the stored children no longer visible — added next to
  `childIds` when the stored body had none; `toId` and `id` of an issue that
  is not visible become `<hidden>`. A deleted issue counts as not visible.
  The repeat never adds anything else and never restores what the first
  answer did not show, even after access returns.
- **Still running.** A repeat while the first request runs is 409
  `idempotency_in_progress` (`retryable`); send it again later. The mark lives
  `SKEIN_PUBLIC_API_WRITE_TIMEOUT` plus 30 seconds
  (`internal/idempotency/store.go#MarkerGrace`); the operation itself is cut
  off and rolled back at `SKEIN_PUBLIC_API_WRITE_TIMEOUT`, so once the mark has
  expired the first request has either committed with its outcome or written
  nothing.
- **A crash between commit and answer.** The outcome (status, `id`, version)
  is recorded in the same transaction as the write; the body is stored after
  the commit. If the process failed in between, a repeat answers the same
  status, `id` and version (`ETag`), the same `Location`, and the other fields
  of the resource as they are now.

## Request id

Every response of `/api/v1` carries `X-Request-Id`
(`internal/publicapi/requestid.go#RequestIDHeader`): successes, every refusal,
an unknown path or method, `getOpenApi`, and a 500 after a panic. It is
assigned before authentication and routing:

- A request may propose its own id: one `X-Request-Id` header of 1..128
  characters of `A-Z a-z 0-9 . _ : -` is taken over and answered back. A value
  that starts with `ska_` in any case (the form of an API key or of its
  prefix) is never taken over, answered or logged. Any other value — empty,
  longer, with another character, or the header repeated — is ignored without
  a refusal, and a new id is assigned, as when no header is sent.
- Every problem document carries the same id in `requestId`.
- Every log line skein-api writes while it serves the request, up to the end
  of the response, carries it in the attribute `requestId`. Quote it when you
  report a failure.
- A repeated request answered from a stored refusal (see "Repeating a
  request") carries the id of the repeat, not of the first request; a stored
  success has no `requestId` member.
- An import that goes on after its 202 logs that work with the id of the
  import, without the request id: the response has ended.
- A reverse proxy or gateway in front of skein-api may replace the
  `X-Request-Id` of the request with an id of its own, or set one when the
  client sent none. skein-api reads the id it receives by the rules above: a
  proxy's id that meets them is taken over, and the response and
  `requestId` carry it, not the client's; another value is replaced by a new
  id. The `X-Request-Id` of the response is the id to quote. Whether a
  client's id reaches skein-api depends on the deployment; an operator who
  wants it kept configures the proxy to pass the header through.

## The duplicate gate

`createIssue` looks for similar issues of the project first. When it finds
some, nothing is created and the answer is 422 `duplicate_suspected` with the
candidates in `duplicates` (`degraded: true` when only the lexical check ran)
(`internal/errcode/codes.go#DuplicateSuspected`). Repeat with `force: true` in
the body to create the issue anyway, or with `duplicateOf` to create it as a
duplicate of a candidate. This refusal is kept by `Idempotency-Key`: the
repeat with `force` or `duplicateOf` is another request, so send it with a
**new** `Idempotency-Key` — under the first one it is 422
`idempotency_key_reused`.
`createEpic` has no duplicate gate.

## Errors

Every error is RFC 9457 `application/problem+json`
(`internal/publicapi/problem.go#ProblemDocument`). Five members are always
there: `type` (`about:blank`), `title`, `status`, `code` — the same code MCP
answers —, and `requestId`, equal to the `X-Request-Id` header of the same
response (see "Request id"). `detail`, a text for a human, is optional. Some
codes add members (`requiredRight` and `operationId` of `insufficient_scope`,
`currentVersion` of `version_conflict`, `validation` and `field` of
`validation_error`, …). A "not found" refusal names its object under one
member per code in every operation — `issueId` of `issue_not_found`, `project`
of `project_not_found` and `ambiguous_project` (the handle as the request
named it), `user` of `user_not_found`, … (`internal/publicapi/problem.go#objectMembers`);
MCP keeps its own member names. A body member of the wrong type is named in
`field` by its path in the request.

`retryable: true` says the same request may succeed later without any change
by the client. Decide by this member of the answer, not by a list of codes:
it is present on every code defined `Transient` in
`internal/errcode/codes.go` (`internal/publicapi/problem.go#WriteProblem`) —
for example `already_claimed`, `locked_by_other`, `serialization_retry`,
`rate_limited`, `database_unavailable`, and the transient codes of an import
(`request_body_timeout`, `upload_limit_exceeded`, `import_rate_limited`,
`import_in_progress`, `import_precheck_timeout`, `storage_quota_exceeded`,
`result_unavailable`, `import_admission_closed`; see "Importing an issue
tree"). A code without it is defined `Permanent`: the same request needs a
change of the request or of the state first. A refusal that decides it per
case (`import_failed`) carries `retryable` always, `false` included.

Statuses (`internal/publicapi/problem.go#Status`):

| Status | When |
|---|---|
| 400 | malformed request: body, unknown parameter, field or filter, `limit` out of range (`validation_error`), unsupported `Idempotency-Key`; an import body that did not arrive within the read limit of its route (`request_body_timeout`) |
| 401 | no key, or a key that does not authenticate (`unauthenticated`) |
| 403 | missing key right (`insufficient_scope`) or owner role |
| 404 | the object named by the path does not exist or is outside the key's scope (`issue_not_found`, `component_not_found`, `notification_not_found`, `watch_filter_not_found`, `theme_not_found`, …); a `source` of `forkTheme` that names no theme of the caller (`theme_not_found`, the one reference in a body answered 404); unknown path (`route_not_found`) |
| 405 | the path exists, the method does not; `Allow` lists the methods |
| 409 | `idempotency_in_progress` |
| 412 | stale `If-Match` (`version_conflict`) |
| 413 | body over 1 MiB, a multipart import body over its own limit (`payload_too_large`) |
| 415 | body is not `application/json` (nor `multipart/form-data` on `POST /api/v1/imports`) (`unsupported_media_type`) |
| 422 | business refusal (`locked_by_other`, `cannot_claim_closed`, `duplicate_suspected`, …); a value the domain refuses (`validation_error`, its subcode in `validation`); a reference in the body to a missing or out-of-scope object, with the code MCP answers (`parent_not_found`, `issue_not_found`, …); `idempotency_key_reused` |
| 428 | `If-Match` required and missing (`precondition_required`) |
| 429 | a limit is exceeded (`rate_limited`), with `Retry-After` |
| 500 / 503 | internal error (`internal_error`); a dependency unavailable (`database_unavailable`, `attachments_unavailable`); a continued page of `listIssues` with `q` whose first page included the semantic layer, which could not be read now (`semantic_search_unavailable`, retryable) |

U+0000 cannot be stored, so a request that carries it anywhere — a string
value or a member name of the body (JSON `\u0000`), a query parameter, the
path — is 422 `validation_error` with `validation: "nul_character"` and
`field` naming where (`labels[1]`, `q`, `path`; absent for a member name at
the top of the body), before the operation runs
(`internal/textvalidate/nul.go#ScanJSONForNUL`). The character is never
stripped. MCP refuses it the same way, `code: "nul_character"`.

Successes: 200, 201 for a creation, 204 with no body for every `DELETE`, 207
for a batch with per-item results (`bulkUpdateIssues`, `bulkCloseIssues`,
`bulkAddDependencies`; a refusal of the whole batch — rights, format, limit —
is an ordinary error with nothing executed).

## The start-of-work summary

`getAgenda` (`GET /api/v1/me/agenda`) answers in one call what the MCP tool
`skein_prime` answers: the key's owner, the executor of the request, the
owner's issues in progress, ready to start and blocked, the recent activity of
his issues and a one-line summary. The sections are computed by the same code
as the tool's (`internal/agenda`), within the key's scope; the differences are
these:

- **Whole or nothing.** When any section cannot be read the request answers
  500; the tool answers that section empty.
- **The component.** A component that does not exist, is archived, or whose
  project is out of reach of the owner or of the key is 422
  `component_not_found`, which names neither the component nor its project.
- **The ready rows** carry no `labels` member: readiness does not read the
  labels, and an absent member means "not given", not "no labels". They are
  read in one statement with their visibility, so an issue that went out of
  reach while the request ran is left out, and `summary` counts the rows
  given out.
- **`limit`** is 1..25 (default 10); out of range is 400, never clipped.
- **`fields=`** projects the rows of the three issue sections; `user`,
  `executor`, `scope`, `recentActivity` and `summary` are not projected.

## Comments since a moment

- `listComments?since=<RFC 3339>` returns only the comments created strictly
  after the moment: the bound is exclusive and reads the creation time, so a
  comment created at the moment is left out, and an older comment edited
  later does not come back. A deleted comment created after the moment
  stays in its place as a tombstone with an empty body.
- The order (oldest first) and the paging do not change. `since` is not
  part of the cursor: send the same `since` with every continuation.
- `since` given twice or not in RFC 3339 is 400 `validation_error` with
  `field: "since"`.

## Listing issues for synchronisation

`listIssues` takes these parameters for keeping a copy of the list up to
date. Each is given at most once; a repeat is 400.

| Parameter | Meaning | With `project` | Without `project` | With `q` |
|---|---|---|---|---|
| `updatedSince`, `createdSince` | issues updated / created at or after the moment (inclusive) | yes | yes | yes: they narrow the search, the order stays by relevance |
| `updatedBefore`, `createdBefore` | issues updated / created before the moment (exclusive) | yes | yes | yes, as above |
| `order` | `desc` (default) or `asc`: the direction of the walk by `sortBy`, ties broken by id | yes | yes | `desc` only; `asc` is 400 |
| `ids` | up to 100 comma-separated full issue ids | yes | yes | 400 |
| `createdBy=<username>` | the issues that user created (case-insensitive) | yes | yes | yes |

- A bound is an RFC 3339 date-time; another form is 400 with `field` naming
  the parameter. In each pair `Since` must be before `Before` as sent;
  otherwise 400 with `field` naming the `Before` parameter. The server keeps
  microseconds: each bound is then rounded up to the microsecond, so a pair
  less than a microsecond apart may give an empty page.
- `ids`: repeats count once; an id that does not exist or is out of reach is
  simply absent, and the order follows `sortBy` and `order`. More than 100
  elements, an empty element, or one that is not a full issue id (`demo-42`,
  `demo-42.1`, `my-proj-7`; no whitespace) is 400 with `field: "ids"`.
- `createdBy` takes `me`, `not-me` (the issues the caller did not create) or
  a username. `me` and `not-me` are reserved: a user named `not-me` is not
  selected by name, and another spelling of them (`ME`, `Not-Me`) is 400
  with `field: "createdBy"`, before any user is looked up. A username no user
  has gives an empty list; a project the key cannot reach is still 422
  `project_not_found` first. Another value is 400.
- A cursor carries the `sortBy` and `order` it was issued for. A cursor of
  another pair is 400 `validation_error`; restart from the first page. A
  cursor issued before the pair was recorded continues a walk with the
  default `order=desc` and is refused with `order=asc`. A search cursor
  (`q`) keeps its own rules. A cursor of a walk without `q` does not
  continue a search: with `q`, a cursor that carries its pair is 400
  `validation_error`. A cursor issued before the pair was recorded is
  refused too when its time lies beyond the scores a search cursor of that
  form carried (later than 1970-01-12T13:46:40Z); one within that range
  has the very form of such a search cursor and is read as one.
- A write the server has confirmed is in the next `listIssues` without `q`
  whose `updatedSince` is not later than its `updatedAt`. With `q` the
  semantic layer may lag as before.

## Synchronising issues

A client keeps a local copy of a set of issues with `listIssues`, in two
kinds of pass: frequent incremental passes, which bring what changed, and
periodic full reconciliations, which find what disappeared or appeared
without a change. Both are part of the cycle; the frequency of the
reconciliation is the client's choice.

### The target set

The set is what one key sees (what its user sees, narrowed by the key's
scope) under one fixed set of the client's filters (`project`, `statuses`,
`labels`, `createdBy` and so on; never `ids`, `q` or `fields`). The copy
remembers which set it belongs to. Name the objects of the filters by
identifiers that do not change: `project` by the project's UUID (a name, an
alias or a prefix is resolved again on each request and after a rename may
name another project); `createdBy` by the username as it was when the set was
set up — a renamed user means a new set, set up again with a full
reconciliation.

### What a pass tracks

A pass brings the issue's own state: whatever moves its `updatedAt` when it
changes. These writes move it:

- the fields of the issue (title, description and the other texts, type,
  priority, assignee, dates, estimate, external reference), its status
  (claim, unclaim, close, reopen, standing), its pin and its acceptance;
- its labels and its components;
- a change of its parent: reparent, and adding or removing a `parent-child`
  edge, on the child;
- a lock released by the server (a stale lock reaped, an unlock by an owner)
  and an assignment or lock dropped when the assignee loses access.

These do not move it: comments, attachments, commit references, watchers,
edges other than `parent-child`, and the review flag and mark.

`updatedAt` is given to the microsecond, the precision of the database; this
is part of the cycle's contract. The time is set by the database at the start
of the writing transaction, so the order of `updatedAt` is not the order of
commits.

Fields of the row that a pass does not track — computed when the row is read
or taken from other objects, so they change without the issue's
`updatedAt` moving:

| Field | Why it is not tracked |
|---|---|
| `isBlocked` | derived from the `blocks` and `waits-for` edges and the status of the issues at their other ends |
| `epicProgress` | counted over the children the reader sees |
| `iAssigned` | depends on the caller |
| `parentIdCurrent` | the parent is hidden from a reader who cannot see it, and a child is detached when its parent's space is deleted; a reparent itself is tracked |
| `createdByUsername`, `assigneeUserId` | resolved from the user accounts: a rename, a new account matching the assignee's name, an anonymised account |
| `assignee` | tracked, except when the assignee's account is anonymised |
| `assigneeStatus`, `createdByStatus` | the marks of the person: `departed` (the person left the context of the issue's project), `deleted` (the account was deleted) with its permanent `pseudonym`; they change with membership and accounts, not with the issue |
| `spaceId` | the space of the issue's project |

`id`, `projectId`, `createdBy` and `createdAt` never change for an issue.
To refresh the untracked fields, read the issues again (`ids=`,
`isBlocked=true`, `parentId=`) or take them from the next full
reconciliation.

### The incremental pass

Passes of one client over one set run strictly one after another. Every
request of a pass is sent without `fields`: only a whole row replaces the
copy.

1. **Bound.** Before the first page, read the newest issue of the set:
   `sortBy=updated&order=desc&limit=1` with the set's filters. Its
   `updatedAt` is `M`; the bound of the pass is `T = M + 1 µs`
   (`updatedBefore` is exclusive, so `M` and every issue with the same
   `updatedAt` are in the pass). `T` and the `updatedAt` of the rows come from
   one clock, the database's; the clocks of the API's replicas do not matter.
2. **Pages.** Walk `sortBy=updated&order=asc&updatedSince=<W − window>&updatedBefore=<T>`
   with the cursor until `hasMore` is `false`. `W` is the watermark of the
   last completed pass. The first pass of a set has no `W`: it is a full
   reconciliation (below).
3. **Empty set, or a bound that went back.** If the set is empty, or
   `T ≤ W − window` (the newest issue of the set was deleted or left the set),
   the pass is empty: send nothing more and keep `W`. Only a full
   reconciliation sees such a change.
4. **Replacement.** A row replaces the copy of its issue when its `rowSeq` is
   not less than the stored one (a missing `rowSeq` reads as 0); otherwise it
   is dropped. An equal `rowSeq` replaces: the own state is the same and the
   computed fields are fresher. A row with `rowSeq` 0 never replaces a copy
   with a positive one. Do not compare `version`: labels, components and a
   parent change without a new version, while `rowSeq` grows on every write
   of the issue. This keeps a delayed answer of an earlier read from rolling
   a fresher copy back.
5. **Watermark.** Only after the last page has been read, set
   `W = max(W, T)`. A broken pass (an error, a lost cursor) is repeated whole
   with the old `W` and a new `T`.

A row may come twice in one pass or in two passes; the replacement rule makes
that harmless.

### The overlap window

The window is **300 seconds**; a client may take a longer one. It covers the
longest write transaction of an issue: a write gets its `updatedAt` when its
transaction starts and becomes visible when it commits, possibly after a pass
has walked past its position. The longest writes are bounded as follows: one
pass of an import ends within 120 seconds (see "Importing an issue tree"),
and an operation of this API within `SKEIN_PUBLIC_API_WRITE_TIMEOUT` (30
seconds by default; an operator who raises it above the window leaves the
guarantee below). Writes through MCP and the web interface have no limit in
the code: for them the guarantee holds while the condition below holds.

What a pass sees. Pages read the rows committed at the moment of reading. A
change with `updatedAt ≥ T` is not in this pass; it comes in a later one. A
change with `updatedAt < T` is in this pass if it committed before the page
holding its position (`updatedAt`, `id`) was read; if it committed later, it
comes in the **first pass started after its commit** — passes completed before
the commit do not see it, however many there are. Such a change may also move
an issue already delivered forward past the cursor: below `T` it comes again
in this pass, otherwise in the next one.

**The condition.** In the database's clock: for every write with
`updatedAt = u`, every `M` that a pass started before the commit of that write
(completed before or after the commit, including a pass that walked past the
write's position before it committed) took into `W` satisfies `M − u < window`
— on the grid of microseconds, `M − u ≤ window − 1 µs`. Then with
`W = M + 1 µs`, `u ≥ W − window`, and the inclusive lower bound
`updatedSince = W − window` does not cut the write off; `u = W − window`
exactly is kept. `M − u` is the real time the write stays open plus every
adjustment of the database's clock in that time, forwards and backwards,
summed. A sufficient operating condition: write transactions are bounded by
database timeouts and the database's clock is adjusted only by slewing, so
that the length of a transaction plus the total adjustment in either
direction during it is strictly less than the window.

**The guarantee.** For a client that runs this cycle with a window not shorter
than the one above, while the condition holds, no change of the own state of
an issue that it sees and that stays in its set between the passes and the
write is lost: it comes no later than the first pass started after its
commit, or a later change of the same issue overrides it and comes the same
way. When an issue stops changing, the copy equals its own state after the
first completed pass started after its last commit. Untracked fields,
disappearances (including an issue leaving the set by a filter that changes)
and issues appearing without a change are outside the guarantee: the full
reconciliation covers them.

Examples:

- **A pass across a commit.** A pass starts before the commit of a write with
  `updatedAt = u`, takes `M` from another row and walks past the write's
  position; the write commits between its pages. The pass completes with
  `W = M + 1 µs`. The next pass starts from `updatedSince = W − window` and
  brings the write when `M − u < window`; when `M − u ≥ window`, the condition
  is broken: an incident.
- **Exactly at the bound.** `M − u = window − 1 µs`, `W = M + 1 µs`,
  `u = W − window`: the write comes (the bound is inclusive).
- **The clock jumps forward while a write is open.** Write A has its
  `updatedAt`; the database's clock jumps forward by the window or more;
  another write commits with a new `updatedAt` and is taken into `W` before A
  commits. The condition is broken and A may be lost: an incident.
- **Steps back.** Two backward adjustments, each shorter than the window,
  together not shorter than it — or one of exactly the window — break the
  condition: an incident outside the guarantee, even when a fresher issue is
  in the set.

**A clock incident.** A jump of the database's clock in either direction,
including one accumulated from several adjustments, is an operating incident
the operator announces. For its duration the client drops `W` and
synchronises only by full reconciliations; afterwards it resumes with
`W = T` of the next full reconciliation (not the maximum with the old `W`).

### The full reconciliation

A walk over every page of the set **without** `updatedSince` and
`updatedBefore`, in the order `sortBy=created&order=asc`, applying the
replacement rule. The creation time never changes, so an issue updated
between pages does not move against the cursor and does not drop out.

- Read `T` before the first page, as in a pass. After the walk, if `T` was
  read, set `W = max(W, T)` (`W = T` for the first one); if the set was empty
  and there is no `T`, keep `W`, and with no `W` the next cycle starts with a
  full reconciliation again, until the set is not empty.
- An empty set does not skip the reconciliation: one with no rows is a
  successful result.
- Only after it completed may the client delete the copies **of this set**
  that were not in it. Absence from another set (another `project`, another
  filter, another key), from a broken walk or from a walk with `fields` proves
  nothing.
- An issue created by a transaction that committed after the cursor passed
  its creation time may be absent; the copy has nothing to delete, and the
  issue comes in an incremental pass.
- Beyond the exception below, the reconciliation is the only way the client
  learns that issues disappeared (deleted, out of reach, out of the key's
  scope, their space deleted, or out of the set by a filter that changes — a
  status or a label), that issues appeared without a change (access given to
  a project, a wider key scope), and the current computed fields.
- Absence of an issue from a successful reconciliation means it was not in
  the set the key saw when its page was read. The set is consistent page by
  page, not at one moment: an issue closed after its page was read under
  `statuses=open` stays in the copy until the next reconciliation removes it;
  an issue that left the set before its page was read and came back after it
  (a label taken off and put back) is absent and removed, and its return —
  a change of its own state — comes in the first pass started after the
  return committed. "The copy equals the set" holds for a reconciliation
  during which neither rights nor membership in the set changed.
- A change of rights between pages may give a missing or an extra row. A
  client that got a refusal of visibility, or noticed a change of rights,
  repeats the reconciliation.

**A lost filter object.** As in the rest of `listIssues`: only `project` (by
UUID) answers a lost project with 422 `project_not_found`. It means the whole
set is gone for the key: the client deletes every copy of the set, at any
moment — also in the middle of a broken reconciliation or of a pass. The other
object filters give no refusal: an unknown `space` gives an empty list;
`parentId` without `project` and a parent out of reach gives an empty list;
`parentId` with `project` checks the parent–child edge, and a visible child of
a parent in another project out of the key's scope is still returned. An
empty list is handled as an empty set: a reconciliation with no rows deletes
the set's copies.

## Counting issues

`countIssues` (`GET /api/v1/issues/count`) answers `{"count": N}`: the exact
number of issues a full walk of `listIssues` with the same filters would
return, within the visibility of the key's owner and the key's scope. It
reads the filters exactly as `listIssues` does — the same two modes, the same
refusals of a filter of the other mode, the same bounds `updatedSince`,
`updatedBefore`, `createdSince`, `createdBefore` and the same `ids` — so a
count and a walk of one query string agree.

- The parameters of the walk (`cursor`, `limit`, `sortBy`, `order`) and the
  search `q` are unknown parameters here: 400 `validation_error`. A search has
  no count.
- `fields` is refused whatever it names (400, `field: "fields"`): a count has
  no fields to choose.
- Object filters behave as in `listIssues`: a `project` out of reach is 422
  `project_not_found`; an unknown `createdBy` username, a `space` without
  matching issues and a `parentId` without `project` whose parent is out of
  reach count 0; `parentId` with `project` counts a visible child of a parent
  in another project.
- A count is a moment's number, not a snapshot of a later walk: an issue
  written between the count and the walk changes the walk.

## History

`listIssueActivity` (`GET /api/v1/issues/{issue}/activity`),
`listProjectActivity` (`GET /api/v1/projects/{project}/activity`) and
`listMyActivity` (`GET /api/v1/me/activity`) answer the history the web UI
shows, as values. The records are built by
`internal/issues/activity_public.go#ListPublicActivity`; the handlers add no
masking of their own.

Which events each feed holds:

| Feed | Events |
|---|---|
| issue | the events of the issue; the comments created on it; the events of every link the issue is either end of, in whatever project the event was written |
| project | the events written in the project |
| mine | the events of every project the key's owner sees, within the key's scope |

The types are those of the web UI's history: creation, acceptance, change,
status and outcome change, archiving, closing, claim and release,
re-parenting, comment creation, link creation and removal. The order is
newest first by event id — the order the events were written in, not their
time.

The record (`issues.PublicActivityEntry`): `id`, `occurredAt`, `type`,
`actor`, `entity` (`type`, `id`, `projectIdPrefix`), `projectId`, `spaceId`,
`field`, `summary`, `oldValue`, `newValue`, `changes`. Its form follows the
event:

- a creation carries the issue's snapshot in `newValue`, without `oldValue`
  and `changes`;
- a claim carries `oldValue` and `newValue`;
- an ordinary change of an issue (`issue.updated`) carries only `changes[]`,
  each with `field`, `oldValue`, `newValue`; no top-level `field`, `oldValue`
  or `newValue`;
- a comment's `body` is the comment's current text: the edited one, or the
  deletion marker of a deleted comment.

A `null` member is there with its value hidden; an absent member is not part
of the record's form.

**Issues out of reach.** An issue the caller cannot see, or one outside the
key's scope, is the literal `<hidden>` — also inside a link's composite id
`from::to::type` — and the project of such an issue is `null`. Lists inside a
record keep their length.

**An event of a project out of reach.** The issue feed shows the links into
the issue from a project the caller is not a member of. Such a record keeps a
closed list of members:

| Member | Value |
|---|---|
| `id`, `occurredAt`, `type`, `entity.type` | as written |
| `entity.id` | the composite id of the link, the end out of reach `<hidden>` |
| `projectId`, `spaceId`, `entity.projectIdPrefix`, `summary` | `null` |
| `newValue` (link creation) / `oldValue` (link removal) | only `fromId`, `toId`, `type`, masked as above; the other value is absent |
| `field`, `changes` | absent |
| `actor` | by the rule of people below, without `departed` (it would be read from the membership of the hidden project) |

**People.** Every structured reference to a person — the actor, an assignee
in the old and new values and in `changes`, `acceptedBy` (also in the
creation snapshot of an imported issue), a comment's `author`, a link's
creator `createdBy` — is shown only when the person is visible to the caller
now (`internal/authz/people.go#PersonVisibleExpr`); otherwise it is `null`.
A summary whose text names a hidden actor is `null`. Each reference is
checked on its own: a visible actor says nothing about the people in the
values. Text a user wrote — a title, a description, a comment's body — is
user data, not a reference, and is not masked. An assignee of an old event
that cannot be matched to a user is `null` too.

`fields` projects the records after the masking; `id` always stays. The
cursor belongs to its feed: the cursor of another issue, another project or
of `listMyActivity` is 400 `validation_error`, as is a malformed one. A key
whose scope narrowed between two pages gets the next page masked by the new
scope. An issue out of reach is 404 `issue_not_found`, a project 404
`project_not_found`. `listIssueEvents` stays as it is.

## Themes

Six operations under `/api/v1/me/themes` do what the MCP tool `skein_theme`
does, on the same functions of the themes domain
(`internal/themes/ops.go`, `internal/themes/store.go#ForkTheme`,
`#MergeThemeVariables`): `getThemeGuide` (the guide as `text/markdown`, the
text of `action=instructions`; `fields` is 400), `describeThemes`,
`forkTheme`, `updateThemeVariables`, `previewThemeVariables` and
`clearInspectSelections`.

- **Only the caller's own themes.** Another user's theme is neither listed
  nor addressed: a `{theme}` that is not a UUID, another user's or missing is
  404 `theme_not_found` with `themeId`; so is a UUID in `forkTheme`'s
  `source`. Built-in themes are named only as a `source`
  (`builtin-light`, `builtin-dark`). MCP and the web UI keep their own codes.
- **`forkTheme`** takes exactly `{source, name}` and copies the source's
  variables and base; change the copy with `updateThemeVariables`. The checks
  run in the order body, `name` (400, `field: "name"`: missing, not a string,
  empty or over 100 bytes (UTF-8) after trimming), `source` (400,
  `field: "source"`; 404 for a UUID), then the name taken among the caller's
  themes, case ignored (422 `validation_error`, `field: "name"`). The theme is
  created and made active in one transaction; 201 means it was active when the
  write committed (choosing another theme right after is legitimate).
  `source=active` keeps the caller's built-in choice; the other sources set it
  to the base of the copy. A repeat with the same `Idempotency-Key` follows
  "Repeating a request"; when the created theme is gone, the repeat is 404
  `theme_not_found`.
- **`updateThemeVariables` merges**: the roles sent are overwritten, the
  others kept, in one statement, so concurrent merges through any channel keep
  each other's roles. A replacement of the whole map through the web
  interface stays last-writer-wins and may overwrite a merge running at the
  same time. A key that is not a role of the current dictionary refuses the
  whole request with 422 `unknown_theme_role` and `roles`; nothing is
  written. A theme has no version: `If-Match` is 400.
- **Inputs of variables** (`updateThemeVariables`, `previewThemeVariables`):
  the body is `{variables}`, a non-empty object of string values; a refusal
  is 400 `validation_error` with `field` (`variables`, or `variables.<key>`
  for one value) and, for a rule of the themes, its code in `validation`.
- **Live updates.** A write publishes a live update to the caller's open
  tabs; a failed publication is logged and the write stands.
  `previewThemeVariables` only publishes: without an event bus it is 503
  `preview_unavailable` (`retryable`), a failed publication 500; a key that
  is not a role is sent as is and named in `warning` and `roles`.
- **Inspector selections** live in the memory of one replica:
  `describeThemes` answers the selections of the replica that serves the
  request (at most a fixed number of entries and bytes, the freshest;
  `selectedTargetsOmitted` counts the rest) and `clearInspectSelections`
  (204) clears that replica's.

## Shorter responses

- `fields=a,b` on a read keeps only those fields plus `id`; on a list it
  applies to each item and `nextCursor` and `hasMore` stay. An unknown field,
  or `fields` on a write, is 400.
- `Prefer: return=minimal` on a single write that returns one issue or comment
  with its own version answers only `id` and `version`, with
  `Preference-Applied: return=minimal`. Elsewhere — batches, `claimIssues`,
  operations without a version — it changes nothing and no
  `Preference-Applied` is sent; `createAttachmentUpload` always returns the
  upload URL.
- The response schemas of the document list as `required` every member a
  full response always carries. A response shortened by `fields=` or by
  `Prefer: return=minimal` leaves some of them out by design.
- If a write committed but the issue could not be read back afterwards, the
  success response carries `id`, `version`, `status` and the holder; every
  other member is empty (`""`, `[]`, `{}`). Read the issue again to see it.
- Lists use a keyset cursor: `items`, `nextCursor`, `hasMore`; `limit` out of
  range is 400, never silently clipped. The range and the default of each
  list's `limit` are the `minimum`, `maximum` and `default` of the parameter
  in the OpenAPI document; an issue title is 1..1000 characters (`maxLength`).
  Both are checked against the behaviour by
  `src/cmd/api/public_spec_limits_test.go#TestPublicSpecLimitsMatchBehaviour`.
- A bounded list has no cursor: `items` and `hasMore` only, and it takes no
  `cursor`. It returns everything up to a bound; `hasMore: true` says there
  was more, and the rest cannot be read by paging. `listProjectLabels`
  returns at most 500 labels, most used first, then by label, and takes no
  `limit`. `listPeople` returns at most `limit` people (1..100, 50 by
  default); the people past it are reached by narrowing `q`. `fields`
  applies to each item.

## Limits

- **Requests per key:** `SKEIN_PUBLIC_API_RATE_LIMIT_PER_MINUTE` (default 100)
  in a fixed one-minute window (`internal/publicapi/ratelimit.go#LimitWindow`).
  The counter lives in the memory of each replica: **the effective limit is
  this value times the number of replicas.** Over it: 429 `rate_limited` with
  `Retry-After` in whole seconds until the window ends, at least 1
  (`internal/publicapi/ratelimit.go#RetryAfterSeconds`). MCP is not limited by
  it.
- **The limit in every counted answer:** every response to a request the
  request limit counted carries three headers
  (`internal/publicapi/auth.go#setRateLimitHeaders`), whatever its status —
  success, 400, 403, 404, 412, 415, 422, 5xx, an import's refusal before or
  after its body is read, and a repeat with `Idempotency-Key`, which shows its
  own count, not the stored one:
  - `RateLimit-Limit` — the requests a key may make in one window;
  - `RateLimit-Remaining` — how many more the window admits after this one;
  - `RateLimit-Reset` — whole seconds, rounded up, until the window ends
    (1–60).

  The values are a snapshot of the moment the request was counted, so an
  answer delivered after the window ended still shows the window it was
  counted in. They are per replica, like the counter: another replica counts
  its own window. A window may also start anew before its minute is over —
  when the replica's table of windows evicts it, or the replica restarts — and
  then counts from the limit again (`Remaining` from `Limit − 1`, `Reset` from
  60). The 429 of the request limit carries `RateLimit-Remaining: 0`,
  `RateLimit-Reset` equal to `Retry-After`, and `"limit": "requests"` in its
  problem. An answer to a request the limit did not count carries none of the
  headers: 401, the 429 of failed authentications, the 404 and 405 of an
  unknown route, `getOpenApi`.
- **Failed authentications per client address:**
  `SKEIN_PUBLIC_API_AUTH_FAILURES_PER_MINUTE` (default 20), counted before the
  key is checked, per replica as well. While an address is over it, only keys
  that authenticated within the last 15 minutes
  (`internal/publicapi/warmkeys.go#WarmKeyWindow`) still pass from it; any other
  key, valid or not, gets 429 until the window ends, with
  `"limit": "auth_failures"` in its problem and no `RateLimit-*` headers.
- **The client address** (`internal/publicapi/clientip.go#ClientIP`) is the
  direct peer. `X-Forwarded-For` and `X-Real-IP` are believed only from a peer
  in `SKEIN_PUBLIC_API_TRUSTED_PROXIES`; from anyone else they are ignored.
  `X-Forwarded-For` is read right to left, skipping trusted proxies; the first
  untrusted address is the client. An IPv4-mapped IPv6 address
  (`::ffff:a.b.c.d`) is the IPv4 address. The failure limit counts an IPv4
  address whole and an IPv6 address by its /64
  (`internal/publicapi/clientip.go#LimitKey`).
- **Timeouts:** one operation may run `SKEIN_PUBLIC_API_WRITE_TIMEOUT`
  (default `30s`); past it the operation is cancelled and its transaction
  rolled back. Request bodies are limited to 1 MiB
  (`internal/publicapi/router.go#MaxBodyBytes`). The import operations have
  limits of their own: see the next section.

## Importing an issue tree

Three operations import a manifest — one JSON file of items and edges — as
an issue tree, the same import as the MCP tool `skein_import`. The manifest
format is described by its JSON Schema, served with an example and the
catalogue of import codes on the agent listener; the result format is the
`ImportResult` schema of the OpenAPI document. The catalogue lists every code
a refusal of an import can carry, `request_body_timeout` of these operations
included; the codes every operation shares (`unauthenticated`,
`payload_too_large`, `unsupported_media_type`, `rate_limited`,
`internal_error`, …) are those of "Errors" above.

- `POST /api/v1/imports` with `multipart/form-data`: the part `params` first
  (a JSON object: `dryRun`, `atomic`, `dupCheck`, `expectedSha256`, `kind`),
  then the part `file`, and nothing after it. This is the one operation of the
  API that takes a body other than JSON.
- Or in two steps: `POST /api/v1/imports/uploads` (`project` or `issueId`,
  `filename`, `sizeBytes`) answers `uploadId` and the signed storage form
  (`url`, `fields`, `expiresAt`); post the file to `url` with every field of
  `fields`, then the file; then `POST /api/v1/imports` with
  `application/json` `{"uploadId": …}` and the same parameters.
- `POST /api/v1/imports/retry` with `{"project", "importId"}` answers the
  outcome of an import again, waiting for it while it runs, without a file.
  It neither starts nor continues the writing of issues: a `partial` import
  is continued by the same `importIssues` call again. It writes what its
  answer needs — the rendering of the outcome for the caller, unless the same
  one is stored, and a fresh token for its link — and, for an import whose
  executor lost its lease, the end of that pass, as the janitor writes it:
  the record leaves `running`, with the snapshot of the pass and the effects
  of the issues the pass created (`internal/imports/wait.go#Again`).

**Answers.** 200 is the result file whole — the same document the link it
carries (`resultUrl` read with `resultToken` in the header
`X-Skein-Import-Token`, until `resultExpiresAt`) serves: `succeeded`,
`partial`, or `valid` for a `dryRun` (counts, no ids). 202 means the import
still runs as the window ends: `retryAfter` and `Retry-After` say when to call
`retryImport` (or the same call again). 422 with a report carries `errors`
(at most 200, whole), `errorCount`, `errorCodes` (a map of code to count:
the 10 most frequent codes, the rest under `other`) and the link to the report:
`import_rejected` (nothing was written), `import_failed` with `retryable`,
always present (true only when every finding of the report is retryable,
false otherwise),
`sha256_mismatch`, `import_id_conflict`, `import_options_conflict`, and
`project_not_found`, `ambiguous_project` or `validation_error` for the project
the file names. A 422 without a report is the problem document of the refusal
(a value missing, the upload, the file, `import_not_found`, …); on
`import_rate_limited` and `import_in_progress` it carries `retryAfter` and the
header `Retry-After`, the same whole seconds. A refusal with a report of
`retryImport` is `import_failed` (the report of a failed import) or
`import_rejected` (the report of an attempt); the refusal of the attempt
(`import_id_conflict`, `import_options_conflict`, the findings of the
manifest) is among its findings. Without a report, `retryImport` also
answers `result_not_found` when the outcome it chose can no longer be given
as its link is issued (the report removed meanwhile, or less than a minute
of its term left), and `import_precheck_timeout` (`retryable`) when its
window ends before it has the outcome to give, in any read before it waits
for a running import; once it waits, the end of the window answers 202. The OpenAPI document declares
the two forms as a `oneOf` of `ImportRefusal` and `ImportProblem`; only a
refusal with a report carries `errorCount` and `resultUrl`. Every error of the
three import operations is `application/problem+json`, as on every operation.
The same bytes under another multipart boundary are the same file: a repeat
finds its import. `Idempotency-Key` is refused as on every operation that does not
accept it: `importId` is the key of an import.

**Write modes.** `atomic` is `all`, the default, or `per-node`. `all` writes
the whole tree in one transaction: the import succeeds or writes nothing.
`per-node` commits it unit by unit — the items without a parent, then the
children of each item — each unit after the unit of its parent and of the
close target of its closed items; an edge is written with the later of its
two ends. A unit the live state refuses leaves its items failed, the units
that depend on it not started and its edges waiting; the other units are
written. When at least one unit committed over all the passes of the import
and the graph is not whole, it answers 200 with state `partial`: the member
`partial` of the result lists the items committed, not started and failed
(with their code) and the edges waiting and refused (with their code), and
`errorCodes` counts the findings of the pass. A first pass in which no unit
commits writes nothing: it answers 422 `import_failed` with its findings, and
the `importId` stays free for a new import. The same file again with the
same parameters — the same multipart call, an import of the same upload while
its copy is kept, or a new upload of the same bytes — continues the import: it
writes what is left with the parameters, identity and defaults of the first
call, and never creates again an issue people deleted (an edge to it is
refused with `target_deleted`). A link the import wrote that people removed or
changed since is reported as `link_changed_after_import` and keeps the import
`partial`; it is `succeeded` only when every item, edge and close link is
written and every link it wrote is still in place, and a `succeeded` import is
not compared again. A `dryRun` with the file of a partial import checks what is
left. The price of `per-node`: an issue created before the target of its
`blocks` or `waits-for` edge is seen unblocked until the unit of that target
commits.

**The window.** A call waits for the outcome for ω = min(20 s,
`SKEIN_PUBLIC_API_WRITE_TIMEOUT`), counted from the end of its body, not from
the start of the request; then it answers 202. The server's write deadline
for these operations is set before the body is read: the read limit of the
route, plus ω, plus the time to issue the link and write the response — so a
slow but valid body, the refusal of a body past its read limit, and the
outcome after ω all reach the client. With `SKEIN_PUBLIC_API_WRITE_TIMEOUT`
below 20 s the window shrinks with it and a long import answers 202 sooner;
the import itself runs on to its outcome either way, within 120 s.

**Limits** (`internal/imports/limits.go`, `internal/imports/parse.go`,
`internal/imports/upload.go`, `internal/imports/admission.go`):

| Limit | Value |
|---|---|
| file | 10 MiB (`import_too_large`) |
| items, edges, depth of the tree | 1000, 3000, 16 |
| multipart body | the file limit plus 64 KiB for the part `params` and the envelope (`payload_too_large`) |
| reading a multipart body | 60 s to read the body once the headers are read (`request_body_timeout`) |
| a JSON body of these operations | 1 MiB, read within the server's read timeout of 30 s (`request_body_timeout`), on `POST /api/v1/imports` as well |
| window of one call, W | 20 s, or less as above |
| execution of one import, E | 120 s; an `all` import past it fails with `import_timeout`, a `per-node` import keeps the units it committed |
| lease of a running import | 30 s, renewed by the executor |
| hold of an issue counter, L | 5 s; an ordinary issue create already queued for the counter waits for an import's hold at most about this long, while the process runs at most its bound of concurrent counted creates and its connection pool is not saturated; past that it waits within the request deadline (`DATABASE_MAX_CONNS` in `docs/env-reference.md`) |
| calls with a file per user | 60 in a sliding hour; then `import_rate_limited` with `Retry-After`; on a multipart call it is answered before the part `file` is read, with `Connection: close` |
| reports held per user | 1620, 27 times the hourly calls: a call with a file holds one from its admission. A call that ends with neither a record nor a report frees it at its end; a `succeeded` import at the end of its pass; a refusal with a report and a `failed` import when the sweep removes them, which they are due for 25 h after the refusal (its report is available 24 h) and 24 h after the import ended; a `partial` import only when a continuation of it takes the slot over, never by time; a slot still admitted when the process of its call died, after D. Past the ceiling, `import_rate_limited` with `Retry-After` |
| from admitting a call to its report, D | 230 s: reading the body, W, E and the lease |
| waiting uploads per user and project | 10 (`upload_limit_exceeded`) |
| the upload form and every result link | `SKEIN_ATTACHMENT_URL_TTL_SECONDS` |
| an unused upload | lives at least 1 h after its permission |
| repeating an import of an upload, R | 24 h from its pin by the first import; calls do not extend it |
| a report of a refusal or a failure | available 24 h |
| stop of the process | running imports are cancelled; an `all` import is ended as failed (a repeat may succeed), a `per-node` import by what it accumulated: `partial` when a unit committed and work is left, `succeeded` when nothing is left, `failed` when no unit committed; the stop waits for them at most 5 s, before the servers stop |

The server never splits an import silently: a file past a limit is refused
whole.

**In front of the server.** A proxy or ingress in front of the public port
must let `POST /api/v1/imports` through with a body of the file limit plus the
envelope and for the read limit above; with a smaller body limit or timeout
there the multipart form fails at the proxy, and the two-step form through
`imports/uploads` still works.

**The manifest format.** The part `file` of the multipart form is a JSON
part described by the component `ImportManifestV1` of the OpenAPI document:
the version 1 manifest schema (`skein-import/v1`), whole, with every attribute
of an item and an edge — the same schema the agent listener serves at
`/agent/v1/schemas/skein-import/v1/manifest.schema.json`. The schema checks
the structure; rules across members (keys, parents, cycles, close targets)
are checked by the import and reported as findings.

**The result format.** The document names its format in `schema`
(`skein-import-result/v1`); every attribute of an item, a node and a finding
is in the OpenAPI document. A later format, for example one that adds the
history of an import, comes under a new `schema` value on the same
operations.

## Origin of writes

A write may send `kind` (`directed` | `autonomous`) with the same meaning as
in MCP. Without it, the issue `source` or the comment `author_kind` is `api`,
which every source-dependent rule treats as `agent_directed`; the web UI shows
it as «API». A write by key is never recorded as `human`, and editing an
object does not change its original origin.

## Monitoring

- `http_requests_total` and the request duration count public requests with
  the label `entry="public"` (`internal/handler/metrics.go#PublicHTTPMetrics`).
- `skein_public_api_auth_failures_total` (by `reason`),
  `skein_public_api_rate_limited_total` (by `limit`) and
  `skein_public_api_scope_refusals_total` (by `required_right`) —
  `internal/publicapi/metrics.go`.
- Imports, through REST and MCP alike (`internal/imports/metrics.go`):
  `skein_import_outcomes_total` (by `outcome`: `succeeded`, `partial`,
  `failed` per terminal pass, `rejected`, `valid` per call),
  `skein_import_phase_duration_seconds` (by `phase`: `pin`, `precheck`,
  `slot_wait`, `write`, `render`), `skein_import_manifest_bytes`,
  `skein_import_report_slot_events_total` (by `event`: `admitted`, `refused`,
  `released`, `expired`), `skein_import_storage_reservation_events_total` (by
  `event`: `reserved`, `refused`, `released`, `abandoned`) and
  `skein_import_result_renderings_total` (by `result`: `rendered`, `reused`).
  Their labels are those closed sets: no body, token or identifier.
- **The ordinary 4xx answers of the public API — 401, 403, 404, 409, 412, 422,
  428, 429 — are not alerts.** They are how a public API answers its clients.
  Alert on 5xx, and on a sustained surge of one authentication failure reason
  from many addresses (key guessing).

## Compatibility

Within `/api/v1`, these are compatible changes a client must tolerate: new
response fields, new optional parameters, new operations, and new values of
enumerations (`source`, `code`, statuses). Accepting a parameter that an
operation, or one mode of it, used to refuse with `validation_error` is
compatible too: a request that was refused gets an answer, and no request that
succeeded changes. So is `listIssues?createdBy=<username>`, refused before,
and the cursor check of `listIssues`: a cursor issued before it still
continues every walk it could continue (the default descending order);
only the new `order=asc` refuses it. Removing a field or an operation,
or changing its meaning, happens only in a new version of the path
(`/api/v2`). The old version is then kept for at least two minor releases
after the new one appears and its responses carry the `Deprecation` and
`Sunset` headers.

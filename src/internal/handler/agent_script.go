package handler

import (
	"bufio"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"

	"skein-api/internal/monitorassets"
	"skein-api/internal/monitorregistry"
)

// runnerParts holds the parts of the Python poll runner served by
// GET /agent/v1/monitor-script and the manifest that orders them
// (internal/monitorassets, shared with the client branch of the loader).
var runnerParts fs.FS = monitorassets.Runner

// runnerPartsDir is the directory of the parts and of their manifest.
const runnerPartsDir = monitorassets.RunnerDir

// runnerTemplate is the runner body joined from its parts in manifest order,
// with every __SKEIN_*__ placeholder still in place. The Python tests join the
// same parts by the same manifest (runner_tests/harness.py).
var runnerTemplate = mustAssembleRunner()

// mustAssembleRunner joins the parts listed in parts.txt. The parts are
// compiled into the binary, so a missing or unreadable part is a defect of
// the build, never of the environment: it panics at start-up.
func mustAssembleRunner() string {
	body, err := assembleRunner(runnerParts, runnerPartsDir)
	if err != nil {
		panic(fmt.Sprintf("monitor runner: %v", err))
	}
	return body
}

// assembleRunner reads dir/parts.txt and joins the named files of dir in its
// order. Blank lines and lines starting with "#" are ignored; every part ends
// with a newline in the joined body.
func assembleRunner(fsys fs.FS, dir string) (string, error) {
	manifest, err := fs.ReadFile(fsys, path.Join(dir, "parts.txt"))
	if err != nil {
		return "", fmt.Errorf("reading the parts manifest: %w", err)
	}
	var b strings.Builder
	parts := 0
	sc := bufio.NewScanner(strings.NewReader(string(manifest)))
	for sc.Scan() {
		name := strings.TrimSpace(sc.Text())
		if name == "" || strings.HasPrefix(name, "#") {
			continue
		}
		part, err := fs.ReadFile(fsys, path.Join(dir, name))
		if err != nil {
			return "", fmt.Errorf("reading part %q: %w", name, err)
		}
		b.Write(part)
		if len(part) > 0 && part[len(part)-1] != '\n' {
			b.WriteByte('\n')
		}
		parts++
	}
	if err := sc.Err(); err != nil {
		return "", fmt.Errorf("reading the parts manifest: %w", err)
	}
	if parts == 0 {
		return "", fmt.Errorf("the parts manifest lists no part")
	}
	return b.String(), nil
}

// Placeholder tokens the served body carries until the handler substitutes
// them. The timing and window tokens sit inside int("…") and the registry
// token inside a string literal, so the substituted result stays valid
// Python (plain string replacement, NOT text/template, to avoid {{…}}
// clashing with Python).
const (
	pollIntervalPlaceholder   = "__SKEIN_POLL_INTERVAL_SEC__"
	backoffCeilingPlaceholder = "__SKEIN_BACKOFF_CEILING_SEC__"
	requestLimitPlaceholder   = "__SKEIN_REQUEST_LIMIT_SEC__"
	stallThresholdPlaceholder = "__SKEIN_STALL_THRESHOLD_SEC__"
	tokenIdlePlaceholder      = "__SKEIN_TOKEN_IDLE_SEC__"
	registryPlaceholder       = "__SKEIN_REGISTRY_B64__"
	// placeholderPrefix starts every placeholder; none is left in a served
	// body.
	placeholderPrefix = "__SKEIN_"
)

// AgentScriptHandler serves the agent task-monitor poll runner (sk-142.6) on
// the /agent/v1 data plane. Like AgentPollHandler it is mounted on the MCP
// listener under RequireMonitorToken, so a request only reaches Script
// with a valid skm_ monitor token — the gate is for audit (the body itself is
// generic: it carries no secret, the token is read by the runner from a private
// file at runtime).
type AgentScriptHandler struct {
	// body is the assembled runner with every placeholder already
	// substituted once at construction time — the served bytes are identical
	// for every request, so there is no need to re-template per call.
	body string
	// sha256 is the hex SHA-256 of body. The mint (skein_get_monitor_script)
	// bakes it into the bootstrap, and the loader refuses to run a
	// downloaded body with another digest: a tampered download is never
	// executed.
	sha256 string
}

// NewAgentScriptHandler builds the handler: it substitutes the runner
// timings (sk-579, INV-6), the token renewal window and the monitor registry
// into the assembled body. The caller passes every value explicitly — in
// production config.RunnerTimings(cfg.MonitorRunnerPollInterval) for the
// cadence, backoff ceiling and per-request limit, cfg.MonitorStallThreshold
// and cfg.MonitorTokenIdleTTL — so the body runs exactly the timings the
// server checked at startup; the handler derives nothing itself. Every
// duration is templated as whole seconds floored at 1, so a sub-second value
// never templates a 0 (busy loop, zero cap, zero limit or zero window). The
// registry is the embedded registry.json, base64-encoded, so the body's
// digest covers it.
func NewAgentScriptHandler(pollIntervalSec int, backoffCeiling, requestLimit, stallThreshold, tokenIdle time.Duration) *AgentScriptHandler {
	return NewAgentScriptHandlerWithRegistry(monitorregistry.Embedded(), pollIntervalSec, backoffCeiling,
		requestLimit, stallThreshold, tokenIdle)
}

// NewAgentScriptHandlerWithRegistry is NewAgentScriptHandler with the monitor
// registry document the body carries (registryDoc, base64 in the body); the
// caller has validated it (cmd/api buildServingRouter). A test hands a
// fixture registry here.
func NewAgentScriptHandlerWithRegistry(registryDoc []byte, pollIntervalSec int, backoffCeiling, requestLimit,
	stallThreshold, tokenIdle time.Duration) *AgentScriptHandler {
	if pollIntervalSec < 1 {
		pollIntervalSec = 1
	}
	body := runnerTemplate
	body = strings.ReplaceAll(body, pollIntervalPlaceholder, strconv.Itoa(pollIntervalSec))
	body = strings.ReplaceAll(body, backoffCeilingPlaceholder, strconv.Itoa(wholeSecondsAtLeastOne(backoffCeiling)))
	body = strings.ReplaceAll(body, requestLimitPlaceholder, strconv.Itoa(wholeSecondsAtLeastOne(requestLimit)))
	body = strings.ReplaceAll(body, stallThresholdPlaceholder, strconv.Itoa(wholeSecondsAtLeastOne(stallThreshold)))
	body = strings.ReplaceAll(body, tokenIdlePlaceholder, strconv.Itoa(wholeSecondsAtLeastOne(tokenIdle)))
	body = strings.ReplaceAll(body, registryPlaceholder, base64.StdEncoding.EncodeToString(registryDoc))
	if i := strings.Index(body, placeholderPrefix); i >= 0 {
		end := min(i+64, len(body))
		panic(fmt.Sprintf("monitor runner: placeholder left unsubstituted near %q", body[i:end]))
	}
	sum := sha256.Sum256([]byte(body))
	return &AgentScriptHandler{body: body, sha256: hex.EncodeToString(sum[:])}
}

// SHA256 returns the hex SHA-256 of the exact bytes Script serves.
func (h *AgentScriptHandler) SHA256() string {
	return h.sha256
}

// wholeSecondsAtLeastOne truncates d to whole seconds, floored at 1.
func wholeSecondsAtLeastOne(d time.Duration) int {
	if secs := int(d / time.Second); secs >= 1 {
		return secs
	}
	return 1
}

// Script handles GET /agent/v1/monitor-script.
//
// @Summary      Serve the agent task-monitor poll runner (Python)
// @Description  Returns the Python 3 stdlib poll-runner body of the agent
// @Description  task monitor. The loader downloads it under the monitor token
// @Description  and runs it only when its SHA-256 equals SKEIN_RUNNER_SHA256
// @Description  of the start command. The body carries no secret; the runner
// @Description  reads its skm_ token from a private file (SKEIN_TOKEN_FILE) at
// @Description  runtime. The operator-configured timings — poll cadence,
// @Description  backoff ceiling, per-request limit and stall threshold
// @Description  (sk-579) — are substituted into the body before it is served,
// @Description  together with the token renewal window
// @Description  (SKEIN_MONITOR_TOKEN_IDLE_TTL, whole seconds) and the monitor
// @Description  registry (the agents, their methods and the delivery channels,
// @Description  base64 of the server's registry document). The body is joined
// @Description  from ordered parts; its SHA-256, which the bootstrap names and
// @Description  the loader checks, covers the timings, the window and the
// @Description  registry.
// @Description  The runner never gives up on transient failures while its
// @Description  token lives and aborts any single request past the limit. Its
// @Description  two working cycles (the polling loop, and the cycle of
// @Description  `stream` and exit-on-event) back off within the ceiling and
// @Description  print one `degraded` line on a failing series longer than
// @Description  the stall threshold and one `recovered` line on the first
// @Description  successful poll of that series (both non-terminal; `degraded`
// @Description  names its cause in `cause`). A 403
// @Description  of the poll is such a transient failure unless its body is
// @Description  the visibility-lost sign (the whole body, read within the
// @Description  request's deadline and at most 32 KiB, strict UTF-8, a JSON
// @Description  object with exactly one top-level member `error` whose value
// @Description  is the string `visibility_lost`, other members allowed; the
// @Description  full rule is in the description of
// @Description  /agent/v1/notifications/poll): the
// @Description  token and the cursor stay. The `lastStatus` of the
// @Description  `degraded` `poll_failing` line is the status of the poll that
// @Description  crossed the threshold: 403 only when that poll was such a 403.
// @Description  In exit-on-event a service line is shortened to what the
// @Description  output of the cycle has left beside the room it keeps, and
// @Description  goes to the journal only when it does not fit even so. The
// @Description  polls nested in the working cycles keep their own
// @Description  outcomes and have no `poll_failing` or `recovered` line: the
// @Description  access check before a stream batch holds the batch for the
// @Description  next round, the hold on an unwritable state saves and polls
// @Description  again after a poll interval, the wait of a detached delivery
// @Description  polls again no sooner than a poll interval later and does
// @Description  not renew the freshness of the last successful poll.
// @Description  The end of the token: the first successful poll, a nested one
// @Description  included, whose `token` says that at most 50 minutes are left
// @Description  to `absoluteDeadline` by `serverTime` makes the runner warn
// @Description  the agent before the next event, also when there is none, by
// @Description  one non-terminal line `{event: "token_expiring", issue,
// @Description  endsAt, checkSince, action}` without `reason` (`checkSince`:
// @Description  the cursor of the last page whose events all have an outcome,
// @Description  absent without one). It is a line of stdout, in the `journal`
// @Description  method a line of the journal; in `stream` and exit-on-event
// @Description  the full line goes to the journal first and stdout gets the
// @Description  first form that fits, the last one refers to that journal
// @Description  record. It does not move the cursor or change the events. The
// @Description  state remembers it, so the token gets it once across restarts,
// @Description  cycles and a new preflight; a state that takes no write lets a
// @Description  later run repeat it. When no form fits, or the journal of the
// @Description  `journal` method refuses it, nothing is printed, events go on,
// @Description  and the next attempt comes no sooner than 5 minutes after,
// @Description  across restarts and cycles too. A detached monitor writes the
// @Description  full line to the journal and sends the warning as one text by
// @Description  the channels of its events, in their order, with their calls
// @Description  per channel, addressee check and poll freshness; the outcome
// @Description  goes to the journal as `{event: "notice_outcome", notice:
// @Description  "token_expiring", issue, status, channel, channelAnswer}`. A
// @Description  threshold seen before an event is handed over withdraws that
// @Description  attempt, uncounted, and the warning goes first. A busy
// @Description  addressee, the rate window and a stale poll are waited for as
// @Description  long as the token lives. A channel no form fits is not called.
// @Description  When every channel refused, the next attempt comes 5 minutes
// @Description  later. An unknown outcome is remembered with its channel and
// @Description  addressee, across restarts, and repeated once by that channel
// @Description  after 5 minutes; that repeat is the last one whatever it
// @Description  gives. With external delivery off only the journal has the
// @Description  warning, and the token may still get it from a later run. The
// @Description  warning is no event of the shared ledger: it holds the rate
// @Description  window of the addressee until its attempt ends, for monitors
// @Description  of an earlier version too. Once `rootClosed` is known
// @Description  there is no warning. Failed polls never cause one. What the
// @Description  warning means beside a stop of the same monitor:
// @Description  `token_expired` and `visibility_lost` outrank
// @Description  `token_expiring` in whichever order the agent reads them;
// @Description  `token_expiring` outranks `runner_mismatch`,
// @Description  `token_file_missing` and `token_file_insecure`, whose own
// @Description  action is not followed then. These stops of another monitor
// @Description  change nothing for it. The close of the root (`root_closed`),
// @Description  whichever monitor tells of it, voids the warning of every
// @Description  monitor of the issue, unless the issue is reopened. Every request
// @Description  of the runner and of the loader carries
// @Description  `User-Agent: skein-monitor/1`.
// @Description  The poll cursor is saved next to the token file (state.json)
// @Description  after every printed page: the first run of a new token, or
// @Description  of a token whose cursor is lost, unreadable or reset, reads
// @Description  from the moment the token was minted, a restart with the same
// @Description  token file resumes from the saved cursor, at most one page
// @Description  per poll interval. The
// @Description  state file shares the token file's fate below. The loader
// @Description  names its mode to the body (`_SKEIN_LOADER_MODE`, `legacy`
// @Description  or `client`; none means `legacy`); in `legacy` mode no
// @Description  environment variable of the agent's machine changes the
// @Description  runner.
// @Description
// @Description  In `client` mode every command names its mode in
// @Description  SKEIN_MONITOR_MODE: `preflight` (the preflight command) or
// @Description  `run` (the working command); any other value or none is
// @Description  `config_invalid`. In `legacy` mode it is not read.
// @Description
// @Description  Preflight (`client` mode with SKEIN_MONITOR_MODE=preflight):
// @Description  the runner does not poll and does not move the cursor; it
// @Description  chooses how the monitor runs by the method order (override
// @Description  SKEIN_MONITOR_CHANNEL, the record's stream, own delivery
// @Description  command and exit-on-event, hosts, blind channels unless
// @Description  SKEIN_MONITOR_BLIND=off, journal; in the automatic walk a
// @Description  channel whose probe says unavailable is skipped, a forced
// @Description  channel that is unavailable gives the journal). It checks
// @Description  that the token and journal directories take a write (else
// @Description  `config_invalid` naming the directory); a ledger directory
// @Description  that takes no write is a warning and no external channel is
// @Description  used. It saves the result with its number, reason, warnings,
// @Description  journal, the addressee identity, the pane binding of a blind
// @Description  channel, the base URL of each endpoint file the channels
// @Description  read (a working start that reads another one has another
// @Description  addressee) and a degraded cause of the detection in
// @Description  preflight.json next to the token under state.lock, and
// @Description  prints one line `{event:
// @Description  "preflight", preflightId, client, method, channel, reason,
// @Description  warnings, journal, command, instruction}`. `client` is the
// @Description  record used (its id, or `general` for an unknown name).
// @Description  `command` is the working command: the variables of the
// @Description  preflight command, the starter path and both digests with
// @Description  SKEIN_MONITOR_MODE=run, SKEIN_MONITOR_PREFLIGHT and every
// @Description  override set explicitly. `instruction` is what the agent
// @Description  does in the chosen method (tool and parameters, restart,
// @Description  warnings of the record and the channel), without the
// @Description  journal path. With a live runner of the token it answers
// @Description  `already_running` and changes nothing.
// @Description
// @Description  Working start (`client` mode with SKEIN_MONITOR_MODE=run, the
// @Description  `command` of the preflight line): the runner first checks
// @Description  that SKEIN_MONITOR_PREFLIGHT names the last saved preflight
// @Description  result and that SKEIN_MONITOR_CHANNEL and
// @Description  SKEIN_MONITOR_BLIND are the values it ran with, the Python
// @Description  version and the journal directory (else `config_invalid`,
// @Description  before any poll). `stream` and `exit-on-event` then run in
// @Description  the foreground; `detached` and `journal` start a detached
// @Description  process (a new session on POSIX) that gets this body on its
// @Description  stdin. In `stream` and `exit-on-event` an event whose only
// @Description  carrier is the journal (`unfit`: its line, or its stand-in
// @Description  that points at the journal) waits while the journal refuses
// @Description  its record (`degraded` `journal_unavailable` once, then
// @Description  `recovered`); the cursor does not pass it. A state that
// @Description  cannot be written holds the run (`degraded`
// @Description  `state_unavailable`, then `recovered`; 401 and a 403 of the
// @Description  poll with the visibility-lost sign still stop it, any other
// @Description  403 keeps the hold): the cursor moves, and exit-on-event prints `delivered`,
// @Description  only after the state is saved. Their stdout is UTF-8; in
// @Description  exit-on-event the batch limit holds for the whole output of
// @Description  the cycle, with room kept for its stop line; until the token
// @Description  has had its `token_expiring`, service lines leave room for that
// @Description  line in its shortest form and for the shortest line of an
// @Description  event too. A stop line with the call that mints a new monitor
// @Description  (`root_closed`) names the tool and "the same parameters as at
// @Description  the mint" instead when the call does not fit in the rest of
// @Description  the cycle. Every start
// @Description  takes, in this order: the one-runner lock
// @Description  (the stable file skein-monitor/locks/<key>.lock of the token
// @Description  path), the token (opened, checked private, read, its
// @Description  descriptor closed), state.lock, a second check of the result
// @Description  and the overrides by the lock holder; a mismatch there is
// @Description  `config_invalid` with no poll. The start of any monitor
// @Description  removes files of locks/ older than 24 h that no one holds.
// @Description  The command that starts a detached process prints exactly
// @Description  one line and returns: `monitor_started` when the detached
// @Description  process is alive, holds the lock and its journal took that
// @Description  line (it polls only after the line is printed), or the stop
// @Description  line of its failed start (a journal that refuses the line is
// @Description  `config_invalid`). `monitor_started` of the first start by a
// @Description  result is `{event, preflightId, method, channel, issue,
// @Description  pollIntervalSec, reason, warnings, journal}`; a restart by
// @Description  the same command prints only `{event, preflightId, method,
// @Description  channel}` (the result is marked announced in preflight.json).
// @Description  A detached or journal monitor writes its lines and events to
// @Description  the journal. A detached monitor also carries every event of
// @Description  a page to the chosen channel before its cursor moves: an
// @Description  attempt is published in the shared ledger of the user
// @Description  (skein-monitor/ledger/, one delivery per addressee and event,
// @Description  10 s rate window per addressee from each delivery, 60 s
// @Description  while a series of 30 deliveries of one session within 10 min
// @Description  lasts; any refusal of the ledger turns external delivery off:
// @Description  `degraded` `state_unavailable`, the journal only), the
// @Description  addressee and the address of the preflight are checked, the
// @Description  record's program is run by its argument list (never a shell;
// @Description  the text by stdin, a private message file or one argument,
// @Description  with every secret of the monitor replaced), and its answer
// @Description  gives one
// @Description  outcome by the record's closed table (anything else is
// @Description  unknown). A refusal before send is retried after 5, 30 and
// @Description  120 s (at most 4 calls within the idle window), then the
// @Description  next non-blind channel of the preflight or the journal takes
// @Description  that event (`degraded` `channel_failing` once per switch,
// @Description  `recovered` when that channel delivers again); unknown is
// @Description  never retried (`degraded` `delivery_unknown`); a changed
// @Description  addressee sends later events to the journal only
// @Description  (`addressee_changed`); an unusable ledger sends nothing out
// @Description  (`state_unavailable`); a journal that takes no write holds
// @Description  new sends and the cursor until it does.
// @Description
// @Description  A saved or current cursor the poll rejects (400) is dropped:
// @Description  the monitor says `degraded` `cursor_reset` once, delivers the
// @Description  rest of a page it kept, then polls without a cursor, which
// @Description  reads from the mint of the token, so events since then may come
// @Description  again. `action` names the time of the rejected cursor to check
// @Description  the issue from (the whole issue when that is no RFC 3339 moment
// @Description  with a zone), because a server of an earlier version reads from
// @Description  now instead. The pause between polls does not grow while the
// @Description  server returns full pages.
// @Description
// @Description  Stop protocol (sk-579 US-3): every controlled stop prints
// @Description  exactly one last stdout line `{event, reason, action[, status]}`
// @Description  — the only line with `reason` and `action` together (the
// @Description  preflight line also has a `reason`: why the method was
// @Description  chosen, never a stop). `event` is `closed`
// @Description  (the monitor ended: a new mint starts another, except
// @Description  `config_invalid`, whose `action` names what to fix before
// @Description  the same command runs again; the token and the cursor
// @Description  stay), `paused` (the command that stopped runs again: the
// @Description  `bootstrap` without `client`, the working command with it,
// @Description  the preflight command when it stopped before its line) or
// @Description  `duplicate` (a second runner on a
// @Description  token file that already has one). `action` is a finished
// @Description  instruction naming the root issue. Reasons and token-file
// @Description  fate: `token_expired` (401, `status` 401, file deleted, exit
// @Description  0); `visibility_lost` (only a 403 of the poll with the
// @Description  visibility-lost sign; `status` 403, deleted, 0; any other
// @Description  403 of the poll is a transient failure, not a stop); the lines
// @Description  of these two also carry `stoppedAt` (the clock of the agent's
// @Description  machine at that answer) and `missedSince` (server time: the
// @Description  cursor of the last page whose events all have an outcome; events
// @Description  from that moment on, it included, may not have been delivered;
// @Description  absent when unknown), and their `action` asks for one mint only
// @Description  when no new monitor runs yet (`visibility_lost`: once the access
// @Description  is back) and for a check of the issue from `missedSince`, or of
// @Description  the whole issue; on a tight line limit it gets shorter, refers
// @Description  to the journal record, and in the minimal form, printed whatever
// @Description  the limit, `action` and `status` are absent. In `client` mode
// @Description  that line is recorded before the files go: in the journal, else
// @Description  in the deferred tail, else on stderr with one more try of both
// @Description  under the same `lineId`; from the answer to that record the
// @Description  monitor waits for a ledger lock held by another one 10 s at most.
// @Description  A detached monitor then sends one message about these two
// @Description  reasons, whatever became of that record, by the channels of its
// @Description  events, with their order, calls per channel, addressee check
// @Description  and rate window, but without a poll; 10 minutes after the
// @Description  answer no call begins and one under way is interrupted. An
// @Description  accepted and an unknown outcome both end it. Then the journal
// @Description  gets `{event: "notice_outcome", notice: <reason>, issue, status,
// @Description  channel, channelAnswer}` (`addressee-busy`: another delivery had
// @Description  the addressee all that time), in the same places as the stop
// @Description  line when it refuses; there is none when external delivery is
// @Description  off. The files go after it. A signal meanwhile changes neither
// @Description  the reason nor the line, it ends the waits;
// @Description  `root_closed` (the poll reported `rootClosed`, after that
// @Description  page's notifications; deleted, 0; in `client` mode the flag
// @Description  is sticky and the runner reads on while the pages are full,
// @Description  at most 20 pages after the first one with `rootClosed`,
// @Description  kept in the state across restarts; `action` and the journal
// @Description  line carry the summary of the events received since the
// @Description  close: not delivered, unknown, input without a receipt, does
// @Description  not fit, and whether reading on was limited; in
// @Description  exit-on-event it ends only the cycle whose batch held the
// @Description  rest of such a page with nothing more to read, otherwise the
// @Description  cycle ends `delivered`); `token_file_missing`
// @Description  (exit 1; a missing file stays missing, an empty one is
// @Description  deleted, an unreadable one is left alone); `misconfigured`
// @Description  (exit 1; deleted when its path is known); `stopped`
// @Description  (SIGTERM/SIGINT; kept, 0); `internal_error` (kept, 1,
// @Description  traceback to stderr only); `already_running` (`duplicate`,
// @Description  file untouched, 0); `config_invalid` (`client` mode: an
// @Description  invalid override, client name or platform, a token or
// @Description  journal directory that takes no write, an old Python, no
// @Description  preflight result, a SKEIN_MONITOR_PREFLIGHT that is missing
// @Description  or not the last result, overrides other than the
// @Description  preflight's, a one-runner lock that cannot be taken for an
// @Description  OS error; `action` names what to fix; kept, 1); `delivered`
// @Description  (`client` mode, exit-on-event: the batch is out; `paused`,
// @Description  kept, 0; `action` says to run the working command of the
// @Description  named preflight again. A cycle that printed `token_expiring`
// @Description  ends so too, at once when the state holds its mark, the cursor
// @Description  and the kept rest unchanged: events of that poll come in the
// @Description  next cycle; without the mark the cycle goes on to its events.
// @Description  Its `action` says to mint and start a new monitor first and
// @Description  only then to run the working command again. When the events
// @Description  printed before the warning was due leave no room for it, the
// @Description  next cycle begins with it); `addressee_gone` (`client` mode,
// @Description  detached: the channel's check says the agent has ended;
// @Description  `closed`, deleted, 0). In `client` mode `stopped` and
// @Description  `internal_error` name the working command of the preflight
// @Description  to resume, never repeat it; a command that mints a new
// @Description  monitor keeps the parameters of this one (`subtree` and
// @Description  `eventTypes` when not the defaults, `client`, `platform`,
// @Description  `tokenDir` on Windows). The client branch of the loader that
// @Description  downloads this body reads the token only after the token
// @Description  directory and `starter.py` pass the token's privacy check
// @Description  (else `token_file_insecure`); it maps the answer of this
// @Description  route: 401 `token_expired` (it ends the monitor under its
// @Description  one-runner lock: `missedSince` is the saved cursor, kept events
// @Description  get "access lost" without the preview, the line is recorded,
// @Description  then the files go; a live runner holding the lock is left to
// @Description  end it, and the line has no `missedSince`); a 403 whatever its body (the body of an
// @Description  error answer is not read: this route never answers 403
// @Description  itself, so the 403 is an edge's), a network failure, a
// @Description  timeout or another status `server_unreachable` (`paused`;
// @Description  the token, the state, the journal and the kept rest are not
// @Description  touched and no lock is taken); a body of another SHA-256
// @Description  `runner_mismatch` (the files go under the lock). While a detached monitor waits
// @Description  to deliver it polls from the cursor of its last fixed
// @Description  outcome; it sends only when the last successful poll is at
// @Description  most two poll intervals old (a failed poll, a 403 without
// @Description  the visibility-lost sign included, does not renew that); 401
// @Description  and a 403 with the sign win over waiting events, which get "access lost" without the preview (in the
// @Description  journal, or in the deferred tail with a stop summary when the
// @Description  journal takes no write). A client-mode runner ends under its
// @Description  one-runner lock: waiting events get their outcomes, a stop
// @Description  that keeps access (`root_closed`, `stopped`,
// @Description  `internal_error`) is reported once by the same channel (a stop
// @Description  by lost access as said above, `addressee_gone` by none), the
// @Description  files sharing the token's fate (state, exclusion file,
// @Description  starter, preflight result, state lock, message files) and
// @Description  then the empty token directory are removed with a deleted
// @Description  token, and the lock is released last, after the channel
// @Description  programs left to run have ended. One runner per token file: in
// @Description  `legacy` mode the runner takes an exclusive non-blocking
// @Description  flock on the token file it opened and reads the token once
// @Description  from that descriptor; on a platform without OS file locks it
// @Description  runs unlocked and says so once on stderr. In `client` mode
// @Description  the lock is skein-monitor/locks/<key>.lock (above). The
// @Description  endpoint is gated by RequireMonitorToken purely for audit.
// @Tags         agent-monitor
// @Produce      text/x-python
// @Security     MonitorTokenAuth
// @Success      200  {string}  string  "Python runner source"
// @Failure      401  {object}  map[string]any  "unauthenticated: the monitor token is missing, malformed, sent more than once, expired, revoked or stopped; an API key is not accepted"
// @Failure      405  "method other than GET; empty body, Allow: GET"
// @Failure      500  {object}  map[string]any  "internal_error: the monitor token could not be looked up"
// @Router       /agent/v1/monitor-script [get]
func (h *AgentScriptHandler) Script(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/x-python; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	if _, err := w.Write([]byte(h.body)); err != nil {
		slog.WarnContext(r.Context(), "monitor-script: write response failed", "error", err)
	}
}

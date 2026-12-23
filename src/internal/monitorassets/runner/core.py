#!/usr/bin/env python3
# Skein agent task-monitor poll runner (sk-142.6).
#
# Pure Python 3 standard library — NO third-party dependencies — so it runs
# unchanged in any agent environment that ships python3. It is served verbatim
# (with the timing placeholders below substituted) by
# GET /agent/v1/monitor-script and is meant to be launched under Claude Code's
# `Monitor` tool, which streams its stdout into the agent's context.
#
# Contract with the Monitor (do not break):
#   - EXACTLY one JSON object per line on stdout, flushed immediately. Claude
#     Monitor reads line-by-line; a buffered stdout means the agent sees
#     nothing until the process exits, which destroys the near-real-time goal.
#   - Notification lines carry a compact projection of the poll payload.
#   - Lifecycle lines carry {"event": "..."}: monitor_started, degraded,
#     recovered and token_expiring are non-terminal; a stop prints exactly one
#     last line per the stop table (STOPS). Only a stop line carries "reason" — degraded
#     names its cause in "cause" — so a reader can tell a stop by that field.
#     Nothing is printed for an empty poll — an idle issue produces
#     NO stdout at all. Claude Code's Monitor tool already surfaces its own
#     "N monitor(s) still running" liveness indicator, so the runner does not
#     duplicate that with a heartbeat: every stdout line wakes the consuming
#     agent for a full turn, and a periodic heartbeat would burn a turn on
#     nothing every cycle for as long as the monitor runs.
#
# Auth + secret hygiene (spec §6 / R8):
#   - The skm_ token is read once from the file at SKEIN_TOKEN_FILE — never
#     from argv / process-env / shell history. The file must be no one else's
#     to read: ours, not a symlink, and either without group/other bits or
#     inside a directory of ours without them (the mint's `prepare`);
#     otherwise the runner stops with token_file_insecure. The file's fate on each
#     stop is the token-file column of the stop table: it is kept on a
#     signal or an internal error, so the same bootstrap can restart the
#     monitor while the token lives, and deleted when the token is dead.
#
# Cursor (spec §6 / §9):
#   - The FIRST poll of a new token sends NO since_ts/since_id; the server
#     reads from the moment the token was minted, a server of an earlier
#     version from the moment of the poll.
#   - Every later poll echoes back the cursor (ts, id) from the prior response.
#   - The cursor is saved next to the token (state.json, the state part) after
#     every printed page, so a restart with the same token file resumes from
#     it; the state file is deleted with the token file.
#   - The server uses a watermark+lag fence, so the overlap can re-deliver a
#     row; a bounded seen-id set dedupes across that overlap.
#
# Env:
#   SKEIN_TOKEN_FILE      path to a 0600 file holding the skm_ token (required)
#   SKEIN_PUBLIC_URL      base URL of the agent door, e.g. https://host (required)
#   SKEIN_ISSUE           issue id this monitor targets (optional; for labelling)
#   SKEIN_EXCLUDE_SESSION minting agent's MCP session, sent verbatim as the
#                         exclude_session poll query-param for server best-effort
#                         echo suppression (sk-164 FR-2). Optional; read once at
#                         start (this runner is detached and cannot learn a
#                         rotated session — the reader-side self-skip in the
#                         monitor guide is the authoritative echo layer). Empty
#                         = not sent = no server-side suppression (safe, INV-9).

import json
import os
import queue
import signal
import subprocess
import sys
import threading
import time
import traceback
import urllib.parse

# --- timings, templated by the serving handler (integer seconds) ------------
# Each placeholder token below is replaced by plain string substitution in
# agent_script.go before the body is served (e.g. the right side becomes
# int("2")). They sit inside int("...") so the RAW asset is still valid Python
# (parses, py_compile/linters pass); only execution before substitution would
# raise a clear ValueError rather than a NameError on module init. All four
# come from ONE server-side derivation (config.RunnerTimings + the stall
# threshold), which is what lets the server check INV-6 at startup.
POLL_INTERVAL_SEC = int("__SKEIN_POLL_INTERVAL_SEC__")
# Cap on every wait between two requests: the backoff after failures, the
# growth of quiet polls, and any server Retry-After.
BACKOFF_CEILING_SEC = int("__SKEIN_BACKOFF_CEILING_SEC__")
# Hard bound on ONE request (name resolution, connect, body). The request runs
# in a separate executor process; past this bound the executor is killed, so
# the I/O really stops and the next attempt can start at once.
REQUEST_LIMIT_SEC = int("__SKEIN_REQUEST_LIMIT_SEC__")
# A run of failures longer than this prints one non-terminal "degraded" line.
STALL_THRESHOLD_SEC = int("__SKEIN_STALL_THRESHOLD_SEC__")
# The sliding renewal window of the monitor token (whole seconds): the
# server renews the token on every successful poll for this long.
TOKEN_IDLE_SEC = int("__SKEIN_TOKEN_IDLE_SEC__")
# The monitor registry (registry.json of the server, base64): the agents,
# their methods and the delivery channels. It travels inside the body so the
# body's SHA-256, which the loader checks, covers it too.
REGISTRY_B64 = "__SKEIN_REGISTRY_B64__"

# --- runner-side tuning (not operator-configurable) -------------------------
# Cap on the dedupe set so a long-lived monitor cannot grow it without bound.
SEEN_IDS_CAP = 2000
# Step of the executor wait loop. The deadline is checked between steps on
# time.monotonic(); the step only bounds how late a finished answer is
# noticed.
REQUEST_WAIT_STEP_SEC = 0.05
# The most bytes of the body of a 403 answer the executor delivers: a longer
# body, in any framing, is no body.
ERROR_BODY_LIMIT = 32 * 1024

# The request executor: a tiny stdlib loop run as `python3 -c`. One JSON line
# in ({"url", "token", "timeout", "userAgent", "bodyLimit"}) → one JSON line
# out ({"status", "body"} on 2xx, {"status", "retryAfter"} on an HTTP error,
# {"status": 0, "error"} on anything else). The token travels over the pipe —
# never argv or env. Redirects are not followed: urllib would resend
# X-Skein-Api-Key to any host and scheme; a 3xx comes back as an HTTP error
# status instead.
#
# A 403 answers with two lines: the head {"status": 403, "retryAfter",
# "head": true}, flushed as soon as the status is known, then the result
# {"status": 403, "retryAfter"[, "body"]} once the body is read. The body is
# read by the framing of the answer's headers straight from the response's
# buffered socket file (HTTPResponse.fp), since http.client cannot tell an
# early end of the connection from the end of the body:
#   - exactly one Content-Length of digits and no Transfer-Encoding: exactly
#     that many bytes; fewer, or more than the limit (not read at all), is no
#     body;
#   - Transfer-Encoding exactly "chunked", no Content-Length, an HTTP/1.1
#     answer: the chunks up to the zero chunk, then the trailer up to its
#     empty line; the body is complete only after that empty line. A chunk
#     size line may carry extensions and a trailer line is a field
#     (name ":" value), both by the syntax of RFC 9112; any other line is no
#     body;
#   - neither: the bytes up to the end of the connection;
#   - any other framing (another Transfer-Encoding, several Content-Length,
#     both at once) is no body.
# The body travels as a latin-1 string, byte for byte; it is never written
# anywhere but this pipe.
EXECUTOR_SRC = r"""
import json, re, sys, urllib.error, urllib.request
class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *args):
        return None
opener = urllib.request.build_opener(NoRedirect)
DIGITS = b"0123456789"
TOKEN = rb"[!#$%&'*+.^_`|~0-9A-Za-z-]+"
QUOTED = rb'"(?:[\t !#-\[\]-~\x80-\xff]|\\[\t -~\x80-\xff])*"'
SIZE_LINE = re.compile(rb"([0-9A-Fa-f]+)(?:[ \t]*;[ \t]*" + TOKEN +
                       rb"(?:[ \t]*=[ \t]*(?:" + TOKEN + rb"|" + QUOTED + rb"))?)*")
FIELD_LINE = re.compile(TOKEN + rb":[\t \x21-\x7e\x80-\xff]*")
def write(out):
    sys.stdout.write(json.dumps(out) + "\n")
    sys.stdout.flush()
def framed_line(raw, room):
    line = raw.readline(room + 3)
    if len(line) > room + 2 or not line.endswith(b"\r\n"):
        return None
    return line[:-2]
def read_chunked(raw, limit):
    parts = []
    size = 0
    while True:
        line = framed_line(raw, limit)
        if line is None:
            return None
        size_line = SIZE_LINE.fullmatch(line)
        if size_line is None:
            return None
        n = int(size_line.group(1), 16)
        if n == 0:
            break
        if size + n > limit:
            return None
        data = raw.read(n)
        if len(data) != n or raw.read(2) != b"\r\n":
            return None
        parts.append(data)
        size += n
    room = limit
    while True:
        line = framed_line(raw, room)
        if line is None:
            return None
        if not line:
            return b"".join(parts)
        if FIELD_LINE.fullmatch(line) is None:
            return None
        room -= len(line)
def read_body(exc, limit):
    raw = getattr(getattr(exc, "fp", None), "fp", None)
    headers = exc.headers
    if raw is None or headers is None:
        return None
    lengths = headers.get_all("Content-Length") or []
    codings = headers.get_all("Transfer-Encoding") or []
    if codings:
        if lengths or len(codings) != 1 or codings[0].strip().lower() != "chunked":
            return None
        if getattr(exc.fp, "version", None) != 11:
            return None
        return read_chunked(raw, limit)
    if lengths:
        value = lengths[0].strip().encode("latin-1")
        if len(lengths) != 1 or not value or value.strip(DIGITS):
            return None
        n = int(value)
        if n > limit:
            return None
        data = raw.read(n)
        return data if len(data) == n else None
    data = raw.read(limit + 1)
    return data if len(data) <= limit else None
for line in sys.stdin:
    req = json.loads(line)
    try:
        r = urllib.request.Request(req["url"], headers={"X-Skein-Api-Key": req["token"],
                                                        "User-Agent": req["userAgent"]})
        with opener.open(r, timeout=req["timeout"]) as resp:
            out = {"status": resp.status, "body": resp.read().decode("utf-8", "replace")}
    except urllib.error.HTTPError as exc:
        out = {"status": exc.code, "retryAfter": exc.headers.get("Retry-After") if exc.headers else None}
        if exc.code == 403:
            write(dict(out, head=True))
            try:
                body = read_body(exc, req["bodyLimit"])
            except Exception:
                body = None
            if body is not None:
                out["body"] = body.decode("latin-1")
            try:
                exc.close()
            except Exception:
                pass
    except Exception as exc:
        out = {"status": 0, "error": type(exc).__name__}
    write(out)
"""


def build_url(base, cursor, exclude_session="", limit=None):
    poll_url = base.rstrip("/") + "/agent/v1/notifications/poll"
    params = {}
    # No cursor → no since_* params: the server reads from the mint of the token
    # (a server of an earlier version, from now).
    if cursor is not None:
        ts = cursor.get("ts")
        cid = cursor.get("id")
        if ts is not None and cid is not None:
            params["since_ts"] = ts
            params["since_id"] = cid
    # sk-164 FR-2: pass the agent's session for server best-effort echo
    # suppression. Sent on EVERY poll (incl. the first one) when
    # non-empty; empty → omitted so an unset SKEIN_EXCLUDE_SESSION leaves the
    # request byte-identical to the pre-rebind runner. Narrow-only server-side.
    if exclude_session:
        params["exclude_session"] = exclude_session
    # A client-mode poll names its page size: a full page means more may
    # follow (reading on after rootClosed, rootclosed.py).
    if limit is not None:
        params["limit"] = limit
    if params:
        poll_url += "?" + urllib.parse.urlencode(params)
    return poll_url


class Executor:
    """The request executor process and its bounded wait.

    At most one executor process is alive at a time. A request that does not
    answer within REQUEST_LIMIT_SEC gets its executor killed and reaped, so its
    I/O (including a hung name resolution) stops; the next request starts a
    fresh executor.
    """

    def __init__(self):
        self.proc = None
        self.pending = []
        # The answers of a reader thread (a pipe that cannot be read without
        # blocking), or None.
        self.lines = None

    def _start(self):
        self.proc = subprocess.Popen(
            [sys.executable, "-c", EXECUTOR_SRC],
            stdin=subprocess.PIPE,
            stdout=subprocess.PIPE,
            close_fds=True,
            **current_platform().child_popen_options()
        )
        self.pending = []
        self.lines = None
        if pipe_reads_without_blocking():
            os.set_blocking(self.proc.stdout.fileno(), False)
            return
        # A Windows pipe of an older Python (a monitor without client, US-1,
        # INV-7) is read by a thread; the request waits on its lines.
        self.lines = queue.Queue()
        reader = threading.Thread(target=_read_lines, args=(self.proc.stdout, self.lines))
        reader.daemon = True
        reader.start()

    def stop(self):
        """Kill and reap the executor, if any. What it has written and the
        request has not taken goes with it, so the next request cannot get
        another request's lines."""
        self.pending = []
        proc, self.proc = self.proc, None
        if proc is None:
            return
        try:
            proc.kill()
        except OSError:
            pass
        try:
            proc.wait()
        except OSError:
            pass
        for stream in (proc.stdin, proc.stdout):
            try:
                stream.close()
            except OSError:
                pass

    def request(self, url, token):
        """Run one request; returns the executor's answer dict, or a status-0
        failure dict when the executor died or the request outlived its limit.

        The deadline bounds the WHOLE request, transfer of the answer
        included. A 403 is the exception: its head, once the request has it,
        keeps the 403 whatever becomes of its body. When the deadline comes,
        the request takes once, without waiting, what the executor has
        already written: a head among it is the 403 (its result too, when
        that is there and valid); a head the executor writes later is not
        waited for, and the answer is request_limit as for any status. A 403
        whose result does not come or is not valid is the 403 without body."""
        if self.proc is None or self.proc.poll() is not None:
            self.stop()
            self._start()
        line = json.dumps({"url": url, "token": token, "timeout": REQUEST_LIMIT_SEC,
                           "userAgent": MONITOR_USER_AGENT, "bodyLimit": ERROR_BODY_LIMIT}) + "\n"
        try:
            self.proc.stdin.write(line.encode("utf-8"))
            self.proc.stdin.flush()
        except OSError:
            self.stop()
            return {"status": 0, "error": "executor_unavailable"}
        deadline = time.monotonic() + REQUEST_LIMIT_SEC
        if self.lines is not None:
            return self._answer_of_thread(deadline)
        return self._answer_of_pipe(deadline)

    def _ended(self, answer):
        """The answer of a request that stops its executor."""
        self.stop()
        return answer

    def _answer_of_pipe(self, deadline):
        # The bytes of the answer: what an earlier request left after its
        # last line first, then the pipe. Kept in one buffer (no quadratic
        # copying); a newline is searched for only in bytes not searched
        # yet. The clock is checked before every read and once more before
        # an answer other than a 403 head is accepted.
        fd = self.proc.stdout.fileno()
        data = bytearray(b"".join(self.pending))
        self.pending = []
        searched = 0
        head = None
        drained = False
        while True:
            newline = data.find(b"\n", searched)
            if newline < 0:
                searched = len(data)
            else:
                answer = _executor_answer(bytes(data[:newline]))
                del data[:newline + 1]
                searched = 0
                if head is None and _is_403_head(answer):
                    head = answer
                    continue
                if head is not None:
                    result = _403_result(answer)
                    if result is None:
                        return self._ended(_403_without_body(head))
                    self.pending = [bytes(data)] if data else []
                    return result
                if time.monotonic() >= deadline:
                    return self._ended({"status": 0, "error": "request_limit"})
                if answer is None:
                    return self._ended({"status": 0, "error": "executor_garbled"})
                self.pending = [bytes(data)] if data else []
                return answer
            if drained:
                if head is not None:
                    return self._ended(_403_without_body(head))
                return self._ended({"status": 0, "error": "request_limit"})
            if time.monotonic() >= deadline:
                # The deadline: take once what is already written.
                drained = True
                _read_available(fd, data)
                continue
            try:
                chunk = os.read(fd, 65536)
            except BlockingIOError:
                time.sleep(REQUEST_WAIT_STEP_SEC)
                continue
            if not chunk:
                # EOF: the executor died mid-request.
                if head is not None:
                    return self._ended(_403_without_body(head))
                return self._ended({"status": 0, "error": "executor_died"})
            data.extend(chunk)

    def _answer_of_thread(self, deadline):
        head = None
        while True:
            try:
                if head is not None and time.monotonic() >= deadline:
                    # The deadline after a head: only a line already queued.
                    line = self.lines.get_nowait()
                else:
                    line = self.lines.get(timeout=max(deadline - time.monotonic(), 0))
            except queue.Empty:
                if head is not None:
                    return self._ended(_403_without_body(head))
                return self._ended({"status": 0, "error": "request_limit"})
            answer = _executor_answer(line) if line is not None else None
            if head is not None:
                result = _403_result(answer)
                if result is None:
                    return self._ended(_403_without_body(head))
                return result
            if _is_403_head(answer):
                head = answer
                continue
            # A queued line may be returned after the deadline has passed.
            if time.monotonic() >= deadline:
                return self._ended({"status": 0, "error": "request_limit"})
            if line is None:
                return self._ended({"status": 0, "error": "executor_died"})
            if answer is None:
                return self._ended({"status": 0, "error": "executor_garbled"})
            return answer


def _executor_answer(line):
    """The JSON object of one line of the executor, or None."""
    try:
        answer = json.loads(line.decode("utf-8"))
    except ValueError:
        return None
    return answer if isinstance(answer, dict) else None


def _is_403_head(answer):
    """Whether an answer of the executor is the head of a 403."""
    return answer is not None and answer.get("head") is True and answer.get("status") == 403


def _403_result(answer):
    """The result line that follows a 403 head, as the request's answer; None
    when it is not the result of that 403 (another status, a body that is
    not a string, another head)."""
    if answer is None or answer.get("status") != 403 or "head" in answer:
        return None
    body = answer.get("body")
    if "body" in answer and not isinstance(body, str):
        return None
    result = {"status": 403, "retryAfter": answer.get("retryAfter")}
    if body is not None:
        result["body"] = body
    return result


def _403_without_body(head):
    """The answer of a 403 whose result did not come or is not valid."""
    return {"status": 403, "retryAfter": head.get("retryAfter")}


def _read_available(fd, data):
    """Append to data what the pipe holds now, without waiting."""
    while True:
        try:
            chunk = os.read(fd, 65536)
        except BlockingIOError:
            return
        if not chunk:
            return
        data.extend(chunk)


def pipe_reads_without_blocking():
    """Whether a pipe can be set non-blocking: POSIX, and Windows pipes from
    Python 3.12 on (the lowest Python of a Windows monitor with client,
    R-9)."""
    return os.name == "posix" or sys.version_info >= (3, 12)


def _read_lines(stream, lines):
    """Hand every complete line of the executor's stdout to the queue; None
    at its end. A last line without its newline is cut, not complete, and is
    dropped, as the pipe path drops it."""
    try:
        for line in iter(stream.readline, b""):
            if not line.endswith(b"\n"):
                break
            lines.put(line)
    except (OSError, ValueError):
        pass
    lines.put(None)


class _Pairs(list):
    """A JSON object of an error body as the list of its (name, value) pairs,
    in order, repeats kept: the top level of a body is told from an array
    by this type."""


def _reject_constant(name):
    raise ValueError("not JSON: %s" % name)


def _is_visibility_lost_body(body):
    """Whether the body of a 403 is the visibility-lost sign: the whole body,
    at most ERROR_BODY_LIMIT bytes, strict UTF-8, a JSON object whose top
    level has exactly one "error" member and its value the string
    "visibility_lost"; other members do not matter. Numbers are not
    converted and NaN, Infinity and -Infinity are not JSON. Any failure to
    decode (a too deep document included) is no sign; the body is never
    printed."""
    if not isinstance(body, str):
        return False
    try:
        raw = body.encode("latin-1")
        if len(raw) > ERROR_BODY_LIMIT:
            return False
        document = json.loads(raw.decode("utf-8"), object_pairs_hook=_Pairs,
                              parse_constant=_reject_constant, parse_int=str, parse_float=str)
    except Exception:
        return False
    if not isinstance(document, _Pairs):
        return False
    errors = [value for name, value in document if name == "error"]
    return len(errors) == 1 and isinstance(errors[0], str) and errors[0] == "visibility_lost"


def poll_access_stop(status, body):
    """The decision on a poll answer that is not a success: "token_expired"
    for a 401 whatever its body (the body is not classified), "visibility_lost"
    for a 403 with the visibility-lost sign, None for any other answer (a
    transient failure, a 403 without the sign included)."""
    if status == 401:
        return "token_expired"
    if status == 403 and _is_visibility_lost_body(body):
        return "visibility_lost"
    return None


def poll_once(executor, base, token, cursor, exclude_session="", limit=None):
    """Issue one poll. exclude_session is the mint's session id or the
    Exclusion of a client-mode monitor, read again for this poll (US-13);
    limit is the page size a client-mode poll asks for.

    Returns (status, payload, retry_after, access_stop): status is the
    original HTTP status (0 for a network failure, a timeout or a request
    past its limit), for diagnostics and for the outcomes other than a lost
    access; payload is the decoded JSON value of a 2xx body, or None when it
    did not parse; retry_after is the raw Retry-After header of an HTTP
    error, or None; access_stop is the only result of the classification of
    a lost access (poll_access_stop): its reason, or None.
    """
    answer = executor.request(build_url(base, cursor, exclusion_value(exclude_session), limit), token)
    status = answer.get("status")
    if not isinstance(status, int):
        return 0, None, None, None
    if 200 <= status < 300:
        try:
            return status, json.loads(answer.get("body") or ""), None, None
        except ValueError:
            return status, None, None, None
    return status, None, answer.get("retryAfter"), poll_access_stop(status, answer.get("body"))


def retry_after_seconds(header, fallback):
    """Parse a Retry-After header (delta-seconds form); fallback otherwise."""
    if header:
        try:
            secs = int(str(header).strip())
            if secs >= 0:
                return secs
        except ValueError:
            pass
    return fallback


def failure_backoff(backoff):
    """Next backoff after a transient failure: doubled, capped at the ceiling."""
    return min(max(backoff, float(POLL_INTERVAL_SEC)) * 2, float(BACKOFF_CEILING_SEC))


class StdoutSink(object):
    """Where the lines of a legacy monitor go: stdout, one JSON line each,
    beginning with its monitor_started line."""

    def __init__(self, issue, secrets=(), exclude_session=""):
        self.issue = issue
        self.exclusion = as_exclusion(exclude_session)
        # The secrets of the monitor: no line on stdout carries one (INV-6).
        self.secrets = [s for s in secrets if s]

    def started(self):
        emit({"event": "monitor_started", "issue": self.issue,
              "pollIntervalSec": POLL_INTERVAL_SEC})

    def lifecycle(self, line):
        emit(_redact(line, self.secrets))

    def expiring(self, issue, ends_at, cursor):
        """The warning about the end of the token; True: the line is out."""
        emit(ExpiringMessage(issue, ends_at, cursor, secrets=self.secrets).line())
        return True

    def notification(self, n):
        if not self.exclusion.own(n):
            write_stdout([notification_line(_redact(n, self.secrets))])


# Stands for "the state still keeps a rest of a page": the next persist
# writes the cursor whatever it is.
_REST_KEPT = object()


def work(executor, base, token, issue, exclude_session, token_file, sink=None, root=None, watch=None):
    """The polling loop. Never returns: it ends by raising Stop. sink takes
    the lines (stdout by default); a sink with page(cursor, notifications)
    takes each page whole. A sink that raises JournalUnavailable for a
    notification or a page leaves the page undone: the cursor stays and the
    same page is polled again. root is the RootClosed of a client-mode
    monitor, which reads on after rootClosed (rootclosed.py); without it the
    first page with rootClosed ends the monitor. watch is the ExpiryWatch of
    the run; a sink with expiring() takes the warning about the end of the
    token, before the notifications of the page."""
    if sink is None:
        sink = StdoutSink(issue, monitor_secrets(token, os.environ, load_registry()), exclude_session)
    if watch is None:
        clock = getattr(sink, "clock", None)
        watch = ExpiryWatch(token_file) if clock is None else ExpiryWatch(
            token_file, clock.now, getattr(clock, "monotonic", None))
    if root is not None and root.active:
        # The close of the root is known from the state.
        watch.closed = True
    if hasattr(sink, "watch"):
        # A sink that waits and polls between its sends (deliver.py) sends
        # the warning itself, before whatever it would send next.
        sink.watch = watch
    if hasattr(sink, "started"):
        sink.started()

    # A restart with the same token file resumes from the saved cursor; a
    # new token (no state) starts without one, from its mint.
    cursor = load_cursor(token_file)
    # The cursor the state file holds: a failed save is retried on every
    # later page until the file matches the cursor in memory again.
    saved = [cursor]
    # The cursor of the last save that went through, for the stderr line.
    last_saved = [cursor]
    state_failed = [False]
    # The rest of a page an exit-on-event cycle of an earlier result kept
    # (a new preflight may choose another method): it is taken first, from
    # the state, not from a new poll of the same page (US-12).
    rest = load_remainder(token_file, cursor)

    def persist(value):
        # The cursor is saved only after its page was printed. A state that
        # cannot be written costs the resume after a restart, not the run:
        # say so once and go on.
        if value != saved[0]:
            store(value, save_cursor, value)

    def store(value, save, *args):
        try:
            save(token_file, *args)
            saved[0] = last_saved[0] = value
            state_failed[0] = False
            watch.saved()
        except (OSError, PlatformRefusal) as exc:
            if not state_failed[0]:
                log_stderr(cursor_unsaved_text(issue, last_saved[0], exc))
            state_failed[0] = True

    seen = set()
    seen_order = []
    backoff = float(POLL_INTERVAL_SEC)
    # A run of consecutive failures (sk-579 US-1). There is NO failure
    # counter: while the token lives the runner keeps polling. The run
    # only decides the single "degraded" line (once it outlasts the stall
    # threshold) and the single "recovered" line on the first success
    # after it.
    series_started = None
    series_degraded = False

    while True:
        if hasattr(sink, "maybe_tails"):
            # A journal-only monitor appends the user's deferred tails
            # periodically too (a detached one does it with its pages).
            sink.maybe_tails()
        asked = watch.monotonic()
        status, payload, retry_after, lost = poll_once(executor, base, token, cursor, exclude_session,
                                                       POLL_PAGE_LIMIT if root is not None else None)
        # The time of the stop runs from this answer; the boundary is the
        # last closed page.
        loss = None if lost is None else AccessLoss(lost, status, cursor, getattr(sink, "clock", None))

        if status == 200 and poll_page_ok(payload):
            watch.note(payload, asked)
            if root is not None and rest is None:
                root.received(cursor, payload.get("notifications") or [], payload.get("rootClosed") is True)
            if hasattr(sink, "note_poll_ok"):
                sink.note_poll_ok()
            if series_degraded:
                sink.lifecycle({"event": "recovered", "issue": issue,
                                "failedForSec": int(time.monotonic() - series_started)})
            series_started = None
            series_degraded = False
            watch.settle()
            if hasattr(sink, "expiring") and watch.due(root is not None and root.active):
                if sink.expiring(issue, watch.ends_at, cursor):
                    watch.delivered()
                else:
                    watch.refused()
            if rest is not None:
                # This poll only kept the access boundary.
                notifs = list(rest[0])
            else:
                notifs = payload.get("notifications") or []
            new_count = 0
            try:
                if hasattr(sink, "page"):
                    # A detached sink carries the whole page to outcomes
                    # (deliver.py); its state, not the seen set, says what
                    # is done when the page comes again.
                    sink.page(cursor, notifs)
                    new_count = len(notifs)
                    notifs = []
                for n in notifs:
                    nid = n.get("id") if isinstance(n, dict) else None
                    if nid is not None and nid in seen:
                        continue
                    sink.notification(n)
                    new_count += 1
                    if nid is not None:
                        seen.add(nid)
                        seen_order.append(nid)
                        if len(seen_order) > SEEN_IDS_CAP:
                            old = seen_order.pop(0)
                            seen.discard(old)
            except JournalUnavailable as exc:
                # The page is not done: the same cursor is polled again; the
                # events already written are skipped by the seen set.
                log_stderr("monitor runner: the journal cannot be written (%s); the page is "
                           "polled again" % exc.reason)
                time.sleep(jitter(float(POLL_INTERVAL_SEC)))
                continue
            if rest is not None:
                nxt = rest[1]
                root_closed = rest[2]
            else:
                nxt = payload.get("cursor")
                nxt = nxt if isinstance(nxt, dict) else cursor
                root_closed = payload.get("rootClosed") is True
            if root is not None:
                # Every event of the page has its outcome: count them, then
                # stop or read on (rootclosed.py).
                if hasattr(sink, "page"):
                    root.tally(load_page_outcomes(token_file, cursor)[0].values())
                if root.page_done(cursor, nxt):
                    if hasattr(sink, "journal"):
                        note_read_limited(sink.journal, root)
                    raise Stop("root_closed", delete_token=True, detail=root.summary())
            elif root_closed:
                # The root issue is closed and everything owed is delivered
                # (the server decides, INV-12): stop only after printing
                # this page.
                raise Stop("root_closed", delete_token=True)
            # Advance the watermark cursor to whatever the server returned.
            cursor = nxt
            if rest is not None:
                # The kept rest is done: the state drops it even when the
                # cursor does not move (a rest kept after a cursor reset).
                rest = None
                saved[0] = _REST_KEPT
            persist(cursor)
            if new_count > 0 or len(payload.get("notifications") or []) >= POLL_PAGE_LIMIT:
                # Active dialog, or a full page of events already seen (more
                # may follow it) → the base cadence.
                backoff = float(POLL_INTERVAL_SEC)
            else:
                # Quiet but healthy → grow the sleep toward the ceiling.
                backoff = min(backoff + POLL_INTERVAL_SEC, float(BACKOFF_CEILING_SEC))
            # At most one page per poll interval: a tail waiting after a
            # restart comes no faster than ordinary polling.
            sleep_or_hand_over(max(jitter(backoff), float(POLL_INTERVAL_SEC)), sink)
            continue

        if lost is not None:
            # The token died (renewal window passed, 12h cap, revoked: 401)
            # or the owner lost visibility of the monitored project (a 403
            # with the sign); any other 403 is a transient failure below.
            if rest is not None and hasattr(sink, "journal"):
                # The kept rest of a page loses its delivery with the access:
                # "access lost" without the preview (US-12).
                close_stored(sink.journal, (load_preflight(token_file) or {}).get("method"),
                             [(n, OUTCOME_ACCESS_LOST) for n in rest[0]], lost, getattr(sink, "env", None), loss)
            if hasattr(sink, "end_open_page"):
                # A page the journal left undone gets its outcomes by the lost
                # access before the stop.
                sink.end_open_page(lost, loss)
            raise Stop(lost, status=status, delete_token=True, loss=loss)

        if status == 400 and cursor is not None:
            # The server rejected the cursor we sent. Repeating it cannot
            # help: poll without one, which reads from the mint of the token,
            # and say so once. Not part of a failure run — the next poll is
            # fresh.
            rejected_cursor = cursor
            cursor = None
            if rest is not None:
                # Received events keep their delivery; the cursor of their
                # page does not move the reading from the mint forward.
                rest = (rest[0], None, rest[2])
                store(None, save_remainder, None, rest[0], None, rest[2])
            else:
                persist(None)
            line = {"event": "degraded", "cause": "cursor_reset", "issue": issue,
                    "action": cursor_reset_action(issue, rejected_cursor)}
            if hasattr(sink, "cursor_reset"):
                sink.cursor_reset(line, rejected_cursor)
            else:
                sink.lifecycle(line)
            sleep_or_hand_over(jitter(float(POLL_INTERVAL_SEC)), sink)
            continue

        # Every other outcome is a transient failure (network, timeout, a
        # request past its limit, 5xx, 429, a malformed 200, any other
        # 4xx): back off within the ceiling and poll again with the SAME
        # cursor.
        now = time.monotonic()
        if series_started is None:
            series_started = now
        if not series_degraded and now - series_started > STALL_THRESHOLD_SEC:
            series_degraded = True
            sink.lifecycle({"event": "degraded", "cause": "poll_failing", "issue": issue,
                            "failingForSec": int(now - series_started), "lastStatus": status,
                            "action": "Polls for issue %s have been failing for a while; the monitor "
                                      "keeps retrying on its own, so do not restart it. If this does not "
                                      "clear, check that the Skein server is reachable." % issue})
        if status == 429:
            wait = retry_after_seconds(retry_after, BACKOFF_CEILING_SEC)
            wait = min(max(float(wait), float(POLL_INTERVAL_SEC)), float(BACKOFF_CEILING_SEC))
            log_stderr("poll rate-limited (429); waiting up to %.1fs" % wait)
            sleep_or_hand_over(jitter(wait), sink)
            continue
        backoff = failure_backoff(backoff)
        if status == 200:
            log_stderr("malformed poll response; backing off %.1fs" % backoff)
        else:
            log_stderr("transient poll failure status=%s; backing off %.1fs" % (status, backoff))
        sleep_or_hand_over(jitter(backoff), sink)


def run():
    """Run the monitor; returns the process exit code. Prints exactly one stop
    line (the last stdout line) on every controlled stop. In client mode this
    is the working start (run_client of the detach part), and in the detached
    child it starts, the child's run (run_detached_child)."""
    global _stopping
    if LOADER_MODE == "client":
        return run_detached_child() if DETACHED_CHILD else run_client()
    issue = os.environ.get("SKEIN_ISSUE", "")
    token_file = os.environ.get("SKEIN_TOKEN_FILE", "")
    executor = Executor()
    outcome = None
    lock_fd = None
    try:
        base = os.environ.get("SKEIN_PUBLIC_URL", "")
        # sk-164 FR-2: read once at start (detached runner — env is static for
        # the process lifetime). Empty = no echo suppression.
        exclude_session = os.environ.get("SKEIN_EXCLUDE_SESSION", "")
        if not token_file or not base:
            raise Stop("misconfigured", delete_token=bool(token_file))
        # lock_fd holds the one-runner lock for as long as the runner works;
        # it is released only when run() ends (or the process dies).
        lock_fd, token = open_token(token_file)
        work(executor, base, token, issue, exclude_session, token_file)
    except Stop as stop:
        outcome = stop
    except StopSignal:
        outcome = Stop("stopped")
    except Exception:
        _stopping = True
        log_stderr("monitor runner: unexpected error\n" + traceback.format_exc())
        outcome = Stop("internal_error")
    finally:
        executor.stop()
        if lock_fd is not None:
            try:
                os.close(lock_fd)
            except OSError:
                pass
    return finish(outcome, issue, token_file)


def run_preflight():
    """Run the preflight; returns the process exit code. Prints the preflight
    line, or exactly one stop line."""
    global _stopping
    issue = os.environ.get("SKEIN_ISSUE", "")
    token_file = os.environ.get("SKEIN_TOKEN_FILE", "")
    try:
        if not token_file or not os.environ.get("SKEIN_PUBLIC_URL", ""):
            raise Stop("misconfigured", delete_token=bool(token_file))
        registry = load_registry()
        settings = read_settings(os.environ, registry)
        emit(preflight(token_file, agent_env(os.environ, registry), registry, settings))
        return 0
    except ConfigInvalid as exc:
        outcome = Stop("config_invalid", detail="%s (%s)" % (exc.variable, exc.detail))
    except Stop as stop:
        outcome = stop
    except StopSignal:
        outcome = Stop("stopped")
    except Exception:
        _stopping = True
        log_stderr("monitor runner: unexpected error in preflight\n" + traceback.format_exc())
        outcome = Stop("internal_error")
    return finish(outcome, issue, token_file)


def main():
    # SIGTERM / SIGINT are the normal ways the Monitor (or a person) stops the
    # runner. Both raise StopSignal in the main thread — never sys.exit in the
    # handler — so run() turns them into the single "stopped" line and keeps
    # the token file for a restart of the same bootstrap. The handlers are
    # installed INSIDE the try: a signal that lands outside run()'s own
    # handling (right after installation, during stdout set-up, at the very
    # start of one of run()'s except blocks) still ends in exactly one
    # "stopped" line. The handler raises at most once, so one catch suffices.
    try:
        signal.signal(signal.SIGTERM, _on_signal)
        signal.signal(signal.SIGINT, _on_signal)
        # Line-buffer stdout where supported (Python 3.7+); the explicit flush
        # in emit() covers older interpreters and pipes regardless. This is
        # the CRITICAL bit — without it the Monitor sees nothing until exit.
        reconfigure = getattr(sys.stdout, "reconfigure", None)
        if callable(reconfigure):
            try:
                reconfigure(line_buffering=True)
            except ValueError:
                pass
        code = start()
    except StopSignal:
        code = finish(Stop("stopped"), os.environ.get("SKEIN_ISSUE", ""),
                      os.environ.get("SKEIN_TOKEN_FILE", ""))
    sys.exit(code)


if __name__ == "__main__":
    main()

"""Shared helpers of the monitor runner tests.

Builds the runner body the way the server does (agent_script.go): the parts
listed in internal/monitorassets/runner/parts.txt joined in order, every __SKEIN_*__ placeholder
substituted, the registry being the server's registry.json in base64. Also
holds the fake poll and loader servers the test files share.

Standard library of Python 3.6 only — no f-strings, no ThreadingHTTPServer
(3.7), nothing newer — so the Python 3.6 test kind can import it too.
"""

import base64
import datetime
import json
import os
import socket
import socketserver
import struct
import subprocess
import threading
import time
import types
import unittest
from http.server import BaseHTTPRequestHandler, HTTPServer
from urllib.parse import parse_qs, urlparse

HERE = os.path.dirname(os.path.abspath(__file__))
# The directory of the runner parts and of their manifest.
RUNNER_DIR = os.path.join(HERE, "..", "..", "..", "monitorassets", "runner")
PARTS_MANIFEST = os.path.join(RUNNER_DIR, "parts.txt")
# The module name a mutation tool derives from the path of the core part
# (src/internal/monitorassets/runner/core.py). The in-process runner is
# loaded under this name so the tool attributes the runner's functions to
# the file it mutated.
RUNNER_MODULE = "internal.monitorassets.runner.core"
# The module of each part as mutmut names it from its path: this prefix and
# the part's file name without .py.
PART_MODULE_PREFIX = "internal.monitorassets.runner."
# An earlier version of the ledger part (load_released_runner).
RELEASED_LEDGER = os.path.join(HERE, "released_ledger.py")
# The registry the server embeds into the body.
REGISTRY_JSON = os.path.join(HERE, "..", "..", "..", "monitorregistry", "registry.json")
# Shared interpreter hooks for runner subprocesses (virtual clock, pinned
# random, blocked resolver) — see its header.
SITE_DIR = os.path.join(HERE, "..", "..", "testdata", "runner_site")
# The loader asset (one part of the served loader).
LOADER_SRC = os.path.join(HERE, "..", "..", "..", "mcp", "tools", "assets", "monitor_loader.py")
# The starter asset (monitor_loader.go#monitorStarter substitutes the mode).
STARTER_SRC = os.path.join(os.path.dirname(LOADER_SRC), "monitor_starter.py")
STARTER_CLIENT_PLACEHOLDER = "__SKEIN_STARTER_CLIENT__"
# The manifest of the loader GET /agent/v1/monitor-loader serves
# (monitor_loader.go#servedLoaderSource); paths relative to its directory.
LOADER_PARTS_MANIFEST = os.path.join(os.path.dirname(LOADER_SRC), "loader_parts.txt")
# The manifest of the client branch of the loader, joined before those parts.
LOADER_CLIENT_MANIFEST = os.path.join(HERE, "..", "..", "..", "monitorassets", "loader_client", "parts.txt")

# The token renewal window the server templates by default (6 h).
DEFAULT_TOKEN_IDLE_SEC = 6 * 3600

ROOT = "zz-77"
EMPTY = {"notifications": [], "cursor": {"ts": "2026-01-01T00:00:00Z", "id": 0}}

# The body of the 403 by which Skein says that the owner lost visibility of
# the monitored project (the visibility-lost sign). A 403 from anything
# between the runner and Skein carries another body and does not stop.
SKEIN_403_BODY = '{"error":"visibility_lost"}'


def skein_403(retry_after=None):
    """The request executor's answer to a poll Skein refused with its 403:
    the status with the visibility-lost body."""
    return {"status": 403, "retryAfter": retry_after, "body": SKEIN_403_BODY}

# Whether the tests run under mutmut. `mutmut run` (3.10.0) puts the variable
# MUTANT_UNDER_TEST into its own environment before it collects any test
# (`_run` calls `set_mutant_under_test("mutant_generation")` first, and
# `set_mutant_under_test` of mutation/trampoline.py writes the name to
# os.environ) and keeps it set in every later phase: the stats, the clean
# run (an empty name), the forced failure and each mutant. Read once, at
# import: a test may clear os.environ while it runs.
UNDER_MUTMUT = "MUTANT_UNDER_TEST" in os.environ


def subprocess_runner(test):
    """Skip a test method or class when the tests run under mutmut.

    For the tests that run the runner body, the loader, the starter, prepare
    or the working command in a child interpreter: under mutmut the child
    runs the mutated copy of the parts, mutmut credits no mutant killed
    there to the test, and its stats run fails on such tests. Without
    mutmut the test runs as usual."""
    return unittest.skipIf(UNDER_MUTMUT, "runs the runner in a child interpreter, which mutmut does not measure")(test)


def source_size(test):
    """Skip a test method or class when the tests run under mutmut.

    For the tests that measure the size of the text of the parts (the body,
    the served loader): mutmut's copy of a part holds every mutant of its
    functions, so the size measured there is not the size the server
    serves. Without mutmut the test runs as usual."""
    return unittest.skipIf(UNDER_MUTMUT, "measures the text of the parts, which mutmut's copy inflates")(test)


def _join_manifest(manifest):
    """The parts a manifest lists (paths relative to its directory), each
    ending with a newline, joined in order."""
    base = os.path.dirname(manifest)
    chunks = []
    with open(manifest, "r") as fh:
        for line in fh:
            name = line.strip()
            if name and not name.startswith("#"):
                with open(os.path.join(base, name), "r") as part:
                    text = part.read()
                if text and not text.endswith("\n"):
                    text += "\n"
                chunks.append(text)
    if not chunks:
        raise AssertionError("the manifest %s lists no part" % manifest)
    return "".join(chunks)


def served_loader():
    """The loader the route serves: the source of the client branch
    (LOADER_CLIENT_MANIFEST) as the string _skein_loader_client_src, then
    the parts of loader_parts.txt, joined in order the way
    monitor_loader.go assembles them. The starter runs these
    bytes; a test that runs the loader runs them too."""
    client = json.dumps(_join_manifest(LOADER_CLIENT_MANIFEST), ensure_ascii=False)
    return "_skein_loader_client_src = " + client + "\n" + _join_manifest(LOADER_PARTS_MANIFEST)


def starter(client):
    """The starter the server serves: of a call with `client` (written by
    prepare as starter.py) or without it (the text of the bootstrap), without
    the trailing newline, as monitor_loader.go#mustStarter builds it."""
    with open(STARTER_SRC, "r") as fh:
        text = fh.read()
    if text.count(STARTER_CLIENT_PLACEHOLDER) != 1:
        raise AssertionError("the starter must carry the mode placeholder exactly once")
    return text.replace(STARTER_CLIENT_PLACEHOLDER, "1" if client else "0", 1).rstrip("\n")


def part_names():
    """The part file names of the manifest, in order."""
    names = []
    with open(PARTS_MANIFEST, "r") as fh:
        for line in fh:
            name = line.strip()
            if name and not name.startswith("#"):
                names.append(name)
    if not names:
        raise AssertionError("the parts manifest lists no part")
    return names


def registry_b64(path=REGISTRY_JSON):
    with open(path, "rb") as fh:
        return base64.b64encode(fh.read()).decode("ascii")


def render_runner(**substitutions):
    """The served body: substitute every placeholder the way agent_script.go
    does (render_parts). registry is the base64 registry document; the
    server's registry.json by default."""
    return "".join(text for _, text in render_parts(**substitutions))


def render_parts(poll_sec=1, ceiling_sec=10, limit_sec=15, stall_sec=180,
                 idle_sec=DEFAULT_TOKEN_IDLE_SEC, registry=None, in_place_of=None):
    """[(part file name, its text with every placeholder substituted)] in
    manifest order; joined, they are the served body. in_place_of: {part
    file name: path of the file to take instead}."""
    registry = registry if registry is not None else registry_b64()
    out = []
    for name in part_names():
        with open((in_place_of or {}).get(name) or os.path.join(RUNNER_DIR, name), "r") as fh:
            text = fh.read()
        if text and not text.endswith("\n"):
            text += "\n"
        out.append((name, _substitute(text, poll_sec, ceiling_sec, limit_sec, stall_sec, idle_sec, registry)))
    if any("__SKEIN_" in text for _, text in out):
        raise AssertionError("placeholder left unsubstituted in rendered runner")
    return out


def _substitute(body, poll_sec, ceiling_sec, limit_sec, stall_sec, idle_sec, registry):
    body = body.replace("__SKEIN_POLL_INTERVAL_SEC__", str(poll_sec))
    body = body.replace("__SKEIN_BACKOFF_CEILING_SEC__", str(ceiling_sec))
    body = body.replace("__SKEIN_REQUEST_LIMIT_SEC__", str(limit_sec))
    body = body.replace("__SKEIN_STALL_THRESHOLD_SEC__", str(stall_sec))
    body = body.replace("__SKEIN_TOKEN_IDLE_SEC__", str(idle_sec))
    body = body.replace("__SKEIN_REGISTRY_B64__", registry)
    return body


def load_runner(namespace=None, **substitutions):
    """Execute the rendered body in a fresh module named RUNNER_MODULE (so
    `__name__ != "__main__"` and main() does not run) and return it.
    namespace: names put into it before the body runs (the loader's mode
    marker).

    The parts run in manifest order in the one namespace the served body
    has, each compiled under its own file and run with `__name__` set to the
    module of its file (PART_MODULE_PREFIX + its name), so every function
    and class carries the module of the part it is written in: a mutation
    tool that keys a function by its `__module__` (mutmut) finds the part it
    mutated. `__name__` is RUNNER_MODULE again at the end. The runner reads
    no `__name__` of its own but the `__main__` guard of its core part."""
    mod = types.ModuleType(RUNNER_MODULE)
    g = mod.__dict__
    g.update(namespace or {})
    for name, text in render_parts(**substitutions):
        g["__name__"] = PART_MODULE_PREFIX + os.path.splitext(name)[0]
        exec(compile(text, os.path.join(RUNNER_DIR, name), "exec"), g)
    g["__name__"] = RUNNER_MODULE
    return mod


def load_released_runner(**substitutions):
    """load_runner with the ledger of an earlier release (RELEASED_LEDGER):
    only its Ledger is that of the release, the other parts are today's."""
    return load_runner(in_place_of={"ledger.py": RELEASED_LEDGER}, **substitutions)


class BlockingWait(BaseException):
    """The runner waits without a limit for a lock the test holds
    (ForeignLock): the test fails here instead of hanging."""


class ForeignLock(object):
    """A lock file another process of the user holds from take() to
    release(). platform is the platform layer of the runner under test: while
    the lock is held, its blocking wait for this very file calls on_blocking,
    which raises BlockingWait unless the test names another."""

    def __init__(self, test, platform, path, on_blocking=None):
        self.platform = platform
        self.path = path
        self.on_blocking = on_blocking or self._refuse
        self.fd = None
        self._real = platform.lock_fd
        test.addCleanup(self.release)

    @staticmethod
    def _refuse():
        raise BlockingWait("a blocking wait for a lock held by another process")

    def take(self):
        import fcntl
        if self.fd is not None:
            return
        self.fd = os.open(self.path, os.O_RDWR | os.O_CREAT, 0o600)
        fcntl.flock(self.fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        self.platform.lock_fd = staticmethod(self._lock_fd)

    def _lock_fd(self, fd, blocking=True):
        if blocking and self.fd is not None and os.path.sameopenfile(fd, self.fd):
            self.on_blocking()
        return self._real(fd, blocking)

    def release(self):
        fd, self.fd = self.fd, None
        if fd is not None:
            self.platform.lock_fd = staticmethod(self._real)
            os.close(fd)


class ThreadingHTTPServer(socketserver.ThreadingMixIn, HTTPServer):
    """http.server.ThreadingHTTPServer of Python 3.7, for Python 3.6."""

    daemon_threads = True


class _ScriptedHandler(BaseHTTPRequestHandler):
    """Answers each poll with whatever server.respond(handler, qs) decides."""

    def do_GET(self):
        parsed = urlparse(self.path)
        qs = parse_qs(parsed.query)
        self.server.requests.append(qs)
        self.server.respond(self, qs)

    def send_json(self, status, obj, headers=None):
        self.send_raw(status, json.dumps(obj).encode("utf-8"), headers)

    def send_raw(self, status, body, headers=None):
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        for k, v in (headers or {}).items():
            self.send_header(k, v)
        self.end_headers()
        try:
            self.wfile.write(body)
        except (BrokenPipeError, ConnectionResetError):
            pass

    def reset_connection(self):
        """Abort the TCP connection (RST) without any HTTP response."""
        self.request.setsockopt(socket.SOL_SOCKET, socket.SO_LINGER, struct.pack("ii", 1, 0))
        self.close_connection = True
        self.request.close()

    def log_message(self, *args):
        pass


class ScriptedServer(ThreadingHTTPServer):
    daemon_threads = True

    def __init__(self, respond):
        super().__init__(("127.0.0.1", 0), _ScriptedHandler)
        self.respond = respond
        self.requests = []
        self.thread = threading.Thread(target=self.serve_forever, daemon=True)
        self.thread.start()

    def url(self):
        return "http://127.0.0.1:%d" % self.server_address[1]

    def handle_error(self, request, client_address):
        pass  # aborted connections are the point of some scenarios

    def stop(self):
        self.shutdown()
        self.server_close()


class _LoaderHandler(BaseHTTPRequestHandler):
    def do_GET(self):
        parsed = urlparse(self.path)
        srv = self.server
        if parsed.path == "/agent/v1/monitor-script":
            srv.script_hits += 1
            srv.script(self)
        elif parsed.path == "/agent/v1/monitor-loader":
            srv.loader_hits += 1
            srv.loader(self)
        else:
            srv.poll(self)

    def send_body(self, status, body, declared_len=None):
        self.send_response(status)
        self.send_header("Content-Type", "text/x-python")
        self.send_header("Content-Length", str(declared_len if declared_len is not None else len(body)))
        self.end_headers()
        try:
            self.wfile.write(body)
            self.wfile.flush()
        except (BrokenPipeError, ConnectionResetError):
            pass

    def log_message(self, *args):
        pass


class LoaderServer(ThreadingHTTPServer):
    daemon_threads = True

    def __init__(self, script, poll=None, loader=None):
        super().__init__(("127.0.0.1", 0), _LoaderHandler)
        self.script = script
        self.poll = poll or (lambda h: h.send_body(200, json.dumps(EMPTY).encode()))
        # The loader route answers with the served loader unless told otherwise.
        self.loader = loader or (lambda h: h.send_body(200, served_loader().encode("utf-8")))
        self.script_hits = 0
        self.loader_hits = 0
        threading.Thread(target=self.serve_forever, daemon=True).start()

    def url(self):
        return "http://127.0.0.1:%d" % self.server_address[1]

    def handle_error(self, request, client_address):
        pass

    def stop(self):
        self.shutdown()
        self.server_close()


class PushServer(ThreadingHTTPServer):
    """A poll server that serves pushed notifications by each runner's cursor."""

    daemon_threads = True

    def __init__(self):
        super().__init__(("127.0.0.1", 0), _ScriptedHandler)
        self.requests = []
        self.lock = threading.Lock()
        self.notifications = []
        self.next_id = 100
        self.respond = self._respond
        threading.Thread(target=self.serve_forever, daemon=True).start()

    def _respond(self, h, qs):
        # A first poll may race with the test's first push after monitor_started.
        # Give that poll the fixture's history so either ordering sees the push.
        since_id = int(qs.get("since_id", ["0"])[0])
        with self.lock:
            notes = [note for note in self.notifications if note["id"] > since_id]
            cursor_id = self.next_id
        h.send_json(200, {"notifications": notes, "cursor": {"ts": "2026-01-01T00:00:00Z", "id": cursor_id}})

    def push(self):
        with self.lock:
            self.next_id += 1
            self.notifications.append({"id": self.next_id, "type": "comment.created",
                                       "entity": {"id": ROOT}, "commentId": "c-%d" % self.next_id})
            return self.next_id

    def url(self):
        return "http://127.0.0.1:%d" % self.server_address[1]

    def handle_error(self, request, client_address):
        pass

    def stop(self):
        self.shutdown()
        self.server_close()


class MonitorServer(LoaderServer):
    """The agent API of Skein for the monitors it mints: the served loader,
    the runner body, and a poll that answers by the monitor's own scope,
    event types, mint and deadline.

    The clock is the server's own: every mint and event comes one second
    after the previous one, advance() moves it further. A poll without a
    cursor reads from the mint; legacy=True answers as a server of an earlier
    version, without `token` and reading from the moment of such a poll.
    unnamed_time gives cursors whose time names no moment. visible is whether
    the owner of the monitors sees the project."""

    DEFAULT_EVENT_TYPES = ("comment.created", "issue.closed")
    LIFETIME_SEC = 12 * 3600
    RENEWAL_SEC = 6 * 3600
    UNNAMED_TIME = "not-a-time"

    def __init__(self, body, legacy=False):
        # Held by a test to make several changes one for every poll.
        self.lock = threading.RLock()
        self.body = body
        self.legacy = legacy
        self.unnamed_time = False
        self.visible = True
        self._now = datetime.datetime(2026, 1, 2, tzinfo=datetime.timezone.utc)
        self._events = []
        self._monitors = {}
        super().__init__(self._script, self._poll)

    def _stamp(self, ahead_sec=0):
        return (self._now + datetime.timedelta(seconds=ahead_sec)).strftime("%Y-%m-%dT%H:%M:%SZ")

    def advance(self, seconds):
        with self.lock:
            self._now += datetime.timedelta(seconds=seconds)

    def mint(self, issue, subtree=False, event_types=None):
        """The token of a new monitor of issue."""
        with self.lock:
            self.advance(1)
            token = "skm_%043d" % (len(self._monitors) + 1)
            self._monitors[token] = {
                "issue": issue, "subtree": subtree, "types": tuple(event_types or self.DEFAULT_EVENT_TYPES),
                "minted": self._stamp(), "deadline": self._stamp(self.LIFETIME_SEC), "revoked": False,
                "failure": None, "reject": None, "since": None, "position": None, "answers": []}
            return token

    def emit(self, issue, kind="comment.created", at=None, preview="hello"):
        """An event of issue; at: the time it carries instead of the next
        second. Returns it as the poll gives it, with its time in "ts"."""
        with self.lock:
            if at is None:
                self.advance(1)
            nid = len(self._events) + 1
            event = {"id": nid, "ts": at or self._stamp(), "type": kind, "entity": {"type": "issue", "id": issue},
                     "actor": {"username": "bob"}, "actorSessionId": "s-%d" % nid}
            if kind == "comment.created":
                event.update({"commentId": "c%d" % nid, "bodyPreview": preview, "truncated": False})
            self._events.append(event)
            return event

    def withdraw(self, events):
        """These events are in no monitor's scope any more."""
        with self.lock:
            gone = set(e["id"] for e in events)
            for event in self._events:
                if event["id"] in gone:
                    event["entity"] = {"type": "issue", "id": "out-of-scope"}

    def revoke(self, *tokens):
        with self.lock:
            for token in tokens:
                self._monitors[token]["revoked"] = True

    def fail(self, token, status):
        """Answer the polls of token with this status until it is revoked."""
        with self.lock:
            self._monitors[token]["failure"] = status

    def reject_cursor(self, token, then=lambda: None):
        """Answer the next poll of token that carries a cursor with 400;
        then() runs before any other poll is answered."""
        with self.lock:
            self._monitors[token]["reject"] = then

    def answers(self, token):
        """The statuses of the polls of token, in order."""
        with self.lock:
            return list(self._monitors[token]["answers"])

    def minted(self, token):
        return self._monitors[token]["minted"]

    def since(self, token):
        """(time, id) of the cursor the last poll of token carried, or
        None."""
        with self.lock:
            return self._monitors[token]["since"]

    def position(self, token):
        """(time, id) the last successful poll of token ended at."""
        with self.lock:
            return self._monitors[token]["position"]

    def _monitor(self, h):
        """The monitor of a request, or None when its token is dead."""
        monitor = self._monitors.get(h.headers.get("X-Skein-Api-Key"))
        if monitor is None or monitor["revoked"] or self._stamp() >= monitor["deadline"]:
            return None
        return monitor

    def _script(self, h):
        with self.lock:
            alive, body = self._monitor(h) is not None, self.body
        h.send_body(200 if alive else 401, body if alive else b"{}")

    def _poll(self, h):
        qs = parse_qs(urlparse(h.path).query)
        with self.lock:
            monitor = self._monitors.get(h.headers.get("X-Skein-Api-Key"))
            status, body = self._answer(self._monitor(h), qs)
            if monitor is not None:
                monitor["answers"].append(status)
        h.send_body(status, body.encode("utf-8"))

    def _answer(self, monitor, qs):
        if monitor is None:
            return 401, "{}"
        if monitor["failure"] is not None:
            return monitor["failure"], "{}"
        if not self.visible:
            return 403, SKEIN_403_BODY
        monitor["since"] = self._cursor(monitor, qs)
        if monitor["since"] is not None and monitor["reject"] is not None:
            then, monitor["reject"] = monitor["reject"], None
            then()
            return 400, "{}"
        start = monitor["since"]
        if not self.legacy:
            start = max(start or ("", 0), (monitor["minted"], 0))
        elif start is None:
            start = (self._stamp(), len(self._events))
        found = sorted((e for e in self._events if (e["ts"], e["id"]) > start and self._in_scope(monitor, e)),
                       key=lambda e: (e["ts"], e["id"]))
        page = found[:int(qs.get("limit", ["50"])[0])]
        end = (page[-1]["ts"], page[-1]["id"]) if page else start
        monitor["position"] = end
        answer = {"notifications": [dict((k, v) for k, v in e.items() if k != "ts") for e in page],
                  "cursor": {"ts": self.UNNAMED_TIME if self.unnamed_time else end[0], "id": end[1]},
                  "rootClosed": False}
        if not self.legacy:
            answer["token"] = {"absoluteDeadline": monitor["deadline"], "serverTime": self._stamp(),
                               "expiresAt": min(monitor["deadline"], self._stamp(self.RENEWAL_SEC))}
        return 200, json.dumps(answer)

    def _cursor(self, monitor, qs):
        if "since_ts" not in qs or "since_id" not in qs:
            return None
        ts, nid = qs["since_ts"][0], int(qs["since_id"][0])
        if ts == self.UNNAMED_TIME:
            ts = self._events[nid - 1]["ts"] if nid else monitor["minted"]
        return ts, nid

    @staticmethod
    def _in_scope(monitor, event):
        issue = event["entity"]["id"]
        return event["type"] in monitor["types"] and (
            issue == monitor["issue"] or (monitor["subtree"] and issue.startswith(monitor["issue"] + ".")))


class StreamedRun(object):
    """A child process (a loader, a starter) whose stdout is read line by
    line while it runs, so a test sees a stop line before the process ends
    and before anything it holds is released; stderr is read to its end
    beside it. Every stdout line must be one JSON document: a line that is
    not is a failure of the run, not a line to skip."""

    # How long kill waits for the child and for both readers.
    KILL_GUARD_SEC = 30

    def __init__(self, argv, env):
        self.proc = subprocess.Popen(argv, stdout=subprocess.PIPE, stderr=subprocess.PIPE, env=env,
                                     universal_newlines=True)
        self._cond = threading.Condition()
        self._out = []
        self._err = []
        self._errors = []
        self._eof = False
        self._pumps = [threading.Thread(target=self._pump_out), threading.Thread(target=self._pump_err)]
        for pump in self._pumps:
            pump.daemon = True
            pump.start()

    def _pump_out(self):
        try:
            for raw in self.proc.stdout:
                with self._cond:
                    self._out.append(raw)
                    self._cond.notify_all()
        except Exception as exc:  # noqa: BLE001 - handed to the test
            self._errors.append(exc)
        finally:
            self.proc.stdout.close()
            with self._cond:
                self._eof = True
                self._cond.notify_all()

    def _pump_err(self):
        try:
            self._err.append(self.proc.stderr.read())
        except Exception as exc:  # noqa: BLE001 - handed to the test
            self._errors.append(exc)
        finally:
            self.proc.stderr.close()

    def _docs(self):
        if self._errors:
            raise AssertionError("reading the child's streams failed: %r" % self._errors)
        docs = []
        for raw in self._out:
            if raw.strip():
                try:
                    docs.append(json.loads(raw))
                except ValueError:
                    raise AssertionError("a stdout line is not JSON: %r" % raw)
        return docs

    def wait_line(self, accept, guard):
        """The first stdout line accept takes, waited for at most guard
        seconds; an AssertionError when stdout ends or the guard runs out
        first."""
        deadline = time.monotonic() + guard
        with self._cond:
            while True:
                for doc in self._docs():
                    if accept(doc):
                        return doc
                if self._eof:
                    raise AssertionError("stdout ended without the awaited line: %r" % self._out)
                left = deadline - time.monotonic()
                if left <= 0:
                    raise AssertionError("no awaited line within %s s: %r" % (guard, self._out))
                self._cond.wait(left)

    def finish(self, guard):
        """Wait for the end of both streams and of the process, at most
        guard seconds (then the child is killed and the run fails); returns
        (exit code, stdout documents, stderr)."""
        deadline = time.monotonic() + guard
        try:
            for pump in self._pumps:
                pump.join(max(0.0, deadline - time.monotonic()))
                if pump.is_alive():
                    raise AssertionError("the child's streams did not end within %s s" % guard)
            rc = self.proc.wait(max(0.0, deadline - time.monotonic()))
        except subprocess.TimeoutExpired:
            raise AssertionError("the child did not exit within %s s" % guard)
        finally:
            self.kill()
        with self._cond:
            return rc, self._docs(), "".join(self._err)

    def kill(self):
        """End the child if it still runs and wait for it and for both
        readers (which close their pipes) within KILL_GUARD_SEC."""
        deadline = time.monotonic() + self.KILL_GUARD_SEC
        if self.proc.poll() is None:
            self.proc.kill()
        try:
            self.proc.wait(self.KILL_GUARD_SEC)
        except subprocess.TimeoutExpired:
            raise AssertionError("the child did not end within %s s of its kill" % self.KILL_GUARD_SEC)
        for pump in self._pumps:
            pump.join(max(0.0, deadline - time.monotonic()))
            if pump.is_alive():
                raise AssertionError("a reader of the child did not end within %s s" % self.KILL_GUARD_SEC)

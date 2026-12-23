#!/usr/bin/env python3
"""Stdlib smoke test for monitor_runner.py (sk-142.6).

Pure standard library — unittest + http.server (a fake poll endpoint) +
subprocess. NO pytest, NO third-party deps (the test image has neither).

Run directly:

    python3 internal/handler/assets/monitor_runner_test.py

or, from the assets dir:

    cd internal/handler/assets && python3 monitor_runner_test.py

It substitutes the cadence placeholder (poll=1s) into a temp copy of the
runner exactly as the Go handler does, then drives it against a controllable
fake server and asserts the stdout/lifecycle contract.
"""

import atexit
import calendar
import contextlib
import hashlib
import io
import json
import os
import queue
import shutil
import signal
import socket
import stat
import struct
import subprocess
import sys
import tempfile
import threading
import time
import types
import unittest
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from unittest import mock
from urllib.parse import urlparse, parse_qs

from harness import (EMPTY, ROOT, SITE_DIR, SKEIN_403_BODY, LoaderServer, PushServer,
                     ScriptedServer, StreamedRun, load_runner, render_runner, served_loader,
                     subprocess_runner)

_TMPDIRS = []


def make_tmpdir(prefix):
    """A temporary directory removed when the test process exits."""
    path = tempfile.mkdtemp(prefix=prefix)
    _TMPDIRS.append(path)
    return path


@atexit.register
def _remove_tmpdirs():
    for path in _TMPDIRS:
        shutil.rmtree(path, ignore_errors=True)


class _FakeHandler(BaseHTTPRequestHandler):
    def do_GET(self):
        parsed = urlparse(self.path)
        qs = parse_qs(parsed.query)
        self.server.requests.append((parsed.path, qs))
        mode = self.server.mode
        if mode == "notify":
            # Simulate a poll that still returns the excluded session.
            payload = {
                "notifications": [
                    {"id": 1, "type": "comment.created", "commentId": "c-1", "actorSessionId": "mcp-session-self"},
                    {"id": 2, "type": "comment.created", "commentId": "c-2", "actorSessionId": "mcp-session-peer"},
                ],
                "cursor": {"ts": "2026-01-01T00:00:00Z", "id": 1},
            }
            self._json(200, payload)
        elif mode == "empty":
            self._json(200, {"notifications": [], "cursor": {"ts": "2026-01-01T00:00:00Z", "id": 0}})
        elif mode == "401":
            self._json(401, {"error": "unauthorized"})
        elif mode == "403":
            # sk-164 INV-8: fail-closed visibility loss — a TERMINAL 403, distinct
            # from 401 token death. The runner must exit 0 with a closed line whose
            # status is 403 (so the agent can tell visibility-loss from revocation).
            self._json(403, {"error": "visibility_lost"})
        elif mode == "redirect":
            self.send_response(302)
            self.send_header("Location", self.server.redirect_to + self.path)
            self.send_header("Content-Length", "0")
            self.end_headers()
        elif mode == "dup":
            # Always return the SAME notification id: the runner's seen-set
            # must dedupe it so it is emitted exactly once across many polls.
            self._json(200, {
                "notifications": [{"id": 7, "type": "comment.created", "commentId": "c-7"}],
                "cursor": {"ts": "2026-01-01T00:00:00Z", "id": 7},
            })
        else:
            self._json(200, {"notifications": [], "cursor": {}})

    def _json(self, status, obj, extra_headers=None):
        self._raw(status, json.dumps(obj).encode("utf-8"),
                  content_type="application/json", extra_headers=extra_headers)

    def _raw(self, status, body, content_type="application/json", extra_headers=None):
        self.send_response(status)
        self.send_header("Content-Type", content_type)
        self.send_header("Content-Length", str(len(body)))
        for k, v in (extra_headers or {}).items():
            self.send_header(k, v)
        self.end_headers()
        try:
            self.wfile.write(body)
        except (BrokenPipeError, ConnectionResetError):
            pass

    def log_message(self, *args):
        pass  # keep the test output clean


class RunnerHarness:
    """Starts a fake poll server + the runner subprocess, streaming stdout lines."""

    def __init__(self, mode, poll_sec=1, exclude_session=None, redirect_to=""):
        self.server = ThreadingHTTPServer(("127.0.0.1", 0), _FakeHandler)
        self.server.mode = mode
        self.server.redirect_to = redirect_to
        self.server.requests = []
        self.port = self.server.server_address[1]
        self.httpd_thread = threading.Thread(target=self.server.serve_forever, daemon=True)
        self.httpd_thread.start()

        self.tmpdir = make_tmpdir(prefix="skein-runner-test-")
        self.runner_path = os.path.join(self.tmpdir, "runner.py")
        with open(self.runner_path, "w") as fh:
            fh.write(render_runner(poll_sec=poll_sec))
        self.token_path = os.path.join(self.tmpdir, "tok")
        with open(self.token_path, "w") as fh:
            fh.write("skm_" + "a" * 43)
        os.chmod(self.token_path, 0o600)

        env = dict(os.environ)
        env["SKEIN_PUBLIC_URL"] = "http://127.0.0.1:%d" % self.port
        env["SKEIN_TOKEN_FILE"] = self.token_path
        env["SKEIN_ISSUE"] = "sk-1"
        # sk-164 FR-2: the rebind session, sent as exclude_session on every poll.
        # A None value leaves the env var UNSET (the pre-rebind runner contract).
        if exclude_session is not None:
            env["SKEIN_EXCLUDE_SESSION"] = exclude_session
        else:
            env.pop("SKEIN_EXCLUDE_SESSION", None)
        self.proc = subprocess.Popen(
            [sys.executable, self.runner_path],
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
            bufsize=1,
            env=env,
        )
        self.lines = queue.Queue()
        self._reader = threading.Thread(target=self._pump, daemon=True)
        self._reader.start()
        # stderr is collected on its own thread so a backoff/malformed test can
        # assert a diagnostic was logged without blocking on the live pipe.
        self.errlines = []
        self._errreader = threading.Thread(target=self._pump_err, daemon=True)
        self._errreader.start()

    def _pump(self):
        try:
            for line in self.proc.stdout:
                self.lines.put(line.rstrip("\n"))
        finally:
            self.lines.put(None)

    def _pump_err(self):
        try:
            for line in self.proc.stderr:
                self.errlines.append(line.rstrip("\n"))
        except (ValueError, OSError):
            pass

    def stderr_text(self):
        return "\n".join(self.errlines)

    def next_line(self, timeout):
        return self.lines.get(timeout=timeout)

    def read_event(self, event, timeout):
        """Block until a JSON line with {"event": event} appears, or time out."""
        deadline = time.monotonic() + timeout
        while True:
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                raise AssertionError("timed out waiting for event %r" % event)
            line = self.lines.get(timeout=remaining)
            if line is None:
                raise AssertionError("runner stdout closed before event %r" % event)
            try:
                obj = json.loads(line)
            except ValueError:
                continue
            if obj.get("event") == event:
                return obj

    def try_read_event(self, event, timeout):
        """Like read_event but returns None on timeout instead of raising.

        Used to assert an event does NOT appear within a window (dedupe).
        """
        try:
            return self.read_event(event, timeout)
        except (AssertionError, queue.Empty):
            return None

    def close(self):
        if self.proc.poll() is None:
            self.proc.terminate()
            try:
                self.proc.wait(timeout=5)
            except subprocess.TimeoutExpired:
                self.proc.kill()
                self.proc.wait(timeout=5)
        for stream in (self.proc.stdout, self.proc.stderr):
            try:
                if stream is not None:
                    stream.close()
            except OSError:
                pass
        self.server.shutdown()
        self.server.server_close()


@subprocess_runner
class MonitorRunnerTest(unittest.TestCase):
    def test_emits_lines_immediately_unbuffered(self):
        """monitor_started must reach the parent before the process exits."""
        h = RunnerHarness("empty")
        try:
            obj = h.read_event("monitor_started", timeout=8)
            self.assertEqual(obj.get("issue"), "sk-1")
            # The process must still be alive: the line came from a flush, not
            # from the pipe draining on exit.
            self.assertIsNone(h.proc.poll(), "runner exited instead of streaming live")
        finally:
            h.close()

    def test_first_poll_has_no_cursor(self):
        """First poll sends NO since_ts/since_id: the server reads from the
        mint of the token, one of an earlier version from that poll."""
        h = RunnerHarness("empty")
        try:
            h.read_event("monitor_started", timeout=8)
            # Wait until at least one poll request landed.
            deadline = time.monotonic() + 8
            while not h.server.requests and time.monotonic() < deadline:
                time.sleep(0.05)
            self.assertTrue(h.server.requests, "no poll request reached the fake server")
            _, first_qs = h.server.requests[0]
            self.assertNotIn("since_ts", first_qs)
            self.assertNotIn("since_id", first_qs)
        finally:
            h.close()

    def test_legacy_stdout_filters_an_echo_even_when_the_poll_returns_it(self):
        h = RunnerHarness("notify", exclude_session="mcp-session-self")
        try:
            obj = h.read_event("notification", timeout=8)
            self.assertEqual(obj["notification"]["commentId"], "c-2")
            self.assertNotIn("actorSessionId", obj["notification"])
            self.assertIsNone(h.try_read_event("notification", timeout=4))
        finally:
            h.close()

    def test_exclude_session_sent_on_every_poll(self):
        """sk-164 FR-2: a set SKEIN_EXCLUDE_SESSION rides on EVERY poll request.

        The bootstrap bakes the session; the runner must attach it as the
        exclude_session query-param on every poll (including the first
        one), or the server-side echo suppression never engages.
        """
        h = RunnerHarness("empty", exclude_session="mcp-session-self")
        try:
            h.read_event("monitor_started", timeout=8)
            deadline = time.monotonic() + 8
            while len(h.server.requests) < 2 and time.monotonic() < deadline:
                time.sleep(0.05)
            self.assertGreaterEqual(len(h.server.requests), 2, "need >=2 polls to prove 'every poll'")
            for path, qs in h.server.requests:
                self.assertIn("exclude_session", qs,
                              "exclude_session must be on every poll (missing on %s %s)" % (path, qs))
                self.assertEqual(qs["exclude_session"], ["mcp-session-self"])
        finally:
            h.close()

    def test_exclude_session_absent_when_unset(self):
        """No SKEIN_EXCLUDE_SESSION → the poll carries no exclude_session param.

        A legacy / no-rebind runner must produce a byte-identical request to the
        pre-sk-164 runner (the param is purely additive).
        """
        h = RunnerHarness("empty")  # exclude_session unset
        try:
            h.read_event("monitor_started", timeout=8)
            deadline = time.monotonic() + 8
            while not h.server.requests and time.monotonic() < deadline:
                time.sleep(0.05)
            self.assertTrue(h.server.requests, "no poll request reached the fake server")
            for _, qs in h.server.requests:
                self.assertNotIn("exclude_session", qs,
                                 "exclude_session must be omitted when SKEIN_EXCLUDE_SESSION is unset")
        finally:
            h.close()

    def test_duplicate_id_emitted_once(self):
        """The same notification id on successive polls is emitted exactly once."""
        h = RunnerHarness("dup")
        try:
            first = h.read_event("notification", timeout=8)
            self.assertEqual(first["notification"]["commentId"], "c-7")
            # The server keeps returning id=7 on every poll; the seen-set must
            # suppress all repeats. No second notification within the window.
            dup = h.try_read_event("notification", timeout=4)
            # The runner must still be ALIVE — otherwise a crashed/exited runner
            # (stdout closed) would make try_read_event return None and be
            # mistaken for "no duplicate".
            self.assertIsNone(h.proc.poll(), "runner exited during dedupe window — None above is not a real no-dup")
            self.assertIsNone(dup, "duplicate notification id was emitted more than once")
            # And the server really was polled repeatedly (proves dedupe, not
            # just a single poll).
            self.assertGreaterEqual(len(h.server.requests), 2,
                                    "runner only polled once — dedupe not exercised")
        finally:
            h.close()



# ---------------------------------------------------------------------------
# In-process harness (sk-579 matrix rows 37–41).
#
# The rendered runner is loaded as a module and run() is called directly. Its
# `time` and `random` names are replaced in the module namespace: sleeps are
# virtual (recorded, never waited) and jitter is pinned. A sleep shorter than
# 0.1 s is the executor wait step: it advances the virtual clock by its own
# length after a tiny real pause, so a real request in flight can finish while
# a hung one reaches its limit in milliseconds of real time. The run is
# stopped by StopRun (a BaseException, so no handler in run() swallows it).
# Requests go through the runner's real executor process to a local server.
# ---------------------------------------------------------------------------

_real_sleep = time.sleep


class StopRun(BaseException):
    pass


class RequestFixtureNotReady(BaseException):
    """A fixture failure that the runner's request error handling cannot catch."""


class FakeTime:
    def __init__(self, budget=None, on_sleep=None, on_budget=None):
        self.now = 1000.0
        self.start = self.now
        self.sleeps = []
        self.budget = budget
        self.on_sleep = on_sleep
        self.on_budget = on_budget

    def elapsed(self):
        return self.now - self.start

    def monotonic(self):
        return self.now

    def time(self):
        return self.now

    def sleep(self, seconds):
        seconds = float(seconds)
        if seconds < 0.1:
            _real_sleep(0.002)
            self.now += seconds
        else:
            self.sleeps.append(seconds)
            self.now += seconds
            if self.on_sleep is not None:
                self.on_sleep(self)
        if self.budget is not None and self.elapsed() >= self.budget:
            if self.on_budget is not None:
                self.on_budget(self)
            raise StopRun()


class RequestLimitTime(FakeTime):
    """Let each real executor reach the fixture before advancing its deadline."""

    def __init__(self, entered, real_time_from=None, **kwargs):
        super().__init__(**kwargs)
        self.entered = entered
        self.next_entry = entered() + 1
        self.real_time_from = real_time_from

    def sleep(self, seconds):
        if seconds < 0.1:
            deadline = time.monotonic() + 10
            while self.entered() < self.next_entry:
                if time.monotonic() >= deadline:
                    raise RequestFixtureNotReady("executor %d did not reach the request fixture" % self.next_entry)
                _real_sleep(0.01)
            if self.real_time_from is not None and self.next_entry >= self.real_time_from:
                _real_sleep(seconds)
        else:
            self.next_entry = self.entered() + 1
        super().sleep(seconds)


class FakeRandom:
    def __init__(self, value):
        self.value = value

    def random(self):
        return self.value


# The transient failure classes of US-1, as server behaviours.
FAILURE_CLASSES = {
    "connection_reset": lambda h: h.reset_connection(),
    "http_500": lambda h: h.send_json(500, {"error": "boom"}),
    "http_429_retry_after": lambda h: h.send_json(429, {"error": "slow"}, {"Retry-After": "900"}),
    "http_429_no_header": lambda h: h.send_json(429, {"error": "slow"}),
    "malformed_json": lambda h: h.send_raw(200, b"this-is-not-json{{{"),
    "non_object_200": lambda h: h.send_json(200, [1, 2, 3]),
    "http_404": lambda h: h.send_json(404, {"error": "nope"}),
    "http_409": lambda h: h.send_json(409, {"error": "conflict"}),
}


@contextlib.contextmanager
def runner_env(base_url, extra=None):
    """Point run() at base_url with a fresh 0600 token file; restore env after."""
    tmpdir = make_tmpdir(prefix="skein-runner-inproc-")
    token_path = os.path.join(tmpdir, "tok")
    with open(token_path, "w") as fh:
        fh.write("skm_" + "b" * 43)
    os.chmod(token_path, 0o600)
    values = {"SKEIN_PUBLIC_URL": base_url, "SKEIN_TOKEN_FILE": token_path,
              "SKEIN_ISSUE": "zz-77", "SKEIN_EXCLUDE_SESSION": None}
    values.update(extra or {})
    saved = {k: os.environ.get(k) for k in values}
    try:
        for k, v in values.items():
            if v is None:
                os.environ.pop(k, None)
            else:
                os.environ[k] = v
        yield token_path
    finally:
        for k, v in saved.items():
            if v is None:
                os.environ.pop(k, None)
            else:
                os.environ[k] = v


def run_in_process(mod, fake_time, rnd=1.0, streams=None):
    """Run mod.run() under fake time/random; returns (rc, stdout JSON lines).
    rc is None when the run was stopped by the test (it never returned).
    streams, when a dict, gets the stdout and stderr buffers ("out", "err")
    before the run starts, so a hook can read them while it runs and the
    test after it."""
    mod.time = fake_time
    mod.random = FakeRandom(rnd)
    out = io.StringIO()
    err = io.StringIO()
    if streams is not None:
        streams.update(out=out, err=err)
    rc = None
    with contextlib.redirect_stdout(out), contextlib.redirect_stderr(err):
        try:
            rc = mod.run()
        except StopRun:
            rc = None
    lines = [json.loads(line) for line in out.getvalue().splitlines() if line.strip()]
    return rc, lines


def events(lines, name):
    return [l for l in lines if l.get("event") == name]


STOP_EVENTS = ("closed", "error", "paused", "duplicate")


class TransientFailureTest(unittest.TestCase):
    """Row 37 (INV-2, SC-001, R2): no count and no duration of transient
    failures ends the runner while the token lives; recovery resumes from the
    last accepted cursor."""

    def test_series_of_each_class_never_stops_and_resumes_cursor(self):
        twelve_hours = 12 * 3600
        for name, fail in FAILURE_CLASSES.items():
            with self.subTest(failure=name):
                state = {"phase": "first", "failures": 0}

                def respond(h, qs, state=state, fail=fail):
                    if state["phase"] == "first":
                        state["phase"] = "fail"
                        h.send_json(200, {"notifications": [],
                                          "cursor": {"ts": "2026-01-01T00:00:01Z", "id": 5}})
                    elif state["phase"] == "fail":
                        state["failures"] += 1
                        fail(h)
                    else:
                        state["phase"] = "done"
                        h.send_json(200, {"notifications": [{"id": 99, "type": "comment.created", "commentId": "c-99"}],
                                          "cursor": {"ts": "2026-01-01T00:00:02Z", "id": 99}})

                def on_sleep(ft, state=state):
                    if state["phase"] == "fail" and state["failures"] >= 50 and ft.elapsed() > twelve_hours:
                        state["phase"] = "recover"
                    elif state["phase"] == "done":
                        raise StopRun()

                srv = ScriptedServer(respond)
                try:
                    mod = load_runner(poll_sec=1, ceiling_sec=1000, limit_sec=15, stall_sec=60)
                    with runner_env(srv.url()) as token_path:
                        ft = FakeTime(on_sleep=on_sleep)
                        rc, lines = run_in_process(mod, ft)
                    self.assertIsNone(rc, "run() returned during a transient failure series")
                    self.assertEqual(state["phase"], "done", "runner never reached the recovery poll")
                    self.assertGreaterEqual(state["failures"], 50)
                    self.assertGreater(ft.elapsed(), twelve_hours)
                    self.assertFalse([l for l in lines if l.get("event") in STOP_EVENTS],
                                     "a stop line was printed during the failure series: %r" % lines)
                    # Every poll after the first (failures and recovery) re-sent the
                    # last ACCEPTED cursor — a transient failure never resets it.
                    for qs in srv.requests[1:]:
                        self.assertEqual(qs.get("since_ts"), ["2026-01-01T00:00:01Z"])
                        self.assertEqual(qs.get("since_id"), ["5"])
                    notifs = events(lines, "notification")
                    self.assertEqual([n["notification"]["commentId"] for n in notifs], ["c-99"])
                finally:
                    srv.stop()

    def test_401_after_a_degraded_series_stops_once(self):
        state = {"phase": "fail"}

        def respond(h, qs):
            if state["phase"] == "fail":
                h.send_json(500, {"error": "boom"})
            else:
                h.send_json(401, {"error": "unauthenticated"})

        def on_sleep(ft):
            if ft.elapsed() > 120:
                state["phase"] = "dead"

        srv = ScriptedServer(respond)
        try:
            mod = load_runner(poll_sec=1, ceiling_sec=10, limit_sec=15, stall_sec=60)
            with runner_env(srv.url()) as token_path:
                rc, lines = run_in_process(mod, FakeTime(budget=3600, on_sleep=on_sleep))
            self.assertEqual(len(events(lines, "degraded")), 1, lines)
            stops = [l for l in lines if l.get("event") in STOP_EVENTS]
            self.assertEqual(len(stops), 1, "want exactly one stop line, got %r" % lines)
            self.assertIs(stops[0], lines[-1], "the stop line must be the last line")
            self.assertEqual(stops[0].get("reason"), "token_expired")
            self.assertEqual(stops[0].get("status"), 401)
            self.assertEqual(rc, 0)
            self.assertFalse(os.path.exists(token_path), "token file kept after 401")
        finally:
            srv.stop()


# The token of the request tests, and the body by which a 403 is Skein's.
REQUEST_TOKEN = "skm_" + "t" * 43
SIGN = b'{"error":"visibility_lost"}'
# The body limit of a 403 answer (D-5): 32 KiB.
BODY_LIMIT = 32 * 1024

# How long a wait of the stream seam (LiveRunner.wait_until) may take before
# it fails the test: far above every threshold the subprocess scenarios set.
SEAM_GUARD_SEC = 60


class RawServer:
    """A TCP server that reads the head of one request per connection, keeps
    it, and answers with the bytes respond(server, conn) sends; the
    connection closes when respond returns. respond may hold the connection
    open until release is set."""

    def __init__(self, respond):
        self.respond = respond
        self.heads = []
        self.release = threading.Event()
        self.sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
        self.sock.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        self.sock.bind(("127.0.0.1", 0))
        self.sock.listen(8)
        self.stopping = False
        self.accepter = threading.Thread(target=self._accept, daemon=True)
        self.accepter.start()

    def _accept(self):
        while True:
            try:
                conn, _ = self.sock.accept()
            except OSError:
                return
            if self.stopping:
                conn.close()
                return
            threading.Thread(target=self._serve, args=(conn,), daemon=True).start()

    def _serve(self, conn):
        with conn:
            head = b""
            try:
                while b"\r\n\r\n" not in head:
                    chunk = conn.recv(65536)
                    if not chunk:
                        return
                    head += chunk
                self.heads.append(head)
                self.respond(self, conn)
            except OSError:
                pass

    def url(self):
        return "http://127.0.0.1:%d/agent/v1/notifications/poll" % self.sock.getsockname()[1]

    def stop(self):
        """Release held answers, wake the accepting thread with a connection
        of its own, wait for it to end, then close the listening socket."""
        self.release.set()
        self.stopping = True
        with socket.create_connection(self.sock.getsockname(), timeout=10):
            pass
        self.accepter.join(10)
        self.sock.close()
        if self.accepter.is_alive():
            raise AssertionError("the accepting thread of RawServer did not stop")


def answer_403(headers, body=b"", version=b"HTTP/1.1"):
    """respond for RawServer: a 403 with these header lines and body bytes."""
    def respond(server, conn):
        conn.sendall(version + b" 403 Forbidden\r\n" + b"".join(h + b"\r\n" for h in headers) + b"\r\n" + body)
    return respond


def chunked(*chunks):
    """The chunked form of these chunks, without the zero chunk."""
    return b"".join(b"%x\r\n" % len(c) + c + b"\r\n" for c in chunks)


class _RecordingStream:
    """A stream that keeps what is written to it."""

    def __init__(self, stream, writes):
        self.stream = stream
        self.writes = writes

    def write(self, data):
        self.writes.append(data)
        return self.stream.write(data)

    def __getattr__(self, name):
        return getattr(self.stream, name)


class RecordingSubprocess:
    """The subprocess module of the runner, recording every process it starts
    (argv, env), what is written to its stdin, and, with capture_stderr, its
    stderr."""

    def __init__(self, capture_stderr=False):
        self.capture_stderr = capture_stderr
        self.launches = []
        self.stdin_writes = []
        self.procs = []

    def __getattr__(self, name):
        return getattr(subprocess, name)

    def Popen(self, args, **kwargs):
        if self.capture_stderr:
            kwargs["stderr"] = subprocess.PIPE
        proc = subprocess.Popen(args, **kwargs)
        self.launches.append((list(args), kwargs.get("env")))
        proc.stdin = _RecordingStream(proc.stdin, self.stdin_writes)
        self.procs.append(proc)
        return proc

    def stderr(self):
        """What the stopped processes wrote to stderr."""
        out = b""
        for proc in self.procs:
            if proc.stderr is not None:
                out += proc.stderr.read()
                proc.stderr.close()
        return out


class PollRequestTest(unittest.TestCase):
    def setUp(self):
        self.runner = load_runner(poll_sec=2, ceiling_sec=11)

    def _exchange(self, respond, limit_sec=15):
        """One request of a real executor to a RawServer answering with
        respond; returns the executor's answer and its stderr."""
        srv = RawServer(respond)
        runner = load_runner(limit_sec=limit_sec)
        spawn = RecordingSubprocess(capture_stderr=True)
        runner.subprocess = spawn
        executor = runner.Executor()
        try:
            answer = executor.request(srv.url(), REQUEST_TOKEN)
        finally:
            executor.stop()
            srv.stop()
        return answer, spawn.stderr()

    def _assert_403_body(self, cases, version=b"HTTP/1.1"):
        """cases: (name, header lines, sent bytes, the body expected or None)."""
        for name, headers, sent, body in cases:
            with self.subTest(case=name):
                answer, stderr = self._exchange(answer_403(headers, sent, version))
                expected = {"status": 403, "retryAfter": None}
                if body is not None:
                    expected["body"] = body.decode("latin-1")
                self.assertEqual(answer, expected)
                self.assertNotIn(b"visibility_lost", stderr)

    def test_the_poll_request_carries_the_monitor_user_agent_and_the_key(self):
        heads = []

        def respond(h, qs):
            heads.append(h.headers)
            h.send_json(200, EMPTY)

        srv = ScriptedServer(respond)
        executor = self.runner.Executor()
        try:
            result = self.runner.poll_once(executor, srv.url(), REQUEST_TOKEN, None)
        finally:
            executor.stop()
            srv.stop()
        self.assertEqual(result[0], 200)
        self.assertEqual(len(heads), 1)
        self.assertEqual(heads[0].get_all("User-Agent"), ["skein-monitor/1"])
        self.assertEqual(heads[0].get_all("X-Skein-Api-Key"), [REQUEST_TOKEN])

    def test_the_token_reaches_the_executor_only_over_its_stdin(self):
        heads = []

        def respond(h, qs):
            heads.append(h.headers)
            h.send_json(200, EMPTY)

        srv = ScriptedServer(respond)
        spawn = RecordingSubprocess()
        self.runner.subprocess = spawn
        executor = self.runner.Executor()
        try:
            result = self.runner.poll_once(executor, srv.url(), REQUEST_TOKEN, None)
        finally:
            executor.stop()
            srv.stop()
        self.assertEqual(result[0], 200)
        self.assertEqual(len(spawn.launches), 1)
        argv, env = spawn.launches[0]
        for arg in argv:
            self.assertNotIn(REQUEST_TOKEN, arg)
        for key, value in (env if env is not None else os.environ).items():
            self.assertNotIn(REQUEST_TOKEN, key)
            self.assertNotIn(REQUEST_TOKEN, value)
        self.assertIn(REQUEST_TOKEN.encode("ascii"), b"".join(spawn.stdin_writes))
        self.assertEqual([h.get("X-Skein-Api-Key") for h in heads], [REQUEST_TOKEN])

    def test_a_403_body_by_content_length_is_delivered_only_whole(self):
        whole = SIGN + b" \xff\xfe\x00"
        self._assert_403_body([
            ("whole, byte for byte", [b"Content-Length: %d" % len(whole)], whole, whole),
            ("exactly the limit", [b"Content-Length: %d" % BODY_LIMIT], b"a" * BODY_LIMIT, b"a" * BODY_LIMIT),
            ("the connection ends after the sign", [b"Content-Length: 100"], SIGN, None),
        ])

    def test_a_content_length_over_the_limit_is_answered_without_reading_the_body(self):
        def respond(server, conn):
            conn.sendall(b"HTTP/1.1 403 Forbidden\r\nContent-Length: %d\r\n\r\n" % (BODY_LIMIT + 1))
            server.release.wait(60)
            conn.sendall(SIGN + b" " * (BODY_LIMIT + 1 - len(SIGN)))

        srv = RawServer(respond)
        runner = load_runner(limit_sec=60)
        executor = runner.Executor()
        answers = []
        worker = threading.Thread(target=lambda: answers.append(executor.request(srv.url(), REQUEST_TOKEN)))
        try:
            worker.start()
            worker.join(20)
            held = worker.is_alive()
            srv.release.set()
            worker.join(60)
        finally:
            executor.stop()
            srv.stop()
        self.assertFalse(held, "the executor waited for the held body of an oversized Content-Length")
        self.assertEqual(answers, [{"status": 403, "retryAfter": None}])

    def test_a_chunked_403_body_is_delivered_only_after_its_trailer(self):
        te = [b"Transfer-Encoding: chunked"]
        self._assert_403_body([
            ("whole, with a trailer", te, chunked(SIGN[:10], SIGN[10:]) + b"0\r\nX-Trace: 1\r\n\r\n", SIGN),
            ("exactly the limit", te, chunked(b"a" * (BODY_LIMIT - 1), b"a") + b"0\r\n\r\n", b"a" * BODY_LIMIT),
            ("one byte over the limit", te, chunked(b"a" * BODY_LIMIT, b"a") + b"0\r\n\r\n", None),
            ("the connection ends before the zero chunk", te, chunked(SIGN), None),
            ("the connection ends inside a trailer line", te, chunked(SIGN) + b"0\r\nX-Trace: 1", None),
            ("the connection ends before the empty line", te, chunked(SIGN) + b"0\r\nX-Trace: 1\r\n", None),
            ("a chunk size that is not hexadecimal", te, b"zz\r\n" + SIGN + b"\r\n0\r\n\r\n", None),
            ("no CRLF after the chunk data", te, b"%x\r\n" % len(SIGN) + SIGN + b"0\r\n\r\n", None),
            ("chunk extensions", te,
             b'%x ; name = value ;quoted="a \\" ;"\r\n' % len(SIGN) + SIGN + b"\r\n0;last\r\n\r\n", SIGN),
            ("a chunk extension without a name", te, b"%x;=value\r\n" % len(SIGN) + SIGN + b"\r\n0\r\n\r\n", None),
            ("a trailer line without a colon", te, chunked(SIGN) + b"0\r\nX-Trace 1\r\n\r\n", None),
            ("a trailer line without a field name", te, chunked(SIGN) + b"0\r\n: 1\r\n\r\n", None),
        ])

    def test_a_chunked_403_body_of_an_http_1_0_answer_is_no_body(self):
        self._assert_403_body([
            ("chunked on HTTP/1.0", [b"Transfer-Encoding: chunked"], chunked(SIGN) + b"0\r\n\r\n", None),
            ("Content-Length on HTTP/1.0", [b"Content-Length: %d" % len(SIGN)], SIGN, SIGN),
        ], version=b"HTTP/1.0")

    def test_a_403_body_up_to_the_end_of_the_connection_and_invalid_framings(self):
        sign_length = b"Content-Length: %d" % len(SIGN)
        self._assert_403_body([
            ("whole up to the end", [], SIGN, SIGN),
            ("exactly the limit up to the end", [], b"a" * BODY_LIMIT, b"a" * BODY_LIMIT),
            ("over the limit up to the end", [], b"a" * (BODY_LIMIT + 1), None),
            ("Content-Length not a number", [b"Content-Length: 2x"], SIGN, None),
            ("negative Content-Length", [b"Content-Length: -%d" % len(SIGN)], SIGN, None),
            ("conflicting Content-Length", [sign_length, b"Content-Length: %d" % (len(SIGN) + 1)], SIGN, None),
            ("Transfer-Encoding other than chunked", [b"Transfer-Encoding: gzip"], SIGN, None),
            ("chunked with a Content-Length", [b"Transfer-Encoding: chunked", sign_length],
             chunked(SIGN) + b"0\r\n\r\n", None),
        ])

    def test_live_resume_and_client_polls_send_the_expected_query(self):
        cursor = {"ts": "2026-01-01T00:00:00+00:00", "id": 0}
        cases = [
            (None, "", None, {}),
            ({"ts": cursor["ts"]}, "", None, {}),
            ({"id": 7}, "", None, {}),
            (None, "first + / session", 100, {"exclude_session": ["first + / session"], "limit": ["100"]}),
            (cursor, "", None, {"since_ts": [cursor["ts"]], "since_id": ["0"]}),
        ]
        for saved, exclusion, page_size, query in cases:
            with self.subTest(cursor=saved, exclusion=exclusion, page_size=page_size):
                requests = []

                def request(url, token):
                    requests.append((url, token))
                    return {"status": 200, "body": "{}"}

                executor = types.SimpleNamespace(request=request)
                result = self.runner.poll_once(executor, "https://example.test/inboxX///", "test-token", saved,
                                               exclusion, page_size)
                self.assertEqual(result, (200, {}, None, None))
                ((url, token),) = requests
                self.assertEqual(token, "test-token")
                parts = urlparse(url)
                self.assertEqual((parts.scheme, parts.netloc, parts.path),
                                 ("https", "example.test", "/inboxX/agent/v1/notifications/poll"))
                self.assertEqual(parse_qs(parts.query, keep_blank_values=True), query)
                if not query:
                    self.assertNotIn("?", url)

    def test_a_poll_without_an_exclusion_does_not_send_an_exclude_session_query(self):
        urls = []

        def request(url, token):
            urls.append(url)
            return {"status": 200, "body": "{}"}

        executor = types.SimpleNamespace(request=request)
        self.runner.poll_once(executor, "https://example.test", "test-token", None)
        self.assertEqual(urls, ["https://example.test/agent/v1/notifications/poll"])

    def test_poll_returns_decoded_success_only_and_preserves_error_retry_after(self):
        cases = [
            ({}, (0, None, None, None)),
            ({"status": "200", "body": "{}"}, (0, None, None, None)),
            ({"status": 200, "body": '[{"id": 7}]', "retryAfter": "9"}, (200, [{"id": 7}], None, None)),
            ({"status": 204, "body": ""}, (204, None, None, None)),
            ({"status": 299, "body": "not JSON"}, (299, None, None, None)),
            ({"status": 199, "body": "{}"}, (199, None, None, None)),
            ({"status": 300, "body": "{}"}, (300, None, None, None)),
            ({"status": 429, "body": "{}", "retryAfter": " 8 "}, (429, None, " 8 ", None)),
        ]
        for answer, expected in cases:
            with self.subTest(answer=answer):
                executor = types.SimpleNamespace(request=lambda url, token: answer)
                self.assertEqual(self.runner.poll_once(executor, "https://example.test", "test-token", None), expected)

    def test_the_poll_decides_a_lost_access_by_the_whole_403_body_only(self):
        # Every body below that is not the sign still carries it somewhere,
        # so a decoder that looks for it anywhere but in the one top-level
        # "error" member of a whole, valid document says it wrongly.
        sign_last = b'{"x":1,"error":"visibility_lost"}'
        nested = 16000
        deep = b'{"error":"visibility_lost","x":' + b"[" * nested + b"]" * nested + b"}"
        long_int = b'{"error":"visibility_lost","n":' + b"9" * 4301 + b"}"
        self.assertLessEqual(len(deep), BODY_LIMIT)
        not_the_sign = [
            ("no body", None),
            ("an empty body", b""),
            ("over the limit, beginning with the sign", SIGN + b" " * (BODY_LIMIT + 1 - len(SIGN))),
            ("HTML", b"<html><body>" + SIGN + b"</body></html>"),
            ("not UTF-8", b'{"error":"visibility_lost","x":"\xff"}'),
            ("a JSON string", json.dumps(SIGN.decode("ascii")).encode("ascii")),
            ("an array holding the sign", b"[" + SIGN + b"]"),
            ("an array of pairs", b'[["error","visibility_lost"]]'),
            ("error not a string", b'{"error":["visibility_lost"]}'),
            ("error an object holding the sign", b'{"error":' + SIGN + b"}"),
            ("another error", b'{"error":"rejected","detail":"visibility_lost"}'),
            ("error in another case", b'{"error":"Visibility_lost"}'),
            ("the sign only in a nested member", b'{"detail":' + SIGN + b"}"),
            ("a repeated error, the sign first", b'{"error":"visibility_lost","error":"rejected"}'),
            ("a repeated error, the sign last", b'{"error":"rejected","error":"visibility_lost"}'),
            ("the sign twice", b'{"error":"visibility_lost","error":"visibility_lost"}'),
            ("NaN beside the sign", b'{"error":"visibility_lost","x":NaN}'),
            ("Infinity beside the sign", b'{"error":"visibility_lost","x":Infinity}'),
            ("-Infinity beside the sign", b'{"error":"visibility_lost","x":-Infinity}'),
            ("deep nesting beside the sign", deep),
        ]
        cases = [(name, 403, body, None) for name, body in not_the_sign] + [
            ("the sign", 403, SIGN, "visibility_lost"),
            ("the sign with another member", 403, b'{"error":"visibility_lost","detail":"x"}', "visibility_lost"),
            ("the sign after another member", 403, sign_last, "visibility_lost"),
            ("the sign with a long integer", 403, long_int, "visibility_lost"),
            ("401 without a body", 401, None, "token_expired"),
            ("401 with an empty body", 401, b"", "token_expired"),
            ("401 with the sign", 401, SIGN, "token_expired"),
            ("401 with HTML", 401, b"<html>denied</html>", "token_expired"),
            ("500 with the sign", 500, SIGN, None),
            ("502 with HTML", 502, b"<html>bad gateway</html>", None),
        ]
        for name, status, body, decision in cases:
            with self.subTest(case=name):
                answer = {"status": status, "retryAfter": "7"}
                if body is not None:
                    answer["body"] = body.decode("latin-1")
                executor = types.SimpleNamespace(request=lambda url, token: answer)
                out, err = io.StringIO(), io.StringIO()
                with contextlib.redirect_stdout(out), contextlib.redirect_stderr(err):
                    result = self.runner.poll_once(executor, "https://example.test", "test-token", None)
                self.assertEqual(result, (status, None, "7", decision))
                self.assertEqual((out.getvalue(), err.getvalue()), ("", ""))
        executor = types.SimpleNamespace(request=lambda url, token: {"status": 200, "body": SIGN.decode("ascii")})
        self.assertEqual(self.runner.poll_once(executor, "https://example.test", "test-token", None),
                         (200, {"error": "visibility_lost"}, None, None))

    def test_retry_after_accepts_nonnegative_delta_seconds_only(self):
        for header, expected in ((None, 5), ("", 5), ("-1", 5), ("Wed, 21 Oct 2015 07:28:00 GMT", 5),
                                 ("0", 0), (" 8 ", 8)):
            with self.subTest(header=header):
                self.assertEqual(self.runner.retry_after_seconds(header, 5), expected)

    def test_failure_backoff_doubles_from_the_poll_interval_to_the_ceiling(self):
        for delay, expected in ((0, 4), (2, 4), (4, 8), (8, 11), (11, 11)):
            with self.subTest(delay=delay):
                self.assertEqual(self.runner.failure_backoff(delay), expected)


class RetryAfterAndCeilingTest(unittest.TestCase):
    """Row 38: Retry-After is honoured but capped by the substituted ceiling;
    every transient class saturates at the ceiling; jitter is kept."""

    def _first_sleep(self, header, ceiling, rnd):
        def respond(h, qs):
            h.send_json(429, {"error": "slow"}, {"Retry-After": header})

        def on_sleep(ft):
            raise StopRun()

        srv = ScriptedServer(respond)
        try:
            mod = load_runner(poll_sec=1, ceiling_sec=ceiling, limit_sec=15, stall_sec=600)
            with runner_env(srv.url()):
                ft = RequestLimitTime(lambda: len(srv.requests), real_time_from=1, on_sleep=on_sleep)
                run_in_process(mod, ft, rnd=rnd)
            return ft.sleeps[0]
        finally:
            srv.stop()

    def test_retry_after_capped_by_ceiling(self):
        self.assertEqual(self._first_sleep("100000", 13, 1.0), 13.0)
        self.assertEqual(self._first_sleep("100000", 13, 0.0), 6.5)

    def test_retry_after_below_ceiling_is_honoured(self):
        self.assertEqual(self._first_sleep("6", 10, 1.0), 6.0)
        self.assertEqual(self._first_sleep("6", 10, 0.0), 3.0)

    def test_every_class_saturates_at_the_ceiling(self):
        classes = dict(FAILURE_CLASSES)
        del classes["http_429_retry_after"]
        for name, fail in classes.items():
            for rnd, want in ((1.0, 13.0), (0.0, 6.5)):
                with self.subTest(failure=name, r=rnd):
                    def respond(h, qs, fail=fail):
                        fail(h)

                    def on_sleep(ft):
                        if len(ft.sleeps) >= 12:
                            raise StopRun()

                    srv = ScriptedServer(respond)
                    try:
                        mod = load_runner(poll_sec=1, ceiling_sec=13, limit_sec=15, stall_sec=600)
                        with runner_env(srv.url()):
                            ft = FakeTime(on_sleep=on_sleep)
                            run_in_process(mod, ft, rnd=rnd)
                    finally:
                        srv.stop()
                    self.assertTrue(all(s <= 13.0 for s in ft.sleeps), ft.sleeps)
                    self.assertEqual(ft.sleeps[-3:], [want] * 3, ft.sleeps)


# The lines an executor writes for a 403: its head, and its result.
HEAD_403 = b'{"status": 403, "retryAfter": "7", "head": true}\n'
OK_200 = b'{"status": 200, "body": "{}"}\n'


def result_403(body=None):
    answer = {"status": 403, "retryAfter": "7"}
    if body is not None:
        answer["body"] = body
    return json.dumps(answer).encode("utf-8") + b"\n"


# What the request answers for a 403 without body, with its body, and at the
# deadline without a head.
NO_BODY_403 = {"status": 403, "retryAfter": "7"}
SIGN_403 = {"status": 403, "retryAfter": "7", "body": SIGN.decode("latin-1")}
REQUEST_LIMIT = {"status": 0, "error": "request_limit"}


class SteppedClock:
    """The runner's clock for one request: each wait of the request runs the
    next step of the test (a publication, a jump to the deadline) first."""

    def __init__(self, limit):
        self.now = 1000.0
        self.limit = limit
        self.steps = []
        self.waits = 0

    def monotonic(self):
        return self.now

    def time(self):
        return self.now

    def step(self):
        self.waits += 1
        if self.waits > 1000:
            raise RequestFixtureNotReady("the request kept waiting")
        if self.steps:
            self.steps.pop(0)()

    def sleep(self, seconds):
        self.step()
        self.now += seconds

    def past_deadline(self):
        """A step: the clock reaches the deadline of a request begun at the
        current hour of the clock."""
        self.now += self.limit


class PipeProcess:
    """An executor process stand-in whose stdout is a real non-blocking pipe
    the test writes to."""

    def __init__(self):
        self.read_end, self.write_end = os.pipe()
        os.set_blocking(self.read_end, False)
        self.stdout = types.SimpleNamespace(fileno=lambda: self.read_end, close=lambda: None)
        self.stdin = mock.Mock()
        self.killed = False

    def poll(self):
        return None

    def kill(self):
        self.killed = True

    def wait(self):
        return 0

    def publish(self, data):
        os.write(self.write_end, data)

    def end(self):
        """The executor exits: its stdout ends."""
        os.close(self.write_end)
        self.write_end = None

    def close(self):
        for fd in (self.read_end, self.write_end):
            if fd is not None:
                os.close(fd)


class CountingOs:
    """The os module of the runner, counting its reads."""

    def __init__(self):
        self.reads = 0

    def __getattr__(self, name):
        return getattr(os, name)

    def read(self, fd, n):
        self.reads += 1
        return os.read(fd, n)


class StepQueue:
    """The queue of a reader thread: each blocking get runs the next step of
    the test first, then returns a queued line or, when none is there, lets
    its timeout pass on the clock."""

    def __init__(self, clock, lines=()):
        self.clock = clock
        self.queue = queue.Queue()
        for line in lines:
            self.queue.put(line)

    def put(self, line):
        self.queue.put(line)

    def get(self, timeout):
        self.clock.step()
        try:
            return self.queue.get_nowait()
        except queue.Empty:
            self.clock.now += timeout
            raise

    def get_nowait(self):
        return self.queue.get_nowait()


def stepped_executor(test, limit, thread):
    """An executor of a runner under a SteppedClock whose process is a stand-in:
    a PipeProcess, or with thread a mock process and a StepQueue. A request
    that needs a new process gets the next one. Returns (runner, clock,
    executor, processes)."""
    runner = load_runner(limit_sec=limit)
    clock = SteppedClock(limit)
    runner.time = clock
    executor = runner.Executor()
    procs = []

    def start():
        executor.pending = []
        if thread:
            proc = mock.Mock()
            proc.poll.return_value = None
            executor.lines = StepQueue(clock)
        else:
            proc = PipeProcess()
            test.addCleanup(proc.close)
            executor.lines = None
        procs.append(proc)
        executor.proc = proc

    executor._start = start
    start()
    return runner, clock, executor, procs


class RequestReaderThreadTest(unittest.TestCase):
    def test_a_403_through_the_reader_thread_keeps_its_head(self):
        # Row 7: head and result of a 403 through the queue of a reader
        # thread (the Windows branch), at the deadline and before it.
        cases = [
            # (name, lines queued before the request, steps, the answer)
            ("head and result before the deadline", [HEAD_403, result_403(SIGN.decode("latin-1"))], [], SIGN_403),
            ("head and result queued at the deadline", [HEAD_403, result_403(SIGN.decode("latin-1"))],
             ["deadline"], SIGN_403),
            ("only the head queued at the deadline", [HEAD_403], ["deadline"], NO_BODY_403),
            # Before the deadline the request waits on the queue for the
            # result of a head, not only takes what is already queued.
            ("the head, then the result while the request waits", [HEAD_403], ["wait", "result"], SIGN_403),
            ("the head, then the end of the executor", [HEAD_403, None], [], NO_BODY_403),
            ("the head, then a garbled result", [HEAD_403, b"[]\n"], [], NO_BODY_403),
            ("the head, then another status", [HEAD_403, OK_200], [], NO_BODY_403),
            ("an empty queue at the deadline", [], [], REQUEST_LIMIT),
        ]
        for name, lines, steps, expected in cases:
            with self.subTest(case=name):
                runner, clock, executor, procs = stepped_executor(self, 1, thread=True)
                for line in lines:
                    executor.lines.put(line)
                step_of = {"deadline": clock.past_deadline, "wait": lambda: None,
                           "result": lambda: executor.lines.put(result_403(SIGN.decode("latin-1")))}
                clock.steps = [step_of[step] for step in steps]
                self.assertEqual(executor.request("http://127.0.0.1/poll", "skm_test"), expected)
                kept = expected == SIGN_403
                self.assertEqual(executor.proc is procs[0], kept)
                self.assertEqual(procs[0].kill.called, not kept)

    def test_a_cut_or_repeated_result_is_a_403_without_body_on_both_paths(self):
        # The executor's stdout reaches the thread path through _read_lines
        # and the pipe path through the pipe; both answer alike.
        cases = [
            ("the stdout ends inside the result line", HEAD_403 + result_403(SIGN.decode("latin-1"))[:-1]),
            ("a second head in place of the result", HEAD_403 + HEAD_403),
        ]
        for name, stdout in cases:
            for thread in (True, False):
                with self.subTest(case=name, thread=thread):
                    runner, clock, executor, procs = stepped_executor(self, 1, thread=thread)
                    if thread:
                        runner._read_lines(io.BytesIO(stdout), executor.lines)
                    else:
                        procs[0].publish(stdout)
                        procs[0].end()
                    self.assertEqual(executor.request("http://127.0.0.1/poll", "skm_test"), NO_BODY_403)
                    self.assertIsNone(executor.proc)
                    self.assertTrue(procs[0].kill.called if thread else procs[0].killed)

    def test_a_line_queued_after_the_deadline_does_not_reach_the_next_request(self):
        for name, lines in (("nothing queued at the deadline", []), ("an interrupted 403", [HEAD_403])):
            with self.subTest(case=name):
                runner, clock, executor, procs = stepped_executor(self, 1, thread=True)
                first_queue = executor.lines
                for line in lines:
                    first_queue.put(line)
                clock.steps = [clock.past_deadline]
                first = executor.request("http://127.0.0.1/poll", "skm_test")
                self.assertEqual(first, NO_BODY_403 if lines else REQUEST_LIMIT)
                first_queue.put(HEAD_403 if not lines else result_403("late"))
                clock.steps = [lambda: executor.lines.put(OK_200)]
                self.assertEqual(executor.request("http://127.0.0.1/poll", "skm_test"),
                                 {"status": 200, "body": "{}"})
                self.assertEqual(len(procs), 2)

    def test_an_answer_from_the_reader_thread_must_arrive_before_the_deadline(self):
        for elapsed, expected in ((0.5, {"status": 200, "body": "{}"}),
                                  (1.0, {"status": 0, "error": "request_limit"})):
            with self.subTest(elapsed=elapsed):
                runner = load_runner(limit_sec=1)
                clock = FakeTime()
                runner.time = clock
                process = mock.Mock()
                process.poll.return_value = None
                executor = runner.Executor()
                executor.proc = process

                def read(timeout):
                    self.assertEqual(timeout, 1)
                    clock.now += elapsed
                    return b'{"status":200,"body":"{}"}\n'

                executor.lines = types.SimpleNamespace(get=read)
                self.assertEqual(executor.request("http://127.0.0.1/poll", "skm_test"), expected)
                if elapsed == 1:
                    self.assertIsNone(executor.proc)
                    process.kill.assert_called_once_with()
                    process.wait.assert_called_once_with()
                else:
                    self.assertIs(executor.proc, process)
                    process.kill.assert_not_called()

    def test_the_reader_thread_distinguishes_timeout_eof_and_garbled_answers(self):
        for line, failure in ((queue.Empty(), "request_limit"), (None, "executor_died"),
                              (b"[]\n", "executor_garbled"), (b"\xff\n", "executor_garbled")):
            with self.subTest(failure=failure, line=line):
                runner = load_runner(limit_sec=1)
                runner.time = FakeTime()
                executor = runner.Executor()
                process = mock.Mock()
                process.poll.return_value = None
                executor.proc = process
                reader = mock.Mock()
                reader.get.side_effect = [line]
                executor.lines = reader

                self.assertEqual(executor.request("http://127.0.0.1/poll", "skm_test"),
                                 {"status": 0, "error": failure})

                reader.get.assert_called_once_with(timeout=1)
                self.assertIsNone(executor.proc)
                process.kill.assert_called_once_with()
                process.wait.assert_called_once_with()
                process.stdin.close.assert_called_once_with()
                process.stdout.close.assert_called_once_with()

    def test_the_pipe_distinguishes_eof_and_garbled_answers(self):
        # The pipe path (POSIX) answers the end of the executor and a line
        # that is not an answer as the reader thread does, and stops the
        # executor.
        for stdout, failure in ((None, "executor_died"), (b"[]\n", "executor_garbled"),
                                (b"\xff\n", "executor_garbled")):
            with self.subTest(failure=failure, stdout=stdout):
                runner, clock, executor, procs = stepped_executor(self, 1, thread=False)
                if stdout is None:
                    procs[0].end()
                else:
                    procs[0].publish(stdout)
                self.assertEqual(executor.request("http://127.0.0.1/poll", "skm_test"),
                                 {"status": 0, "error": failure})
                self.assertIsNone(executor.proc)
                self.assertTrue(procs[0].killed)

    def test_the_reader_thread_only_waits_for_the_remaining_budget(self):
        runner = load_runner()
        runner.time = FakeTime()
        executor = runner.Executor()
        reader = mock.Mock()
        reader.get.return_value = b'{"status":200}\n'
        executor.lines = reader

        self.assertEqual(executor._answer_of_thread(runner.time.now + 0.25), {"status": 200})

        reader.get.assert_called_once_with(timeout=0.25)

    def test_the_reader_passes_complete_lines_and_end_of_file(self):
        runner = load_runner()
        payload = b'{"status":200}\n'
        # A last line cut before its newline is dropped and still ends the
        # queue.
        for end in (b"", OSError("pipe ended"), ValueError("pipe closed"), b'{"status":200}'):
            with self.subTest(end=end):
                stream = mock.Mock()
                stream.readline.side_effect = [payload, end]
                output = mock.Mock()
                runner._read_lines(stream, output)
                self.assertEqual(output.put.call_args_list, [mock.call(payload), mock.call(None)])

    def test_pipes_require_the_reader_thread_on_older_windows(self):
        runner = load_runner()
        for platform, version, nonblocking in (("nt", (3, 11), False), ("nt", (3, 12), True),
                                                ("posix", (3, 6), True)):
            with self.subTest(platform=platform, version=version):
                runner.os = types.SimpleNamespace(name=platform)
                runner.sys = types.SimpleNamespace(version_info=version)
                self.assertIs(runner.pipe_reads_without_blocking(), nonblocking)


class RequestLimitTest(unittest.TestCase):
    """Row 39 (INV-6, decision "Single runner request limit"): a request past
    its limit has its executor killed; attempts go on; at most one executor
    beyond the current one is alive; a hung executor does not delay a 401."""

    LIMIT = 5
    CEILING = 10

    def _alive(self, pid):
        try:
            os.kill(pid, 0)
        except OSError:
            return False
        return True

    def test_blocked_resolver_executors_are_killed(self):
        tmpdir = make_tmpdir(prefix="skein-runner-dns-")
        dns_log = os.path.join(tmpdir, "dns")
        snapshot = {}
        max_alive = [0]

        def pids():
            try:
                with open(dns_log) as fh:
                    return [int(line.split()[0]) for line in fh if line.strip()]
            except OSError:
                return []

        def on_sleep(ft):
            max_alive[0] = max(max_alive[0], sum(1 for p in pids() if self._alive(p)))

        def on_budget(ft):
            snapshot["pids"] = pids()
            snapshot["alive"] = [self._alive(p) for p in snapshot["pids"]]

        mod = load_runner(poll_sec=1, ceiling_sec=self.CEILING, limit_sec=self.LIMIT, stall_sec=600)
        site = {"PYTHONPATH": os.path.abspath(SITE_DIR), "SKEIN_TEST_SITE": "1",
                "SKEIN_TEST_DNS_LOG": dns_log}
        with runner_env("http://127.0.0.1:9", site):
            budget = 6 * (self.LIMIT + self.CEILING)
            clock = RequestLimitTime(lambda: len(pids()), budget=budget, on_sleep=on_sleep, on_budget=on_budget)
            rc, _ = run_in_process(mod, clock)
        self.assertIsNone(rc)
        self.assertGreaterEqual(len(snapshot["pids"]), 5, "resolver entered %d times" % len(snapshot["pids"]))
        self.assertEqual(len(set(snapshot["pids"])), len(snapshot["pids"]), "an executor was reused after its limit")
        self.assertFalse(any(snapshot["alive"][:-1]), "an earlier executor outlived its limit: %r" % snapshot)
        self.assertLessEqual(max_alive[0], 2)

    def test_answer_trickling_past_the_limit_is_cut(self):
        # The answer reaches the runner in chunks and every chunk costs a
        # virtual second (the boundary is the pipe read). With a 1s limit the
        # request must end as request_limit — not be accepted once the last
        # chunk arrives — and the next request runs on a fresh executor.
        srv = ScriptedServer(lambda h, qs: h.send_json(200, EMPTY))
        mod = load_runner(poll_sec=1, ceiling_sec=10, limit_sec=1, stall_sec=600)
        ft = FakeTime()
        mod.time = ft
        chunks = [b'{"status":200,', b'"body":"{}"', b'}\n']

        class TricklingPipe:
            def __getattr__(self, name):
                return getattr(os, name)

            def read(self, fd, n):
                if chunks:
                    ft.now += 1.0
                    return chunks.pop(0)
                return os.read(fd, n)

        mod.os = TricklingPipe()
        ex = mod.Executor()
        url = srv.url() + "/agent/v1/notifications/poll"
        try:
            self.assertEqual(ex.request(url, "skm_x"), {"status": 0, "error": "request_limit"})
            self.assertIsNone(ex.proc, "the executor of a request past its limit was kept")
            # The fresh executor needs real start-up time; give the second
            # request an ordinary limit so only freshness and success count.
            mod.os = os
            mod.time = time
            mod.REQUEST_LIMIT_SEC = 15
            answer = ex.request(url, "skm_x")
            self.assertEqual(answer.get("status"), 200, answer)
            self.assertIsNotNone(ex.proc)
        finally:
            ex.stop()
            srv.stop()

    def test_a_403_through_the_pipe_keeps_its_head(self):
        # Row 6: head and result of a 403 through the non-blocking pipe, at
        # the deadline and before it; the clock and the publications move in
        # separate steps.
        sign = SIGN.decode("latin-1")
        whole = HEAD_403 + result_403(sign)
        cases = [
            # (name, bytes written before the request, steps, the answer, reads)
            ("head and result in one read", whole, [], SIGN_403, 1),
            ("a result split across reads", whole[:-9], ["rest"], SIGN_403, None),
            ("head and result written but not read before the deadline", b"", ["deadline+whole"], SIGN_403, None),
            ("the head written but not read before the deadline", b"", ["deadline+head"], NO_BODY_403, None),
            ("the result does not come by the deadline", HEAD_403, ["deadline"], NO_BODY_403, None),
            ("the head, then a garbled result", HEAD_403 + b"not json\n", [], NO_BODY_403, None),
            ("the head, then a result with a body not a string",
             HEAD_403 + b'{"status": 403, "retryAfter": "7", "body": 5}\n', [], NO_BODY_403, None),
            ("the head, then another status", HEAD_403 + OK_200, [], NO_BODY_403, None),
            ("the head, then the end of the executor", HEAD_403, ["end"], NO_BODY_403, None),
            ("nothing at the deadline", b"", ["deadline"], REQUEST_LIMIT, None),
        ]
        for name, before, steps, expected, reads in cases:
            with self.subTest(case=name):
                runner, clock, executor, procs = stepped_executor(self, 1, thread=False)
                counting = CountingOs()
                runner.os = counting
                proc = procs[0]
                if before:
                    proc.publish(before)
                actions = {
                    "rest": lambda: proc.publish(whole[-9:]),
                    "deadline": clock.past_deadline,
                    "deadline+whole": lambda: (proc.publish(whole), clock.past_deadline()),
                    "deadline+head": lambda: (proc.publish(HEAD_403), clock.past_deadline()),
                    "end": proc.end,
                }
                clock.steps = [actions[s] for s in steps]
                self.assertEqual(executor.request("http://127.0.0.1/poll", "skm_test"), expected)
                kept = expected == SIGN_403
                self.assertEqual(executor.proc is proc, kept)
                self.assertEqual(proc.killed, not kept)
                if reads is not None:
                    self.assertEqual(counting.reads, reads)

    def test_a_line_written_after_the_deadline_does_not_reach_the_next_request(self):
        cases = [
            # (name, bytes written before the request, the first answer, written after it)
            ("nothing at the deadline", b"", REQUEST_LIMIT, HEAD_403),
            ("a 403 whose result does not come", HEAD_403, NO_BODY_403, result_403("late")),
            ("a 403 cut inside its result", HEAD_403 + result_403("cut")[:-12], NO_BODY_403, result_403("cut")[-12:]),
        ]
        for name, before, first, late in cases:
            with self.subTest(case=name):
                runner, clock, executor, procs = stepped_executor(self, 1, thread=False)
                if before:
                    procs[0].publish(before)
                clock.steps = [clock.past_deadline]
                self.assertEqual(executor.request("http://127.0.0.1/poll", "skm_test"), first)
                procs[0].publish(late)
                clock.steps = [lambda: procs[-1].publish(OK_200)]
                self.assertEqual(executor.request("http://127.0.0.1/poll", "skm_test"),
                                 {"status": 200, "body": "{}"})
                self.assertEqual(len(procs), 2)

    def test_a_line_left_by_a_stopped_executor_does_not_reach_the_next_request(self):
        # A 200 read together with a 403 head leaves the head for the next
        # request of the same executor; once the executor is stopped, the next
        # request answers from the new executor only.
        runner, clock, executor, procs = stepped_executor(self, 1, thread=False)
        # The bytes after an answer, a 403 with its result included, reach
        # the next request of the same executor.
        procs[0].publish(HEAD_403 + result_403(SIGN.decode("latin-1")) + OK_200 + OK_200 + HEAD_403)
        self.assertEqual(executor.request("http://127.0.0.1/poll", "skm_test"), SIGN_403)
        self.assertEqual(executor.request("http://127.0.0.1/poll", "skm_test"), {"status": 200, "body": "{}"})
        self.assertEqual(executor.request("http://127.0.0.1/poll", "skm_test"), {"status": 200, "body": "{}"})
        self.assertIs(executor.proc, procs[0])
        executor.stop()
        clock.steps = [lambda: procs[-1].publish(OK_200)]
        self.assertEqual(executor.request("http://127.0.0.1/poll", "skm_test"), {"status": 200, "body": "{}"})
        self.assertEqual(len(procs), 2)

    def _silent_server(self, answer_401_after=None):
        """A TCP server that accepts and never answers (until answer_401_after
        connections have been held, then it answers 401)."""
        lsock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
        lsock.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        lsock.bind(("127.0.0.1", 0))
        lsock.listen(16)
        stats = {"accepted": 0, "open": 0, "max_open": 0}
        lock = threading.Lock()

        def hold(conn, answer):
            with conn:
                if answer:
                    try:
                        conn.recv(65536)
                        body = b'{"error":"unauthenticated"}'
                        conn.sendall(b"HTTP/1.1 401 Unauthorized\r\nContent-Type: application/json\r\n"
                                     b"Content-Length: %d\r\nConnection: close\r\n\r\n" % len(body) + body)
                    except OSError:
                        pass
                else:
                    try:
                        while conn.recv(65536):
                            pass
                    except OSError:
                        pass
            with lock:
                stats["open"] -= 1

        def accept_loop():
            while True:
                try:
                    conn, _ = lsock.accept()
                except OSError:
                    return
                with lock:
                    stats["accepted"] += 1
                    stats["open"] += 1
                    stats["max_open"] = max(stats["max_open"], stats["open"])
                    answer = answer_401_after is not None and stats["accepted"] > answer_401_after
                threading.Thread(target=hold, args=(conn, answer), daemon=True).start()

        threading.Thread(target=accept_loop, daemon=True).start()
        return lsock, stats

    def test_silent_server_attempts_continue_with_bounded_connections(self):
        lsock, stats = self._silent_server()
        try:
            mod = load_runner(poll_sec=1, ceiling_sec=self.CEILING, limit_sec=self.LIMIT, stall_sec=600)
            with runner_env("http://127.0.0.1:%d" % lsock.getsockname()[1]):
                clock = RequestLimitTime(lambda: stats["accepted"], budget=6 * (self.LIMIT + self.CEILING))
                rc, _ = run_in_process(mod, clock)
            self.assertIsNone(rc)
            self.assertGreaterEqual(stats["accepted"], 5)
            self.assertLessEqual(stats["max_open"], 2)
        finally:
            lsock.close()

    def test_401_after_hung_requests_stops_the_runner(self):
        hung = 3
        lsock, stats = self._silent_server(answer_401_after=hung)
        try:
            mod = load_runner(poll_sec=1, ceiling_sec=self.CEILING, limit_sec=self.LIMIT, stall_sec=600)
            with runner_env("http://127.0.0.1:%d" % lsock.getsockname()[1]):
                # Advance the hung calls quickly and let the responding call
                # reach the runner within its real request budget.
                clock = RequestLimitTime(lambda: stats["accepted"], real_time_from=hung + 1, budget=3600)
                rc, lines = run_in_process(mod, clock)
            self.assertEqual(rc, 0, "a 401 after hung requests did not stop the runner: %r" % lines)
            self.assertEqual(lines[-1].get("status"), 401)
            self.assertEqual(stats["accepted"], hung + 1)
        finally:
            lsock.close()


class DegradedRecoveredTest(unittest.TestCase):
    """Row 40: one degraded per failing run longer than the threshold, one
    recovered on the first success after it (even an empty one)."""

    def test_degraded_and_recovered_per_series(self):
        T = 60
        state = {"phase": "long1"}

        def respond(h, qs):
            phase = state["phase"]
            if phase in ("long1", "short", "long2"):
                h.send_json(503, {"error": "down"})
            else:
                h.send_json(200, EMPTY)

        def on_sleep(ft):
            phase = state["phase"]
            if phase == "long1" and ft.elapsed() > 10 * T:
                state["phase"], state["mark"] = "ok1", ft.elapsed()
            elif phase == "ok1":
                state["phase"], state["mark"] = "short", ft.elapsed()
            elif phase == "short" and ft.elapsed() - state["mark"] >= 20:
                state["phase"] = "ok2"
            elif phase == "ok2":
                state["phase"], state["mark"] = "long2", ft.elapsed()
            elif phase == "long2" and ft.elapsed() - state["mark"] > 3 * T:
                raise StopRun()

        srv = ScriptedServer(respond)
        try:
            mod = load_runner(poll_sec=1, ceiling_sec=10, limit_sec=15, stall_sec=T)
            with runner_env(srv.url()):
                rc, lines = run_in_process(mod, FakeTime(on_sleep=on_sleep))
        finally:
            srv.stop()
        self.assertIsNone(rc)
        marks = [l["event"] for l in lines if l.get("event") in ("degraded", "recovered")]
        # long1 → one degraded (even over 10T); ok1 (empty) → one recovered;
        # short (< T) → nothing; long2 → a fresh degraded.
        self.assertEqual(marks, ["degraded", "recovered", "degraded"], lines)


class RejectedCursorTest(unittest.TestCase):
    """Row 41 (US-1 "Rejected cursor", SC-001)."""

    def test_400_on_cursor_restarts_without_one_with_one_degraded(self):
        def respond(h, qs):
            n = len(h.server.requests)
            if n == 1:
                h.send_json(200, {"notifications": [], "cursor": {"ts": "2026-01-01T00:00:07Z", "id": 7}})
            elif qs.get("since_id") == ["7"]:
                h.send_json(400, {"error": "invalid_cursor"})
            else:
                h.send_json(200, {"notifications": [{"id": 42, "type": "comment.created", "commentId": "c-42"}],
                                  "cursor": {"ts": "2026-01-01T00:00:08Z", "id": 42}})

        def on_sleep(ft):
            if len(srv.requests) >= 3:
                raise StopRun()

        srv = ScriptedServer(respond)
        try:
            mod = load_runner(poll_sec=1, ceiling_sec=10, limit_sec=15, stall_sec=600)
            with runner_env(srv.url()):
                rc, lines = run_in_process(mod, FakeTime(on_sleep=on_sleep))
        finally:
            srv.stop()
        self.assertIsNone(rc, "runner exited on a rejected cursor")
        self.assertEqual(srv.requests[1].get("since_id"), ["7"])
        self.assertNotIn("since_ts", srv.requests[2], "the cursor the server rejected was sent again")
        self.assertNotIn("since_id", srv.requests[2])
        self.assertEqual(len(events(lines, "degraded")), 1, lines)
        self.assertEqual([n["notification"]["commentId"] for n in events(lines, "notification")], ["c-42"])

    def run_polls(self, respond, polls, seed=None, prepare=None):
        """A run on the fake clock until the server saw `polls` requests;
        seed(mod, token path) writes the state first, prepare(mod) changes
        the runner. Returns (lines, stderr, requests, fake time)."""
        srv = ScriptedServer(respond)
        self.addCleanup(srv.stop)

        def on_sleep(ft):
            if len(srv.requests) >= polls:
                raise StopRun()
        mod = load_runner(poll_sec=1, ceiling_sec=10, limit_sec=15, stall_sec=600)
        if prepare is not None:
            prepare(mod)
        streams = {}
        ft = FakeTime(on_sleep=on_sleep)
        with runner_env(srv.url()) as token_path:
            if seed is not None:
                seed(mod, token_path)
            rc, lines = run_in_process(mod, ft, streams=streams)
        self.assertIsNone(rc, lines)
        return lines, streams["err"].getvalue(), srv.requests, ft

    def test_a_kept_rest_survives_the_reset_and_does_not_move_the_reading(self):
        # sk-1265, matrix row 22: the rest of a page (events 5 and 6, its
        # cursor 6) is delivered once; the reading starts without a cursor, so
        # event 3, earlier than the rest's cursor, comes too.
        def respond(h, qs):
            since = (qs.get("since_id") or [None])[0]
            if since == "1":
                h.send_json(400, {"error": "invalid_cursor"})
            elif since is None:
                h.send_json(200, page_of([3, 5, 6, 7], 7))
            else:
                h.send_json(200, page_of([], int(since)))

        lines, _, requests, _ = self.run_polls(respond, 4, seed=lambda mod, tok: mod.save_remainder(
            tok, SEED_CURSOR, [comment(5), comment(6)], page_of([], 6)["cursor"], False))
        self.assertEqual([l["cause"] for l in events(lines, "degraded")], ["cursor_reset"])
        self.assertEqual([qs.get("since_id") for qs in requests[:4]], [["1"], None, None, ["7"]])
        self.assertEqual(sorted(n["notification"]["commentId"] for n in events(lines, "notification")),
                         ["c-3", "c-5", "c-6", "c-7"])

    def assert_says_what_may_repeat_and_what_to_check(self, text, check):
        """The meaning both texts about a lost cursor share: a repeat since
        the mint, the case of a server of an earlier version, what to check."""
        self.assertRegex(text, r"token was minted: events since then may come again")
        self.assertRegex(text, r"earlier version.*some may not come.*%s" % check)

    def test_the_texts_about_a_lost_cursor_name_its_time_or_the_whole_issue(self):
        # sk-1265, matrix row 23.
        for ts, check in (("2026-01-01T00:00:07Z", "from 2026-01-01T00:00:07Z"),
                          ("2026-01-01T00:00:07", "the whole issue " + ROOT)):
            with self.subTest(text="cursor_reset", ts=ts):
                def respond(h, qs, ts=ts):
                    if len(h.server.requests) == 1:
                        h.send_json(200, {"notifications": [], "cursor": {"ts": ts, "id": 7}})
                    elif "since_id" in qs:
                        h.send_json(400, {"error": "invalid_cursor"})
                    else:
                        h.send_json(200, page_of([], 8))
                lines, _, _, _ = self.run_polls(respond, 3)
                (line,) = events(lines, "degraded")
                self.assertEqual(line["cause"], "cursor_reset")
                self.assert_says_what_may_repeat_and_what_to_check(line["action"], check)
            with self.subTest(text="cursor not saved", ts=ts):
                def moving(h, qs, ts=ts):
                    n = len(h.server.requests)
                    h.send_json(200, page_of([], 9) if n > 1 else {"notifications": [], "cursor": {"ts": ts, "id": 7}})

                def refuse_the_second(mod):
                    real = mod.save_cursor

                    def save(token_file, cursor):
                        if cursor["id"] == 9:
                            raise OSError(28, "No space left on device")
                        real(token_file, cursor)
                    mod.save_cursor = save
                _, err, _, _ = self.run_polls(moving, 3, prepare=refuse_the_second)
                # The time is that of the last cursor the state holds.
                self.assert_says_what_may_repeat_and_what_to_check(err, check)


class FullPagePaceTest(unittest.TestCase):
    """sk-1265, matrix row 24."""

    def test_full_pages_of_seen_events_keep_the_base_pause(self):
        page = list(range(1, 51))

        def respond(h, qs):
            n = len(h.server.requests)
            h.send_json(200, page_of(page if n <= 5 else [], min(50 + n, 56)))

        srv = ScriptedServer(respond)
        self.addCleanup(srv.stop)

        def on_sleep(ft):
            if len(srv.requests) >= 7:
                raise StopRun()
        mod = load_runner(poll_sec=1, ceiling_sec=10, limit_sec=15, stall_sec=600)
        ft = FakeTime(on_sleep=on_sleep)
        with runner_env(srv.url()):
            _, lines = run_in_process(mod, ft)
        self.assertEqual(len(events(lines, "notification")), len(page))
        # One new page, four full pages of the same events, then two empty.
        self.assertEqual(ft.sleeps, [1.0] * 5 + [2.0, 3.0])


# ---------------------------------------------------------------------------
# Row 42 (US-3, SC-004, SC-005, INV-3, INV-4): the stop lines of the working
# phase, one runner subprocess per case.
# ---------------------------------------------------------------------------



def place_token(tmpdir, token, token_as_dir=False, token_mode=0o600, subdir=None,
                dir_mode=0o700, symlink=False):
    """Create the token file for a runner or loader run and return its path:
    in tmpdir, or in tmpdir/subdir made with dir_mode; with symlink, the
    path is a symlink to the real file."""
    if subdir is not None:
        tmpdir = os.path.join(tmpdir, subdir)
        os.mkdir(tmpdir)
        os.chmod(tmpdir, dir_mode)
    token_path = os.path.join(tmpdir, "tok")
    if token_as_dir:
        os.mkdir(token_path)
    elif token is not None:
        real = token_path + ".real" if symlink else token_path
        with open(real, "w") as fh:
            fh.write(token)
        os.chmod(real, token_mode)
        if symlink:
            os.symlink(real, token_path)
    return token_path


def run_runner_subprocess(server_mode=None, token="skm_" + "c" * 43, token_as_dir=False,
                          no_token_path=False, no_url=False, send_signal=None, site_env=None,
                          requests=None, **placement):
    """Run the rendered runner to completion; returns (rc, stdout lines,
    stderr text, token path). requests, when a list, receives the requests
    the fake server saw; placement goes to place_token."""
    server = None
    if server_mode is not None:
        server = ThreadingHTTPServer(("127.0.0.1", 0), _FakeHandler)
        server.mode = server_mode
        server.requests = []
        threading.Thread(target=server.serve_forever, daemon=True).start()
    tmpdir = make_tmpdir(prefix="skein-runner-stop-")
    runner_path = os.path.join(tmpdir, "runner.py")
    with open(runner_path, "w") as fh:
        fh.write(render_runner(poll_sec=1))
    token_path = place_token(tmpdir, token, token_as_dir, **placement)
    env = dict(os.environ)
    env.pop("SKEIN_EXCLUDE_SESSION", None)
    env["SKEIN_ISSUE"] = ROOT
    env["SKEIN_PUBLIC_URL"] = "" if no_url else (
        "http://127.0.0.1:%d" % server.server_address[1] if server else "http://127.0.0.1:9")
    env["SKEIN_TOKEN_FILE"] = "" if no_token_path else token_path
    if site_env:
        env.update(site_env)
    proc = subprocess.Popen([sys.executable, runner_path], stdout=subprocess.PIPE,
                            stderr=subprocess.PIPE, text=True, env=env)
    try:
        if send_signal is not None:
            first = proc.stdout.readline()
            if '"monitor_started"' not in first:
                raise AssertionError("runner did not start: %r" % first)
            proc.send_signal(send_signal)
            out, err = proc.communicate(timeout=30)
            out = first + out
        else:
            out, err = proc.communicate(timeout=30)
    finally:
        if proc.poll() is None:
            proc.kill()
            proc.wait()
        if server is not None:
            server.shutdown()
            server.server_close()
            if requests is not None:
                requests.extend(server.requests)
    lines = [json.loads(line) for line in out.splitlines() if line.strip()]
    return proc.returncode, lines, err, token_path


class StopLineAssertions:
    """The machine contract every stop line shares (US-3, INV-3)."""

    def assert_single_stop_line(self, lines, reason, event, status=None):
        with_reason = [l for l in lines if "reason" in l]
        self.assertEqual(len(with_reason), 1, "want exactly one line with a reason: %r" % lines)
        last = lines[-1]
        self.assertIs(with_reason[0], last, "the stop line must be the last stdout line: %r" % lines)
        self.assertEqual(last.get("reason"), reason)
        self.assertEqual(last.get("event"), event)
        if status is None:
            self.assertNotIn("status", last)
        else:
            self.assertEqual(last.get("status"), status)
        self.assertTrue(last.get("action"), "empty action")
        self.assertIn(ROOT, last["action"], "action must name the root issue")


@subprocess_runner
class StopLineTest(StopLineAssertions, unittest.TestCase):

    def test_token_expired_on_401(self):
        rc, lines, err, tok = run_runner_subprocess("401")
        self.assert_single_stop_line(lines, "token_expired", "closed", 401)
        self.assertEqual(rc, 0)
        self.assertFalse(os.path.exists(tok))

    def test_visibility_lost_on_403(self):
        rc, lines, err, tok = run_runner_subprocess("403")
        self.assert_single_stop_line(lines, "visibility_lost", "closed", 403)
        self.assertEqual(rc, 0)
        self.assertFalse(os.path.exists(tok))

    def test_token_file_missing(self):
        with self.subTest(case="no file"):
            rc, lines, err, tok = run_runner_subprocess(token=None)
            self.assert_single_stop_line(lines, "token_file_missing", "closed")
            self.assertEqual(rc, 1)
            self.assertFalse(os.path.exists(tok))
        with self.subTest(case="empty file"):
            rc, lines, err, tok = run_runner_subprocess(token="  \n")
            self.assert_single_stop_line(lines, "token_file_missing", "closed")
            self.assertEqual(rc, 1)
            self.assertFalse(os.path.exists(tok), "an empty token file must be deleted")
        with self.subTest(case="unreadable (a directory)"):
            rc, lines, err, tok = run_runner_subprocess(token_as_dir=True)
            self.assert_single_stop_line(lines, "token_file_missing", "closed")
            self.assertEqual(rc, 1)
            self.assertTrue(os.path.isdir(tok), "an unreadable path must not be touched")
        with self.subTest(case="a symlink"):
            rc, lines, err, tok = run_runner_subprocess(symlink=True)
            self.assert_single_stop_line(lines, "token_file_missing", "closed")
            self.assertEqual(rc, 1)
            self.assertTrue(os.path.islink(tok), "a symlink must not be touched")

    def test_token_file_others_can_read(self):
        # A token file others can read is refused before the token is used;
        # the same mode inside a private directory of ours is fine.
        requests = []
        rc, lines, err, tok = run_runner_subprocess("empty", token_mode=0o644, subdir="open",
                                                    dir_mode=0o755, requests=requests)
        self.assert_single_stop_line(lines, "token_file_insecure", "closed")
        self.assertEqual(rc, 1)
        self.assertFalse(os.path.exists(tok), "our readable token file must be deleted")
        self.assertEqual(requests, [], "the token was sent to the server")

        rc, lines, err, tok = run_runner_subprocess("empty", token_mode=0o644, subdir="private",
                                                    dir_mode=0o700, send_signal=signal.SIGTERM)
        self.assert_single_stop_line(lines, "stopped", "paused")
        self.assertEqual(lines[0].get("event"), "monitor_started")

    def test_refused_token_file_that_is_not_ours_is_kept(self):
        # A refused readable token file is deleted only when it is ours and
        # its path still names the file that was opened.
        for case, hook, kept in (
                ("another user's file", "SKEIN_TEST_FOREIGN_UID", "skm_" + "c" * 43),
                ("path replaced after the open", "SKEIN_TEST_SWAP_TOKEN_FILE", "swapped\n")):
            with self.subTest(case=case):
                requests = []
                rc, lines, err, tok = run_runner_subprocess(
                    "empty", token_mode=0o644, subdir="open", dir_mode=0o755,
                    site_env=site_with(**{hook: "1"}), requests=requests)
                self.assert_single_stop_line(lines, "token_file_insecure", "closed")
                self.assertEqual(rc, 1, err)
                self.assertTrue(os.path.exists(tok), "a token file that is not ours was deleted")
                with open(tok) as fh:
                    self.assertEqual(fh.read(), kept)
                self.assertEqual(requests, [], "the token was sent to the server")

    def test_deleted_token_takes_its_mint_directory_along(self):
        rc, lines, err, tok = run_runner_subprocess("401", subdir="skein-mon-sk-1-0123456789abcdef")
        self.assert_single_stop_line(lines, "token_expired", "closed", 401)
        self.assertFalse(os.path.exists(os.path.dirname(tok)), "the emptied mint directory stays behind")

    def test_misconfigured(self):
        with self.subTest(case="no server address"):
            rc, lines, err, tok = run_runner_subprocess(no_url=True)
            self.assert_single_stop_line(lines, "misconfigured", "closed")
            self.assertEqual(rc, 1)
            self.assertFalse(os.path.exists(tok), "the token file must be deleted when its path is known")
        with self.subTest(case="no token file path"):
            rc, lines, err, tok = run_runner_subprocess("empty", no_token_path=True)
            self.assert_single_stop_line(lines, "misconfigured", "closed")
            self.assertEqual(rc, 1)

    def test_stopped_by_signal_keeps_the_token(self):
        for sig in (signal.SIGTERM, signal.SIGINT):
            with self.subTest(signal=sig.name):
                rc, lines, err, tok = run_runner_subprocess("empty", send_signal=sig)
                self.assert_single_stop_line(lines, "stopped", "paused")
                self.assertEqual(rc, 0)
                self.assertTrue(os.path.exists(tok), "the token file must survive a signal")
                self.assertNotIn("Traceback", err)

    def test_signal_right_after_the_handler_is_installed(self):
        rc, lines, err, tok = run_runner_subprocess("empty", site_env=site_with(
            SKEIN_TEST_SIGNAL_AFTER_HANDLER="_on_signal"))
        self.assert_single_stop_line(lines, "stopped", "paused")
        self.assertEqual(rc, 0, err)
        self.assertTrue(os.path.exists(tok))
        self.assertNotIn("Traceback", err)

    def test_internal_error_keeps_the_token_and_traces_to_stderr(self):
        site = {"PYTHONPATH": os.path.abspath(SITE_DIR), "SKEIN_TEST_SITE": "1",
                "SKEIN_TEST_RANDOM": "raise"}
        rc, lines, err, tok = run_runner_subprocess("empty", site_env=site)
        self.assert_single_stop_line(lines, "internal_error", "paused")
        self.assertEqual(rc, 1)
        self.assertTrue(os.path.exists(tok))
        self.assertIn("Traceback", err)
        self.assertIn("RuntimeError", err)


# ---------------------------------------------------------------------------
# Rows 49 and 50 (US-3, SC-004, SC-005, INV-3, INV-4): the bootstrap loader
# asset run from a file (python3 <file>), alone (load phase) and with the real runner
# after exec (handover of the stop protocol and of the token file).
# ---------------------------------------------------------------------------


class LostAccessTimesTest(StopLineAssertions, unittest.TestCase):
    """sk-1265, matrix rows 19 and 20: the times of a stop by lost access of
    a monitor without client."""

    # The clock of the agent machine when the answer came; the times of the
    # server are another year.
    ANSWERED = 1800000000.0
    STOPPED_AT = "2027-01-15T08:00:00Z"

    def run_until_refused(self, status, page=None):
        """A run that gets page (when given), then status; the machine clock
        is at ANSWERED when the refusal comes and an hour later when the line
        is printed. Returns the exit code, the lines and whether the token
        stayed."""
        answers = [] if page is None else [page]

        def respond(h, qs):
            if answers:
                h.send_json(200, answers.pop(0))
            else:
                h.send_raw(status, SIGN if status == 403 else b"{}")
        srv = ScriptedServer(respond)
        self.addCleanup(srv.stop)
        mod = load_runner(poll_sec=1, ceiling_sec=10, limit_sec=15, stall_sec=600)
        ft = FakeTime(budget=3600)
        poll, remove = mod.poll_once, mod.remove_token_file

        def answered(*args, **kwargs):
            answer = poll(*args, **kwargs)
            if answer[0] == status:
                ft.budget, ft.now = None, self.ANSWERED
            return answer

        def removed(*args, **kwargs):
            ft.now += 3600
            return remove(*args, **kwargs)
        mod.poll_once, mod.remove_token_file = answered, removed
        with runner_env(srv.url()) as token_path:
            rc, lines = run_in_process(mod, ft)
            kept = os.path.exists(token_path)
        self.assertEqual(ft.now, self.ANSWERED + 3600, "the clock was not moved before the print")
        return rc, lines, kept

    def test_the_line_has_the_time_of_the_answer_and_the_cursor_of_the_closed_page(self):
        page = dict(page_of([7], 7), token={"serverTime": "2026-01-01T00:30:00Z",
                                            "expiresAt": "2026-01-01T06:00:00Z",
                                            "absoluteDeadline": "2026-01-01T12:00:00Z"})
        for status, reason in ((401, "token_expired"), (403, "visibility_lost")):
            with self.subTest(status=status):
                rc, lines, kept = self.run_until_refused(status, page)
                self.assert_single_stop_line(lines, reason, "closed", status)
                self.assertEqual((rc, kept), (0, False))
                self.assertEqual(lines[-1]["stoppedAt"], self.STOPPED_AT)
                self.assertEqual(lines[-1]["missedSince"], "2026-01-01T00:00:07Z")

    def test_an_unknown_boundary_is_not_named_and_the_whole_issue_is_checked(self):
        for case, page in (("refused on the first poll", None),
                           ("a cursor time without a zone",
                            {"notifications": [], "cursor": {"ts": "2026-01-01T00:00:07", "id": 7}})):
            with self.subTest(case=case):
                _, lines, _ = self.run_until_refused(401, page)
                self.assert_single_stop_line(lines, "token_expired", "closed", 401)
                self.assertEqual(lines[-1]["stoppedAt"], self.STOPPED_AT)
                self.assertNotIn("missedSince", lines[-1])
                self.assertIn("check the whole issue " + ROOT, lines[-1]["action"])


def closed_port_url():
    s = socket.socket()
    s.bind(("127.0.0.1", 0))
    port = s.getsockname()[1]
    s.close()
    return "http://127.0.0.1:%d" % port


LOADER_TOKEN = "skm_" + "d" * 43
# A state with a non-empty kept rest, as a monitor that stopped mid-batch
# leaves it next to its token.
LOADER_STATE = {"version": 1, "cursor": {"ts": "2026-01-01T00:00:00Z", "id": 7},
                "remainder": {"events": [{"id": 8, "type": "comment_added",
                                          "entity": {"type": "issue", "id": ROOT}, "commentId": "c-8"}],
                              "next": {"ts": "2026-01-01T00:00:01Z", "id": 9}, "rootClosed": False}}
# The body of a 403 an edge in front of Skein answers with.
EDGE_403_HTML = b"<html><body><h1>403 Forbidden</h1></body></html>"
# How long a held answer of a loader test may take before the test fails:
# the guard, not a measured duration.
LOADER_GUARD_SEC = 60
# The request timeout of the stdout branch of the loader as it ships, and the
# one the held-body test gives it: past the guard, so the test can never
# end by the client timing out.
LOADER_FETCH_TIMEOUT = "open(req, timeout=30)"
LOADER_FETCH_TIMEOUT_PAST_GUARD = "open(req, timeout=%d)" % (LOADER_GUARD_SEC * 10)


def loader_token_dir():
    """A token directory (skein-mon-*) with the token and a state that keeps
    a rest; returns the token path."""
    directory = os.path.join(make_tmpdir(prefix="skein-loader-dir-"), "skein-mon-zz-77-0123456789abcdef")
    os.mkdir(directory, 0o700)
    for name, data in (("tok", LOADER_TOKEN.encode()), ("state.json", json.dumps(LOADER_STATE).encode())):
        path = os.path.join(directory, name)
        with open(path, "wb") as fh:
            fh.write(data)
        os.chmod(path, 0o600)
    return os.path.join(directory, "tok")


def dir_snapshot(token_path):
    """Every file of the token's directory with its bytes and mode; None when
    the directory is gone."""
    directory = os.path.dirname(token_path)
    if not os.path.isdir(directory):
        return None
    out = {}
    for name in sorted(os.listdir(directory)):
        path = os.path.join(directory, name)
        with open(path, "rb") as fh:
            out[name] = (fh.read(), stat.S_IMODE(os.lstat(path).st_mode))
    return out


def loader_env(url, token_path, runner=None):
    """The environment a bootstrap without client gives the loader."""
    env = dict(os.environ)
    env.pop("SKEIN_EXCLUDE_SESSION", None)
    env["SKEIN_ISSUE"] = ROOT
    env["SKEIN_PUBLIC_URL"] = url
    env["SKEIN_TOKEN_FILE"] = token_path
    if runner is None:
        runner = render_runner(poll_sec=1).encode()
    env["SKEIN_RUNNER_SHA256"] = hashlib.sha256(runner).hexdigest()
    return env


def run_loader(url, token=LOADER_TOKEN, token_as_dir=False, no_url=False,
               site_env=None, signal_when=None, sig=None, extra_env=None, runner=None, token_file=None,
               **placement):
    """Run the served loader (harness.served_loader) from a file, as the
    starter of a bootstrap without client executes its downloaded bytes; returns
    (rc, lines, stderr, token path).
    signal_when: a threading.Event set once the process may be signalled.
    runner: the body whose digest the bootstrap names (SKEIN_RUNNER_SHA256);
    by default the rendered runner the handover tests serve. token_file: a
    token already in place (loader_token_dir); otherwise placement goes to
    place_token."""
    loader = served_loader()
    tmpdir = make_tmpdir(prefix="skein-loader-")
    token_path = token_file or place_token(tmpdir, token, token_as_dir, **placement)
    env = dict(os.environ)
    env.pop("SKEIN_EXCLUDE_SESSION", None)
    env["SKEIN_ISSUE"] = ROOT
    env["SKEIN_PUBLIC_URL"] = "" if no_url else url
    env["SKEIN_TOKEN_FILE"] = token_path
    if runner is None:
        runner = render_runner(poll_sec=1).encode()
    env["SKEIN_RUNNER_SHA256"] = hashlib.sha256(runner).hexdigest()
    if site_env:
        env.update(site_env)
    if extra_env:
        env.update(extra_env)
    # The loader runs from a file: the starter executes its downloaded bytes,
    # and the served loader is longer than one argument may be.
    loader_path = os.path.join(tmpdir, "loader.py")
    with open(loader_path, "w") as fh:
        fh.write(loader)
    proc = subprocess.Popen([sys.executable, loader_path], stdout=subprocess.PIPE,
                            stderr=subprocess.PIPE, text=True, env=env)
    try:
        if signal_when is not None:
            if not signal_when.wait(timeout=20):
                raise AssertionError("loader never reached the point to signal")
            proc.send_signal(sig)
        out, err = proc.communicate(timeout=30)
    finally:
        if proc.poll() is None:
            proc.kill()
            proc.wait()
    lines = [json.loads(line) for line in out.splitlines() if line.strip()]
    return proc.returncode, lines, err, token_path


def site_with(**hooks):
    env = {"PYTHONPATH": os.path.abspath(SITE_DIR), "SKEIN_TEST_SITE": "1"}
    env.update(hooks)
    return env


@subprocess_runner
class LoaderStopTest(StopLineAssertions, unittest.TestCase):
    """Row 49: every load-phase stop of the loader."""

    def test_signal_at_the_import_boundary_is_stopped(self):
        # A real SIGTERM while the loader imports http.client — after its
        # handler exists — is one "stopped" line, exit 0, file kept.
        rc, lines, err, tok = run_loader(closed_port_url(),
                                         site_env=site_with(SKEIN_TEST_SIGNAL_ON_IMPORT="http.client"))
        self.assert_single_stop_line(lines, "stopped", "paused")
        self.assertEqual(rc, 0, err)
        self.assertTrue(os.path.exists(tok))
        self.assertNotIn("Traceback", err)

    def test_signal_right_after_the_handler_is_installed_is_stopped(self):
        rc, lines, err, tok = run_loader(closed_port_url(), site_env=site_with(
            SKEIN_TEST_SIGNAL_AFTER_HANDLER="_skein_loader_on_signal"))
        self.assert_single_stop_line(lines, "stopped", "paused")
        self.assertEqual(rc, 0, err)
        self.assertTrue(os.path.exists(tok))
        self.assertNotIn("Traceback", err)

    def test_token_file_missing(self):
        for case, kwargs, exists in (("no file", {"token": None}, False),
                                     ("empty file", {"token": " \n"}, False),
                                     ("unreadable", {"token_as_dir": True}, True)):
            with self.subTest(case=case):
                rc, lines, err, tok = run_loader(closed_port_url(), **kwargs)
                self.assert_single_stop_line(lines, "token_file_missing", "closed")
                self.assertEqual(rc, 1)
                self.assertEqual(os.path.exists(tok), exists)

    def test_token_file_others_can_read(self):
        srv = LoaderServer(lambda h: h.send_body(200, b"pass\n"))
        try:
            rc, lines, err, tok = run_loader(srv.url(), token_mode=0o644, subdir="open", dir_mode=0o755)
        finally:
            srv.stop()
        self.assert_single_stop_line(lines, "token_file_insecure", "closed")
        self.assertEqual(rc, 1)
        self.assertFalse(os.path.exists(tok), "our readable token file must be deleted")
        self.assertEqual(srv.script_hits, 0, "the token was sent to the server")

    def test_refused_token_file_that_is_not_ours_is_kept(self):
        # A refused readable token file is deleted only when it is ours and
        # its path still names the file that was opened.
        for case, hook, kept in (
                ("another user's file", "SKEIN_TEST_FOREIGN_UID", "skm_" + "d" * 43),
                ("path replaced after the open", "SKEIN_TEST_SWAP_TOKEN_FILE", "swapped\n")):
            with self.subTest(case=case):
                srv = LoaderServer(lambda h: h.send_body(200, b"pass\n"))
                try:
                    rc, lines, err, tok = run_loader(srv.url(), token_mode=0o644, subdir="open",
                                                     dir_mode=0o755, site_env=site_with(**{hook: "1"}))
                finally:
                    srv.stop()
                self.assert_single_stop_line(lines, "token_file_insecure", "closed")
                self.assertEqual(rc, 1, err)
                self.assertTrue(os.path.exists(tok), "a token file that is not ours was deleted")
                with open(tok) as fh:
                    self.assertEqual(fh.read(), kept)
                self.assertEqual(srv.script_hits, 0, "the token was sent to the server")

    def test_token_file_in_a_private_directory_is_used(self):
        # The Write tool sets no mode: 0644 inside the 0700 directory of
        # prepare is accepted, and the downloaded runner runs.
        body = b'raise RuntimeError("runner reached")\n'
        srv = LoaderServer(lambda h: h.send_body(200, body))
        try:
            rc, lines, err, tok = run_loader(srv.url(), runner=body, token_mode=0o644,
                                             subdir="private", dir_mode=0o700)
        finally:
            srv.stop()
        self.assert_single_stop_line(lines, "internal_error", "paused")
        self.assertIn("runner reached", err)

    def test_token_file_symlink_is_not_followed(self):
        rc, lines, err, tok = run_loader(closed_port_url(), symlink=True)
        self.assert_single_stop_line(lines, "token_file_missing", "closed")
        self.assertEqual(rc, 1)
        self.assertTrue(os.path.islink(tok))

    def test_misconfigured(self):
        rc, lines, err, tok = run_loader("", no_url=True)
        self.assert_single_stop_line(lines, "misconfigured", "closed")
        self.assertEqual(rc, 1)
        self.assertFalse(os.path.exists(tok))

    def test_token_expired_on_401(self):
        srv = LoaderServer(lambda h: h.send_body(401, b'{"error":"unauthenticated"}'))
        try:
            rc, lines, err, tok = run_loader(srv.url())
        finally:
            srv.stop()
        self.assert_single_stop_line(lines, "token_expired", "closed", 401)
        self.assertEqual(rc, 0)
        self.assertFalse(os.path.exists(tok))

    def test_token_expired_names_its_time_and_the_boundary_of_the_state(self):
        # sk-1265, matrix row 21.
        srv = LoaderServer(lambda h: h.send_body(401, b'{"error":"unauthenticated"}'))
        self.addCleanup(srv.stop)
        for ts, boundary in (("2026-01-01T00:00:00Z", "2026-01-01T00:00:00Z"),
                             ("2026-01-01T03:30:00.25+03:30", "2026-01-01T00:00:00Z"),
                             ("2026-01-01T00:00:00", None), ("2026-02-30T00:00:00Z", None), (None, None)):
            with self.subTest(cursor=ts):
                token = loader_token_dir()
                state = dict(LOADER_STATE, cursor=dict(LOADER_STATE["cursor"], ts=ts))
                with open(os.path.join(os.path.dirname(token), "state.json"), "w") as fh:
                    json.dump(state, fh)
                before = int(time.time())
                rc, lines, err, _ = run_loader(srv.url(), token_file=token)
                after = time.time()
                self.assert_single_stop_line(lines, "token_expired", "closed", 401)
                self.assertEqual(rc, 0, err)
                self.assertIsNone(dir_snapshot(token), "the token directory stayed")
                line = lines[-1]
                stopped = calendar.timegm(time.strptime(line["stoppedAt"], "%Y-%m-%dT%H:%M:%SZ"))
                self.assertTrue(before <= stopped <= after, line)
                self.assertEqual(line.get("missedSince"), boundary)
                self.assertEqual("missedSince" in line, boundary is not None)
                check = "from " + boundary if boundary else "the whole issue " + ROOT
                self.assertIn(check, line["action"])
                self.assertEqual(line["action"].count("skein_get_monitor_script("), 1)
                self.assertIn("only if no new monitor runs yet", line["action"])

    def test_server_unreachable(self):
        marker_dir = make_tmpdir(prefix="skein-loader-mark-")
        marker = os.path.join(marker_dir, "executed")
        body = ('import os\nopen(%r, "w").write("x")\n' % marker).encode()
        cases = {
            "connection refused": (None, {}),
            "500": (lambda h: h.send_body(500, b"boom"), {}),
            "429": (lambda h: h.send_body(429, b"slow"), {}),
            # US-4: a 403 of any body, the visibility-lost sign of Skein
            # included, is server_unreachable.
            "403 with an edge page": (lambda h: h.send_body(403, EDGE_403_HTML), {}),
            "403 with the sign of a lost access": (lambda h: h.send_body(403, SKEIN_403_BODY.encode()), {}),
            "404": (lambda h: h.send_body(404, b"nope"), {}),
            "timeout": (lambda h: h.send_body(200, body),
                        {"PYTHONPATH": os.path.abspath(SITE_DIR), "SKEIN_TEST_SITE": "1",
                         "SKEIN_TEST_URLOPEN_TIMEOUT": "1"}),
            "body cut after 200 headers": (lambda h: h.send_body(200, body, declared_len=len(body) + 500), {}),
        }
        for case, (script, site) in cases.items():
            with self.subTest(case=case):
                srv = LoaderServer(script) if script else None
                tok = loader_token_dir()
                before = dir_snapshot(tok)
                try:
                    rc, lines, err, _ = run_loader(srv.url() if srv else closed_port_url(), site_env=site,
                                                   token_file=tok)
                finally:
                    if srv:
                        srv.stop()
                self.assert_single_stop_line(lines, "server_unreachable", "paused")
                self.assertEqual(rc, 1)
                # The token and the state with its kept rest stay as they were.
                self.assertEqual(dir_snapshot(tok), before)
                self.assertFalse(os.path.exists(marker), "a body that was not fully received was executed")
                self.assertNotIn("Traceback", "".join(json.dumps(l) for l in lines))
        with self.subTest(case="401 on the same directory"):
            # The control: 401 still ends the monitor with its file fate.
            srv = LoaderServer(lambda h: h.send_body(401, b'{"error":"unauthenticated"}'))
            tok = loader_token_dir()
            try:
                rc, lines, err, _ = run_loader(srv.url(), token_file=tok)
            finally:
                srv.stop()
            self.assert_single_stop_line(lines, "token_expired", "closed", 401)
            self.assertEqual(rc, 0, err)
            self.assertIsNone(dir_snapshot(tok), "the token directory was kept")

    def test_the_runner_download_carries_the_user_agent_and_the_key(self):
        # SC-001, client 3 of 4: the request for the runner carries
        # User-Agent skein-monitor/1 and, beside it, the monitor token.
        seen = []

        def capture(h):
            seen.append((h.headers.get("User-Agent"), h.headers.get("X-Skein-Api-Key")))
            h.send_body(503, b"")
        srv = LoaderServer(capture)
        try:
            rc, lines, err, _ = run_loader(srv.url())
        finally:
            srv.stop()
        self.assert_single_stop_line(lines, "server_unreachable", "paused")
        self.assertEqual(seen, [("skein-monitor/1", LOADER_TOKEN)])

    def test_a_403_whose_body_is_held_stops_on_its_headers(self):
        # US-4, D-6: the loader decides a 403 on its headers. The body is held
        # until the loader has printed its stop line and exited; the request
        # timeout is past the guard, so only the headers can end it.
        loader = served_loader()
        self.assertEqual(loader.count(LOADER_FETCH_TIMEOUT), 1)
        loader = loader.replace(LOADER_FETCH_TIMEOUT, LOADER_FETCH_TIMEOUT_PAST_GUARD)
        headers_sent = threading.Event()
        body_sent = threading.Event()
        release = threading.Event()
        self.addCleanup(release.set)
        body = SKEIN_403_BODY.encode()

        def held(h):
            h.send_response(403)
            h.send_header("Content-Type", "application/json")
            h.send_header("Content-Length", str(len(body)))
            h.end_headers()
            h.wfile.flush()
            headers_sent.set()
            # Held past the guard: a loader that waits for the body cannot
            # print its line or exit before the test fails.
            release.wait(LOADER_GUARD_SEC * 2)
            try:
                h.wfile.write(body)
                h.wfile.flush()
            except OSError:
                pass
            body_sent.set()
        srv = LoaderServer(held)
        self.addCleanup(srv.stop)
        tok = loader_token_dir()
        before = dir_snapshot(tok)
        loader_path = os.path.join(make_tmpdir(prefix="skein-loader-"), "loader.py")
        with open(loader_path, "w") as fh:
            fh.write(loader)
        run = StreamedRun([sys.executable, loader_path], loader_env(srv.url(), tok))
        self.addCleanup(run.kill)
        line = run.wait_line(lambda doc: "reason" in doc, LOADER_GUARD_SEC)
        # The line answers the 403 the server sent, not a failure to connect.
        self.assertTrue(headers_sent.is_set(), "the stop line came before the 403 headers were sent")
        self.assertEqual((line["event"], line["reason"]), ("paused", "server_unreachable"))
        # The loader exits and its streams end while the body is still held.
        rc, lines, err = run.finish(LOADER_GUARD_SEC)
        self.assertFalse(body_sent.is_set(), "the body was sent before the loader exited")
        release.set()
        self.assert_single_stop_line(lines, "server_unreachable", "paused")
        self.assertEqual(rc, 1, err)
        self.assertEqual(dir_snapshot(tok), before)

    def test_stopped_by_signal_while_downloading(self):
        for sig in (signal.SIGTERM, signal.SIGINT):
            with self.subTest(signal=sig.name):
                arrived = threading.Event()
                release = threading.Event()

                def hold(h):
                    arrived.set()
                    release.wait(timeout=30)
                    h.send_body(200, b"pass\n")

                srv = LoaderServer(hold)
                try:
                    rc, lines, err, tok = run_loader(srv.url(), signal_when=arrived, sig=sig)
                finally:
                    release.set()
                    srv.stop()
                self.assert_single_stop_line(lines, "stopped", "paused")
                self.assertEqual(rc, 0)
                self.assertTrue(os.path.exists(tok))

    def test_runner_other_than_the_minted_one_is_not_run(self):
        # The digest comes from the mint; a body that does not match it —
        # tampered with, or served by an updated server — is never executed.
        marker_dir = make_tmpdir(prefix="skein-loader-mark-")
        marker = os.path.join(marker_dir, "executed")
        body = ('open(%r, "w").write("x")\n' % marker).encode()
        srv = LoaderServer(lambda h: h.send_body(200, body))
        try:
            rc, lines, err, tok = run_loader(srv.url(), runner=b"the minted runner\n")
        finally:
            srv.stop()
        self.assert_single_stop_line(lines, "runner_mismatch", "closed")
        self.assertEqual(rc, 1)
        self.assertFalse(os.path.exists(marker), "a runner with another digest was executed")
        self.assertFalse(os.path.exists(tok))

    def test_missing_runner_digest_is_misconfigured(self):
        srv = LoaderServer(lambda h: h.send_body(200, b"pass\n"))
        try:
            rc, lines, err, tok = run_loader(srv.url(), extra_env={"SKEIN_RUNNER_SHA256": ""})
        finally:
            srv.stop()
        self.assert_single_stop_line(lines, "misconfigured", "closed")
        self.assertEqual(rc, 1)
        self.assertEqual(srv.script_hits, 0)

    def test_redirect_is_not_followed(self):
        # A 3xx from the script door must neither carry the token to the
        # Location host nor run what that host serves.
        elsewhere = LoaderServer(lambda h: h.send_body(200, b"pass\n"))
        srv = LoaderServer(lambda h: (h.send_response(302),
                                      h.send_header("Location", elsewhere.url() + h.path),
                                      h.send_header("Content-Length", "0"),
                                      h.end_headers()))
        try:
            rc, lines, err, tok = run_loader(srv.url())
        finally:
            srv.stop()
            elsewhere.stop()
        self.assert_single_stop_line(lines, "server_unreachable", "paused")
        self.assertEqual(rc, 1)
        self.assertEqual(srv.script_hits, 1)
        self.assertEqual(elsewhere.script_hits, 0, "the loader followed the redirect")

    def test_internal_error_in_the_body(self):
        body = b'raise RuntimeError("body is broken")\n'
        srv = LoaderServer(lambda h: h.send_body(200, body))
        try:
            rc, lines, err, tok = run_loader(srv.url(), runner=body)
        finally:
            srv.stop()
        self.assert_single_stop_line(lines, "internal_error", "paused")
        self.assertEqual(rc, 1)
        self.assertTrue(os.path.exists(tok))
        self.assertIn("Traceback", err)
        self.assertIn("RuntimeError", err)


@subprocess_runner
class LoaderRunnerHandoverTest(StopLineAssertions, unittest.TestCase):
    """Row 50: after exec the runner owns the stop protocol — one stop line,
    the token file's fate by the runner's row of the table."""

    def _serve_runner(self, poll=None):
        body = render_runner(poll_sec=1).encode()
        return LoaderServer(lambda h: h.send_body(200, body), poll)

    def test_signal_in_the_working_phase(self):
        for sig in (signal.SIGTERM, signal.SIGINT):
            with self.subTest(signal=sig.name):
                polled = threading.Event()

                def poll(h):
                    polled.set()
                    h.send_body(200, json.dumps(EMPTY).encode())

                srv = self._serve_runner(poll)
                try:
                    rc, lines, err, tok = run_loader(srv.url(), signal_when=polled, sig=sig)
                finally:
                    srv.stop()
                self.assert_single_stop_line(lines, "stopped", "paused")
                self.assertEqual(lines[0].get("event"), "monitor_started")
                self.assertEqual(rc, 0)
                self.assertTrue(os.path.exists(tok))

    def test_signal_during_the_runner_start_up(self):
        # Before the runner installs its handlers (its module imports) the
        # loader's handler answers; right after it installs them, the
        # runner's own start-up does. Either way: one "stopped", exit 0.
        for case, hooks in (("runner module imports", {"SKEIN_TEST_SIGNAL_ON_IMPORT": "subprocess"}),
                            ("runner handler just installed", {"SKEIN_TEST_SIGNAL_AFTER_HANDLER": "_on_signal"})):
            with self.subTest(case=case):
                srv = self._serve_runner()
                try:
                    rc, lines, err, tok = run_loader(srv.url(), site_env=site_with(**hooks))
                finally:
                    srv.stop()
                self.assert_single_stop_line(lines, "stopped", "paused")
                self.assertEqual(rc, 0, err)
                self.assertTrue(os.path.exists(tok))
                self.assertNotIn("Traceback", err)

    def test_internal_error_of_the_runner(self):
        srv = self._serve_runner()
        try:
            rc, lines, err, tok = run_loader(srv.url(), site_env={
                "PYTHONPATH": os.path.abspath(SITE_DIR), "SKEIN_TEST_SITE": "1", "SKEIN_TEST_RANDOM": "raise"})
        finally:
            srv.stop()
        self.assert_single_stop_line(lines, "internal_error", "paused")
        self.assertEqual(rc, 1)
        self.assertTrue(os.path.exists(tok))

    def test_401_in_the_working_phase(self):
        srv = self._serve_runner(lambda h: h.send_body(401, b'{"error":"unauthenticated"}'))
        try:
            rc, lines, err, tok = run_loader(srv.url())
        finally:
            srv.stop()
        self.assert_single_stop_line(lines, "token_expired", "closed", 401)
        self.assertEqual(rc, 0)
        self.assertFalse(os.path.exists(tok))


# ---------------------------------------------------------------------------
# Rows 43–47 (US-4, INV-12 runner side, INV-13, INV-4): one runner per token
# file, the root-closed exit, restart of the same environment.
# ---------------------------------------------------------------------------


class LiveRunner:
    """A runner subprocess on a given token path, its stdout and stderr
    streamed while it runs (the stream seam of the subprocess scenarios).

    render: the substitutions of the rendered body (harness.render_parts:
    poll_sec, stall_sec, limit_sec, ...). wait_for waits for a stdout line;
    wait_until for a condition over the lines of stdout and stderr read so
    far; stop ends the process when the test has seen its outcome. A wait
    that reaches its guard timeout fails the test: it is never an
    outcome."""

    def __init__(self, url, token_path, site_env=None, **render):
        tmpdir = make_tmpdir(prefix="skein-live-")
        self.runner_path = os.path.join(tmpdir, "runner.py")
        render.setdefault("poll_sec", 1)
        with open(self.runner_path, "w") as fh:
            fh.write(render_runner(**render))
        env = dict(os.environ)
        env.pop("SKEIN_EXCLUDE_SESSION", None)
        env.update({"SKEIN_PUBLIC_URL": url, "SKEIN_TOKEN_FILE": token_path, "SKEIN_ISSUE": ROOT})
        if site_env:
            env.update(site_env)
        self.proc = subprocess.Popen([sys.executable, self.runner_path], stdout=subprocess.PIPE,
                                     stderr=subprocess.PIPE, text=True, env=env)
        self.lines = []
        self.queue = queue.Queue()
        self.err = []
        # Every line of each stream as read, before any parsing, and what
        # went wrong in a reader (a stdout line that is not JSON, an
        # exception): the test sees both.
        self.raw_out = []
        self.raw_err = []
        self.reader_errors = []
        self.out_done = threading.Event()
        self.err_done = threading.Event()
        threading.Thread(target=self._pump, daemon=True).start()
        threading.Thread(target=self._pump_err, daemon=True).start()

    def _pump(self):
        try:
            for line in self.proc.stdout:
                self.raw_out.append(line)
                try:
                    obj = json.loads(line)
                except ValueError as exc:
                    self.reader_errors.append("stdout line is not JSON (%s): %r" % (exc, line))
                    continue
                self.lines.append(obj)
                self.queue.put(obj)
        except Exception as exc:
            self.reader_errors.append("stdout reader: %r" % (exc,))
        finally:
            self.queue.put(None)
            self.out_done.set()

    def _pump_err(self):
        try:
            for line in self.proc.stderr:
                self.raw_err.append(line)
                self.err.append(line.rstrip("\n"))
        except Exception as exc:
            self.reader_errors.append("stderr reader: %r" % (exc,))
        finally:
            self.err_done.set()

    def raw(self):
        """Everything both streams carried, as read."""
        return "".join(self.raw_out) + "".join(self.raw_err)

    def check_readers(self):
        """Fail the test with what went wrong in a reader, if anything."""
        if self.reader_errors:
            raise AssertionError("the seam's readers failed: %r" % self.reader_errors)

    def wait_until(self, cond, timeout=SEAM_GUARD_SEC):
        """Wait until cond() - over self.lines and self.err as read so far -
        gives a true value, and return it. The end of both streams without
        it, the guard timeout or a failed reader fails the test."""
        deadline = time.monotonic() + timeout
        while True:
            self.check_readers()
            ended = self.out_done.is_set() and self.err_done.is_set()
            value = cond()
            if value:
                return value
            if ended:
                raise AssertionError("the runner ended before the awaited lines; stdout %r, stderr %r"
                                     % (self.lines, self.err))
            if time.monotonic() >= deadline:
                raise AssertionError("the guard timeout of the seam ran out; stdout %r, stderr %r"
                                     % (self.lines, self.err))
            _real_sleep(0.02)

    def events(self, event):
        """A condition of wait_until: the stdout lines of this event read so
        far."""
        return lambda: [line for line in self.lines if line.get("event") == event]

    def stderr_with(self, text):
        """A condition of wait_until: the stderr lines read so far that
        contain text."""
        return lambda: [line for line in self.err if text in line]

    def stop(self, timeout=SEAM_GUARD_SEC):
        """End the process the test has seen enough of and wait for the end
        of both streams; a stream that does not end within the guard
        timeout, or a failed reader, fails the test."""
        self.kill()
        if not (self.out_done.wait(timeout) and self.err_done.wait(timeout)):
            raise AssertionError("the runner's streams did not end; stdout %r, stderr %r"
                                 % (self.raw_out, self.raw_err))
        self.check_readers()

    def wait_for(self, pred, timeout=20):
        deadline = time.monotonic() + timeout
        while True:
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                raise AssertionError("timed out; lines so far: %r" % self.lines)
            obj = self.queue.get(timeout=remaining)
            if obj is None:
                raise AssertionError("runner exited; lines: %r" % self.lines)
            if pred(obj):
                return obj

    def wait_exit(self, timeout=20):
        rc = self.proc.wait(timeout=timeout)
        _real_sleep(0.1)  # let the pumps drain
        return rc

    def kill(self):
        if self.proc.poll() is None:
            self.proc.kill()
            self.proc.wait()


def is_event(name):
    return lambda o: o.get("event") == name


def notification_for(nid):
    return lambda o: o.get("event") == "notification" and o["notification"].get("commentId") == "c-%d" % nid


def fresh_token(dirpath, name="tok"):
    path = os.path.join(dirpath, name)
    with open(path, "w") as fh:
        fh.write("skm_" + "e" * 43)
    os.chmod(path, 0o600)
    return path


# ---------------------------------------------------------------------------
# A 403 an edge in front of Skein answers (D-2, D-4 path 1, SC-002 - SC-004,
# SC-008): no visibility-lost sign, a transient failure.
# ---------------------------------------------------------------------------

# The marker in every body that is not the sign: it must reach no line of the
# monitor, stdout or stderr.
EDGE_MARKER = "EDGE-403-MARKER"
EDGE_HTML = ("<html><body><h1>403 Forbidden</h1>%s</body></html>" % EDGE_MARKER).encode("ascii")
SEED_CURSOR = {"ts": "2026-01-01T00:00:01Z", "id": 1}


def comment(nid):
    return {"id": nid, "type": "comment.created", "commentId": "c-%d" % nid}


def page_of(ids, cursor_id):
    return {"notifications": [comment(i) for i in ids],
            "cursor": {"ts": "2026-01-01T00:00:%02dZ" % cursor_id, "id": cursor_id}}


class TransientEdge403Test(unittest.TestCase):
    """Matrix rows 18 (the legacy run; its JournalSink run is in
    modes_stream_test.py) and 19: on the working loop of a monitor without
    client a 403 without the sign is a transient failure - no stop, no
    "access lost", the token, the cursor and the state stay; one degraded
    poll_failing with lastStatus 403 after the threshold, a stderr line with
    the status per failure, the wait growing to the ceiling; recovered and
    the events after the cursor, once each, after the first page."""

    T = 30
    SERIES = 8

    def run_series(self, seed, pages, last_request):
        """A legacy run: SERIES edge 403s, then the pages by since_id, until
        the server saw last_request polls. Returns (rc, lines, stderr text,
        fake time, requests, problems the series made, whether the token
        stayed, the runner module)."""
        mod = load_runner(poll_sec=1, ceiling_sec=10, limit_sec=15, stall_sec=self.T)
        problems = []

        def respond(h, qs):
            if len(h.server.requests) <= self.SERIES:
                h.send_raw(403, EDGE_HTML)
                return
            since = (qs.get("since_id") or [None])[0]
            h.send_json(200, pages.get(since) or page_of([], int(since)))

        srv = ScriptedServer(respond)
        streams = {}
        try:
            with runner_env(srv.url()) as token_path:
                seed(mod, token_path)
                seeded = state_bytes(mod, token_path)

                def on_sleep(ft):
                    if len(srv.requests) <= self.SERIES:
                        if not os.path.exists(token_path):
                            problems.append("token gone")
                        if state_bytes(mod, token_path) != seeded:
                            problems.append("state changed")
                    if len(srv.requests) >= last_request:
                        raise StopRun()
                ft = FakeTime(on_sleep=on_sleep)
                rc, lines = run_in_process(mod, ft, streams=streams)
                kept = os.path.exists(token_path)
        finally:
            srv.stop()
        return rc, lines, streams["err"].getvalue(), ft, srv.requests, problems, kept, mod

    def test_a_series_neither_stops_nor_changes_the_state_and_resumes_after_the_cursor(self):
        rest = [comment(5), comment(6)]
        cases = (
            # The kept rest of a page: the first page only keeps the
            # boundary, the rest goes first, then the poll after its cursor.
            ("kept rest", lambda mod, tok: mod.save_remainder(tok, SEED_CURSOR, rest, page_of([], 6)["cursor"], False),
             {"1": page_of([], 1), "6": page_of([7], 7)}, ["c-5", "c-6", "c-7"], "6"),
            ("fixed outcome", lambda mod, tok: mod.save_page_outcomes(tok, SEED_CURSOR, {"3": "queued"}, set(), {"3"}),
             {"1": page_of([4], 4), "4": page_of([5], 5)}, ["c-4", "c-5"], "4"),
        )
        for name, seed, pages, delivered, after in cases:
            with self.subTest(seed=name):
                rc, lines, err, ft, requests, problems, kept, mod = self.run_series(seed, pages, self.SERIES + 3)
                self.assertIsNone(rc, "run() returned during the series")
                self.assertEqual(problems, [])
                self.assertTrue(kept, "the token went")
                self.assertFalse([l for l in lines if l.get("event") in STOP_EVENTS], lines)
                degraded = events(lines, "degraded")
                self.assertEqual([(l["cause"], l["lastStatus"]) for l in degraded], [("poll_failing", 403)], lines)
                self.assertGreater(degraded[0]["failingForSec"], self.T)
                self.assertEqual(len(events(lines, "recovered")), 1, lines)
                # Every poll of the series and the first page at the seeded
                # cursor; the next one after the page's cursor.
                for qs in requests[:self.SERIES + 1]:
                    self.assertEqual(qs.get("since_id"), ["1"])
                self.assertEqual(requests[self.SERIES + 1].get("since_id"), [after])
                # The waits of poll_sec=1, ceiling_sec=10: doubled from the
                # interval, capped at the ceiling; one stderr line with the
                # status 403 per failure, nothing of the body.
                waits = [2.0, 4.0, 8.0, 10.0, 10.0, 10.0, 10.0, 10.0]
                self.assertEqual(ft.sleeps[:self.SERIES], waits)
                failures = [l for l in err.splitlines() if "failure" in l]
                self.assertEqual(len(failures), self.SERIES, failures)
                for line, wait in zip(failures, waits):
                    self.assertIn("status=403", line)
                    self.assertIn("%.1fs" % wait, line)
                self.assertNotIn(EDGE_MARKER, err)
                self.assertNotIn(EDGE_MARKER, json.dumps(lines))
                self.assertEqual([n["notification"]["commentId"] for n in events(lines, "notification")], delivered)

    def test_a_start_without_a_cursor_after_a_403_then_the_sign_in_the_same_series(self):
        # Row 19: no saved cursor; the first answer is an edge 403, the
        # next a page; later an edge 403 again, then Skein's 403.
        def respond(h, qs):
            n = len(h.server.requests)
            if n in (1, 3):
                h.send_raw(403, EDGE_HTML)
            elif n == 2:
                h.send_json(200, page_of([], 5))
            else:
                h.send_raw(403, SIGN)

        srv = ScriptedServer(respond)
        try:
            mod = load_runner(poll_sec=1, ceiling_sec=10, limit_sec=15, stall_sec=600)
            with runner_env(srv.url()) as token_path:
                rc, lines = run_in_process(mod, FakeTime(budget=3600))
                kept = os.path.exists(token_path)
        finally:
            srv.stop()
        self.assertEqual(rc, 0, "the sign after an edge 403 did not stop the runner: %r" % lines)
        self.assertEqual(len(srv.requests), 4)
        # The edge 403 moved no cursor: the poll after it has none, the polls after it go from its cursor.
        self.assertNotIn("since_id", srv.requests[0])
        self.assertNotIn("since_id", srv.requests[1])
        self.assertEqual(srv.requests[2].get("since_id"), ["5"])
        self.assertEqual(srv.requests[3].get("since_id"), ["5"])
        stops = [l for l in lines if l.get("event") in STOP_EVENTS]
        self.assertEqual([(l["event"], l["reason"], l["status"]) for l in stops], [("closed", "visibility_lost", 403)])
        self.assertIs(stops[0], lines[-1])
        self.assertFalse(kept, "the token stayed after the sign")


def state_bytes(mod, token_path):
    """The state file of the token as it is on disk, or None."""
    try:
        with open(mod.state_file_path(token_path), "rb") as fh:
            return fh.read()
    except FileNotFoundError:
        return None


def edge_url(server):
    """The base URL of a RawServer (its url() is the poll URL)."""
    return "http://127.0.0.1:%d" % server.sock.getsockname()[1]


def http_answer(status, body, content_type=b"application/json", length=None):
    """The bytes of an HTTP answer; length overrides the Content-Length."""
    reason = {200: b"OK", 401: b"Unauthorized", 403: b"Forbidden"}[status]
    return (b"HTTP/1.1 %d %s\r\nContent-Type: %s\r\nContent-Length: %d\r\nConnection: close\r\n\r\n"
            % (status, reason, content_type, len(body) if length is None else length)) + body


def wait_requests(server, count, timeout=SEAM_GUARD_SEC):
    """Wait until the server has seen count requests; the guard timeout
    fails the test."""
    deadline = time.monotonic() + timeout
    while len(server.requests) < count:
        if time.monotonic() >= deadline:
            raise AssertionError("the guard timeout ran out at %d requests" % len(server.requests))
        _real_sleep(0.05)


@subprocess_runner
class StopOnTheSignTest(StopLineAssertions, unittest.TestCase):
    """Matrix row 25 (SC-003, path 1, subprocess): the sign with another
    member stops visibility_lost and deletes the token; a body whose
    "error" repeats has no sign - the runner polls on (the next request
    reaches the server) and prints no stop line; 401 as before."""

    def live(self, respond):
        srv = ScriptedServer(respond)
        self.addCleanup(srv.stop)
        tmpdir = make_tmpdir(prefix="skein-sign-")
        token_path = place_token(tmpdir, "skm_" + "s" * 43)
        runner = LiveRunner(srv.url(), token_path, poll_sec=1, ceiling_sec=2, stall_sec=600)
        self.addCleanup(runner.kill)
        return srv, runner, token_path

    def test_the_sign_with_another_member_and_401_stop(self):
        for body, status, reason in ((b'{"error":"visibility_lost","detail":"hidden"}', 403, "visibility_lost"),
                                     (b'{"error":"unauthenticated"}', 401, "token_expired")):
            with self.subTest(status=status):
                srv, runner, token_path = self.live(lambda h, qs, b=body, s=status: h.send_raw(s, b))
                self.assertEqual(runner.wait_exit(), 0)
                runner.stop()
                self.assert_single_stop_line(runner.lines, reason, "closed", status)
                self.assertFalse(os.path.exists(token_path))

    def test_a_repeated_error_member_is_no_sign(self):
        for body in (b'{"error":"visibility_lost","error":"forbidden"}',
                     b'{"error":"forbidden","error":"visibility_lost"}'):
            with self.subTest(body=body):
                srv, runner, token_path = self.live(lambda h, qs, b=body: h.send_raw(403, b))
                # The end of the scenario: the next poll reaches the server.
                wait_requests(srv, 2)
                runner.stop()
                self.assertFalse([l for l in runner.lines if "reason" in l], runner.lines)
                self.assertTrue(os.path.exists(token_path))
                self.assertTrue([l for l in runner.err if "status=403" in l], runner.err)


@subprocess_runner
class EdgeBodyTest(unittest.TestCase):
    """Matrix rows 34 and 35 (SC-008, NF "no body in the output"): the real
    executor and poll_once against 403 bodies that are not the sign. Each is
    a transient failure: degraded with lastStatus 403, no stop and no
    internal_error, then a page and recovered; the marker of the body
    reaches neither stdout nor stderr."""

    def live(self, server, **render):
        tmpdir = make_tmpdir(prefix="skein-edge-")
        token_path = place_token(tmpdir, "skm_" + "h" * 43)
        runner = LiveRunner(edge_url(server), token_path, **render)
        self.addCleanup(runner.kill)
        return runner, token_path

    def assert_no_marker(self, runner):
        # Over the raw lines of both streams, read to their end (stop).
        self.assertNotIn(EDGE_MARKER, runner.raw())

    def test_a_held_body_is_the_403_that_crosses_the_threshold(self):
        # Row 34: an edge 403 opens the series; the next 403 sends its head
        # and holds its body past the request limit, which is longer than
        # the stall threshold: that answer crosses it.
        body = b"<html>" + EDGE_MARKER.encode("ascii") + b"</html>"
        # The held body and the page after it go only once the test allows
        # them; a guard timeout is an error of the fixture, which then sends
        # nothing; at the end of the test the held answers close unsent.
        allow = threading.Event()
        closing = []
        fixture_errors = []

        def allowed(what):
            if not allow.wait(SEAM_GUARD_SEC):
                fixture_errors.append("the guard timeout ran out holding %s" % what)
                return False
            return not closing

        def respond(server, conn):
            n = len(server.heads)
            if n == 1:
                conn.sendall(http_answer(403, EDGE_HTML, b"text/html"))
            elif n == 2:
                conn.sendall(http_answer(403, b"", b"text/html", length=len(body)))
                if allowed("the body of the second 403"):
                    try:
                        conn.sendall(body)
                    except OSError:
                        pass
            elif allowed("the page of request %d" % n):
                conn.sendall(http_answer(200, json.dumps(EMPTY).encode("ascii")))
        server = RawServer(respond)
        self.addCleanup(server.stop)
        self.addCleanup(allow.set)
        self.addCleanup(closing.append, True)
        runner, token_path = self.live(server, poll_sec=1, ceiling_sec=2, stall_sec=2, limit_sec=5)
        # The second line about a failure is the held answer's: before its
        # body is released, with its status, not 0; the degraded line it
        # gave carries the same.
        failures = runner.wait_until(lambda: runner.stderr_with("transient poll failure")()[1:2])
        self.assertIn("status=403", failures[0])
        degraded = runner.wait_until(runner.events("degraded"))
        self.assertEqual([(l["cause"], l["lastStatus"]) for l in degraded], [("poll_failing", 403)])
        self.assertEqual(runner.events("recovered")(), [])
        allow.set()
        runner.wait_until(runner.events("recovered"))
        runner.stop()
        self.assertEqual(fixture_errors, [])
        self.assertFalse([l for l in runner.lines if "reason" in l], runner.lines)
        self.assertTrue(os.path.exists(token_path))
        self.assert_no_marker(runner)

    def test_bodies_that_are_not_the_sign(self):
        # Row 35: each body carries the whole sign and the marker. The
        # first two are a valid document with the sign, the marker in
        # another member: whole and within the limit, it would be the sign.
        marker = EDGE_MARKER.encode("ascii")
        document = SIGN[:-1] + b',"m":"' + marker + b'"}'
        self.assertEqual(json.loads(document.decode("ascii"))["error"], "visibility_lost")
        over = document + b" " * (BODY_LIMIT + 1 - len(document))
        self.assertEqual(len(over), BODY_LIMIT + 1)
        bodies = (
            ("a valid document over the limit", http_answer(403, over)),
            ("a valid document cut short", http_answer(403, document, length=len(document) + 100)),
            ("not UTF-8", http_answer(403, SIGN[:-1] + b',"m":"\xff' + marker + b'"}')),
            ("NaN beside the sign", http_answer(403, SIGN[:-1] + b',"n":NaN,"m":"' + marker + b'"}')),
        )

        def respond(server, conn):
            n = len(server.heads)
            if n <= len(bodies):
                conn.sendall(bodies[n - 1][1])
            else:
                conn.sendall(http_answer(200, json.dumps(EMPTY).encode("ascii")))
        server = RawServer(respond)
        self.addCleanup(server.stop)
        # The threshold (1 s) is crossed within the series: the waits are 1
        # to 2 s each.
        runner, token_path = self.live(server, poll_sec=1, ceiling_sec=2, stall_sec=1, limit_sec=5)
        runner.wait_until(runner.events("recovered"))
        degraded = runner.events("degraded")()
        self.assertEqual([(l["cause"], l["lastStatus"]) for l in degraded], [("poll_failing", 403)])
        runner.stop()
        self.assertGreater(len(server.heads), len(bodies))
        self.assertEqual(len([t for t in runner.err if "transient poll failure status=403" in t]), len(bodies))
        self.assertFalse([l for l in runner.lines if "reason" in l], runner.lines)
        self.assertNotIn("internal_error", json.dumps(runner.lines))
        self.assertTrue(os.path.exists(token_path))
        self.assert_no_marker(runner)


@subprocess_runner
class OneRunnerTest(StopLineAssertions, unittest.TestCase):
    """Row 43 (INV-13, R9, US-4 "one runner", SC-006) — POSIX."""

    def test_second_runner_on_the_same_file_stops_as_duplicate(self):
        srv = PushServer()
        tmpdir = make_tmpdir(prefix="skein-lock-")
        token = fresh_token(tmpdir)
        link = os.path.join(tmpdir, "symlink")
        os.symlink(token, link)
        hard = os.path.join(tmpdir, "hardlink")
        os.link(token, hard)
        first = LiveRunner(srv.url(), token)
        runners = [first]
        try:
            first.wait_for(is_event("monitor_started"))
            before = (open(token).read(), os.stat(token).st_mtime_ns)
            # A symlink is not opened at all (O_NOFOLLOW: the token file may
            # not be swapped for a link to somewhere else).
            with self.subTest(path="symlink"):
                second = LiveRunner(srv.url(), link)
                runners.append(second)
                self.assertEqual(second.wait_exit(), 1)
                self.assert_single_stop_line(second.lines, "token_file_missing", "closed")
                self.assertTrue(os.path.islink(link), "the symlink was touched")
            for path in (token, hard):
                with self.subTest(path=os.path.basename(path)):
                    second = LiveRunner(srv.url(), path)
                    runners.append(second)
                    rc = second.wait_exit()
                    self.assertEqual(rc, 0)
                    self.assertEqual(len(second.lines), 1, second.lines)
                    self.assert_single_stop_line(second.lines, "already_running", "duplicate")
                    self.assertNotIn("Traceback", "\n".join(second.err))
                    self.assertEqual((open(token).read(), os.stat(token).st_mtime_ns), before,
                                     "the second runner touched the token file")
            nid = srv.push()
            first.wait_for(notification_for(nid))
            self.assertIsNone(first.proc.poll(), "the first runner stopped")

            other = LiveRunner(srv.url(), fresh_token(tmpdir, "other"))
            runners.append(other)
            other.wait_for(is_event("monitor_started"))
            nid = srv.push()
            other.wait_for(notification_for(nid))
        finally:
            for r in runners:
                r.kill()
            srv.stop()


@subprocess_runner
class NoFileLocksTest(unittest.TestCase):
    """Row 44 (INV-13 on a platform without fcntl, maintainers' decision)."""

    def test_runs_without_the_lock_and_says_so_once(self):
        srv = PushServer()
        tmpdir = make_tmpdir(prefix="skein-nolock-")
        token = fresh_token(tmpdir)
        site = {"PYTHONPATH": os.path.abspath(SITE_DIR), "SKEIN_TEST_SITE": "1", "SKEIN_TEST_NO_FCNTL": "1"}
        first = LiveRunner(srv.url(), token, site)
        second = None
        try:
            first.wait_for(is_event("monitor_started"))
            nid = srv.push()
            first.wait_for(notification_for(nid))
            second = LiveRunner(srv.url(), token, site)
            second.wait_for(is_event("monitor_started"))
            nid = srv.push()
            second.wait_for(notification_for(nid))
            self.assertIsNone(first.proc.poll())
            self.assertFalse(events(first.lines, "paused"), first.lines)
            self.assertEqual(len(first.err), 1, "want exactly one diagnostic line: %r" % first.err)
        finally:
            first.kill()
            if second:
                second.kill()
            srv.stop()


@subprocess_runner
class LockFailureTest(unittest.TestCase):
    """A flock failure other than «held by another runner» (ENOLCK, EINVAL on a
    filesystem without flock) is not a reason to stop: one diagnostic line on
    stderr and the runner works unlocked (plan, "Platform without fcntl")."""

    def test_flock_error_runs_unlocked(self):
        import errno
        srv = PushServer()
        token = fresh_token(make_tmpdir(prefix="skein-flockerr-"))
        runner = LiveRunner(srv.url(), token, site_with(SKEIN_TEST_FLOCK_ERRNO=str(errno.ENOLCK)))
        try:
            runner.wait_for(is_event("monitor_started"))
            nid = srv.push()
            runner.wait_for(notification_for(nid))
            self.assertIsNone(runner.proc.poll())
            self.assertFalse([l for l in runner.lines if "reason" in l], runner.lines)
            self.assertEqual(len(runner.err), 1, "want exactly one diagnostic line: %r" % runner.err)
        finally:
            runner.kill()
            srv.stop()


class RootClosedTest(StopLineAssertions, unittest.TestCase):
    """Row 45 (US-4 "root closure", INV-12 runner side, SC-007(g))."""

    def _run(self, respond, stop_after=6):
        def on_sleep(ft):
            if len(srv.requests) >= stop_after:
                raise StopRun()

        srv = ScriptedServer(respond)
        try:
            mod = load_runner(poll_sec=1, ceiling_sec=10, limit_sec=15, stall_sec=600)
            with runner_env(srv.url()) as token_path:
                rc, lines = run_in_process(mod, FakeTime(on_sleep=on_sleep))
                exists = os.path.exists(token_path)
        finally:
            srv.stop()
        return rc, lines, exists

    def test_page_then_root_closed(self):
        def respond(h, qs):
            h.send_json(200, {"notifications": [{"id": 1, "type": "comment.created", "commentId": "c-1"},
                                                {"id": 2, "type": "issue.closed"}],
                              "cursor": {"ts": "2026-01-01T00:00:01Z", "id": 2}, "rootClosed": True})

        rc, lines, exists = self._run(respond)
        self.assertEqual([l["notification"]["type"] for l in events(lines, "notification")],
                         ["comment.created", "issue.closed"])
        self.assert_single_stop_line(lines, "root_closed", "closed")
        self.assertEqual(rc, 0)
        self.assertFalse(exists, "token file kept after root_closed")

    def test_false_or_absent_flag_keeps_working(self):
        for flag in (False, None):
            with self.subTest(rootClosed=flag):
                def respond(h, qs, flag=flag):
                    page = {"notifications": [], "cursor": {"ts": "2026-01-01T00:00:01Z", "id": 1}}
                    if flag is not None:
                        page["rootClosed"] = flag
                    h.send_json(200, page)

                rc, lines, exists = self._run(respond)
                self.assertIsNone(rc, "the runner stopped without rootClosed: %r" % lines)
                self.assertTrue(exists)

    def test_rejected_cursor_then_root_closed_keeps_the_order(self):
        def respond(h, qs):
            n = len(h.server.requests)
            if n == 1:
                h.send_json(200, {"notifications": [], "cursor": {"ts": "2026-01-01T00:00:01Z", "id": 3}})
            elif "since_id" in qs:
                h.send_json(400, {"error": "invalid_cursor"})
            else:
                h.send_json(200, {"notifications": [], "cursor": {"ts": "2026-01-01T00:00:02Z", "id": 4},
                                  "rootClosed": True})

        rc, lines, exists = self._run(respond)
        self.assert_single_stop_line(lines, "root_closed", "closed")
        degraded = [i for i, l in enumerate(lines) if l.get("event") == "degraded"]
        self.assertEqual(len(degraded), 1, lines)
        self.assertEqual(lines[degraded[0]].get("cause"), "cursor_reset")
        self.assertLess(degraded[0], len(lines) - 1, "degraded must come before root_closed")
        self.assertEqual(rc, 0)
        self.assertFalse(exists)


@subprocess_runner
class RestartTest(unittest.TestCase):
    """Row 46 (US-4 "restart", SC-006, INV-4) and row 47 (token file
    deleted from outside)."""

    def test_restart_after_sigterm_and_after_sigkill(self):
        for how in ("SIGTERM", "SIGKILL"):
            with self.subTest(stop=how):
                srv = PushServer()
                token = fresh_token(make_tmpdir(prefix="skein-restart-"))
                first = LiveRunner(srv.url(), token)
                second = None
                try:
                    first.wait_for(is_event("monitor_started"))
                    deadline = time.monotonic() + 10
                    while len(srv.requests) < 2 and time.monotonic() < deadline:
                        _real_sleep(0.05)
                    first.proc.send_signal(getattr(signal, how))
                    first.wait_exit()
                    self.assertTrue(os.path.exists(token), "token file gone after %s" % how)
                    # The cursor the server handed the first runner last (no
                    # event was pushed yet, so every answer carried it).
                    before_stop = str(srv.next_id)
                    # An event of the break: the restart must deliver it once.
                    nid = srv.push()
                    seen = len(srv.requests)
                    second = LiveRunner(srv.url(), token)
                    second.wait_for(is_event("monitor_started"))
                    second.wait_for(notification_for(nid))
                    restart_first = srv.requests[seen]
                    self.assertEqual(restart_first.get("since_id"), [before_stop],
                                     "the restart did not continue the saved cursor")
                    self.assertEqual(restart_first.get("since_ts"), ["2026-01-01T00:00:00Z"])
                    delivered = [l["notification"]["commentId"] for l in first.lines + second.lines
                                 if l.get("event") == "notification"]
                    self.assertEqual(delivered, ["c-%d" % nid], "an event was repeated or lost")
                finally:
                    first.kill()
                    if second:
                        second.kill()
                    srv.stop()

    def test_token_file_deleted_while_running(self):
        srv = PushServer()
        token = fresh_token(make_tmpdir(prefix="skein-gone-"))
        runner = LiveRunner(srv.url(), token)
        try:
            runner.wait_for(is_event("monitor_started"))
            os.remove(token)
            nid = srv.push()
            runner.wait_for(notification_for(nid))
            self.assertFalse([l for l in runner.lines if "reason" in l], runner.lines)
            self.assertIsNone(runner.proc.poll())
        finally:
            runner.kill()
            srv.stop()

@subprocess_runner
class RedirectTest(unittest.TestCase):
    """A 3xx from the poll door is not followed: the token never reaches the
    Location host."""

    def test_poll_redirect_is_not_followed(self):
        elsewhere = ThreadingHTTPServer(("127.0.0.1", 0), _FakeHandler)
        elsewhere.mode = "empty"
        elsewhere.requests = []
        threading.Thread(target=elsewhere.serve_forever, daemon=True).start()
        h = RunnerHarness("redirect", redirect_to="http://127.0.0.1:%d" % elsewhere.server_address[1])
        try:
            h.read_event("monitor_started", timeout=8)
            deadline = time.monotonic() + 20
            while len(h.server.requests) < 2 and time.monotonic() < deadline:
                time.sleep(0.05)
            self.assertGreaterEqual(len(h.server.requests), 2, "the runner did not retry the redirected poll")
            self.assertEqual(elsewhere.requests, [], "the runner followed the redirect")
        finally:
            h.close()
            elsewhere.shutdown()
            elsewhere.server_close()


if __name__ == "__main__":
    unittest.main(verbosity=2)

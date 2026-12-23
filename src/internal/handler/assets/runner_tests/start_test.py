#!/usr/bin/env python3
"""Tests of the working start of client mode (runner/detach.py, run through
runner/core.py#run): matrix rows #37, #38, #39 and the removal of stale
lock files (P-5).

The synchronous process runs in this process, the way the loader runs the
body in client mode; the detached child it starts is a real process that
runs the rendered body and polls a local fake server. The child's pid comes
from a spy on spawn_detached, so a test can stop it with a signal.

Run on its own: python3 internal/handler/assets/runner_tests/start_test.py
Standard library of Python 3.6 only.
"""

import base64
import errno
import io
import json
import os
import shutil
import signal
import sys
import tempfile
import time
import unittest
from unittest import mock

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)

import harness  # noqa: E402

GENERAL_WARNING = "WARN-general-6b31"
REGISTRY = {
    "schemaVersion": 1,
    "general": {"about": "general", "source": "test", "warnings": [GENERAL_WARNING]},
    "agents": [
        {"id": "streamer", "process": {"executables": ["streamer"]}, "methods": [
            {"kind": "stream", "conditions": {}, "instruction": "INSTR-stream",
             "limits": {"line": {"max": 300, "unit": "chars"}}}]},
        {"id": "exiter", "process": {"executables": ["exiter"]}, "methods": [
            {"kind": "exit-on-event", "conditions": {}, "instruction": "INSTR-exit"}]},
        # A cycle with room for monitor_started beside what it keeps room for:
        # the warning about the end of the token, an event and the last line.
        {"id": "four-lines", "process": {"executables": ["four-lines"]}, "methods": [
            {"kind": "exit-on-event", "conditions": {}, "instruction": "INSTR-exit",
             "limits": {"batch": {"max": 4, "unit": "lines"}}}]},
        {"id": "one-line", "process": {"executables": ["one-line"]}, "methods": [
            {"kind": "exit-on-event", "conditions": {}, "instruction": "INSTR-exit",
             "limits": {"batch": {"max": 1, "unit": "lines"}}}]},
    ],
    "channels": [],
    "shells": {"source": "test", "names": ["sh", "bash"]},
    "zavodEngines": {},
}
REGISTRY_B64 = base64.b64encode(json.dumps(REGISTRY).encode("utf-8")).decode("ascii")
RUNNER = harness.load_runner(registry=REGISTRY_B64)
BODY = harness.render_runner(registry=REGISTRY_B64)
REG = RUNNER.load_registry()
ISSUE = "sk-37"
# The keys of the full monitor_started of the first start by a result (C1).
FULL_KEYS = {"event", "issue", "pollIntervalSec", "preflightId", "method", "channel", "reason",
             "warnings", "journal"}
DAY = 24 * 3600


class StartModeDispatchTest(unittest.TestCase):
    def test_client_start_dispatches_the_requested_mode_and_legacy_ignores_it(self):
        cases = (("client", "preflight", 11), ("client", "run", 17),
                 ("legacy", "preflight", 17), ("legacy", "invalid", 17))
        for loader, requested, expected in cases:
            with self.subTest(loader=loader, requested=requested), \
                    mock.patch.object(RUNNER, "LOADER_MODE", loader), \
                    mock.patch.object(RUNNER, "os", mock.Mock(environ={"SKEIN_MONITOR_MODE": requested})), \
                    mock.patch.object(RUNNER, "run_preflight", return_value=11) as preflight, \
                    mock.patch.object(RUNNER, "run", return_value=17) as work:
                self.assertEqual(RUNNER.start(), expected)
                self.assertEqual((preflight.call_count, work.call_count), (1, 0) if expected == 11 else (0, 1))

    def test_client_start_with_an_invalid_mode_finishes_with_issue_token_and_hint(self):
        for requested in (None, "PREFLIGHT", "unknown"):
            env = {}
            if requested is not None:
                env.update(SKEIN_MONITOR_MODE=requested, SKEIN_ISSUE="sk-37", SKEIN_TOKEN_FILE="/fixture/token")
            with self.subTest(requested=requested), \
                    mock.patch.object(RUNNER, "LOADER_MODE", "client"), \
                    mock.patch.object(RUNNER, "_stopping", False), \
                    mock.patch.object(RUNNER, "os", mock.Mock(environ=env)), \
                    mock.patch.object(RUNNER, "finish", return_value=23) as finish, \
                    mock.patch.object(RUNNER, "run_preflight") as preflight, \
                    mock.patch.object(RUNNER, "run") as work:
                self.assertEqual(RUNNER.start(), 23)
                preflight.assert_not_called()
                work.assert_not_called()
            (outcome, issue, token), kwargs = finish.call_args
            self.assertEqual(kwargs, {})
            self.assertEqual(outcome.reason, "config_invalid")
            self.assertEqual(issue, env.get("SKEIN_ISSUE", ""))
            if requested is not None:
                self.assertEqual(token, "/fixture/token")
            for hint in ("SKEIN_MONITOR_MODE", "preflight", "run"):
                self.assertIn(hint, outcome.detail)

    def test_invalid_mode_identifies_the_environment_variable(self):
        with mock.patch.object(RUNNER, "LOADER_MODE", "client"):
            with self.assertRaises(RUNNER.ConfigInvalid) as failure:
                RUNNER.monitor_mode({"SKEIN_MONITOR_MODE": "unknown"})
        self.assertEqual(failure.exception.variable, "SKEIN_MONITOR_MODE")


@unittest.skipUnless(os.name == "posix", "the POSIX journal")
class WorkingStartFailureTest(unittest.TestCase):
    def test_an_incomplete_takeover_journals_a_redacted_failure_in_its_own_state(self):
        with tempfile.TemporaryDirectory(prefix="skein-start-failed-") as root:
            held = RUNNER.WorkingStart()
            held.env = {"HOME": root, "XDG_STATE_HOME": os.path.join(root, "state")}
            held.token_file = os.path.join(root, "token")
            held.token = "skm_" + "F" * 43
            held.issue = ISSUE + " " + held.token
            held.doc = {"record": "streamer"}
            request = object()
            held.takeover = request
            with mock.patch.object(RUNNER, "_stopping", False), \
                    mock.patch.object(RUNNER, "load_registry", return_value=REG), \
                    mock.patch.object(RUNNER, "monitor_secrets", wraps=RUNNER.monitor_secrets) as secrets, \
                    mock.patch.object(RUNNER, "withdraw_takeover") as withdraw:
                held.failed(RUNNER.Stop("config_invalid"))
            secrets.assert_called_once_with(held.token, held.env, REG, "streamer")
            withdraw.assert_called_once_with(held.token_file, request)
            self.assertIsNone(held.takeover)
            path = RUNNER.journal_path(held.token_file, held.env)
            with open(path, encoding="utf-8") as fh:
                (line,) = [json.loads(text) for text in fh]
            self.assertEqual((line["event"], line["reason"]), ("takeover_incomplete", "config_invalid"))
            self.assertEqual(line["issue"], ISSUE + " [redacted]")

    def test_a_runner_does_not_wait_to_retake_a_lock_held_by_its_successor(self):
        held = RUNNER.WorkingStart()
        held.token_file = "/fixture/token"
        env = {"HOME": "/fixture"}
        platform = mock.Mock()
        platform.acquire_runner_lock.side_effect = RUNNER.LockBusy(held.token_file)
        with mock.patch.object(RUNNER, "current_platform", return_value=platform):
            self.assertFalse(held.retake(env))
        platform.acquire_runner_lock.assert_called_once_with(held.token_file, 0, env)
        self.assertIsNone(held.lock)

    def test_foreground_keeps_the_issue_and_state_directory_through_start_and_stop(self):
        with tempfile.TemporaryDirectory(prefix="skein-foreground-") as root:
            token_file = os.path.join(root, "token")
            env = {"HOME": root, "XDG_STATE_HOME": os.path.join(root, "foreground-state")}
            doc = {"preflightId": 7, "method": "exit-on-event", "record": "exiter"}
            held = mock.Mock(token="skm_" + "S" * 43, doc=doc, full=False, lock=object(),
                             line={"event": "monitor_started", "preflightId": 7})
            with mock.patch.dict(os.environ, HOME=root, XDG_STATE_HOME=os.path.join(root, "other-state")), \
                    mock.patch.object(RUNNER, "_stopping", False), \
                    mock.patch.object(RUNNER, "Executor"), mock.patch.object(RUNNER, "DETACHED_CALLS"), \
                    mock.patch.object(RUNNER, "write_stdout"), \
                    mock.patch.object(RUNNER, "cycle_stop_lines", wraps=RUNNER.cycle_stop_lines) as stop_lines, \
                    mock.patch.object(RUNNER, "finish_client", return_value=23) as finish:
                stopped = RUNNER.Stop("token_expired")
                with mock.patch.object(RUNNER, "run_stream_loop", side_effect=stopped) as stream:
                    self.assertEqual(RUNNER._run_foreground(held, token_file, ISSUE, env, {}, doc), 23)

            (_, _, _, issue, _, token, used_doc, output), options = stream.call_args
            self.assertEqual((issue, token, used_doc, options), (ISSUE, token_file, doc, {"env": env}))
            self.assertEqual(output.issue, ISSUE)
            self.assertEqual(output.journal.path, RUNNER.journal_path(token_file, env))
            stop_lines.assert_called_once_with(ISSUE, 7)
            held.started.assert_called_once_with(output.journal)
            held.failed.assert_called_once_with(stopped, output.journal)
            finish.assert_called_once_with(stopped, ISSUE, token_file, write=mock.ANY, preflight=7)
            # The line of a lost access is in the journal before the files
            # get their fate; printing it goes to the output of the run and
            # adds no second record.
            with mock.patch.object(RUNNER, "write_stdout") as stdout:
                finish.call_args[1]["write"](RUNNER.stop_line(stopped, ISSUE, token_file))
            ((texts, out),) = [call[0] for call in stdout.call_args_list]
            self.assertEqual(json.loads(texts[-1])["reason"], "token_expired")
            self.assertIs(out, output.out)
            with open(output.journal.path, encoding="utf-8") as fh:
                recorded = [json.loads(text) for text in fh]
            self.assertEqual([l["issue"] for l in recorded if l.get("reason") == "token_expired"], [ISSUE])

    def test_foreground_refusal_before_start_has_no_journal_and_keeps_the_issue(self):
        held = mock.Mock(lock=None, doc=None)
        held.begin.side_effect = RUNNER.ConfigInvalid("fixture", "choose a usable setting")
        token_file = "/fixture/token"
        with mock.patch.object(RUNNER, "_stopping", False), \
                mock.patch.object(RUNNER, "Executor"), mock.patch.object(RUNNER, "DETACHED_CALLS"), \
                mock.patch.object(RUNNER, "finish", return_value=23) as finish:
            self.assertEqual(RUNNER._run_foreground(held, token_file, ISSUE, {}, {}, {}), 23)
        (outcome, issue, token), _ = finish.call_args
        self.assertEqual((outcome.reason, issue, token), ("config_invalid", ISSUE, token_file))
        self.assertIn("fixture", outcome.detail)
        held.started.assert_not_called()
        held.failed.assert_called_once_with(outcome, None)

    def test_a_misconfigured_client_with_no_environment_has_empty_stop_context(self):
        with mock.patch.dict(os.environ, {}, clear=True), \
                mock.patch.object(RUNNER, "_stopping", False), \
                mock.patch.object(RUNNER, "unowned_lock", return_value=None), \
                mock.patch.object(RUNNER, "finish", return_value=23) as finish:
            self.assertEqual(RUNNER.run_client(), 23)
        (outcome, issue, token_file), _ = finish.call_args
        self.assertEqual((outcome.reason, issue, token_file), ("misconfigured", "", ""))


def wait_until(pred, sec=30):
    deadline = time.monotonic() + sec
    while time.monotonic() < deadline:
        if pred():
            return True
        time.sleep(0.05)
    return False


class Box(object):
    """A private token directory with its token, a state home, a fake poll
    server and the working environment of client "alpha" (the general
    record: the journal method)."""

    def __init__(self, test, respond=None):
        self.test = test
        self.root = tempfile.mkdtemp(prefix="skein-start-")
        test.addCleanup(shutil.rmtree, self.root, True)
        self.token_dir = os.path.join(self.root, "skein-mon-start")
        os.mkdir(self.token_dir, 0o700)
        self.token = os.path.join(self.token_dir, "token")
        with open(self.token, "w") as fh:
            fh.write("skm_" + "S" * 43)
        os.chmod(self.token, 0o600)
        self.state_home = os.path.join(self.root, "state")
        self.server = harness.ScriptedServer(respond or (lambda h, qs: h.send_json(200, harness.EMPTY)))
        test.addCleanup(self.server.stop)
        self.pids = []
        test.addCleanup(self.kill_children)

    def env(self, **extra):
        env = {"PATH": os.environ.get("PATH", ""), "HOME": self.root, "XDG_STATE_HOME": self.state_home,
               "SKEIN_PUBLIC_URL": self.server.url(), "SKEIN_ISSUE": ISSUE, "SKEIN_TOKEN_FILE": self.token,
               "SKEIN_EXCLUDE_SESSION": "", "SKEIN_RUNNER_SHA256": "ab" * 32, "SKEIN_LOADER_SHA256": "cd" * 32,
               "SKEIN_CLIENT": "alpha", "SKEIN_PLATFORM": "posix", "SKEIN_MONITOR_CHANNEL": "",
               "SKEIN_MONITOR_BLIND": ""}
        for k, v in extra.items():
            if v is None:
                env.pop(k, None)
            else:
                env[k] = v
        return env

    def preflight(self, **extra):
        """A real preflight of this token; returns its line."""
        env = self.env(**extra)
        settings = RUNNER.read_settings(env, REG, mode="client")
        return RUNNER.preflight(self.token, env, REG, settings, detector=RUNNER.Detector())

    def start(self, number, before_spawn=None, on_emit=None, **extra):
        """The working command with SKEIN_MONITOR_PREFLIGHT=number, run as
        the loader runs it; returns (exit code, printed lines)."""
        run = {"SKEIN_MONITOR_MODE": "run", "SKEIN_MONITOR_PREFLIGHT": str(number)}
        run.update(extra)
        env = self.env(**run)
        lines = []
        spawn = RUNNER.PosixPlatform.spawn_detached

        def spy(*args):
            if before_spawn is not None:
                before_spawn()
            pid, receipt = spawn(*args)
            self.pids.append(pid)
            return pid, receipt

        out = io.StringIO()
        with mock.patch.dict(os.environ, env, clear=True), \
                mock.patch.object(RUNNER, "LOADER_MODE", "client"), \
                mock.patch.object(RUNNER, "_skein_loader_body", BODY, create=True), \
                mock.patch.object(RUNNER.PosixPlatform, "spawn_detached", staticmethod(spy)), \
                mock.patch.object(RUNNER, "emit", on_emit or lines.append), \
                mock.patch("sys.stdout", out):
            code = RUNNER.run()
        # Lines written as text (the output of a foreground method) follow
        # the ones emitted as objects.
        self.text_lines = [l for l in out.getvalue().splitlines() if l]
        return code, lines + [json.loads(l) for l in self.text_lines]

    def lock_busy(self):
        """Whether a process holds the one-runner lock of the token."""
        try:
            lock = RUNNER.PosixPlatform.acquire_runner_lock(self.token, 0, self.env())
        except RUNNER.LockBusy:
            return True
        lock.release()
        return False

    def stop_child(self):
        pid = self.pids.pop()
        os.kill(pid, signal.SIGTERM)
        if not wait_until(lambda: not alive(pid)):
            raise AssertionError("the detached runner did not stop")

    def kill_children(self):
        for pid in self.pids:
            try:
                os.killpg(pid, signal.SIGKILL)
            except OSError:
                pass

    def journal_lines(self):
        path = RUNNER.journal_path(self.token, self.env())
        try:
            with open(path) as fh:
                return [json.loads(l) for l in fh if l.strip()]
        except FileNotFoundError:
            return []


def alive(pid):
    try:
        os.kill(pid, 0)
    except ProcessLookupError:
        return False
    return True


# The event of each stop line these tests meet, as the stop protocol states
# it (the spec's table of new reasons; the existing ones as they were).
STOP_EVENTS = {"token_file_missing": "closed", "already_running": "duplicate", "config_invalid": "closed",
               "misconfigured": "closed", "stopped": "paused", "internal_error": "paused"}


def one_stop(test, code, lines, reason, want_code):
    """Exactly one line, the stop line of reason, and no monitor_started."""
    test.assertEqual(len(lines), 1, lines)
    test.assertEqual(lines[0]["reason"], reason, lines)
    test.assertEqual(lines[0]["event"], STOP_EVENTS[reason])
    test.assertEqual(code, want_code)


@harness.subprocess_runner
@unittest.skipUnless(sys.platform.startswith("linux"), "the POSIX detached start")
class MonitorStartedTest(unittest.TestCase):
    """Matrix row #37 (R-3, P-6, C1, SC-012): monitor_started if and only if
    a live holder of the lock runs the current result."""

    def test_monitor_started_means_a_live_holder_of_the_lock(self):
        box = Box(self)
        pre = box.preflight()
        self.assertEqual(pre["method"], "journal")
        code, lines = box.start(pre["preflightId"])
        self.assertEqual((code, len(lines)), (0, 1), lines)
        first = lines[0]
        self.assertEqual(first["event"], "monitor_started")
        # At the return the child is alive and holds the lock.
        self.assertTrue(alive(box.pids[-1]))
        self.assertTrue(box.lock_busy(), "monitor_started while no process holds the lock")
        # The first start by the result: the full line repeats the preflight.
        self.assertEqual(set(first), FULL_KEYS)
        self.assertEqual((first["preflightId"], first["method"], first["channel"]),
                         (pre["preflightId"], pre["method"], pre["channel"]))
        self.assertEqual((first["reason"], first["warnings"], first["journal"]),
                         (pre["reason"], pre["warnings"], pre["journal"]))
        # The general record: no list of ids (its warning) in the line.
        self.assertNotIn(GENERAL_WARNING, json.dumps(first))
        self.assertTrue(wait_until(lambda: box.server.requests), "the detached runner never polled")

        # A restart by the same command: the short line only.
        box.stop_child()
        code, lines = box.start(pre["preflightId"])
        self.assertEqual((code, len(lines)), (0, 1), lines)
        self.assertEqual(lines[0], {"event": "monitor_started", "preflightId": pre["preflightId"],
                                    "method": "journal", "channel": None})
        self.assertLessEqual(len(json.dumps(lines[0], separators=(",", ":")).encode("utf-8")), 256)

        # A new result: its first start is full again.
        box.stop_child()
        again = box.preflight()
        code, lines = box.start(again["preflightId"])
        self.assertEqual((code, set(lines[0]), lines[0]["preflightId"]), (0, FULL_KEYS, again["preflightId"]))

    def test_a_failed_start_of_the_child_prints_one_stop_line(self):
        cases = []

        def no_token(box):
            os.remove(box.token)
        cases.append(("no token", no_token, "token_file_missing", 1))

        def lock_held(box):
            box.held = RUNNER.PosixPlatform.acquire_runner_lock(box.token, 0, box.env())
            self.addCleanup(box.held.release)
        cases.append(("lock held", lock_held, "already_running", 0))

        def lock_os_error(box):
            locks = os.path.join(box.state_home, "skein-monitor", "locks")
            shutil.rmtree(locks)
            with open(locks, "w") as fh:
                fh.write("not a directory")
        cases.append(("lock OS error", lock_os_error, "config_invalid", 1))

        def journal_open(box):
            os.chmod(os.path.join(box.state_home, "skein-monitor", "journal"), 0o755)
        cases.append(("journal open to others", journal_open, "config_invalid", 1))

        # A held lock is awaited up to TAKEOVER_WAIT_SEC before
        # already_running: the body of the child keeps that wait on a
        # managed clock that moves on at each step instead of sleeping.
        short = BODY.replace("HOLDER_WAIT_CLOCK = _MonotonicClock()\n",
                             "class _ManagedClock(object):\n"
                             "    t = 0.0\n\n"
                             "    def now(self):\n"
                             "        return self.t\n\n"
                             "    def sleep(self, sec):\n"
                             "        self.t += sec\n\n\n"
                             "HOLDER_WAIT_CLOCK = _ManagedClock()\n")
        self.assertNotEqual(short, BODY)
        for name, spoil, reason, want_code in cases:
            with self.subTest(case=name), mock.patch.object(sys.modules[__name__], "BODY", short):
                box = Box(self)
                pre = box.preflight()
                spoil(box)
                code, lines = box.start(pre["preflightId"])
                one_stop(self, code, lines, reason, want_code)
                self.assertEqual(box.server.requests, [])
                for pid in box.pids:
                    self.assertTrue(wait_until(lambda: not alive(pid)), "a refused child is still running")


@harness.subprocess_runner
@unittest.skipUnless(sys.platform.startswith("linux"), "the POSIX detached start")
class ReceiptTest(unittest.TestCase):
    """Review finding 8 of wave 6: the receipt is printed while the child
    holds the lock and before it polls, and the child is ready only once its
    journal took the monitor_started line."""

    def test_monitor_started_is_printed_before_the_child_polls(self):
        # Every poll answers 401: a child that polled before the print would
        # have ended and released the lock by then.
        box = Box(self, lambda h, qs: h.send_json(401, {"error": "token_expired"}))
        pre = box.preflight()
        seen = []

        def on_emit(line):
            seen.append((line.get("event"), box.lock_busy(), len(box.server.requests)))

        code, _ = box.start(pre["preflightId"], on_emit=on_emit)
        self.assertEqual(code, 0)
        self.assertEqual(seen, [("monitor_started", True, 0)])
        # Then it polls, gets 401 and ends.
        self.assertTrue(wait_until(lambda: not alive(box.pids[-1])))
        self.assertTrue([l for l in box.journal_lines() if l.get("reason") == "token_expired"])

    def test_a_journal_that_refuses_the_child_is_a_refused_start(self):
        box = Box(self)
        pre = box.preflight()
        journal_dir = os.path.join(box.state_home, "skein-monitor", "journal")
        code, lines = box.start(pre["preflightId"], before_spawn=lambda: os.chmod(journal_dir, 0o755))
        one_stop(self, code, lines, "config_invalid", 1)
        self.assertIn(journal_dir, lines[0]["action"])
        self.assertEqual(box.server.requests, [])
        self.assertTrue(wait_until(lambda: not alive(box.pids[-1])))
        self.assertFalse(box.lock_busy())


def event_page(nid):
    """A page of one event: an exit-on-event cycle that polls it ends with
    delivered."""
    return {"notifications": [{"id": nid, "type": "comment_added", "entity": {"type": "issue", "id": ISSUE},
                               "actor": {"username": "bob"}, "commentId": "c-%d" % nid, "bodyPreview": "hi"}],
            "cursor": {"ts": "2026-01-01T00:00:%02dZ" % nid, "id": nid}}


def event_per_poll():
    """A new event on every poll."""
    served = []

    def respond(h, qs):
        served.append(1)
        h.send_json(200, event_page(len(served)))
    return respond


@unittest.skipUnless(sys.platform.startswith("linux"), "the POSIX detached start")
class AnnouncedTest(unittest.TestCase):
    """Review finding 5 of wave 6: a result is marked announced only after
    its full monitor_started is printed, so a start whose line was not
    printed leaves the next start full."""

    @harness.subprocess_runner
    def test_a_detached_receipt_that_cannot_be_printed_leaves_the_next_start_full(self):
        box = Box(self)
        pre = box.preflight()
        lines = []

        def on_emit(line):
            if line.get("event") == "monitor_started" and not lines:
                lines.append("refused")
                raise BrokenPipeError(32, "Broken pipe")
            lines.append(line)

        code, _ = box.start(pre["preflightId"], on_emit=on_emit)
        self.assertEqual((code, lines[1]["reason"]), (1, "internal_error"))
        # The child of the unprinted receipt does not run on: nothing holds
        # the lock (the spy never saw its pid: the spawn raised).
        self.assertTrue(wait_until(lambda: not box.lock_busy()))
        code, lines = box.start(pre["preflightId"])
        self.assertEqual((code, set(lines[0])), (0, FULL_KEYS))

    def test_a_foreground_line_that_cannot_be_printed_leaves_the_next_start_full(self):
        box = Box(self, event_per_poll())
        pre = box.preflight(SKEIN_CLIENT="exiter")
        self.assertEqual(pre["method"], "exit-on-event")
        real = RUNNER.StreamOutput._write
        calls = []

        def write(output, texts):
            calls.append(texts)
            if len(calls) == 1:
                raise BrokenPipeError(32, "Broken pipe")
            real(output, texts)

        with mock.patch.object(RUNNER.StreamOutput, "_write", write):
            code, lines = box.start(pre["preflightId"], SKEIN_CLIENT="exiter")
        self.assertEqual((code, [l["reason"] for l in lines]), (1, ["internal_error"]))
        code, lines = box.start(pre["preflightId"], SKEIN_CLIENT="exiter")
        self.assertEqual(code, 0)
        self.assertEqual(set(lines[0]), FULL_KEYS)
        self.assertEqual([l["event"] for l in lines[1:]], ["notification", "paused"])
        # Printed in full: the next start is short.
        with mock.patch.object(RUNNER, "save_preflight", wraps=RUNNER.save_preflight) as save:
            code, lines = box.start(pre["preflightId"], SKEIN_CLIENT="exiter")
            RUNNER.mark_announced(box.token, pre["preflightId"])
        self.assertEqual(lines[0], {"event": "monitor_started", "preflightId": pre["preflightId"],
                                    "method": "exit-on-event", "channel": "stdout"})
        save.assert_not_called()

    def test_an_old_receipt_does_not_mark_the_current_result_announced(self):
        box = Box(self, event_per_poll())
        old = box.preflight(SKEIN_CLIENT="exiter")
        current = box.preflight(SKEIN_CLIENT="exiter")
        self.assertNotEqual(old["preflightId"], current["preflightId"])
        RUNNER.mark_announced(box.token, old["preflightId"])
        code, lines = box.start(current["preflightId"], SKEIN_CLIENT="exiter")
        self.assertEqual(code, 0)
        self.assertEqual(set(lines[0]), FULL_KEYS)
        self.assertEqual(lines[0]["preflightId"], current["preflightId"])

    def test_an_unwritable_announcement_leaves_the_next_start_full(self):
        box = Box(self, event_per_poll())
        pre = box.preflight(SKEIN_CLIENT="exiter")
        real_write = RUNNER.PosixPlatform.atomic_write
        result_path = os.path.join(box.token_dir, "preflight.json")

        def write(path, data, **kwargs):
            if path == result_path:
                raise PermissionError(path)
            return real_write(path, data, **kwargs)

        with mock.patch.object(RUNNER.PosixPlatform, "atomic_write", staticmethod(write)), \
                mock.patch("sys.stderr", io.StringIO()) as err:
            code, lines = box.start(pre["preflightId"], SKEIN_CLIENT="exiter")
        self.assertEqual((code, lines[-1]["reason"]), (0, "delivered"))
        self.assertEqual(set(lines[0]), FULL_KEYS)
        self.assertIn(result_path, err.getvalue())
        code, lines = box.start(pre["preflightId"], SKEIN_CLIENT="exiter")
        self.assertEqual(code, 0)
        self.assertEqual(set(lines[0]), FULL_KEYS)


@unittest.skipUnless(sys.platform.startswith("linux"), "the POSIX detached start")
class StaleResultTest(unittest.TestCase):
    """Matrix row #38 (OST-2-9, P-6): a result that is not the current one
    never runs: config_invalid with no ready, no poll and no delivery."""

    def assert_refused_without_poll(self, box, code, lines, variable):
        one_stop(self, code, lines, "config_invalid", 1)
        self.assertIn(variable, lines[0]["action"])
        self.assertEqual(box.server.requests, [], "polled before the result was checked")
        self.assertEqual(box.journal_lines(), [], "the journal got lines of a refused start")
        self.assertTrue(os.path.exists(box.token), "the token was not kept")

    def test_a_windows_journal_refusal_names_the_state_directory_setting(self):
        parent = r"C:\Users\fixture\AppData\Local"
        path = parent + r"\skein-monitor"
        refusal = RUNNER.DirectoryCreateRefusal(path, OSError(5, "fixture access denied"), parent)
        unavailable = RUNNER.JournalUnavailable(refusal.reason, refusal.path, refusal)
        with mock.patch.object(RUNNER, "actual_platform", return_value="windows"), \
                mock.patch.object(RUNNER, "probe_journal_dir", side_effect=unavailable):
            with self.assertRaises(RUNNER.ConfigInvalid) as config:
                RUNNER.require_journal_dir({})
        self.assertEqual(config.exception.variable, path)
        self.assertIn("fixture access denied", config.exception.detail)
        self.assertRegex(config.exception.detail, r"(?i)\bLOCALAPPDATA\b")

    @harness.subprocess_runner
    def test_a_result_replaced_before_the_child_holds_the_lock(self):
        box = Box(self)
        pre = box.preflight()
        # The controlled break: after the check of the synchronous process,
        # before the child takes the lock, a new preflight replaces the result.
        code, lines = box.start(pre["preflightId"], before_spawn=box.preflight)
        self.assert_refused_without_poll(box, code, lines, "SKEIN_MONITOR_PREFLIGHT")
        self.assertTrue(wait_until(lambda: not alive(box.pids[-1])))
        self.assertFalse(box.lock_busy())

    def test_the_child_reports_a_journal_directory_it_cannot_recreate(self):
        box = Box(self)
        pre = box.preflight()
        directory = os.path.dirname(pre["journal"])
        os.rmdir(directory)
        makedirs = os.makedirs

        def deny_journal(path, *args, **kwargs):
            if path == directory:
                raise PermissionError(errno.EACCES, os.strerror(errno.EACCES), path)
            return makedirs(path, *args, **kwargs)

        with mock.patch.object(RUNNER, "DETACHED_CHILD", True), \
                mock.patch.object(RUNNER, "DETACHED_CALLS", RUNNER.DetachedCalls()), \
                mock.patch.object(os, "makedirs", side_effect=deny_journal):
            code, lines = box.start(pre["preflightId"])
        self.assert_refused_without_poll(box, code, lines, directory)
        self.assertRegex(lines[0]["action"], r"\bXDG_STATE_HOME\b")
        self.assertFalse(box.lock_busy())

    def test_every_case_of_the_table_is_refused_before_a_poll(self):
        def no_result(box, pre):
            os.remove(os.path.join(box.token_dir, "preflight.json"))
            return box.start(pre["preflightId"])

        def no_number(box, pre):
            return box.start(pre["preflightId"], SKEIN_MONITOR_PREFLIGHT=None)

        def other_number(box, pre):
            return box.start(pre["preflightId"] + 1)

        def other_override(box, pre):
            return box.start(pre["preflightId"], SKEIN_MONITOR_CHANNEL="journal")

        def journal_dir_unavailable(box, pre):
            path = os.path.join(box.state_home, "skein-monitor", "journal")
            os.chmod(path, 0o755)
            code, lines = box.start(pre["preflightId"])
            self.assertIn(path, lines[0]["action"])
            return code, lines

        def journal_dir_has_no_home(box, pre):
            return box.start(pre["preflightId"], HOME=None, XDG_STATE_HOME=None)

        def old_python(box, pre):
            with mock.patch.object(sys, "version_info", (3, 5)):
                code, lines = box.start(pre["preflightId"])
            self.assertRegex(lines[0]["action"], r"\bpython3\b")
            self.assertIn("3.6", lines[0]["action"])
            return code, lines

        def other_platform(box, pre):
            return box.start(pre["preflightId"], SKEIN_PLATFORM="windows")

        for name, run, variable in (
                ("no result", no_result, "SKEIN_MONITOR_PREFLIGHT"),
                ("no SKEIN_MONITOR_PREFLIGHT", no_number, "SKEIN_MONITOR_PREFLIGHT"),
                ("another number", other_number, "SKEIN_MONITOR_PREFLIGHT"),
                ("another override", other_override, "SKEIN_MONITOR_CHANNEL"),
                ("journal directory unavailable", journal_dir_unavailable, "journal"),
                ("journal directory cannot be named", journal_dir_has_no_home, "journal"),
                ("Python version", old_python, "python3"),
                ("platform", other_platform, "SKEIN_PLATFORM")):
            with self.subTest(case=name):
                box = Box(self)
                pre = box.preflight()
                code, lines = run(box, pre)
                self.assert_refused_without_poll(box, code, lines, variable)
                self.assertEqual(box.pids, [], "a child was started for a refused result")


@unittest.skipUnless(sys.platform.startswith("linux"), "the POSIX detached start")
class JournalMethodTest(unittest.TestCase):
    """Matrix row #39 (US-8, the life of the journal method)."""

    @harness.subprocess_runner
    def test_the_journal_method_starts_detached_and_writes_the_journal(self):
        page = {"notifications": [{"id": 5, "type": "comment_added", "entity": {"type": "issue", "id": ISSUE},
                                   "actor": {"username": "bob"}, "commentId": "c-5", "bodyPreview": "hello"}],
                "cursor": {"ts": "2026-01-01T00:00:05Z", "id": 5}}
        served = []

        def respond(h, qs):
            h.send_json(200, harness.EMPTY if served else page)
            served.append(1)

        box = Box(self, respond)
        pre = box.preflight()
        code, lines = box.start(pre["preflightId"])
        self.assertEqual((code, [l["event"] for l in lines]), (0, ["monitor_started"]))
        self.assertEqual(lines[0]["method"], "journal")
        # Returned to the agent; the detached process holds the lock, polls
        # and writes the event to the journal.
        self.assertTrue(box.lock_busy())
        delivered = lambda: [l for l in box.journal_lines()
                             if l.get("event") == "delivery" and l.get("notificationId") == 5]
        self.assertTrue(wait_until(delivered), box.journal_lines())
        self.assertEqual(delivered()[0]["status"], "journal")
        self.assertEqual(delivered()[0]["bodyPreview"], "hello")
        self.assertTrue([l for l in box.journal_lines() if l.get("event") == "monitor_started"])

    def test_journal_delivery_distinguishes_own_echo_from_other_events(self):
        page = event_page(2)
        own = event_page(1)["notifications"][0]
        page["notifications"].insert(0, dict(own, actorSessionId="own-session"))
        extra = {"SKEIN_EXCLUDE_SESSION": "own-session"}
        pages = iter((page,))

        def respond(handler, qs):
            next_page = next(pages, None)
            if next_page is None:
                handler.send_json(401, {})
            else:
                handler.send_json(200, next_page)

        box = Box(self, respond)
        pre = box.preflight(**extra)
        # The child runs here. Its receipt would normally go through the
        # parent's pipe, which also redirects the child's file descriptors.
        with mock.patch.object(RUNNER, "DETACHED_CHILD", True), \
                mock.patch.object(RUNNER, "DETACHED_CALLS", RUNNER.DetachedCalls()), \
                mock.patch.object(RUNNER, "_stopping", False), \
                mock.patch.object(RUNNER, "_send_receipt", lambda line: RUNNER.emit(line)):
            code, lines = box.start(pre["preflightId"], **extra)

        self.assertEqual((code, [line["event"] for line in lines]), (0, ["monitor_started", "closed"]))
        self.assertEqual(lines[-1]["reason"], "token_expired")
        self.assertEqual(box.server.requests[-1].get("since_id"), ["2"])
        own, other = [line for line in box.journal_lines() if line["event"] == "delivery"]
        self.assertEqual((own["notificationId"], own["status"], own["method"]), (1, "own-echo", "journal"))
        self.assertEqual((other["notificationId"], other["status"], other["method"]), (2, "journal", "journal"))
        # Preflight chose journal-only delivery, so there is no channel.
        self.assertIsNone(own["channel"])
        self.assertIsNone(other["channel"])
        self.assertEqual(other["bodyPreview"], "hi")

    def test_the_working_command_passes_its_token_and_issue_to_detached_start(self):
        box = Box(self)
        pre = box.preflight()
        self.assertIn(pre["method"], ("detached", "journal"))
        with mock.patch.object(RUNNER, "start_detached", return_value=0) as start:
            code, _ = box.start(pre["preflightId"])
        self.assertEqual(code, 0)
        start.assert_called_once_with(box.token, ISSUE)
        self.assertEqual(box.server.requests, [])

    def test_misconfigured_is_the_broken_bootstrap_only(self):
        box = Box(self)
        pre = box.preflight()
        code, lines = box.start(pre["preflightId"], SKEIN_PUBLIC_URL="")
        one_stop(self, code, lines, "misconfigured", 1)
        # The text and the token-file fate it always had: a known path is
        # deleted. The command of the new mint keeps the parameters of this
        # monitor (US-12 "reissue commands"): client and platform.
        self.assertEqual(lines[0]["action"],
                         "The bootstrap of the monitor for issue %s is broken (the server address or the "
                         "token file path is not set). Mint a new monitor with "
                         'skein_get_monitor_script(id="%s", client="alpha", platform="posix").' % (ISSUE, ISSUE))
        self.assertFalse(os.path.exists(box.token), "the token of a broken bootstrap was kept")
        self.assertEqual(box.pids, [])

    def test_an_unset_bootstrap_variable_refuses_before_start(self):
        for name in ("SKEIN_PUBLIC_URL", "SKEIN_TOKEN_FILE"):
            with self.subTest(variable=name):
                box = Box(self)
                pre = box.preflight()
                code, lines = box.start(pre["preflightId"], **{name: None})
                one_stop(self, code, lines, "misconfigured", 1)
                self.assertEqual(box.server.requests, [])
                self.assertEqual(box.pids, [])
                self.assertEqual(os.path.exists(box.token), name == "SKEIN_TOKEN_FILE")


@unittest.skipUnless(sys.platform.startswith("linux"), "the POSIX flock")
class ForegroundStopLineTest(unittest.TestCase):
    """Review finding 4 of wave 6: the stop line of a foreground start that
    fails before its output exists keeps to the record's line limit (US-10
    "Service lines within the limit": oh-my-pi, 400 characters, an issue id
    of 1000)."""

    def test_already_running_of_a_stream_result_keeps_to_the_line_limit(self):
        box = Box(self)
        pre = box.preflight(SKEIN_CLIENT="streamer")
        self.assertEqual(pre["method"], "stream")
        held = RUNNER.PosixPlatform.acquire_runner_lock(box.token, 0, box.env())
        self.addCleanup(held.release)
        code, lines = box.start(pre["preflightId"], SKEIN_CLIENT="streamer", SKEIN_ISSUE="x" * 1000)
        one_stop(self, code, lines, "already_running", 0)
        (text,) = box.text_lines
        self.assertLessEqual(len(text), 300)

    def test_a_refused_check_of_a_stream_result_keeps_to_the_line_limit(self):
        box = Box(self)
        pre = box.preflight(SKEIN_CLIENT="streamer")
        code, lines = box.start(pre["preflightId"] + 1, SKEIN_CLIENT="streamer", SKEIN_ISSUE="x" * 1000)
        one_stop(self, code, lines, "config_invalid", 1)
        (text,) = box.text_lines
        self.assertLessEqual(len(text), 300)

    def test_a_missing_token_path_does_not_limit_the_stop_to_an_unrelated_result(self):
        box = Box(self)
        unrelated = {"method": "stream", "limits": {"line": {"max": 80, "unit": "chars"}}}
        with mock.patch.object(RUNNER, "load_preflight", return_value=unrelated):
            code, lines = box.start(1, SKEIN_CLIENT="streamer", SKEIN_TOKEN_FILE=None)
        one_stop(self, code, lines, "misconfigured", 1)
        self.assertIn("server address", lines[0]["action"])
        self.assertIn("token file path", lines[0]["action"])


@unittest.skipUnless(sys.platform.startswith("linux"), "the POSIX flock")
class ForegroundStartTest(unittest.TestCase):
    """Review finding 10 of wave 6: the foreground start of a stream result
    (run_foreground): the lock order with the holder's second check, the
    full then the short monitor_started, the limits of preflight.json and
    the stop line through the stream output."""

    def stop_on_poll(self, n):
        """Polls as usual up to the n-th, which is a SIGTERM (stopped)."""
        real = RUNNER.poll_once
        calls = []

        def poll(*args, **kwargs):
            calls.append(1)
            if len(calls) >= n:
                raise RUNNER.StopSignal()
            return real(*args, **kwargs)
        return mock.patch.object(RUNNER, "poll_once", poll)

    def signal_during_error_reporting(self):
        log = RUNNER.log_stderr

        def report(text):
            RUNNER._on_signal(signal.SIGTERM, None)
            log(text)

        return mock.patch.object(RUNNER, "log_stderr", report)

    def test_the_foreground_poll_uses_the_configured_endpoint_and_token(self):
        box = Box(self)
        extra = {"SKEIN_CLIENT": "streamer", "SKEIN_EXCLUDE_SESSION": None}
        pre = box.preflight(**extra)
        with open(box.token) as stream:
            token = stream.read()
        requests = []

        def expire(_executor, url, key):
            requests.append((url, key == token))
            return {"status": 401}

        with mock.patch.object(RUNNER.Executor, "request", expire):
            code, lines = box.start(pre["preflightId"], **extra)
        self.assertEqual(code, 0)
        stopped = lines[-1]
        self.assertEqual((stopped["event"], stopped["reason"], stopped["status"]), ("closed", "token_expired", 401))
        # The line limit takes the form that names the issue and the record of
        # the journal with the call of the mint.
        self.assertIn(ISSUE, stopped["action"])
        (record,) = [line for line in box.journal_lines() if line.get("reason") == "token_expired"]
        self.assertIn('id="%s"' % ISSUE, record["action"])
        self.assertFalse(os.path.exists(box.token))
        self.assertEqual(requests, [(box.server.url() + "/agent/v1/notifications/poll?limit=50", True)])

    def test_the_foreground_stream_redacts_its_token_from_event_data(self):
        page = event_page(1)
        box = Box(self, lambda handler, _: handler.send_json(200, page))
        pre = box.preflight(SKEIN_CLIENT="streamer")
        with open(box.token) as stream:
            token = stream.read().strip()
        self.assertTrue(token)
        page["notifications"][0]["bodyPreview"] = "before " + token + " after"

        with self.stop_on_poll(2):
            code, lines = box.start(pre["preflightId"], SKEIN_CLIENT="streamer")

        self.assertEqual(code, 0)
        (event,) = [line for line in lines if line["event"] == "notification"]
        preview = event["notification"]["bodyPreview"]
        self.assertIn("before ", preview)
        self.assertIn(" after", preview)
        self.assertNotIn(token, preview)
        self.assertNotIn(token, json.dumps(box.journal_lines()))

    def test_a_stream_result_runs_in_the_foreground_within_its_limits(self):
        def long_preview(handler, qs):
            page = event_page(len(box.server.requests))
            page["notifications"][0]["bodyPreview"] = "a long preview " * 80
            handler.send_json(200, page)

        box = Box(self, long_preview)
        pre = box.preflight(SKEIN_CLIENT="streamer")
        self.assertEqual(pre["method"], "stream")
        with self.stop_on_poll(2):
            code, lines = box.start(pre["preflightId"], SKEIN_CLIENT="streamer")
        self.assertEqual((code, [l["event"] for l in lines]), (0, ["monitor_started", "notification", "paused"]))
        self.assertEqual(set(lines[0]), FULL_KEYS)
        self.assertEqual((lines[0]["issue"], lines[0]["method"], lines[0]["channel"]),
                         (ISSUE, "stream", "stdout"))
        self.assertEqual(lines[1]["notification"]["commentId"], "c-1")
        self.assertIn("bodyPreview", lines[1]["deliveryCut"])
        self.assertEqual(lines[2]["reason"], "stopped")
        # The line limit of the record, carried by preflight.json.
        self.assertTrue(all(len(t) <= 300 for t in box.text_lines), box.text_lines)
        self.assertFalse(box.lock_busy(), "the foreground runner kept the lock")
        self.assertTrue(os.path.exists(box.token))
        # A restart by the same command: the short line, from the saved cursor.
        with self.stop_on_poll(2):
            code, lines = box.start(pre["preflightId"], SKEIN_CLIENT="streamer")
        self.assertEqual(lines[0], {"event": "monitor_started", "preflightId": pre["preflightId"],
                                    "method": "stream", "channel": "stdout"})
        self.assertEqual(box.server.requests[-1].get("since_id"), ["1"])

    def test_the_minimum_python_version_can_start_a_working_monitor(self):
        box = Box(self, event_per_poll())
        pre = box.preflight(SKEIN_CLIENT="exiter")
        with mock.patch.object(sys, "version_info", (3, 6)):
            code, lines = box.start(pre["preflightId"], SKEIN_CLIENT="exiter")
        self.assertEqual((code, [line["event"] for line in lines]),
                         (0, ["monitor_started", "notification", "paused"]))
        self.assertEqual(lines[-1]["reason"], "delivered")

    def test_exit_on_event_delivers_only_other_sessions_and_names_its_result(self):
        page = event_page(4)
        own = event_page(1)["notifications"][0]
        others = [event_page(nid)["notifications"][0] for nid in (2, 3)]
        page["notifications"][0:0] = [dict(own, actorSessionId="own-session")] + others
        served = iter((page, harness.EMPTY))

        def respond(handler, qs):
            next_page = next(served, None)
            if next_page is None:
                handler.send_json(401, {})
            else:
                handler.send_json(200, next_page)

        box = Box(self, respond)
        extra = {"SKEIN_CLIENT": "four-lines", "SKEIN_EXCLUDE_SESSION": "own-session", "SKEIN_ISSUE": "sk-738"}
        box.preflight(**extra)
        pre = box.preflight(**extra)
        code, lines = box.start(pre["preflightId"], **extra)
        self.assertEqual((code, [line["event"] for line in lines]),
                         (0, ["monitor_started", "notification", "notification", "paused"]))
        self.assertEqual(lines[0]["issue"], "sk-738")
        self.assertEqual([line["notification"]["commentId"] for line in lines[1:3]], ["c-2", "c-3"])
        self.assertEqual(lines[-1]["reason"], "delivered")
        self.assertRegex(lines[-1]["action"], r"\b%d\b" % pre["preflightId"])
        self.assertNotIn("SKEIN_MONITOR_PREFLIGHT=", lines[-1]["action"])
        deliveries = [line for line in box.journal_lines() if line["event"] == "delivery"]
        self.assertEqual({line["notificationId"]: line["status"] for line in deliveries},
                         {1: "own-echo", 2: "printed", 3: "printed"})
        self.assertTrue(all(line["method"] == "exit-on-event" and line["issue"] == "sk-738"
                            for line in deliveries))
        code, lines = box.start(pre["preflightId"], **extra)
        self.assertEqual((code, [line["event"] for line in lines]),
                         (0, ["monitor_started", "notification", "paused"]))
        self.assertEqual(lines[1]["notification"]["commentId"], "c-4")
        self.assertEqual(lines[-1]["reason"], "delivered")

    def test_exit_on_event_uses_the_exclusion_file_before_sending(self):
        page = event_page(2)
        own = dict(event_page(1)["notifications"][0], actorSessionId="current-session")
        page["notifications"].insert(0, own)
        box = Box(self, lambda handler, _: handler.send_json(200, page))
        extra = {"SKEIN_CLIENT": "four-lines", "SKEIN_EXCLUDE_SESSION": "mint-session"}
        pre = box.preflight(**extra)
        with open(RUNNER.exclude_file_path(box.token), "w") as fh:
            fh.write("current-session")

        code, lines = box.start(pre["preflightId"], **extra)
        self.assertEqual((code, [line["event"] for line in lines]), (0, ["monitor_started", "notification", "paused"]))
        self.assertEqual(lines[1]["notification"]["commentId"], "c-2")
        deliveries = [line for line in box.journal_lines() if line["event"] == "delivery"]
        self.assertEqual({line["notificationId"]: line["status"] for line in deliveries},
                         {1: "own-echo", 2: "printed"})

    def test_an_unexpected_poll_failure_pauses_the_working_result(self):
        box = Box(self)
        pre = box.preflight(SKEIN_CLIENT="streamer")
        with mock.patch.object(RUNNER, "poll_once", side_effect=RuntimeError("poll fault")), \
                mock.patch.object(RUNNER, "_stopping", False), \
                self.signal_during_error_reporting(), \
                mock.patch("sys.stderr", io.StringIO()) as err:
            code, lines = box.start(pre["preflightId"], SKEIN_CLIENT="streamer")
        self.assertEqual(lines[0]["event"], "monitor_started")
        one_stop(self, code, lines[1:], "internal_error", 1)
        self.assertIn(ISSUE, lines[-1]["action"])
        self.assertRegex(lines[-1]["action"], r"\b%d\b" % pre["preflightId"])
        self.assertIn("poll fault", err.getvalue())
        self.assertFalse(box.lock_busy())
        self.assertTrue(os.path.exists(box.token))

    def test_exit_on_event_keeps_room_for_the_stop_before_announcing(self):
        box = Box(self, lambda h, qs: h.send_json(401, {}))
        pre = box.preflight(SKEIN_CLIENT="one-line")
        self.assertEqual(pre["method"], "exit-on-event")
        with mock.patch.object(RUNNER, "mark_announced", wraps=RUNNER.mark_announced) as mark:
            code, lines = box.start(pre["preflightId"], SKEIN_CLIENT="one-line")

        self.assertEqual((code, [line["event"] for line in lines]), (0, ["closed"]))
        mark.assert_not_called()
        self.assertEqual(lines[0]["reason"], "token_expired")
        self.assertEqual(lines[0]["status"], 401)
        journal = box.journal_lines()
        (started,) = [line for line in journal if line["event"] == "monitor_started"]
        (closed,) = [line for line in journal if line["event"] == "closed"]
        self.assertEqual(started["preflightId"], pre["preflightId"])
        self.assertEqual((closed["reason"], closed["status"]), ("token_expired", 401))

    def test_a_refusal_during_the_early_start_produces_one_stop(self):
        for failure, reason, exit_code in ((RUNNER.StopSignal(), "stopped", 0),
                                           (RuntimeError("start fault"), "internal_error", 1)):
            with self.subTest(reason=reason):
                box = Box(self)
                pre = box.preflight(SKEIN_CLIENT="exiter")
                with mock.patch.object(RUNNER, "probe_journal_dir", side_effect=failure), \
                        mock.patch.object(RUNNER, "_stopping", False), \
                        self.signal_during_error_reporting(), \
                        mock.patch("sys.stderr", io.StringIO()) as err:
                    code, lines = box.start(pre["preflightId"], SKEIN_CLIENT="exiter")
                one_stop(self, code, lines, reason, exit_code)
                self.assertEqual(bool(err.getvalue().strip()), reason == "internal_error")
                self.assertEqual(box.server.requests, [])
                self.assertEqual(box.pids, [])
                self.assertTrue(os.path.exists(box.token))
                self.assertFalse(box.lock_busy())

    def test_a_start_reports_the_refused_runner_lock_and_its_cause(self):
        box = Box(self)
        preflight = box.preflight(SKEIN_CLIENT="streamer")
        path = os.path.join(box.root, "runner.lock")
        refusal = RUNNER.PlatformRefusal("foreign_owner", path)
        with mock.patch.object(RUNNER, "take_runner_lock", side_effect=refusal):
            code, lines = box.start(preflight["preflightId"], SKEIN_CLIENT="streamer")
        one_stop(self, code, lines, "config_invalid", 1)
        self.assertIn(path, lines[0]["action"])
        self.assertIn("foreign_owner", lines[0]["action"])
        self.assertEqual(box.server.requests, [])
        self.assertTrue(os.path.exists(box.token))

    def test_the_holder_checks_the_result_again(self):
        box = Box(self)
        pre = box.preflight(SKEIN_CLIENT="streamer")
        real = RUNNER.take_runner_lock

        def take(*args):
            # After the synchronous check, before the lock: a new preflight.
            box.preflight(SKEIN_CLIENT="streamer")
            return real(*args)

        with mock.patch.object(RUNNER, "take_runner_lock", take):
            code, lines = box.start(pre["preflightId"], SKEIN_CLIENT="streamer")
        one_stop(self, code, lines, "config_invalid", 1)
        self.assertIn("SKEIN_MONITOR_PREFLIGHT", lines[0]["action"])
        self.assertEqual(box.server.requests, [])
        self.assertFalse(box.lock_busy())


@harness.subprocess_runner
@unittest.skipUnless(sys.platform.startswith("linux"), "the POSIX flock")
class StaleLockSweepTest(unittest.TestCase):
    """P-5: the start of a monitor removes the files of locks/ older than
    24 h that no one holds; a held one and a fresh one stay."""

    def test_old_unlocked_lock_files_are_removed_at_start(self):
        box = Box(self)
        pre = box.preflight()
        locks = os.path.join(box.state_home, "skein-monitor", "locks")
        paths = {}
        for name in ("old", "held", "fresh"):
            paths[name] = os.path.join(locks, "%s.lock" % name)
            fd = os.open(paths[name], os.O_RDWR | os.O_CREAT, 0o600)
            os.close(fd)
        old = time.time() - DAY - 3600
        os.utime(paths["old"], (old, old))
        os.utime(paths["held"], (old, old))
        import fcntl
        held = os.open(paths["held"], os.O_RDWR)
        self.addCleanup(os.close, held)
        fcntl.flock(held, fcntl.LOCK_EX)
        code, lines = box.start(pre["preflightId"])
        self.assertEqual((code, lines[0]["event"]), (0, "monitor_started"), lines)
        self.assertFalse(os.path.exists(paths["old"]), "an old unlocked lock file was kept")
        self.assertTrue(os.path.exists(paths["held"]), "a held lock file was removed")
        self.assertTrue(os.path.exists(paths["fresh"]), "a fresh lock file was removed")
        # The start's own lock file stays and is held.
        self.assertTrue(os.path.exists(RUNNER.runner_lock_path(box.token, box.env())))
        self.assertTrue(box.lock_busy())


if __name__ == "__main__":
    unittest.main()

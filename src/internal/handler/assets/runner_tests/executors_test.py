#!/usr/bin/env python3
"""Tests of the channel executor and the probes of the preflight
(runner/executors.py, its wiring into runner/preflight.py and the start):
matrix rows #43 and #44.

The channel programs are fake programs on PATH (fake_channel.py) that leave
a marker of every call: argv, stdin, the message files they were given and
the variables they saw.

Run on its own: python3 internal/handler/assets/runner_tests/executors_test.py
Standard library of Python 3.6 only.
"""

import base64
import errno
import json
import os
import shutil
import socket
import tempfile
import threading
import time
import unittest
from types import SimpleNamespace
from unittest import mock

HERE = os.path.dirname(os.path.abspath(__file__))
import sys  # noqa: E402

sys.path.insert(0, HERE)

import fake_channel  # noqa: E402
import harness  # noqa: E402

RUNNER = harness.load_runner()
TOKEN = "skm_" + "T" * 43
# A variable of the agent's environment that happens to hold the token.
SECRET_VAR = "SOME_TOOL_SECRET"
# Text that would steer a shell or a program if it were not one element.
HOSTILE = "--flag; rm -rf / $(id) `id` | cat\nsecond line\r\nthird & echo pwned"


class Box(object):
    """A private token directory with its token and a bin directory."""

    def __init__(self, test):
        self.root = tempfile.mkdtemp(prefix="skein-exec-")
        test.addCleanup(shutil.rmtree, self.root, True)
        self.token_dir = os.path.join(self.root, "tok")
        os.mkdir(self.token_dir, 0o700)
        self.token = os.path.join(self.token_dir, "token")
        with open(self.token, "w") as fh:
            fh.write(TOKEN)
        os.chmod(self.token, 0o600)
        self.bin = os.path.join(self.root, "bin")
        os.mkdir(self.bin, 0o700)

    def env(self, **extra):
        env = fake_channel.with_path({"PATH": os.environ.get("PATH", os.defpath), "HOME": self.root,
                                      "XDG_STATE_HOME": os.path.join(self.root, "state"),
                                      SECRET_VAR: "prefix-" + TOKEN}, self.bin)
        env.update(extra)
        return env

    def messages(self):
        return sorted(n for n in os.listdir(self.token_dir) if n.startswith("msg-"))



def _gone(pid):
    """Ended: no such process, or a zombie no one has reaped yet (an orphan
    in a container whose first process reaps nothing). A zombie its adopter
    reaps between the signal check and the read of its /proc entry has no
    entry left, or its read answers ESRCH: that is ended too, not running."""
    try:
        os.kill(pid, 0)
    except ProcessLookupError:
        return True
    try:
        with open("/proc/%d/stat" % pid) as fh:
            return fh.read().rsplit(")", 1)[1].split()[0] in ("Z", "X")
    except (FileNotFoundError, ProcessLookupError):
        return True
    except (OSError, IndexError):
        return False


def _wait_gone(pid, sec=10):
    deadline = time.monotonic() + sec
    while not _gone(pid) and time.monotonic() < deadline:
        time.sleep(0.05)
    return _gone(pid)


def _process_state(pid):
    """The state, the parent and the group of pid as /proc/<pid>/stat gives
    them, for the message of a failed check; or why they cannot be read."""
    try:
        with open("/proc/%d/stat" % pid) as fh:
            fields = fh.read().rsplit(")", 1)[1].split()
    except OSError as exc:
        return "pid %d: no /proc entry (%s)" % (pid, exc.strerror or exc)
    try:
        return "pid %d: state %s, ppid %s, pgid %s" % (pid, fields[0], fields[1], fields[2])
    except IndexError:
        return "pid %d: unreadable stat %r" % (pid, fields)


class FakeMonotonic(object):
    """A monotonic clock each reading of which moves it on by a step: the
    deadlines of a call run out after a bounded number of its waits,
    whatever the real time."""

    def __init__(self, step=0.05):
        self.t = 1000.0
        self.step = step

    def __call__(self):
        self.t += self.step
        return self.t


@unittest.skipUnless(os.name == "posix", "the POSIX program group")
class ProgramWaitTest(unittest.TestCase):
    """Review findings C4 and V3 of wave 7 (P-7: a call is bounded by its
    timeout; on timeout the program and the processes of its session are
    killed): a descendant that keeps the program's pipes open holds no call
    past its timeout, and neither it nor the program outlives the call -
    nor a stop signal during it."""

    def setUp(self):
        self.root = tempfile.mkdtemp(prefix="skein-wait-")
        self.addCleanup(shutil.rmtree, self.root, True)
        self.pidfile = os.path.join(self.root, "descendant.pid")
        self.addCleanup(self.kill_left)

    def kill_left(self):
        pid = self.descendant(wait=False)
        if pid:
            try:
                os.kill(pid, 9)
            except OSError:
                pass

    def descendant(self, wait=True):
        deadline = time.monotonic() + (10 if wait else 0)
        while True:
            try:
                with open(self.pidfile) as fh:
                    text = fh.read().strip()
                if text:
                    return int(text)
            except OSError:
                pass
            if time.monotonic() >= deadline:
                return None
            time.sleep(0.02)

    def test_a_descendant_holding_the_pipes_after_the_program_ended(self):
        argv = ["sh", "-c", "sleep 60 & echo $! > %s; echo done" % self.pidfile]
        clock = FakeMonotonic()
        with mock.patch.object(RUNNER.time, "monotonic", clock):
            started = clock.t
            result = RUNNER.run_program(argv, dict(os.environ), None, 10)
            took = clock.t - started
        self.assertEqual((result.exit_code, result.stdout.strip()), (0, b"done"))
        # The program ended at once; the wait does not last the descendant's
        # minute, nor the call's timeout of 10 s.
        self.assertLess(took, 10)
        self.assertTrue(_wait_gone(self.descendant()), "a descendant on the pipes outlived the call")

    def test_a_stdout_cut_at_the_cap_is_no_answer_of_the_table(self):
        # Review finding 31 of wave 7: a prefix of a longer answer that
        # happens to parse is not the answer.
        code = "import sys; sys.stdout.write('{\"state\":\"queued\"}' + ' ' * 70000 + 'x')"
        result = RUNNER.run_program([sys.executable, "-c", code], dict(os.environ), None, 10)
        self.assertTrue(result.truncated)
        self.assertIsNone(result.json)

    def test_a_timeout_kills_every_process_of_the_program(self):
        argv = ["sh", "-c", "sleep 60 & echo $! > %s; sleep 60" % self.pidfile]
        clock = FakeMonotonic()
        with mock.patch.object(RUNNER.time, "monotonic", clock):
            started = clock.t
            result = RUNNER.run_program(argv, dict(os.environ), b"text", 1)
            took = clock.t - started
        self.assertTrue(result.timed_out)
        self.assertIsNone(result.exit_code)
        # The timeout and the grace of the readers, on the clock the call
        # reads: not the minute of the program.
        self.assertLess(took, 1 + 5)
        self.assertTrue(_wait_gone(self.descendant()), "a descendant outlived the timeout")

    def test_a_stop_signal_during_the_call_kills_the_program_and_its_descendants(self):
        argv = ["sh", "-c", "echo $$ > %s.prog; sleep 60 & echo $! > %s; sleep 60" % (self.pidfile, self.pidfile)]
        real = RUNNER.select.select

        def select(*args):
            if self.descendant(wait=False):
                raise RUNNER.StopSignal()
            return real(*args)

        with mock.patch.object(RUNNER.select, "select", select):
            with self.assertRaises(RUNNER.StopSignal):
                RUNNER.run_program(argv, dict(os.environ), None, 30)
        with open(self.pidfile + ".prog") as fh:
            program = int(fh.read().strip())
        self.assertTrue(_wait_gone(program), "the program outlived the stop")
        self.assertTrue(_wait_gone(self.descendant()), "a descendant outlived the stop")

    def test_a_descendant_that_left_the_pipes_does_not_outlive_the_call(self):
        # Review round 2 of wave 7, K4: both pipes reach their end before the
        # grace (the descendant redirected them), and the descendant is still
        # killed with the program's group.
        argv = ["sh", "-c", "echo $$ > %s.prog; (exec >/dev/null 2>&1 </dev/null; exec sleep 60) & echo $! > %s; "
                "echo done" % (self.pidfile, self.pidfile)]
        result = RUNNER.run_program(argv, dict(os.environ), None, 10)
        self.assertEqual((result.exit_code, result.stdout.strip()), (0, b"done"))
        descendant = self.descendant()
        if not _wait_gone(descendant):
            # The program leads the group of the call (start_new_session):
            # its pid is the group the call kills.
            with open(self.pidfile + ".prog") as fh:
                group = int(fh.read().strip())
            self.fail("a descendant without the pipes outlived the call: %s; the group of the call %d; "
                      "this process: pid %d, pgid %d"
                      % (_process_state(descendant), group, os.getpid(), os.getpgid(0)))

    def test_a_failure_while_setting_up_the_pipes_kills_the_program(self):
        # Review round 2 of wave 7, row 19: the clean-up is armed before the
        # set-up of the pipes.
        started = []
        real_popen = RUNNER.subprocess.Popen

        def popen(*args, **kw):
            proc = real_popen(*args, **kw)
            started.append(proc)
            return proc
        with mock.patch.object(RUNNER.subprocess, "Popen", popen), \
                mock.patch.object(RUNNER.os, "set_blocking", mock.Mock(side_effect=RuntimeError("set-up"))):
            with self.assertRaises(RuntimeError):
                RUNNER.run_program(["sh", "-c", "sleep 60"], dict(os.environ), None, 10)
        self.assertEqual(len(started), 1)
        self.assertIsNotNone(started[0].returncode, "the program outlived a failed set-up")


@unittest.skipUnless(os.name == "posix", "the POSIX process group stands in for the Windows job")
class ThreadWaitTest(ProgramWaitTest):
    """Review round 2 of wave 7, K3: the wait of a platform without select
    on pipes (reader threads), run here on POSIX, where the process tree of
    the call is its session: the call returns within its timeout plus the
    readers' grace whatever the descendants do, and none of them outlives
    it. The cases of ProgramWaitTest run through it."""

    def setUp(self):
        ProgramWaitTest.setUp(self)
        patcher = mock.patch.object(RUNNER, "_run_posix", RUNNER._run_threads)
        patcher.start()
        self.addCleanup(patcher.stop)

    def test_every_wait_of_the_threaded_executor_has_a_deadline(self):
        real_popen = RUNNER.subprocess.Popen

        def popen(*args, **kwargs):
            proc = real_popen(*args, **kwargs)
            real_wait = proc.wait

            def wait(timeout=None):
                self.assertIsNotNone(timeout, "the executor waited for the program without a deadline")
                return real_wait(timeout=timeout)

            proc.wait = wait
            return proc

        with mock.patch.object(RUNNER.subprocess, "Popen", popen):
            result = RUNNER.run_program(["sleep", "60"], dict(os.environ), None, 0)
        self.assertTrue(result.timed_out)

    # Review round 3 of wave 7, row 11: this wait blocks on Popen.wait and
    # Thread.join, which read the real clock, so its bounds are taken on
    # the real clock (the timeout of the call, then one grace of the
    # readers), with a margin for a loaded machine - far below the minute a
    # descendant holds the pipes.

    def test_a_descendant_holding_the_pipes_after_the_program_ended(self):
        argv = ["sh", "-c", "sleep 60 & echo $! > %s; echo done" % self.pidfile]
        started = time.monotonic()
        result = RUNNER.run_program(argv, dict(os.environ), None, 10)
        took = time.monotonic() - started
        self.assertEqual((result.exit_code, result.stdout.strip()), (0, b"done"))
        self.assertLess(took, RUNNER._READER_GRACE_SEC + 5)
        self.assertTrue(_wait_gone(self.descendant()), "a descendant on the pipes outlived the call")

    def test_a_timeout_kills_every_process_of_the_program(self):
        argv = ["sh", "-c", "sleep 60 & echo $! > %s; sleep 60" % self.pidfile]
        started = time.monotonic()
        result = RUNNER.run_program(argv, dict(os.environ), b"text", 1)
        took = time.monotonic() - started
        self.assertTrue(result.timed_out)
        self.assertIsNone(result.exit_code)
        self.assertLess(took, 1 + RUNNER._READER_GRACE_SEC + 5)
        self.assertTrue(_wait_gone(self.descendant()), "a descendant outlived the timeout")

    def test_a_stop_signal_during_the_call_kills_the_program_and_its_descendants(self):
        argv = ["sh", "-c", "echo $$ > %s.prog; sleep 60 & echo $! > %s; sleep 60" % (self.pidfile, self.pidfile)]
        real_wait = RUNNER.subprocess.Popen.wait

        def wait(proc, timeout=None):
            # The stop arrives while the call waits for the program.
            if timeout is not None and self.descendant():
                raise RUNNER.StopSignal()
            return real_wait(proc, timeout)

        with mock.patch.object(RUNNER.subprocess.Popen, "wait", wait):
            with self.assertRaises(RUNNER.StopSignal):
                RUNNER.run_program(argv, dict(os.environ), None, 30)
        with open(self.pidfile + ".prog") as fh:
            program = int(fh.read().strip())
        self.assertTrue(_wait_gone(program), "the program outlived the stop")
        self.assertTrue(_wait_gone(self.descendant()), "a descendant outlived the stop")

    def test_a_failure_while_setting_up_the_pipes_kills_the_program(self):
        started = []
        real_popen = RUNNER.subprocess.Popen

        def popen(*args, **kw):
            proc = real_popen(*args, **kw)
            started.append(proc)
            return proc
        with mock.patch.object(RUNNER.subprocess, "Popen", popen), \
                mock.patch.object(RUNNER, "_Reader", mock.Mock(side_effect=RuntimeError("set-up"))):
            with self.assertRaises(RuntimeError):
                RUNNER.run_program(["sh", "-c", "sleep 60"], dict(os.environ), None, 10)
        self.assertEqual(len(started), 1)
        self.assertIsNotNone(started[0].returncode, "the program outlived a failed set-up")



class AbsoluteProgramTest(unittest.TestCase):
    def test_an_absolute_program_must_be_a_file(self):
        box = Box(self)
        program = fake_channel.FakeProgram(box.bin, "probe")
        for candidate, expected in ((program.path, program.path), (box.bin, None),
                                    (os.path.join(box.bin, "missing"), None), ("", None)):
            with self.subTest(candidate=candidate):
                self.assertEqual(RUNNER.absolute_program(candidate, {}), expected)

    def test_a_relative_search_result_uses_the_requested_path_and_becomes_absolute(self):
        found = os.path.join("local-bin", "probe")
        for env, expected_path in (({"PATH": "local-bin"}, "local-bin"), ({}, os.defpath)):
            with self.subTest(env=env):
                with mock.patch.object(RUNNER.shutil, "which", return_value=found) as which:
                    self.assertEqual(RUNNER.absolute_program("probe", env), os.path.abspath(found))
                which.assert_called_once_with("probe", path=expected_path)
        with mock.patch.object(RUNNER.shutil, "which", return_value=None):
            self.assertIsNone(RUNNER.absolute_program("probe", {"PATH": "local-bin"}))


class OutcomeMatchTest(unittest.TestCase):
    def test_json_types_distinguish_numbers_booleans_and_null(self):
        answers = (({}, "object"), ([], "list"), ("1", "string"), (False, "boolean"),
                   (0, "number"), (0.5, "number"), (None, None))
        for kind in ("object", "list", "string", "boolean", "number", "null"):
            match = {"jsonType": {"answer": kind}}
            for value, actual in answers:
                with self.subTest(kind=kind, value=value):
                    self.assertEqual(RUNNER.outcome_sign_matches(match, doc={"answer": value}), kind == actual)
            self.assertFalse(RUNNER.outcome_sign_matches(match, doc={}))

    def test_the_stderr_prefix_requires_one_token_on_its_own_line(self):
        match = {"stderrLinePrefix": "session: "}
        for stderr, expected in ((b"noise\r\nsession: x\r\nmore\r\n", True),
                                 (b"session: x\n", True), (b"other session: x\n", False),
                                 (b"session: \n", False), (b"session:  x\n", False),
                                 (b"session: x\ty\n", False), (b"session: x \n", False)):
            with self.subTest(stderr=stderr):
                self.assertEqual(RUNNER.outcome_sign_matches(match, stderr=stderr), expected)


class UnreapedWaitTest(unittest.TestCase):
    @unittest.skipUnless(hasattr(os, "waitid") and hasattr(os, "WNOWAIT"), "waitid with WNOWAIT")
    def test_waitid_checks_without_blocking_or_reaping_the_child(self):
        process = mock.Mock(pid=123)
        flags = os.WEXITED | os.WNOHANG | os.WNOWAIT
        with mock.patch.object(RUNNER.os, "waitid", side_effect=[None, object()]) as waitid:
            self.assertFalse(RUNNER._ended_unreaped(process))
            self.assertTrue(RUNNER._ended_unreaped(process))
        self.assertEqual(waitid.call_args_list, [mock.call(os.P_PID, process.pid, flags)] * 2)
        process.poll.assert_not_called()

    def test_an_active_child_stops_the_wait_at_the_deadline(self):
        now = [10.0]
        deadline = now[0] + 0.25

        def sleep(delay):
            self.assertGreater(delay, 0)
            self.assertLessEqual(now[0] + delay, deadline)
            now[0] += delay

        clock = SimpleNamespace(monotonic=lambda: now[0], sleep=sleep)
        with mock.patch.object(RUNNER, "time", clock), \
                mock.patch.object(RUNNER, "_ended_unreaped", return_value=False):
            self.assertFalse(RUNNER._wait_unreaped(mock.Mock(), 0.25))
        self.assertEqual(now[0], deadline)


@unittest.skipUnless(os.name == "posix", "the POSIX executor")
class ArgvExecutorTest(unittest.TestCase):
    """Row #43: the text of an event never steers the call (INV-5), the
    token never reaches the program (INV-6), message files are private and
    removed, a call past its timeout is killed."""

    def setUp(self):
        self.box = Box(self)
        self.prog = fake_channel.FakeProgram(self.box.bin, "chan", watch=[SECRET_VAR])
        self.executor = RUNNER.ArgvExecutor(self.box.token, self.box.env(), [TOKEN])

    def call(self, argv, feed, text=HOSTILE, timeout=10):
        return self.executor.call({"type": "argv", "argv": argv, "feed": feed, "timeoutSec": timeout}, text,
                                  timeout)

    def test_the_text_is_exactly_one_element_of_argv(self):
        self.call(["chan", "--to", "x", "--", "{text}"], "arg")
        calls = self.prog.calls()
        self.assertEqual(len(calls), 1)
        self.assertEqual(calls[0]["argv"], ["--to", "x", "--", HOSTILE])
        self.assertEqual(calls[0]["stdin"], "")

    def test_a_text_that_reads_as_an_option_is_not_passed_without_a_separator(self):
        with self.assertRaises(RUNNER.ExecutorRefusal):
            self.call(["chan", "--message", "{text}"], "arg", text="--delete-everything")
        self.assertEqual(self.prog.calls(), [])

    def test_the_text_goes_only_to_stdin(self):
        self.call(["chan", "--queue"], "stdin")
        calls = self.prog.calls()
        self.assertEqual(calls[0]["argv"], ["--queue"])
        self.assertEqual(calls[0]["stdin"], HOSTILE)

    def test_a_detached_channel_uses_its_registry_key_and_cleaned_call_arguments(self):
        env = self.box.env(SKEIN_TEST_RECIPIENT="session-22", SKEIN_TEST_HTTP_KEY="separate-key")
        program = os.path.join(self.box.bin, "chan")
        executor = RUNNER.ArgvExecutor(self.box.token, env, [TOKEN], {"chan": program},
                                       drop=("SKEIN_TEST_HTTP_KEY",))
        argv = ["chan", "--session", "{env:SKEIN_TEST_RECIPIENT}"]
        spec = {"argv": argv, "feed": "stdin", "detach": True}
        reply = RUNNER.CallResult(7, b"queued", b"", False)
        expected_env = {key: value for key, value in env.items() if key not in (SECRET_VAR, "SKEIN_TEST_HTTP_KEY")}

        with mock.patch.object(RUNNER, "run_detached", return_value=reply) as detached, \
                mock.patch.object(RUNNER, "run_program") as foreground:
            self.assertIs(executor.call(spec, "see " + TOKEN, 9), reply)
        foreground.assert_not_called()
        detached.assert_called_once_with([program, "--session", "session-22"], expected_env,
                                         b"see [redacted]", 9, [TOKEN], key=tuple(argv))

    def test_file_and_argument_feeds_expand_the_registry_environment(self):
        executor = RUNNER.ArgvExecutor(self.box.token, self.box.env(SKEIN_TEST_RECIPIENT="session-22"), [TOKEN])
        for feed, extra in (("file", ["{textFile}"]), ("arg", ["--", "{text}"])):
            with self.subTest(feed=feed):
                argv = ["chan", "--session", "{env:SKEIN_TEST_RECIPIENT}"] + extra
                executor.call({"argv": argv, "feed": feed}, "body", 5)
        calls = self.prog.calls()
        self.assertEqual([call["argv"][:2] for call in calls], [["--session", "session-22"]] * 2)

    def test_a_program_missing_from_preflight_is_refused_even_if_it_is_on_path(self):
        executor = RUNNER.ArgvExecutor(self.box.token, self.box.env(), [TOKEN], programs={})
        with self.assertRaises(RUNNER.ExecutorRefusal) as failure:
            executor.call({"argv": ["chan"], "feed": "stdin"}, "body", 5)
        self.assertIsInstance(failure.exception.reason, str)
        self.assertIn("chan", failure.exception.reason)
        self.assertIn("preflight", failure.exception.reason.lower())
        self.assertEqual(self.prog.calls(), [])

    def test_an_unsupported_feed_reports_the_requested_and_available_feeds(self):
        with self.assertRaises(RUNNER.ExecutorRefusal) as failure:
            self.call(["chan"], "unsupported-feed", text="body")
        self.assertIsInstance(failure.exception.reason, str)
        for name in ("unsupported-feed", "stdin", "file", "arg"):
            self.assertIn(name, failure.exception.reason.lower())
        self.assertEqual(self.prog.calls(), [])

    def test_the_text_goes_only_to_a_private_message_file_removed_after_the_call(self):
        self.call(["chan", "--prompt-file", "{textFile}"], "file")
        call = self.prog.calls()[0]
        self.assertEqual(len(call["argv"]), 2)
        path = call["argv"][1]
        self.assertEqual(os.path.dirname(path), self.box.token_dir)
        self.assertTrue(os.path.basename(path).startswith("msg-"))
        self.assertEqual(call["files"][path]["content"], HOSTILE)
        self.assertEqual(call["files"][path]["mode"], 0o600)
        self.assertEqual(self.box.messages(), [])

    def test_message_file_creation_preserves_an_existing_file(self):
        with tempfile.TemporaryDirectory(dir=self.box.root) as directory:
            busy, free = b"occupied", b"fresh-id"
            existing = os.path.join(directory, RUNNER.MESSAGE_FILE_PREFIX + busy.hex())
            with open(existing, "wb") as stored:
                stored.write(b"keep")

            with mock.patch.object(RUNNER.os, "urandom", side_effect=[busy, free]):
                result = RUNNER.write_message_file(self.box.token, "new text", directory)
            self.assertNotEqual(result, existing)
            with open(result, "rb") as stored:
                self.assertEqual(stored.read(), b"new text")

            with mock.patch.object(RUNNER.os, "urandom", return_value=busy):
                with self.assertRaises(RUNNER.ExecutorRefusal) as caught:
                    RUNNER.write_message_file(self.box.token, "another text", directory)
            self.assertIn("no free name", caught.exception.reason.lower())
            with open(existing, "rb") as stored:
                self.assertEqual(stored.read(), b"keep")

    def test_message_file_open_and_flush_errors_leave_no_partial_file(self):
        cases = (("open", OSError(errno.EACCES, "permission denied")),
                 ("fsync", OSError(errno.ENOSPC, "disk full")))
        for operation, error in cases:
            with self.subTest(operation=operation), tempfile.TemporaryDirectory(dir=self.box.root) as directory:
                with mock.patch.object(RUNNER.os, operation, side_effect=error):
                    with self.assertRaises(RUNNER.ExecutorRefusal) as caught:
                        RUNNER.write_message_file(self.box.token, "message", directory)
                self.assertIn(error.strerror, caught.exception.reason.lower())
                self.assertEqual(os.listdir(directory), [])

    def test_a_platform_with_binary_open_writes_the_message_without_newline_translation(self):
        binary = 0x8000

        def binary_open(path, flags, mode):
            self.assertTrue(flags & binary, "binary mode was omitted")
            return os.open(path, flags & ~binary, mode)

        windows_io = SimpleNamespace(path=os.path, urandom=os.urandom, open=binary_open,
                                     O_WRONLY=os.O_WRONLY, O_CREAT=os.O_CREAT, O_EXCL=os.O_EXCL,
                                     O_BINARY=binary, write=os.write, fsync=os.fsync, close=os.close)
        with tempfile.TemporaryDirectory(dir=self.box.root) as directory:
            with mock.patch.object(RUNNER, "os", windows_io):
                path = RUNNER.write_message_file(self.box.token, "first\nsecond\r\n", directory)
            with open(path, "rb") as stored:
                self.assertEqual(stored.read(), b"first\nsecond\r\n")

    def test_the_token_is_in_neither_argv_nor_environment_nor_message_file(self):
        for argv, feed in ((["chan", "--", "{text}"], "arg"), (["chan"], "stdin"),
                           (["chan", "{textFile}"], "file")):
            with self.subTest(feed=feed):
                self.call(argv, feed)
        calls = self.prog.calls()
        self.assertEqual(len(calls), 3)
        for call in calls:
            self.assertIsNone(call["env"][SECRET_VAR])
            self.assertNotIn(TOKEN, json.dumps(call["argv"]))
            self.assertNotIn(TOKEN, call["stdin"])
            for f in call["files"].values():
                self.assertNotIn(TOKEN, f["content"])

    def test_a_text_that_holds_the_token_reaches_no_feed_with_it(self):
        # Review finding C2 of wave 7: the class "the token nowhere" (#43)
        # covers the text of the event too - a preview that quotes the
        # token - replaced as the journal replaces it.
        text = "see " + TOKEN + " here"
        for argv, feed in ((["chan", "--", "{text}"], "arg"), (["chan"], "stdin"),
                           (["chan", "{textFile}"], "file")):
            with self.subTest(feed=feed):
                self.call(argv, feed, text=text)
        calls = self.prog.calls()
        self.assertEqual(len(calls), 3)
        self.assertEqual(calls[0]["argv"][-1], "see [redacted] here")
        self.assertEqual(calls[1]["stdin"], "see [redacted] here")
        (content,) = [f["content"] for f in calls[2]["files"].values()]
        self.assertEqual(content, "see [redacted] here")

    def test_an_argument_from_a_variable_that_holds_the_token_is_refused_before_the_call(self):
        with self.assertRaises(RUNNER.ExecutorRefusal):
            self.call(["chan", "--key", "{env:%s}" % SECRET_VAR], "stdin")
        self.assertEqual(self.prog.calls(), [])

    def test_a_literal_argument_with_the_token_is_refused_before_the_call(self):
        with self.assertRaises(RUNNER.ExecutorRefusal):
            self.call(["chan", "--key", TOKEN], "stdin")
        self.assertEqual(self.prog.calls(), [])

    def test_the_executor_keeps_its_own_copy_of_a_secret_list(self):
        secrets = [TOKEN]
        self.executor = RUNNER.ArgvExecutor(self.box.token, self.box.env(), secrets)
        secrets.clear()
        with self.assertRaises(RUNNER.ExecutorRefusal) as refused:
            self.call(["chan", "--key", TOKEN], "stdin")
        self.assertTrue(refused.exception.reason)
        self.assertEqual(self.prog.calls(), [])

    def test_a_call_past_its_timeout_is_killed(self):
        self.prog.respond([{"hang": True}])
        started = time.monotonic()
        result = self.call(["chan"], "stdin", timeout=1)
        self.assertTrue(result.timed_out)
        self.assertIsNone(result.exit_code)
        self.assertLess(time.monotonic() - started, 30)
        pid = self.prog.calls()[0]["pid"]

        def gone():
            try:
                os.kill(pid, 0)
            except ProcessLookupError:
                return True
            return False
        deadline = time.monotonic() + 10
        while not gone() and time.monotonic() < deadline:
            time.sleep(0.05)
        self.assertTrue(gone(), "the program outlived its timeout")

    def test_message_files_left_behind_are_removed_when_a_monitor_of_the_token_starts(self):
        leftover = os.path.join(self.box.token_dir, "msg-left0ver")
        with open(leftover, "w") as fh:
            fh.write("old text")
        other = os.path.join(self.box.token_dir, "keep-me")
        with open(other, "w") as fh:
            fh.write("x")
        registry = {"schemaVersion": 1, "general": {"about": "g", "source": "t", "warnings": ["w"]},
                    "agents": [], "channels": [], "shells": {"source": "t", "names": ["sh"]},
                    "zavodEngines": {}}
        runner = harness.load_runner(registry=base64.b64encode(json.dumps(registry).encode()).decode())
        reg = runner.load_registry()
        env = self.box.env(SKEIN_PUBLIC_URL="http://127.0.0.1:9", SKEIN_ISSUE="sk-43",
                           SKEIN_TOKEN_FILE=self.box.token, SKEIN_CLIENT="alpha", SKEIN_PLATFORM="posix",
                           SKEIN_MONITOR_CHANNEL="", SKEIN_MONITOR_BLIND="", SKEIN_MONITOR_MODE="run")
        settings = runner.read_settings(env, reg, mode="client")
        line = runner.preflight(self.box.token, env, reg, settings, detector=runner.Detector(),
                                placement=runner.place([], reg, settings.record))
        env["SKEIN_MONITOR_PREFLIGHT"] = str(line["preflightId"])
        held = runner.WorkingStart()
        with mock.patch.object(runner, "LOADER_MODE", "client"):
            held.begin(self.box.token, env, settings, "sk-43")
        self.addCleanup(held.release)
        self.assertFalse(os.path.exists(leftover))
        self.assertTrue(os.path.exists(other))


class _Listener(object):
    """A listening socket that accepts connections and records every byte
    it receives."""

    def __init__(self, family, address):
        self.sock = socket.socket(family, socket.SOCK_STREAM)
        self.sock.bind(address)
        self.sock.listen(8)
        self.address = self.sock.getsockname()
        self.accepted = 0
        # Connections whose end the listener has seen (the peer closed).
        self.ended = 0
        self.received = b""
        self._stop = False
        self.thread = threading.Thread(target=self._serve)
        self.thread.daemon = True
        self.thread.start()

    def _serve(self):
        self.sock.settimeout(0.2)
        while not self._stop:
            try:
                conn, _ = self.sock.accept()
            except socket.timeout:
                continue
            except OSError:
                return
            self.accepted += 1
            conn.settimeout(1)
            try:
                while True:
                    data = conn.recv(4096)
                    if not data:
                        break
                    self.received += data
            except OSError:
                pass
            finally:
                conn.close()
                self.ended += 1

    def settled(self, sec=10):
        """Wait until at least one connection was accepted and the end of
        every accepted one was seen: then no byte can still be on its way."""
        deadline = time.monotonic() + sec
        while time.monotonic() < deadline:
            if self.accepted >= 1 and self.ended >= self.accepted:
                return True
            time.sleep(0.02)
        return False

    def close(self):
        self._stop = True
        self.sock.close()
        self.thread.join(2)


@unittest.skipUnless(os.name == "posix", "the POSIX probes")
class PreflightProbeTest(unittest.TestCase):
    """Row #44: the preflight runs the real probe of each type; a probe that
    refuses moves the choice to the next method with the cause, a probe that
    passes takes the channel without any delivery call."""

    def setUp(self):
        self.box = Box(self)
        self.deliver1 = fake_channel.FakeProgram(self.box.bin, "deliver-one")
        self.deliver2 = fake_channel.FakeProgram(self.box.bin, "deliver-two")
        self.probe = fake_channel.FakeProgram(self.box.bin, "probe-one")

    def registry(self, probe):
        def channel(cid, program, probes):
            rec = {"id": cid, "about": cid, "source": "test", "step": 3, "order": 1 if cid == "one" else 2,
                   "kind": "addressed", "blind": False, "detect": {},
                   "executor": {"type": "argv", "argv": [program], "feed": "stdin", "timeoutSec": 1},
                   "idle": {"type": "none"}, "outcomes": [{"match": {"exitCode": 0}, "outcome": "queued"}],
                   "addressee": {"process": "none"},
                   "binaries": {"linux": [program], "macos": [program]}}
            if probes:
                rec["probes"] = probes
            else:
                rec["probeUndefined"] = True
            return rec
        doc = {"schemaVersion": 1, "general": {"about": "g", "source": "t", "warnings": ["w"]},
               "agents": [{"id": "alpha", "about": "a", "source": "t", "process": {"executables": ["alpha"]},
                           "methods": [
                               {"kind": "delivery", "channel": "one", "conditions": {}, "instruction": "I1"},
                               {"kind": "delivery", "channel": "two", "conditions": {}, "instruction": "I2"}]}],
               "channels": [channel("one", self.deliver1.path, [probe]), channel("two", self.deliver2.path, None)],
               "shells": {"source": "t", "names": ["sh"]}, "zavodEngines": {}}
        return base64.b64encode(json.dumps(doc).encode("utf-8")).decode("ascii")

    def preflight(self, probe, **extra):
        runner = harness.load_runner(registry=self.registry(probe))
        reg = runner.load_registry()
        env = self.box.env(SKEIN_PUBLIC_URL="http://127.0.0.1:9", SKEIN_ISSUE="sk-44",
                           SKEIN_TOKEN_FILE=self.box.token, SKEIN_CLIENT="alpha", SKEIN_PLATFORM="posix",
                           SKEIN_MONITOR_CHANNEL="", SKEIN_MONITOR_BLIND="", **extra)
        settings = runner.read_settings(env, reg, mode="client")
        return runner.preflight(self.box.token, env, reg, settings, detector=runner.Detector(),
                                placement=runner.place([], reg, settings.record))

    def assert_no_delivery(self):
        self.assertEqual(self.deliver1.calls(), [])
        self.assertEqual(self.deliver2.calls(), [])

    def assert_moved_on(self, line, cause):
        self.assertEqual(line["channel"], "two")
        self.assertIn("one: probe", line["reason"])
        self.assertIn(cause, line["reason"])
        self.assert_no_delivery()

    def argv_probe(self):
        return {"type": "argv", "source": "t", "argv": [self.probe.path, "status"],
                "results": [{"match": {"exitCode": 0}, "result": "available"},
                            {"match": {"exitCode": 7}, "result": "unavailable"}]}

    def test_an_argv_probe_answering_unavailable_moves_on(self):
        self.probe.respond([{"exit": 7}])
        self.assert_moved_on(self.preflight(self.argv_probe()), "unavailable")
        call = self.probe.calls()[0]
        self.assertEqual(call["argv"], ["status"])
        self.assertEqual(call["stdin"], "")
        self.assertEqual(call["files"], {})
        self.assertEqual(self.box.messages(), [])

    def test_the_addressee_check_preserves_types_and_ignores_object_key_order(self):
        self.probe.respond([
            {"exit": 0, "stdout": '{"nil":null,"text":"null","metadata":{"revision":7,"active":true}}'},
            {"exit": 0, "stdout": '{"nil":null,"text":"null","metadata":{"active":true,"revision":7}}'},
        ])
        command = {"argv": [self.probe.path, "check"],
                   "results": [{"match": {"exitCode": 0}, "result": "same"}],
                   "capture": ["missing", "nil", "text", "metadata"]}
        channel = {"addressee": {"command": command}}
        prober = RUNNER.SystemProbeRunner()
        env = self.box.env()

        first = dict(prober.capture(channel, env))
        second = dict(prober.capture(channel, env))

        self.assertIsNone(first["missing"])
        self.assertEqual(first["nil"], {"json": "null"})
        self.assertEqual(first["text"], "null")
        self.assertEqual(json.loads(first["metadata"]["json"]), {"active": True, "revision": 7})
        self.assertEqual(first["metadata"], second["metadata"])

    def test_a_hanging_argv_probe_times_out_and_moves_on(self):
        self.probe.respond([{"hang": True}])
        self.assert_moved_on(self.preflight(self.argv_probe()), "timed out")

    def test_a_directory_without_write_moves_on_and_keeps_no_file(self):
        if os.geteuid() == 0:
            # Permission bits do not stop root: a directory that is gone
            # takes no write either.
            target = os.path.join(self.box.root, "gone", "queue")
        else:
            target = os.path.join(self.box.root, "queue")
            os.mkdir(target, 0o500)
        line = self.preflight({"type": "dir-writable", "source": "t", "path": "{env:QUEUE_DIR}"},
                              QUEUE_DIR=target)
        self.assert_moved_on(line, "unavailable")
        if os.path.isdir(target):
            self.assertEqual(os.listdir(target), [])

    def test_a_socket_that_refuses_moves_on(self):
        path = os.path.join(self.box.root, "nobody.sock")
        line = self.preflight({"type": "socket-connect", "source": "t", "path": "{env:CHAN_SOCK}"},
                              CHAN_SOCK=path)
        self.assert_moved_on(line, "unavailable")

    def test_an_unreachable_tcp_address_moves_on(self):
        free = socket.socket()
        free.bind(("127.0.0.1", 0))
        port = free.getsockname()[1]
        free.close()
        line = self.preflight({"type": "tcp-reach", "source": "t", "address": "{env:CHAN_ADDR}"},
                              CHAN_ADDR="127.0.0.1:%d" % port)
        self.assert_moved_on(line, "unavailable")

    def test_every_probe_type_that_passes_takes_the_channel_without_a_delivery(self):
        sock_path = os.path.join(self.box.root, "chan.sock")
        unix = _Listener(socket.AF_UNIX, sock_path)
        self.addCleanup(unix.close)
        tcp = _Listener(socket.AF_INET, ("127.0.0.1", 0))
        self.addCleanup(tcp.close)
        queue = os.path.join(self.box.root, "queue-ok")
        os.mkdir(queue, 0o700)
        self.probe.respond([{"exit": 0}])
        cases = [
            ("argv", self.argv_probe(), {}),
            ("dir-writable", {"type": "dir-writable", "source": "t", "path": "{env:QUEUE_DIR}"},
             {"QUEUE_DIR": queue}),
            ("socket-connect", {"type": "socket-connect", "source": "t", "path": "{env:CHAN_SOCK}"},
             {"CHAN_SOCK": sock_path}),
            ("tcp-reach", {"type": "tcp-reach", "source": "t", "address": "{env:CHAN_ADDR}"},
             {"CHAN_ADDR": "127.0.0.1:%d" % tcp.address[1]}),
        ]
        for kind, probe, extra in cases:
            with self.subTest(probe=kind):
                line = self.preflight(probe, **extra)
                self.assertEqual(line["method"], "detached")
                self.assertEqual(line["channel"], "one")
        self.assert_no_delivery()
        self.assertEqual(os.listdir(queue), [])
        self.assertTrue(unix.settled(), "the unix listener saw no whole connection")
        self.assertTrue(tcp.settled(), "the tcp listener saw no whole connection")
        self.assertEqual(unix.received, b"")
        self.assertEqual(tcp.received, b"")


class ProbeHomeTest(unittest.TestCase):
    """A probe path under "~/" takes the home of the agent process as its
    programs do: HOME, else USERPROFILE on Windows (the Codex record's
    ~/.codex after CODEX_SQLITE_HOME and CODEX_HOME)."""

    def test_the_home_of_a_windows_process_without_home(self):
        with mock.patch.object(os, "name", "nt"):
            self.assertEqual(RUNNER.expand_path_value("~/.codex", {"USERPROFILE": "/users/ivan"}),
                             os.path.join("/users/ivan", ".codex"))
            self.assertEqual(RUNNER.expand_path_value("~/.codex", {"HOME": "/home/x", "USERPROFILE": "/u"}),
                             os.path.join("/home/x", ".codex"))
            with self.assertRaises(RUNNER.ExecutorRefusal):
                RUNNER.expand_path_value("~/.codex", {})

    def test_posix_takes_home_only(self):
        with self.assertRaises(RUNNER.ExecutorRefusal):
            RUNNER.expand_path_value("~/.codex", {"USERPROFILE": "/users/ivan"})


class ThreadReadRequestTest(unittest.TestCase):
    """The request executor on a pipe that cannot be read without blocking
    (Windows with Python below 3.12, a monitor without client: US-1, INV-7):
    a reader thread hands its answer over, and the limit of a request still
    holds; no traceback."""

    def setUp(self):
        patch = mock.patch.dict(RUNNER.__dict__, {"pipe_reads_without_blocking": lambda: False})
        patch.start()
        self.addCleanup(patch.stop)

    def serve(self, respond):
        server = harness.ScriptedServer(respond)
        self.addCleanup(server.stop)
        executor = RUNNER.Executor()
        self.addCleanup(executor.stop)
        return server, executor

    def test_the_answer_comes_through_the_reader_thread(self):
        server, executor = self.serve(lambda h, qs: h.send_json(200, {"items": []}))
        answer = executor.request(server.url() + "/agent/v1/notifications/poll", TOKEN)
        self.assertIsNotNone(executor.lines)
        self.assertEqual(answer.get("status"), 200)
        self.assertEqual(json.loads(answer["body"]), {"items": []})

    def test_the_limit_of_a_request_holds(self):
        def slow(h, qs):
            time.sleep(3)
            h.send_json(200, {})

        server, executor = self.serve(slow)
        with mock.patch.dict(RUNNER.__dict__, {"REQUEST_LIMIT_SEC": 0.5}):
            answer = executor.request(server.url() + "/x", TOKEN)
        # The executor's own timeout or the limit of the wait, whichever ends
        # first: a failure, not a hang.
        self.assertEqual(answer.get("status"), 0)


class PolledWaitTest(unittest.TestCase):
    """The polled wait (Windows, Python 3.12+): after its timeout the call
    ends within one more grace even when the kill does not end the program
    (its outcome is unknown, a timeout)."""

    @unittest.skipUnless(sys.platform.startswith("linux"), "non-blocking pipes of POSIX")
    def test_the_polled_call_writes_all_input_and_caps_each_output_separately(self):
        cap = 8192
        payload = b"abcdefgh" * 1600
        code = (
            "import os, sys\n"
            "data = sys.stdin.buffer.read()\n"
            "sys.stdout.buffer.write(os.environ['SKEIN_TEST_MARKER'].encode('ascii') + data[::-1])\n"
            "sys.stderr.buffer.write(b'e' * 8192)\n"
            "sys.exit(7 if len(data) == 12800 and os.getsid(0) == os.getpid() else 8)\n"
        )
        write = os.write

        def write_nonblocking(fd, data):
            self.assertFalse(os.get_blocking(fd), "the call could wait forever for the child to read")
            return write(fd, data)

        with mock.patch.object(RUNNER, "OUTPUT_CAP_BYTES", cap), \
                mock.patch.object(RUNNER.os, "write", write_nonblocking):
            result = RUNNER._run_polled([sys.executable, "-c", code], {"SKEIN_TEST_MARKER": "child:"},
                                        payload, 4)
        self.assertFalse(result.timed_out)
        self.assertEqual(result.exit_code, 7)
        self.assertEqual(result.stdout, (b"child:" + payload[::-1])[:cap])
        self.assertTrue(result.truncated)
        self.assertEqual(result.stderr, b"e" * cap)
        self.assertFalse(result.stderr_truncated)

    @unittest.skipUnless(sys.platform.startswith("linux"), "non-blocking pipes of POSIX")
    def test_the_polled_call_closes_inherited_descriptors_and_unused_input(self):
        read_fd, write_fd = os.pipe()
        self.addCleanup(os.close, read_fd)
        self.addCleanup(os.close, write_fd)
        os.set_inheritable(read_fd, True)
        code = (
            "import os, sys\n"
            "try:\n"
            "    os.fstat(int(sys.argv[1]))\n"
            "except OSError:\n"
            "    sys.stdout.write('{\"ready\": true}')\n"
            "    sys.exit(0 if sys.stdin.buffer.read() == b'' else 1)\n"
            "sys.exit(2)\n"
        )
        result = RUNNER._run_polled([sys.executable, "-c", code, str(read_fd)], {}, None, 4)
        self.assertFalse(result.timed_out)
        self.assertEqual(result.exit_code, 0)
        self.assertEqual(result.json, {"ready": True})
        self.assertFalse(result.truncated)

    @unittest.skipUnless(sys.platform.startswith("linux"), "non-blocking pipes of POSIX")
    def test_the_polled_call_reads_stderr_after_the_child_closes_its_input(self):
        code = "import os,sys\nos.close(0)\nsys.stderr.buffer.write(b'e' * 1500)\n"
        with mock.patch.object(RUNNER, "OUTPUT_CAP_BYTES", 1024):
            result = RUNNER._run_polled([sys.executable, "-c", code], {}, b"message" * 5000, 4)
        self.assertFalse(result.timed_out)
        self.assertEqual(result.exit_code, 0)
        self.assertEqual(result.stderr, b"e" * 1024)
        self.assertTrue(result.stderr_truncated)
        self.assertIsNone(result.sign_stderr)

    def test_a_polled_call_reports_why_its_program_cannot_start(self):
        cause = "executable fixture not found"
        for refused in (FileNotFoundError(errno.ENOENT, cause), OSError(cause)):
            with self.subTest(refused=refused), \
                    mock.patch.object(RUNNER.subprocess, "Popen", side_effect=refused):
                with self.assertRaises(RUNNER.ExecutorRefusal) as failure:
                    RUNNER._run_polled(["unavailable-program"], {}, None, 4)
                self.assertIn(cause, failure.exception.reason)

    def test_a_polled_call_waits_for_progress_and_stops_at_its_deadline(self):
        clock = FakeMonotonic(step=0.25)
        deadline = clock.t + 0.25 + 0.5
        proc = mock.Mock(stdin=None, returncode=None)
        proc.stdout.fileno.return_value = 10
        proc.stderr.fileno.return_value = 11
        proc.poll.return_value = None
        killed = []
        waits = []
        tree = mock.Mock(failure=None)
        tree.kill.side_effect = lambda: killed.append(clock.t)

        def wait(timeout):
            waits.append(timeout)
            if len(waits) == 1:
                raise RUNNER.subprocess.TimeoutExpired("program", timeout)
            proc.returncode = -9
            return proc.returncode

        proc.wait.side_effect = wait

        def read(_fd, _size):
            if killed:
                return b""
            raise BlockingIOError()

        with mock.patch.object(RUNNER.subprocess, "Popen", return_value=proc), \
                mock.patch.object(RUNNER, "_ProcessTree", return_value=tree), \
                mock.patch.object(RUNNER.os, "set_blocking", create=True), \
                mock.patch.object(RUNNER.os, "read", read), \
                mock.patch.object(RUNNER.time, "monotonic", clock), \
                mock.patch.object(RUNNER.time, "sleep") as rest:
            result = RUNNER._run_polled(["program"], {}, None, 0.5)
        self.assertTrue(result.timed_out)
        self.assertIsNone(result.exit_code)
        self.assertEqual(killed[0], deadline)
        self.assertGreater(rest.call_count, 0)
        self.assertEqual(len(waits), 2)

    def test_a_polled_call_counts_all_chunks_and_preserves_a_tree_failure(self):
        proc = mock.Mock(stdin=None, returncode=7)
        proc.stdout.fileno.return_value = 10
        proc.stderr.fileno.return_value = 11
        proc.poll.return_value = 7
        chunks = {10: iter((b"abc", b"de", b"f", b"")), 11: iter((b"12", b"34", OSError()))}
        first_read = True
        closed = set()
        tree = mock.Mock(failure="fixture tree could not be closed")

        def read(fd, _size):
            nonlocal first_read
            if first_read:
                first_read = False
                raise BlockingIOError()
            chunk = next(chunks[fd])
            if isinstance(chunk, OSError):
                closed.add(fd)
                raise chunk
            if not chunk:
                closed.add(fd)
            return chunk

        def sleep(_seconds):
            self.assertEqual(closed, set(chunks), "an output pipe was ready while the call waited")

        with mock.patch.object(RUNNER, "OUTPUT_CAP_BYTES", 4), \
                mock.patch.object(RUNNER.subprocess, "Popen", return_value=proc), \
                mock.patch.object(RUNNER, "_ProcessTree", return_value=tree), \
                mock.patch.object(RUNNER.os, "set_blocking", create=True), \
                mock.patch.object(RUNNER.os, "read", read), \
                mock.patch.object(RUNNER.time, "sleep", sleep):
            result = RUNNER._run_polled(["program"], {}, None, 4)
        self.assertEqual(result.exit_code, 7)
        self.assertFalse(result.timed_out)
        self.assertEqual((result.stdout, result.truncated), (b"abcd", True))
        self.assertEqual((result.stderr, result.stderr_truncated), (b"1234", False))
        self.assertEqual(result.tree_failure, "fixture tree could not be closed")
        proc.stdout.close.assert_called_once_with()
        proc.stderr.close.assert_called_once_with()

    def test_a_polled_call_drains_both_pipes_until_the_reader_grace_expires(self):
        proc = mock.Mock(stdin=None, returncode=0)
        proc.stdout.fileno.return_value = 10
        proc.stderr.fileno.return_value = 11
        proc.poll.return_value = 0
        clock = FakeMonotonic(step=0.5)
        ended_at = clock.t + 1
        grace = 2.5
        closed = set()

        def read(fd, _size):
            if clock.t >= ended_at + grace:
                return b"late"
            if not closed:
                closed.add(fd)
                return b""
            if clock.t < ended_at + 1:
                return b"last output"
            raise BlockingIOError()

        with mock.patch.object(RUNNER, "_READER_GRACE_SEC", grace), \
                mock.patch.object(RUNNER.subprocess, "Popen", return_value=proc), \
                mock.patch.object(RUNNER, "_ProcessTree", return_value=mock.Mock(failure=None)), \
                mock.patch.object(RUNNER.os, "set_blocking", create=True), \
                mock.patch.object(RUNNER.os, "read", read), \
                mock.patch.object(RUNNER, "time", mock.Mock(monotonic=clock)):
            result = RUNNER._run_polled(["program"], {}, None, 4)
        self.assertEqual(result.exit_code, 0)
        self.assertIs(result.timed_out, False)
        self.assertEqual(result.stdout, b"" if 10 in closed else b"last output")
        self.assertEqual(result.stderr, b"" if 11 in closed else b"last output")

    def test_a_polled_call_reaps_the_program_when_the_tree_cannot_be_created(self):
        proc = mock.Mock(returncode=None, stdin=None)
        with mock.patch.object(RUNNER.subprocess, "Popen", return_value=proc), \
                mock.patch.object(RUNNER, "_ProcessTree", side_effect=RuntimeError("tree setup failed")):
            with self.assertRaisesRegex(RuntimeError, "tree setup failed"):
                RUNNER._run_polled(["program"], {}, None, 4)
        proc.kill.assert_called_once_with()
        self.assertTrue(proc.wait.called)

    def test_a_polled_call_finishes_the_input_pipe_after_a_write_or_a_refusal(self):
        for refused in (False, True):
            with self.subTest(refused=refused):
                proc = mock.Mock(returncode=0)
                proc.stdin.fileno.return_value = 9
                proc.stdout.fileno.return_value = 10
                proc.stderr.fileno.return_value = 11
                proc.poll.side_effect = lambda: 0 if proc.stdin.close.called else None
                tree = mock.Mock(failure=None)
                stdout = iter((b"answer", b""))
                writes = []
                empty_waits = []

                def write(fd, data):
                    writes.append((fd, bytes(data)))
                    self.assertEqual(writes, [(9, b"x")])
                    if refused:
                        raise BrokenPipeError()
                    return 1

                def read(fd, _size):
                    if not proc.stdin.close.called:
                        raise BlockingIOError()
                    return next(stdout) if fd == 10 else b""

                def sleep(_seconds):
                    empty_waits.append(proc.poll.call_count)

                with mock.patch.object(RUNNER.subprocess, "Popen", return_value=proc), \
                        mock.patch.object(RUNNER, "_ProcessTree", return_value=tree), \
                        mock.patch.object(RUNNER.os, "set_blocking", create=True), \
                        mock.patch.object(RUNNER.os, "read", read), \
                        mock.patch.object(RUNNER.os, "write", write), \
                        mock.patch.object(RUNNER.time, "sleep", sleep):
                    result = RUNNER._run_polled(["program"], {}, b"x", 4)
                self.assertFalse(result.timed_out)
                self.assertEqual((result.exit_code, result.stdout), (0, b"answer"))
                self.assertEqual(writes, [(9, b"x")])
                if not refused:
                    self.assertNotIn(1, empty_waits, "writing one byte already made progress")

    @unittest.skipUnless(sys.platform.startswith("linux"), "non-blocking pipes of POSIX")
    def test_a_program_the_kill_does_not_end_does_not_hold_the_call(self):
        box = {}

        def call():
            box["result"] = RUNNER._run_polled([sys.executable, "-c", "import time; time.sleep(8)"],
                                               dict(os.environ), None, 0.3)

        with mock.patch.object(RUNNER.PosixPlatform, "tree_kill", staticmethod(lambda proc, job: None)):
            worker = threading.Thread(target=call)
            worker.daemon = True
            worker.start()
            worker.join(6)
        self.assertFalse(worker.is_alive(), "the call waits for a program it could not kill")
        self.assertTrue(box["result"].timed_out)
        self.assertIsNone(box["result"].exit_code)

    def test_a_program_without_its_tree_is_killed_and_reaped_within_the_grace(self):
        proc = mock.Mock()

        def unreaped(timeout=None):
            self.assertIsNotNone(timeout)
            self.assertGreater(timeout, 0)
            raise RUNNER.subprocess.TimeoutExpired("program", timeout)

        proc.wait.side_effect = unreaped
        self.assertIsNone(RUNNER._end_tree(proc, None))
        proc.kill.assert_called_once_with()
        proc.wait.assert_called_once()


class ProgramIOTest(unittest.TestCase):
    @unittest.skipUnless(os.name == "posix", "the POSIX process session")
    def test_a_posix_call_starts_in_its_own_session(self):
        code = "import os, sys\nsys.exit(0 if os.getsid(0) == os.getpid() else 1)\n"
        result = RUNNER._run_posix([sys.executable, "-c", code], {}, None, 4)
        self.assertFalse(result.timed_out)
        self.assertEqual(result.exit_code, 0)

    @unittest.skipUnless(os.name == "posix", "the POSIX process session")
    def test_a_posix_timeout_ends_and_reaps_the_program_s_process_group(self):
        clock = FakeMonotonic(step=0.25)
        deadline = clock.t + 0.25 + 0.5
        proc = mock.Mock(pid=120, stdin=None, returncode=None)
        proc.stdout.fileno.return_value = 10
        proc.stderr.fileno.return_value = 11
        killed = []

        def kill_group(group):
            self.assertEqual(group, proc.pid)
            killed.append(clock.t)

        def reap():
            proc.returncode = -9
            return proc.returncode

        proc.wait.side_effect = reap
        turns = []

        def select(reading, _writing, _errors, timeout):
            self.assertIsNotNone(timeout, "the pipe wait must end before the next deadline check")
            self.assertGreater(timeout, 0)
            turns.append(clock.t)
            self.assertLessEqual(len(turns), 6, "the process waited beyond its deadline")
            return (reading if killed else [], [], [])

        with mock.patch.object(RUNNER.subprocess, "Popen", return_value=proc), \
                mock.patch.object(RUNNER, "_ended_unreaped", lambda child: child.returncode is not None), \
                mock.patch.object(RUNNER.PosixPlatform, "kill_group", staticmethod(kill_group)), \
                mock.patch.object(RUNNER.os, "set_blocking"), \
                mock.patch.object(RUNNER.os, "read", return_value=b""), \
                mock.patch.object(RUNNER.time, "monotonic", clock), \
                mock.patch.object(RUNNER.select, "select", select):
            result = RUNNER._run_posix(["program"], {}, None, 0.5)
        self.assertTrue(result.timed_out)
        self.assertIsNone(result.exit_code)
        self.assertEqual(killed[0], deadline)
        proc.wait.assert_called_once_with()

    def test_the_process_is_resumed_in_its_own_tree(self):
        platform = mock.Mock()
        proc, job = object(), object()
        platform.tree_make.return_value = job
        platform.tree_kill.return_value = "termination failed"
        with mock.patch.object(RUNNER, "current_platform", return_value=platform):
            tree = RUNNER._ProcessTree(proc)
            tree.start()
            tree.kill()
        self.assertEqual(platform.mock_calls, [
            mock.call.tree_make(proc), mock.call.tree_start(proc, job), mock.call.tree_kill(proc, job),
        ])
        self.assertEqual(tree.failure, "termination failed")

    def test_multiple_reads_form_one_stdout_value(self):
        pipe = mock.Mock(spec=["read"])
        pipe.read.side_effect = [b'{"status":', b'"ready"}', b""]
        reader = RUNNER._Reader(pipe)
        reader.run()
        self.assertEqual(reader.data(), b'{"status":"ready"}')

    def test_a_blocked_writer_cannot_keep_the_runner_alive(self):
        writer = RUNNER._Writer(mock.Mock(), b"event")
        self.assertTrue(writer.daemon)


class ProbeProgramOfThePreflightTest(unittest.TestCase):
    """Round 2 of the wave 11 review, line 9: the probe runs the program the
    preflight found with the agent process (its own executable, which no
    PATH names), never another program of that name on the PATH; a program
    of the channel's own check or wait that is not found leaves the channel
    unavailable at the preflight."""

    def preflight(self, idle_program=None):
        import fake_proc
        box = Box(self)
        vendor = os.path.join(box.root, "vendor")
        os.mkdir(vendor, 0o700)
        own = fake_channel.FakeProgram(vendor, "tool")
        own.respond([{"exit": 0}])
        decoy = fake_channel.FakeProgram(box.bin, "tool")
        decoy.respond([{"exit": 0}])
        channel = {"id": "own", "about": "own", "source": "t", "step": 3, "order": 1, "kind": "addressed",
                   "blind": False, "detect": {},
                   "executor": {"type": "argv", "argv": ["tool", "send"], "feed": "stdin", "timeoutSec": 1},
                   "idle": {"type": "none"}, "outcomes": [{"match": {"exitCode": 0}, "outcome": "queued"}],
                   "probes": [{"type": "argv", "source": "t", "argv": ["tool", "status"],
                               "results": [{"match": {"exitCode": 0}, "result": "available"}]}],
                   "addressee": {"process": "none"}, "binaries": {"linux": ["tool"], "macos": ["tool"]}}
        if idle_program:
            channel["idle"] = {"type": "argv", "argv": [idle_program, "wait"], "timeoutSec": 1}
        doc = {"schemaVersion": 1, "general": {"about": "g", "source": "t", "warnings": ["w"]},
               "agents": [{"id": "tool", "about": "a", "source": "t", "process": {"executables": ["tool"]},
                           "methods": [{"kind": "delivery", "channel": "own", "conditions": {}, "instruction": "I"}]}],
               "channels": [channel], "shells": {"source": "t", "names": ["sh", "bash"]}, "zavodEngines": {}}
        runner = harness.load_runner(registry=base64.b64encode(json.dumps(doc).encode("utf-8")).decode("ascii"))
        reg = runner.load_registry()
        env = box.env(SKEIN_PUBLIC_URL="http://127.0.0.1:9", SKEIN_ISSUE="sk-44", SKEIN_TOKEN_FILE=box.token,
                      SKEIN_CLIENT="tool", SKEIN_PLATFORM="posix", SKEIN_MONITOR_CHANNEL="", SKEIN_MONITOR_BLIND="")
        source = fake_proc.FakeProcesses()
        source.add(9001, 9000, "python3", ["python3", "-c", "_SKEIN_LOADER_MODE = 'client'"])
        source.add(9000, 8999, "bash")
        source.add(8999, 1, "tool", [own.path], executable=own.path)
        settings = runner.read_settings(env, reg, mode="client")
        pl = runner.place(runner.ancestry(source, 9001), reg, settings.record, self_pid=9001)
        line = runner.preflight(box.token, env, reg, settings, detector=runner.Detector(), placement=pl)
        return line, own, decoy

    def test_the_probe_runs_the_agent_s_own_program(self):
        line, own, decoy = self.preflight()
        self.assertEqual(line["channel"], "own")
        self.assertEqual([c["argv"] for c in own.calls()], [["status"]])
        self.assertEqual(decoy.calls(), [])

    def test_a_check_program_not_found_leaves_the_channel_unavailable(self):
        line, own, decoy = self.preflight(idle_program="no-such-waiter")
        self.assertEqual((line["method"], line["channel"]), ("journal", None))
        self.assertIn("no-such-waiter", line["reason"])

    def test_the_probe_reuses_the_program_checked_for_its_channel(self):
        secret = "private-probe-value"
        runner = RUNNER.SystemProbeRunner([secret], drop=("HTTP_KEY",))
        path = os.path.abspath(os.path.join("fixture", "tool"))
        runner.programs = {"selected": {"tool": path}, "other": {"tool": path + "-other"}}
        channel = {"id": "selected", "executor": {"type": "argv", "argv": ["tool", "send"], "timeoutSec": 2}}
        probe = {"type": "argv", "argv": ["tool", "status", "{env:LABEL}"],
                 "results": [{"match": {"exitCode": 0, "json": {"label": "{env:LABEL}"},
                                        "stderrContains": "probe-ready"}, "result": "available"}]}
        env = {"LABEL": "work", "COPIED_SECRET": "before-" + secret, "HTTP_KEY": "drop-by-name"}
        result = RUNNER.CallResult(0, b'{"label":"work"}', b"probe-ready", False)
        with mock.patch.object(RUNNER, "run_program", return_value=result) as run:
            self.assertEqual(runner.run(channel, probe, env), "available")
        run.assert_called_once_with([path, "status", "work"], {"LABEL": "work"}, None, 2, [secret])

        timed_out = RUNNER.CallResult(None, b"", b"", True)
        with mock.patch.object(RUNNER, "run_program", return_value=timed_out):
            with self.assertRaises(RUNNER.ProbeError) as caught:
                runner.run(channel, probe, env)
        self.assertIn("timed out", str(caught.exception).lower())
        self.assertIn("2 s", str(caught.exception))


if __name__ == "__main__":
    unittest.main()

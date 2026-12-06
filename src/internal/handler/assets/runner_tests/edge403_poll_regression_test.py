#!/usr/bin/env python3
"""Regression scenario of the poll: a 403 an edge in front of Skein answers
with its own HTML page is a transient failure of the runner, not the loss
of visibility.

A runner subprocess polls a test server that answers every poll with such
a page. The runner keeps polling: no stop line, the token stays, and after
the failures outlast the stall threshold it prints degraded poll_failing
with lastStatus 403; then the test stops it. A runner that takes any 403
for the loss of visibility ends with a stop line instead: the seam reads it
to the end of stdout and the test fails on it.

The file stands alone on purpose: it uses only the standard library and the
harness interfaces render_runner, ScriptedServer, ROOT and subprocess_runner,
and keeps its own seam (the runner's streams read while it runs) and
helpers, so it can be laid over an earlier tree of the runner.

Run on its own: python3 internal/handler/assets/runner_tests/edge403_poll_regression_test.py
"""

import json
import os
import shutil
import subprocess
import sys
import tempfile
import threading
import time
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)

from harness import ROOT, ScriptedServer, render_runner, subprocess_runner  # noqa: E402

# The page an edge answers its 403 with; the marker must reach no line of
# the runner.
EDGE_MARKER = "EDGE-403-MARKER"
EDGE_HTML = ("<html><body><h1>403 Forbidden</h1>%s</body></html>" % EDGE_MARKER).encode("ascii")
# How long the seam waits for the outcome before it fails the test: far above
# the stall threshold of the rendered runner (1 s) and its waits (1 to 2 s).
GUARD_SEC = 60


def place_token(test):
    """A token file 0600 in a private temporary directory; its path."""
    tmpdir = tempfile.mkdtemp(prefix="skein-edge403-")
    test.addCleanup(shutil.rmtree, tmpdir, True)
    path = os.path.join(tmpdir, "tok")
    with open(path, "w") as fh:
        fh.write("skm_" + "r" * 43)
    os.chmod(path, 0o600)
    return path


def edge_403(handler, qs):
    """The answer of the test server: the edge's 403 with its HTML page."""
    handler.send_response(403)
    handler.send_header("Content-Type", "text/html")
    handler.send_header("Content-Length", str(len(EDGE_HTML)))
    handler.end_headers()
    try:
        handler.wfile.write(EDGE_HTML)
    except (BrokenPipeError, ConnectionResetError):
        pass


class Seam(object):
    """The runner subprocess with its stdout and stderr read while it runs."""

    def __init__(self, test, url, token_path):
        tmpdir = tempfile.mkdtemp(prefix="skein-edge403-runner-")
        test.addCleanup(shutil.rmtree, tmpdir, True)
        runner_path = os.path.join(tmpdir, "runner.py")
        with open(runner_path, "w") as fh:
            fh.write(render_runner(poll_sec=1, ceiling_sec=2, stall_sec=1))
        env = dict(os.environ)
        env.pop("SKEIN_EXCLUDE_SESSION", None)
        env.update({"SKEIN_PUBLIC_URL": url, "SKEIN_TOKEN_FILE": token_path, "SKEIN_ISSUE": ROOT})
        self.proc = subprocess.Popen([sys.executable, runner_path], stdout=subprocess.PIPE,
                                     stderr=subprocess.PIPE, text=True, env=env)
        test.addCleanup(self.kill)
        self.lines = []
        self.err = []
        # Every line of each stream as read, before any parsing, and what
        # went wrong in a reader: the test sees both.
        self.raw_out = []
        self.raw_err = []
        self.reader_errors = []
        self.out_done = threading.Event()
        self.err_done = threading.Event()
        threading.Thread(target=self._pump_out, daemon=True).start()
        threading.Thread(target=self._pump_err, daemon=True).start()

    def _pump_out(self):
        try:
            for line in self.proc.stdout:
                self.raw_out.append(line)
                try:
                    self.lines.append(json.loads(line))
                except ValueError as exc:
                    self.reader_errors.append("stdout line is not JSON (%s): %r" % (exc, line))
        except Exception as exc:
            self.reader_errors.append("stdout reader: %r" % (exc,))
        finally:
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
        if self.reader_errors:
            raise AssertionError("the seam's readers failed: %r" % self.reader_errors)

    def outcome(self, timeout=GUARD_SEC):
        """The first stdout line that ends the scenario: degraded, or any line
        with a reason (a stop line). The end of stdout without one returns
        None; the guard timeout or a failed reader fails the test."""
        deadline = time.monotonic() + timeout
        while True:
            self.check_readers()
            done = self.out_done.is_set()
            for line in self.lines:
                if line.get("event") == "degraded" or "reason" in line:
                    return line
            if done:
                return None
            if time.monotonic() >= deadline:
                raise AssertionError("the guard timeout ran out; stdout %r, stderr %r" % (self.lines, self.err))
            time.sleep(0.02)

    def kill(self):
        if self.proc.poll() is None:
            self.proc.kill()
            self.proc.wait()

    def stop(self, timeout=GUARD_SEC):
        """End the runner and wait for the end of both streams; a stream that
        does not end within the guard timeout, or a failed reader, fails the
        test."""
        self.kill()
        if not (self.out_done.wait(timeout) and self.err_done.wait(timeout)):
            raise AssertionError("the runner's streams did not end; stdout %r, stderr %r"
                                 % (self.raw_out, self.raw_err))
        self.check_readers()


@subprocess_runner
class EdgeForbiddenPollTest(unittest.TestCase):

    def test_a_series_of_edge_403s_degrades_and_keeps_the_token(self):
        server = ScriptedServer(edge_403)
        self.addCleanup(server.stop)
        token_path = place_token(self)
        seam = Seam(self, server.url(), token_path)
        line = seam.outcome()
        stopped = [l for l in seam.lines if "reason" in l]
        self.assertEqual(stopped, [], "the runner stopped on an edge 403: %r" % seam.lines)
        self.assertIsNotNone(line, "the runner ended without a line: %r %r" % (seam.lines, seam.err))
        self.assertEqual((line["event"], line["cause"], line["lastStatus"]), ("degraded", "poll_failing", 403))
        self.assertTrue(os.path.exists(token_path), "the token went")
        self.assertGreaterEqual(len(server.requests), 2)
        seam.stop()
        self.assertFalse([l for l in seam.lines if "reason" in l], seam.lines)
        # Over the raw lines of both streams, read to their end.
        self.assertNotIn(EDGE_MARKER, seam.raw())


if __name__ == "__main__":
    unittest.main()

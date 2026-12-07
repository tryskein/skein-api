#!/usr/bin/env python3
"""The 403 path of the poll on the lowest Python of POSIX (D-2, D-5, INV-5,
SC-003, SC-006, SC-008): matrix rows 37-39, run by the progon kind pyunit36
on a Python 3.6 image and by pyunit on the current one.

The assembled runner runs in this process (harness.load_runner); its real
request executor talks to a raw test server that answers with the bytes a
case names, so the framing of the answer is exactly the case's. On Python
3.6 http.client returns the rest of a Content-Length body at an early end of
the connection without IncompleteRead and accepts the end of the connection
after the zero chunk, so a body read the ordinary way would pass a cut body
off as whole: every body below that is not whole still carries the whole
sign.

Run on its own: python3 internal/handler/assets/runner_tests/poll403_py36_test.py
Standard library of Python 3.6 only.
"""

import contextlib
import io
import json
import os
import select
import shutil
import socket
import sys
import tempfile
import threading
import time
import types
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)

import harness  # noqa: E402

SIGN = b'{"error":"visibility_lost"}'
TOKEN = "skm_" + "P" * 43
# The marker in the body of an edge's 403: it must reach no output.
EDGE_MARKER = b"EDGE-403-MARKER"
EDGE_HTML = b"<html><body><h1>403 Forbidden</h1>" + EDGE_MARKER + b"</body></html>"
# How long a held answer waits for the test to release it: far above every
# request limit below.
HOLD_SEC = 60


def answer_403(headers, body, version=b"HTTP/1.1"):
    """The bytes of a 403 answer with these header lines and body bytes."""
    return version + b" 403 Forbidden\r\n" + b"".join(h + b"\r\n" for h in headers) + b"\r\n" + body


def chunked(*chunks):
    """The chunked form of these chunks, without the zero chunk."""
    return b"".join(b"%x\r\n" % len(c) + c + b"\r\n" for c in chunks)


class RawServer(object):
    """A TCP server: reads the head of one request per connection and hands
    the connection to respond(server, conn); the connection closes when
    respond returns. respond may hold it until release is set."""

    def __init__(self, test, respond):
        self.respond = respond
        self.release = threading.Event()
        self.heads = []
        self.sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
        self.sock.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        self.sock.bind(("127.0.0.1", 0))
        self.sock.listen(8)
        self.stopping = False
        self.accepter = threading.Thread(target=self._accept)
        self.accepter.daemon = True
        self.accepter.start()
        test.addCleanup(self.stop)

    def _accept(self):
        while True:
            try:
                conn, _ = self.sock.accept()
            except OSError:
                return
            if self.stopping:
                conn.close()
                return
            worker = threading.Thread(target=self._serve, args=(conn,))
            worker.daemon = True
            worker.start()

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

    def base(self):
        return "http://127.0.0.1:%d" % self.sock.getsockname()[1]

    def stop(self):
        if self.stopping:
            return
        self.release.set()
        self.stopping = True
        try:
            with socket.create_connection(self.sock.getsockname(), timeout=10):
                pass
        except OSError:
            pass
        self.accepter.join(10)
        self.sock.close()


def sending(data):
    """respond: send these bytes, then close."""
    def respond(server, conn):
        conn.sendall(data)
    return respond


class FramingTest(unittest.TestCase):
    """Matrix row 37: a real answer, the real executor, poll_once. The sign
    framed by Content-Length, by chunks with a trailer and up to the end of
    the connection is the sign (so the executor reads the response's socket
    file on this Python); a body cut early, a chunked body cut before or in
    its trailer, and every invalid framing is no sign, the status 403
    kept."""

    def poll(self, data):
        runner = harness.load_runner(limit_sec=15)
        server = RawServer(self, sending(data))
        executor = runner.Executor()
        try:
            return runner.poll_once(executor, server.base(), TOKEN, None)
        finally:
            executor.stop()

    def test_the_sign_in_every_valid_framing_stops(self):
        te = [b"Transfer-Encoding: chunked"]
        cases = (
            ("Content-Length", answer_403([b"Content-Length: %d" % len(SIGN)], SIGN)),
            ("chunked with a trailer", answer_403(te, chunked(SIGN[:10], SIGN[10:]) + b"0\r\nX-Trace: 1\r\n\r\n")),
            ("chunked without a trailer", answer_403(te, chunked(SIGN) + b"0\r\n\r\n")),
            ("up to the end of the connection", answer_403([], SIGN)),
            ("Content-Length on HTTP/1.0", answer_403([b"Content-Length: %d" % len(SIGN)], SIGN, b"HTTP/1.0")),
        )
        for name, data in cases:
            with self.subTest(case=name):
                self.assertEqual(self.poll(data), (403, None, None, "visibility_lost"))

    def test_a_cut_or_invalidly_framed_sign_is_no_sign(self):
        te = b"Transfer-Encoding: chunked"
        length = b"Content-Length: %d" % len(SIGN)
        cases = (
            ("the connection ends before Content-Length", answer_403([b"Content-Length: 100"], SIGN)),
            ("the connection ends before the zero chunk", answer_403([te], chunked(SIGN))),
            ("the connection ends after the zero chunk", answer_403([te], chunked(SIGN) + b"0\r\n")),
            ("the connection ends inside a trailer line", answer_403([te], chunked(SIGN) + b"0\r\nX-Trace: 1")),
            ("the connection ends before the empty line", answer_403([te], chunked(SIGN) + b"0\r\nX-Trace: 1\r\n")),
            ("a chunk cut short", answer_403([te], b"%x\r\n" % (len(SIGN) + 5) + SIGN)),
            ("Content-Length not a number", answer_403([b"Content-Length: 2x"], SIGN)),
            ("negative Content-Length", answer_403([b"Content-Length: -%d" % len(SIGN)], SIGN)),
            ("conflicting Content-Length", answer_403([length, b"Content-Length: %d" % (len(SIGN) + 1)], SIGN)),
            ("Transfer-Encoding other than chunked", answer_403([b"Transfer-Encoding: gzip"], SIGN)),
            ("chunked with a Content-Length", answer_403([te, length], chunked(SIGN) + b"0\r\n\r\n")),
            ("chunked on HTTP/1.0", answer_403([te], chunked(SIGN) + b"0\r\n\r\n", b"HTTP/1.0")),
        )
        for name, data in cases:
            with self.subTest(case=name):
                self.assertIn(SIGN, data)
                self.assertEqual(self.poll(data), (403, None, None, None))


class DecoderTest(unittest.TestCase):
    """Matrix row 38: the predicate and its decoder through poll_once. Every
    body that is not the sign holds a top-level "error":"visibility_lost"
    member, so only the decision on the whole, valid document tells them
    apart."""

    def setUp(self):
        self.runner = harness.load_runner()

    def decide(self, body):
        answer = {"status": 403, "retryAfter": None, "body": body.decode("latin-1")}
        executor = types.SimpleNamespace(request=lambda url, token: answer)
        out, err = io.StringIO(), io.StringIO()
        with contextlib.redirect_stdout(out), contextlib.redirect_stderr(err):
            result = self.runner.poll_once(executor, "https://example.test", TOKEN, None)
        self.assertEqual((out.getvalue(), err.getvalue()), ("", ""))
        return result

    def test_the_decision_on_the_whole_document(self):
        member = b'"error":"visibility_lost"'
        nested = 16000
        deep = b'{"error":"visibility_lost","x":' + b"[" * nested + b"]" * nested + b"}"
        self.assertLessEqual(len(deep), self.runner.ERROR_BODY_LIMIT)

        def padded(size):
            # The sign with a padding member: the whole body is size bytes.
            head, tail = b'{"error":"visibility_lost","pad":"', b'"}'
            return head + b"p" * (size - len(head) - len(tail)) + tail
        at_limit = padded(self.runner.ERROR_BODY_LIMIT)
        over_limit = padded(self.runner.ERROR_BODY_LIMIT + 1)
        self.assertEqual((len(at_limit), len(over_limit)),
                         (self.runner.ERROR_BODY_LIMIT, self.runner.ERROR_BODY_LIMIT + 1))
        not_the_sign = (
            ("a repeated error, the sign first", b'{"error":"visibility_lost","error":"rejected"}'),
            ("a repeated error, the sign last", b'{"error":"rejected","error":"visibility_lost"}'),
            ("NaN beside the sign", b'{"error":"visibility_lost","x":NaN}'),
            ("Infinity beside the sign", b'{"error":"visibility_lost","x":Infinity}'),
            ("-Infinity beside the sign", b'{"error":"visibility_lost","x":-Infinity}'),
            ("deep nesting in another member", deep),
            ("an array of pairs", b'[["error","visibility_lost"]]'),
            ("an array holding the sign", b"[" + SIGN + b"]"),
            ("the sign one byte over the body limit", over_limit),
        )
        for name, body in not_the_sign:
            with self.subTest(case=name):
                self.assertIn(b"visibility_lost", body)
                self.assertEqual(self.decide(body), (403, None, None, None))
        the_sign = (
            ("the sign", SIGN),
            ("the sign with a long integer", b'{"error":"visibility_lost","n":' + b"9" * 4301 + b"}"),
            ("the sign with a float", b'{"error":"visibility_lost","f":1e400}'),
            ("the sign after another member", b'{"x":1,' + member + b"}"),
            ("the sign at exactly the body limit", at_limit),
        )
        for name, body in the_sign:
            with self.subTest(case=name):
                self.assertEqual(self.decide(body), (403, None, None, "visibility_lost"))

    def test_numbers_are_not_converted(self):
        # The decoder's number hooks keep the text of a number: a float or an
        # integer in an ignored member is never converted (1e400 would be
        # inf, a long integer may be refused by a newer Python).
        calls = []
        real = json.loads

        def loads(text, **hooks):
            calls.append(hooks)
            return real(text, **hooks)
        self.runner.json = types.SimpleNamespace(loads=loads, dumps=json.dumps)
        self.assertEqual(self.decide(b'{"error":"visibility_lost","f":1e400,"n":12}'),
                         (403, None, None, "visibility_lost"))
        self.assertEqual(len(calls), 1)
        hooks = calls[0]
        self.assertEqual(hooks["parse_float"]("1e400"), "1e400")
        self.assertEqual(hooks["parse_int"]("9" * 4301), "9" * 4301)
        for constant in ("NaN", "Infinity", "-Infinity"):
            with self.assertRaises(ValueError):
                hooks["parse_constant"](constant)


class WorkStop(Exception):
    """Raised by the test in place of the first wait of work."""


class Lines(object):
    """A sink of work: the lines it takes."""

    def __init__(self):
        self.lines = []

    def lifecycle(self, line):
        self.lines.append(line)

    def notification(self, n):
        self.lines.append(n)


class BoundaryPipe(object):
    """The os module of the runner, its reads of a pipe refused (nothing
    there yet) until open; refused_with_data counts the refused reads while
    the pipe already held bytes."""

    def __init__(self):
        self.open = False
        self.refused_with_data = 0

    def read(self, fd, n):
        if not self.open:
            if select.select([fd], [], [], 0)[0]:
                self.refused_with_data += 1
            raise BlockingIOError()
        return os.read(fd, n)

    def __getattr__(self, name):
        return getattr(os, name)


class BoundaryClock(object):
    """The time module of the runner: monotonic stands still while the
    request waits for its executor; once the executor's pipe holds bytes,
    the next wait opens the pipe and moves the clock past the deadline. The
    wall clock is only the guard."""

    def __init__(self, proc, pipe, limit):
        self.proc = proc
        self.pipe = pipe
        self.limit = limit
        self.now = 1000.0
        self.passed = False
        self.guard = time.monotonic() + HOLD_SEC

    def monotonic(self):
        return self.now

    def sleep(self, seconds):
        if time.monotonic() >= self.guard:
            raise AssertionError("the executor wrote nothing within the guard timeout")
        if not self.passed:
            fd = self.proc().stdout.fileno()
            if select.select([fd], [], [], 0.01)[0] and self.pipe.refused_with_data:
                self.pipe.open = True
                self.passed = True
                self.now += self.limit + 1

    def __getattr__(self, name):
        return getattr(time, name)


class DeadlineAndWorkTest(unittest.TestCase):
    """Matrix row 39: a 403 head the executor has written when the request
    reaches its limit is the 403, its body held by the server; one cycle of
    work with an edge's HTML 403 neither stops nor prints the body, its
    stderr line carries the status; with the sign it stops
    visibility_lost."""

    def test_a_head_with_a_held_body_at_the_limit_is_the_403(self):
        # The request reads the executor's pipe only once its deadline has
        # come: until the executor has written the 403 head, every read of
        # the request finds nothing (BoundaryPipe) and its clock stands
        # still (BoundaryClock); then the clock passes the deadline and the
        # request takes what the pipe holds. The server holds the rest of
        # the body until the test allows it, which it does only after the
        # request answered.
        allow = threading.Event()
        closing = []
        fixture_errors = []

        def respond(server, conn):
            conn.sendall(answer_403([b"Content-Length: 100"], SIGN))
            if not allow.wait(HOLD_SEC):
                fixture_errors.append("the guard timeout ran out holding the body")
            elif not closing:
                try:
                    conn.sendall(b" " * (100 - len(SIGN)))
                except OSError:
                    pass
        runner = harness.load_runner(limit_sec=15)
        server = RawServer(self, respond)
        self.addCleanup(allow.set)
        self.addCleanup(closing.append, True)
        executor = runner.Executor()
        self.addCleanup(executor.stop)
        pipe = BoundaryPipe()
        clock = BoundaryClock(lambda: executor.proc, pipe, runner.REQUEST_LIMIT_SEC)
        runner.os = pipe
        runner.time = clock
        result = runner.poll_once(executor, server.base(), TOKEN, None)
        self.assertEqual(fixture_errors, [])
        self.assertFalse(allow.is_set(), "the body was allowed before the request answered")
        self.assertTrue(clock.passed, "the request answered before its deadline")
        # The head was written before the deadline and read only after it.
        self.assertEqual(pipe.refused_with_data, 1)
        self.assertEqual(result, (403, None, None, None))

    def one_cycle(self, data):
        """One cycle of work against an answer of these bytes: (the Stop it
        raised or None, the sink's lines, stderr, the token kept)."""
        runner = harness.load_runner(poll_sec=1, ceiling_sec=4, limit_sec=15, stall_sec=600)
        server = RawServer(self, sending(data))
        tmpdir = tempfile.mkdtemp(prefix="skein-poll403-")
        self.addCleanup(shutil.rmtree, tmpdir, True)
        token_file = os.path.join(tmpdir, "tok")
        with open(token_file, "w") as fh:
            fh.write(TOKEN)
        os.chmod(token_file, 0o600)

        def first_wait(seconds, sink):
            raise WorkStop()
        runner.sleep_or_hand_over = first_wait
        sink = Lines()
        executor = runner.Executor()
        err = io.StringIO()
        stop = None
        try:
            with contextlib.redirect_stderr(err):
                try:
                    runner.work(executor, server.base(), TOKEN, harness.ROOT, "", token_file, sink=sink)
                except WorkStop:
                    pass
                except runner.Stop as exc:
                    stop = exc
        finally:
            executor.stop()
        self.assertEqual(len(server.heads), 1)
        return stop, sink.lines, err.getvalue(), os.path.exists(token_file)

    def test_one_cycle_with_an_edge_html_403_backs_off(self):
        stop, lines, err, kept = self.one_cycle(
            answer_403([b"Content-Type: text/html", b"Content-Length: %d" % len(EDGE_HTML)], EDGE_HTML))
        self.assertIsNone(stop)
        self.assertEqual(lines, [])
        self.assertEqual(err.splitlines(), ["transient poll failure status=403; backing off 2.0s"])
        self.assertNotIn(EDGE_MARKER.decode("ascii"), err)
        self.assertTrue(kept)

    def test_one_cycle_with_the_sign_stops(self):
        stop, lines, err, kept = self.one_cycle(answer_403([b"Content-Length: %d" % len(SIGN)], SIGN))
        self.assertIsNotNone(stop, "work went on after the sign")
        self.assertEqual((stop.reason, stop.status), ("visibility_lost", 403))
        self.assertEqual(lines, [])
        self.assertEqual(err, "")


if __name__ == "__main__":
    unittest.main()

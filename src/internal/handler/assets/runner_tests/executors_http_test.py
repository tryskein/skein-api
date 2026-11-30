#!/usr/bin/env python3
"""Tests of the http executor of a channel (runner/executors.py, type
http, with its wiring into the delivery pipeline and the preflight):
matrix row #97.

The channel is a synthetic record of step 5 whose request goes to a test
HTTP server on 127.0.0.1 (fake_channel.FakeHTTPChannel); a second server
is where a redirect points. The monitor is the DeliverySink of the working
runner over the real ledger, journal and channel executor, with a virtual
clock. The key is the value of a variable of the agent process (the first
of the record's keyEnv that is set).

Run on its own: python3 internal/handler/assets/runner_tests/executors_http_test.py
Standard library of Python 3.6 only.
"""

import base64
import io
import json
import os
import shutil
import socket
import sys
import tempfile
import threading
import time
import unittest
from types import SimpleNamespace
from unittest import mock

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)

import deliver_test as delivery  # noqa: E402
import fake_channel  # noqa: E402
import harness  # noqa: E402

TOKEN = "skm_" + "H" * 43
KEY = "cdk_" + "K" * 40
TOKEN_KEY = "cdt_" + "W" * 40
SERVER = "https://skein.example"
ISSUE = "sk-9"
CURSOR = {"ts": "2026-01-01T00:00:00Z", "id": 7}
# A session id with characters a path must escape: it stays one element.
SESSION = "s 1/../x?y"
SESSION_IN_PATH = "s%201%2F..%2Fx%3Fy"
TABLE = [{"match": {"httpStatus": 201, "json": {"state": "queued"}}, "outcome": "queued"},
         {"match": {"httpStatus": 201, "json": {"state": "sent"}}, "outcome": "input-written"},
         {"match": {"httpStatus": 409}, "outcome": "refused-before-send"}]


def http_channel(timeout=2, key_env=("HOST_KEY", "HOST_TOKEN")):
    rec = {"id": "H", "about": "http host", "source": "test", "step": 5, "order": 1, "kind": "addressed",
           "blind": False, "detect": {"env": [{"name": "HOST_SESSION"}]},
           "executor": {"type": "http", "timeoutSec": timeout,
                        "http": {"method": "POST",
                                 "url": "{env:HOST_URL}/v0/sessions/{env:HOST_SESSION}/messages",
                                 "bodyField": "message"}},
           "idle": {"type": "none"}, "outcomes": TABLE, "addressee": {"process": "none"},
           "address": {"env": "HOST_SESSION"}, "probeUndefined": True}
    if key_env:
        rec["executor"]["http"]["keyEnv"] = list(key_env)
    return rec


def argv_channel():
    """A channel program next to the http channel: it must not see a key."""
    return {"id": "P", "about": "program", "source": "test", "step": 3, "order": 1, "kind": "addressed",
            "blind": False, "detect": {},
            "executor": {"type": "argv", "argv": ["chan-p"], "feed": "stdin", "timeoutSec": 2},
            "idle": {"type": "none"}, "outcomes": [{"match": {"exitCode": 0}, "outcome": "queued"}],
            "addressee": {"process": "none"}, "binaries": {"linux": ["chan-p"], "macos": ["chan-p"]},
            "probeUndefined": True}


def http_channel_b():
    """The next channel of the preflight after the http one: a program."""
    rec = argv_channel()
    rec.update({"id": "B", "executor": {"type": "argv", "argv": ["chan-b"], "feed": "stdin", "timeoutSec": 2},
                "binaries": {"linux": ["chan-b"], "macos": ["chan-b"]}})
    return rec


def note(i, preview="hello there"):
    return {"id": i, "type": "comment_added", "entity": {"type": "issue", "id": ISSUE},
            "actor": {"username": "bob"}, "actorSessionId": "s-1", "commentId": "c%d" % i,
            "bodyPreview": preview, "truncated": False}


class Calls(object):
    """The channel executor with a record of every call: the executor
    type, the virtual time and the timeout the pipeline gave it."""

    def __init__(self, inner, clock):
        self.inner = inner
        self.clock = clock
        self.secrets = inner.secrets
        self.programs = inner.programs
        self.calls = []

    def call(self, spec, text, timeout):
        self.calls.append((spec["type"], self.clock.now(), timeout))
        return self.inner.call(spec, text, timeout)


class World(object):
    """A user directory, the test server of the channel, the runner loaded
    with the channels and the agent's environment."""

    def __init__(self, test, channels=None):
        self.root = tempfile.mkdtemp(prefix="skein-http-")
        test.addCleanup(shutil.rmtree, self.root, True)
        self.bin = os.path.join(self.root, "bin")
        os.mkdir(self.bin, 0o700)
        self.server = fake_channel.FakeHTTPChannel()
        test.addCleanup(self.server.close)
        self.server.respond([{"status": 201, "json": {"messageId": "m-1", "state": "queued", "deepLink": "x"}}])
        self.env = fake_channel.with_path({"PATH": os.environ.get("PATH", os.defpath), "HOME": self.root,
                                           "XDG_STATE_HOME": os.path.join(self.root, "state"),
                                           "HOST_URL": self.server.url, "HOST_SESSION": SESSION,
                                           "HOST_KEY": KEY, "HOST_TOKEN": TOKEN_KEY,
                                           # No proxy for any host: the
                                           # requests go to the test servers.
                                           "no_proxy": "*"}, self.bin)
        self.clock = delivery.Clock()
        registry = {"schemaVersion": 1, "general": {"about": "g", "source": "t", "warnings": ["w"]},
                    "agents": [], "channels": channels or [http_channel()],
                    "shells": {"source": "t", "names": ["sh"]}, "zavodEngines": {}}
        self.runner = harness.load_runner(registry=base64.b64encode(json.dumps(registry).encode()).decode())
        self.reg = self.runner.load_registry()

    def monitor(self, channel="H", fallbacks=(), idle=None, captures=None):
        token_dir = os.path.join(self.root, "tok")
        if not os.path.isdir(token_dir):
            os.mkdir(token_dir, 0o700)
        token = os.path.join(token_dir, "token")
        with open(token, "w") as fh:
            fh.write(TOKEN)
        os.chmod(token, 0o600)
        identity = {"process": None, "addresses": [{"channel": channel, "value": SESSION, "qualifiers": []}],
                    "inherited": [], "terminal": None}
        if captures is not None:
            identity["captures"] = captures
        doc = {"method": "detached", "channel": channel, "fallbacks": list(fallbacks), "identity": identity,
               "preflightId": 1}
        r = self.runner
        journal = r.Journal(token, ISSUE, secrets=[TOKEN], env=self.env)
        ledger = r.Ledger(SERVER, "tok", r.identity_from_doc(identity), env=self.env, clock=self.clock.now)
        calls = Calls(r.ChannelExecutor(token, self.env, [TOKEN], None, self.reg), self.clock)
        sink = r.DeliverySink(journal, token, doc, self.reg, self.env, ledger, calls, ISSUE,
                              cancel=delivery.FakeCancel(), clock=self.clock, idle_window_sec=idle)
        return delivery.Monitor(self, sink, calls, journal, token)

    def journal_text(self, mon):
        try:
            with open(mon.journal.path) as fh:
                return fh.read()
        except OSError:
            return ""


class RequestFromTheRecordTest(unittest.TestCase):
    """Row #97: the method, the URL and the body come from the record; the
    key comes from the first variable of keyEnv that is set and goes in the
    Authorization header; the answer is classified by the status and the
    JSON field of the body."""

    def test_the_request_is_the_record_s(self):
        world = World(self)
        mon = world.monitor()
        mon.page([note(1, "please look")])
        reqs = world.server.requests()
        self.assertEqual(len(reqs), 1)
        self.assertEqual(reqs[0]["method"], "POST")
        self.assertEqual(reqs[0]["path"], "/v0/sessions/%s/messages" % SESSION_IN_PATH)
        body = json.loads(reqs[0]["body"])
        self.assertEqual(list(body), ["message"])
        self.assertIn("please look", body["message"])
        self.assertEqual(reqs[0]["headers"].get("Authorization"), "Bearer " + KEY)
        self.assertEqual([d[:3] for d in mon.deliveries()], [(1, "queued", "H")])

    def test_the_second_key_variable_when_the_first_is_unset(self):
        world = World(self)
        world.env["HOST_KEY"] = ""
        mon = world.monitor()
        mon.page([note(1)])
        self.assertEqual(world.server.requests()[0]["headers"].get("Authorization"), "Bearer " + TOKEN_KEY)

    def test_the_executor_defaults_to_a_text_field_and_get_has_no_payload(self):
        world = World(self)
        executor = world.runner.HTTPExecutor(world.env, [])
        spec = {"keyEnv": ["HOST_KEY"], "bodyFixed": {"source": "fixture"}}
        url = world.server.url + "/available"
        executor.request(spec, url, "POST", None, 2)
        executor.get(spec, url, 2)
        post, get = world.server.requests()

        post_headers = {name.lower(): value for name, value in post["headers"].items()}
        get_headers = {name.lower(): value for name, value in get["headers"].items()}
        self.assertEqual(post_headers["accept"].lower(), "application/json")
        self.assertEqual(post_headers["content-type"].lower(), "application/json")
        self.assertEqual(json.loads(post["body"]), {"source": "fixture", "text": ""})
        self.assertEqual(get["method"], "GET")
        self.assertFalse(get["body"])
        self.assertNotIn("content-type", get_headers)
        self.assertEqual(get_headers["authorization"], "Bearer " + KEY)

    def test_key_validation_refuses_before_the_request_with_a_reason(self):
        world = World(self)
        spec = {"keyEnv": ["HOST_KEY", "HOST_TOKEN"]}
        for env, missing in (({}, True), ({"HOST_KEY": "first\rsecond"}, False)):
            with self.subTest(missing=missing):
                executor = world.runner.HTTPExecutor(env, [])
                with self.assertRaises(world.runner.ExecutorRefusal) as caught:
                    executor.get(spec, world.server.url + "/available", 2)
                reason = caught.exception.reason
                self.assertIsInstance(reason, str)
                self.assertTrue(reason.strip())
                if missing:
                    self.assertIn("HOST_KEY", reason)
                    self.assertIn("HOST_TOKEN", reason)
        self.assertEqual(world.server.requests(), [])

    def test_a_key_used_by_the_executor_is_removed_from_the_body(self):
        world = World(self)
        executor = world.runner.HTTPExecutor(world.env, [])
        spec = {"keyEnv": ["HOST_KEY"]}
        executor.request(spec, world.server.url + "/messages", "POST", "send around " + KEY, 2)
        (sent,) = world.server.requests()
        text = json.loads(sent["body"])["text"]
        self.assertIn("send around ", text)
        self.assertNotIn(KEY, text)

    def test_each_answer_gives_one_outcome(self):
        cases = [("201 queued", {"status": 201, "json": {"state": "queued"}}, "queued"),
                 ("201 sent", {"status": 201, "json": {"state": "sent"}}, "input-written"),
                 ("201 of an unfamiliar state", {"status": 201, "json": {"state": "delivered"}}, "unknown"),
                 ("200 queued", {"status": 200, "json": {"state": "queued"}}, "unknown"),
                 ("401", {"status": 401, "json": {"error": "unauthorized"}}, "unknown"),
                 ("500", {"status": 500, "json": {}}, "unknown")]
        for name, answer, outcome in cases:
            with self.subTest(case=name):
                world = World(self)
                world.server.respond([answer])
                mon = world.monitor()
                mon.page([note(1)])
                self.assertEqual(len(world.server.requests()), 1)
                self.assertEqual([d[:3] for d in mon.deliveries()], [(1, outcome, "H")])


class RedirectTest(unittest.TestCase):
    """Row #97, the class "the key does not go to another address": a 3xx to
    another host is the answer — no request is sent again, the other
    server gets nothing, and the outcome is unknown (not repeated)."""

    def test_a_redirect_to_another_host_is_not_followed(self):
        for status in (301, 302, 307, 308):
            with self.subTest(status=status):
                world = World(self)
                other = fake_channel.FakeHTTPChannel()
                self.addCleanup(other.close)
                other.respond([{"status": 201, "json": {"state": "queued"}}])
                target = other.url.replace("127.0.0.1", "localhost") + "/v0/sessions/x/messages"
                world.server.respond([{"status": status, "headers": {"Location": target}, "json": {}}])
                mon = world.monitor()
                mon.page([note(1)])
                self.assertEqual(other.requests(), [])
                self.assertEqual(len(world.server.requests()), 1)
                self.assertEqual([d[:3] for d in mon.deliveries()], [(1, "unknown", "H")])


class KeyIsASecretTest(unittest.TestCase):
    """Row #97, INV-6: the key reaches only the Authorization header of its
    request — not the text of a delivery, not the journal, not the argument
    list or the environment of a channel program."""

    def test_a_text_that_carries_the_key_sends_it_redacted(self):
        world = World(self)
        mon = world.monitor()
        mon.page([note(1, "leak %s and %s here" % (KEY, TOKEN))])
        body = world.server.requests()[0]["body"]
        self.assertNotIn(KEY, body)
        self.assertNotIn(TOKEN, body)
        self.assertIn("leak", json.loads(body)["message"])
        journal = world.journal_text(mon)
        self.assertTrue(journal, "the journal holds the delivery")
        self.assertNotIn(KEY, journal)

    def test_a_refused_request_does_not_journal_the_key(self):
        world = World(self)
        world.server.respond([{"status": 409, "json": {"detail": "busy"}}])
        mon = world.monitor()
        mon.page([note(1, "key %s" % KEY)])
        journal = world.journal_text(mon)
        self.assertTrue(journal)
        self.assertNotIn(KEY, journal)

    def test_a_channel_program_does_not_see_the_key(self):
        world = World(self, [http_channel(), argv_channel()])
        prog = fake_channel.FakeProgram(world.bin, "chan-p", watch=("HOST_KEY", "HOST_TOKEN"))
        world.env["KEY_COPY"] = KEY
        mon = world.monitor(channel="P")
        mon.page([note(1, "key %s" % KEY)])
        calls = prog.calls()
        self.assertEqual(len(calls), 1)
        marker = json.dumps(calls[0])
        self.assertNotIn(KEY, marker)
        self.assertNotIn(TOKEN_KEY, marker)
        self.assertEqual([d[:3] for d in mon.deliveries()], [(1, "queued", "P")])

    def test_key_redaction_keeps_the_selected_short_key_and_all_distinct_long_keys(self):
        runner = harness.load_runner()
        first = http_channel(key_env=("PRIMARY", "LONG", "REPEATED", "MISSING", "SHORT"))
        second = dict(http_channel(key_env=("REPEATED", "OTHER")), id="second-http")
        unset = dict(http_channel(key_env=("MISSING",)), id="unset-http")
        registry = runner.Registry({"channels": [argv_channel(), first, second, unset]})
        long_key = "A" * runner.MIN_SECRET_CHARS
        other_key = "B" * (runner.MIN_SECRET_CHARS + 1)
        env = {"PRIMARY": "short", "LONG": long_key, "REPEATED": other_key,
               "SHORT": "C" * (runner.MIN_SECRET_CHARS - 1), "OTHER": other_key}

        self.assertCountEqual(runner.http_key_secrets(registry, env), ["short", long_key, other_key])
        self.assertEqual(runner.http_key_secrets(registry, None), [])
        self.assertEqual(runner.http_key_secrets(None, env), [])


def workers_after(runner, wait):
    """The request threads still alive after joining each for at most wait
    seconds (a join, not a poll)."""
    for t in [t for t in threading.enumerate() if t.name == runner.HTTP_WORKER_NAME]:
        t.join(wait)
    return [t for t in threading.enumerate() if t.name == runner.HTTP_WORKER_NAME and t.is_alive()]


class SilentServer(object):
    """A TCP server on 127.0.0.1 that accepts and never speaks: a TLS
    handshake to it never ends. Every byte that came in is kept."""

    def __init__(self, test):
        self.sock = socket.socket()
        self.sock.bind(("127.0.0.1", 0))
        self.sock.listen(4)
        self.port = self.sock.getsockname()[1]
        self.received = []
        self.conns = []
        test.addCleanup(self.close)
        threading.Thread(target=self._accept, daemon=True).start()

    def _accept(self):
        while True:
            try:
                conn, _ = self.sock.accept()
            except OSError:
                return
            self.conns.append(conn)
            threading.Thread(target=self._read, args=(conn,), daemon=True).start()

    def _read(self, conn):
        while True:
            try:
                data = conn.recv(65536)
            except OSError:
                return
            if not data:
                return
            self.received.append(data)

    def close(self):
        self.sock.close()
        for c in self.conns:
            c.close()


class BudgetTest(unittest.TestCase):
    """Row #97: a request is bounded by its timeout within the idle window;
    a request that runs out is unknown and its thread ends; a request that
    could not reach the server is a refusal before send, repeated within the
    budget of INV-8 like any refusal; unknown is never repeated and never
    moves to another channel."""

    def test_a_worker_still_connecting_cannot_extend_the_caller_deadline(self):
        world = World(self)
        runner = world.runner
        executor = runner.HTTPExecutor(world.env, [])
        worker = mock.Mock()
        worker.is_alive.return_value = True
        threads = SimpleNamespace(Thread=mock.Mock(return_value=worker), Lock=threading.Lock)
        clock = SimpleNamespace(monotonic=lambda: 100)
        with mock.patch.object(runner, "threading", threads), mock.patch.object(runner, "time", clock):
            with self.assertRaises(runner.ExecutorRefusal) as caught:
                executor.get({}, world.server.url + "/available", 0.25)
        self.assertIsInstance(caught.exception.reason, str)
        self.assertTrue(caught.exception.reason.strip())
        self.assertIs(worker.daemon, True)
        worker.join.assert_called_once_with(0.25)
        self.assertEqual(world.server.requests(), [])

    def test_a_worker_cannot_begin_transmission_after_its_deadline(self):
        runner = harness.load_runner()
        transfer = runner._Transfer(10.0)
        with mock.patch.object(runner, "time", mock.Mock(monotonic=lambda: 10.0)):
            self.assertFalse(transfer.begin_send())
        self.assertFalse(transfer.cancel())

    def test_a_socket_arriving_after_cancellation_is_closed(self):
        runner = harness.load_runner()
        transfer = runner._Transfer(10.0)
        self.assertFalse(transfer.cancel())
        late_socket = mock.Mock(spec=socket.socket)
        self.assertFalse(transfer.hold(late_socket))
        late_socket.shutdown.assert_called_once_with(socket.SHUT_RDWR)
        late_socket.close.assert_called_once_with()

    def test_a_failed_connection_hands_a_refusal_reason_back_to_the_caller(self):
        runner = harness.load_runner()
        transfer = runner._Transfer(10.0)
        executor = runner.HTTPExecutor({}, [])
        failure = runner._NotReached("connection failed")
        with mock.patch.object(runner, "time", mock.Mock(monotonic=lambda: 0.0)), \
                mock.patch.object(runner, "_connect_within", side_effect=failure):
            executor._send(transfer, "http://127.0.0.1", "GET", None, {})
        self.assertFalse(transfer.sent)
        self.assertIsInstance(transfer.answer["refused"], str)
        self.assertTrue(transfer.answer["refused"])

    def test_a_request_past_its_timeout_is_unknown_and_its_thread_ends(self):
        world = World(self, [http_channel(timeout=1)])
        # The server takes the request and never answers.
        world.server.respond([{"hang": True}])
        mon = world.monitor()
        mon.page([note(1)])
        self.assertEqual([d[:3] for d in mon.deliveries()], [(1, "unknown", "H")])
        self.assertEqual(len(mon.spy.calls), 1)
        # The caller shuts the socket at the deadline: the thread ends.
        self.assertEqual(workers_after(world.runner, 1), [])

    def test_a_window_shorter_than_the_call_sends_nothing(self):
        # The channel's own timeout (30 s) is longer than the idle window
        # (1 s): the call would get less than its own time, so nothing is
        # sent (round 2 of the wave 11 review: a refusal before send, no
        # call).
        world = World(self, [http_channel(timeout=30)])
        mon = world.monitor(idle=1)
        mon.page([note(1)])
        self.assertEqual(mon.spy.calls, [])
        self.assertEqual(world.server.requests(), [])
        self.assertEqual([d[:2] for d in mon.deliveries()], [(1, "refused-before-send")])

    def test_a_closed_port_is_refused_before_send_within_the_budget(self):
        world = World(self, [http_channel(), http_channel_b()])
        sock = socket.socket()
        sock.bind(("127.0.0.1", 0))
        port = sock.getsockname()[1]
        sock.close()
        world.env["HOST_URL"] = "http://127.0.0.1:%d" % port
        fake_channel.FakeProgram(world.bin, "chan-b").respond([{"exit": 0}])
        mon = world.monitor(fallbacks=("B",))
        mon.page([note(1)])
        # At most four calls (INV-8), then the next channel of the preflight.
        self.assertEqual([kind for kind, _, _ in mon.spy.calls], ["http"] * 4 + ["argv"])
        self.assertEqual([d[:3] for d in mon.deliveries()], [(1, "queued", "B")])

    def test_unknown_is_not_repeated_and_moves_to_no_other_channel(self):
        world = World(self, [http_channel(), http_channel_b()])
        world.server.respond([{"status": 500, "json": {"error": "boom"}}])
        program = fake_channel.FakeProgram(world.bin, "chan-b")
        mon = world.monitor(fallbacks=("B",))
        mon.page([note(1)])
        self.assertEqual([kind for kind, _, _ in mon.spy.calls], ["http"])
        self.assertEqual(program.calls(), [])
        self.assertEqual([d[:3] for d in mon.deliveries()], [(1, "unknown", "H")])


class AvailabilityTest(unittest.TestCase):
    """Row #97: the channel is available only when the variables of its URL
    and of its key are set and the URL is https or http of localhost; no
    request is made otherwise."""

    def available(self, world):
        ctx = world.runner.Context(world.reg, None, world.env, None, None, None)
        return world.runner.channel_available(ctx, "H")

    def test_the_variables_of_url_and_key(self):
        world = World(self)
        self.assertEqual(self.available(world), (True, None))
        for name, change in [("no URL", {"HOST_URL": ""}), ("no session", {"HOST_SESSION": ""}),
                             ("no key", {"HOST_KEY": "", "HOST_TOKEN": ""}),
                             ("http of another host", {"HOST_URL": "http://api.example.com"}),
                             ("another scheme", {"HOST_URL": "ftp://127.0.0.1"}),
                             # The authority by the standard parse (urlsplit).
                             ("user information before localhost", {"HOST_URL": "http://localhost:80@evil.example"}),
                             ("user information before 127.0.0.1",
                              {"HOST_URL": "http://127.0.0.1:80@evil.example"}),
                             ("https without a host", {"HOST_URL": "https://"}),
                             ("a port that is no number", {"HOST_URL": "https://api.example.com:abc"}),
                             ("a port out of range", {"HOST_URL": "https://api.example.com:99999"}),
                             ("a URL that cannot be parsed", {"HOST_URL": "http://["}),
                             ("a base with a query", {"HOST_URL": "https://api.example.com/?x=1"}),
                             ("a base with a fragment", {"HOST_URL": "https://api.example.com/#f"})]:
            with self.subTest(case=name):
                world.env.update(change)
                ok, cause = self.available(world)
                self.assertFalse(ok)
                self.assertNotIn(KEY, cause)
                world.env.update({"HOST_URL": world.server.url, "HOST_SESSION": SESSION,
                                  "HOST_KEY": KEY, "HOST_TOKEN": TOKEN_KEY})
        self.assertEqual(world.server.requests(), [])

    def test_a_url_that_is_not_https_is_refused_before_send(self):
        world = World(self)
        world.env["HOST_URL"] = "http://api.example.com"
        executor = world.runner.HTTPExecutor(world.env, [TOKEN])
        with self.assertRaises(world.runner.ExecutorRefusal):
            executor.call(http_channel()["executor"], "hello", 2)


def checked_channel():
    """A host of its own beside the http channel whose probe, addressee
    capture, idle wait and send are all one program: none of them may see
    the key of the http channel."""
    return {"id": "Q", "about": "checked host", "source": "test", "step": 5, "order": 2, "kind": "addressed",
            "blind": False, "detect": {"env": [{"name": "Q_ID"}]},
            "executor": {"type": "argv", "argv": ["chan-q", "send", "{env:Q_ID}"], "feed": "stdin", "timeoutSec": 2},
            "idle": {"type": "argv", "argv": ["chan-q", "idle"], "timeoutSec": 2},
            "outcomes": [{"match": {"exitCode": 0}, "outcome": "queued"}],
            "probes": [{"type": "argv", "source": "test", "argv": ["chan-q", "probe"],
                        "results": [{"match": {"exitCode": 0}, "result": "available"}]}],
            "addressee": {"process": "none",
                          "command": {"argv": ["chan-q", "check", "{env:Q_ID}"], "capture": ["id"],
                                      "results": [{"match": {"exitCode": 0}, "result": "same"}]}},
            "address": {"env": "Q_ID"}, "binaries": {"linux": ["chan-q"], "macos": ["chan-q"]}}


class SavedCaptureTest(unittest.TestCase):
    def test_a_saved_object_still_addresses_the_same_session(self):
        channel = checked_channel()
        channel["addressee"]["command"]["capture"] = ["metadata"]
        world = World(self, [channel])
        world.env["Q_ID"] = SESSION
        program = fake_channel.FakeProgram(world.bin, "chan-q")
        program.respond([{"exit": 0, "stdout": '{"metadata": {"revision": 7, "active": true}}'}])
        # This is the compact value saved by preflight in the working result.
        captures = {"Q": [["metadata", {"json": '{"active":true,"revision":7}'}]]}
        mon = world.monitor(channel="Q", captures=captures)

        mon.page([note(1)])
        self.assertEqual([d[:2] for d in mon.deliveries()], [(1, "queued")])

        program.respond([{"exit": 0, "stdout": '{"metadata": {"revision": 8, "active": true}}'}])
        mon.page([note(2)], cursor={"ts": "2026-01-01T00:00:01Z", "id": 2})
        self.assertEqual([d[:2] for d in mon.deliveries()], [(1, "queued"), (2, "unknown")])
        self.assertEqual(len(mon.degraded("addressee_changed")), 1)
        self.assertEqual([call["argv"] for call in program.calls() if call["argv"][:1] == ["send"]],
                         [["send", SESSION]])


class KeyOutOfEveryCheckTest(unittest.TestCase):
    """Row #97, INV-6: the probe and the capture of the preflight, the idle
    wait and the check of the addressee run no program that sees the key,
    neither by its variable nor by its value under another name."""

    def test_no_program_of_a_check_sees_the_key(self):
        import fake_proc
        world = World(self, [http_channel(), checked_channel()])
        prog = fake_channel.FakeProgram(world.bin, "chan-q", watch=("HOST_KEY", "HOST_TOKEN", "KEY_COPY"))
        prog.respond([{"exit": 0, "stdout": {"id": "q-1"}}])
        env = dict(world.env, Q_ID="q-1", HOST_SESSION="", KEY_COPY=KEY)
        token_dir = os.path.join(world.root, "skein-mon-q")
        os.mkdir(token_dir, 0o700)
        token = os.path.join(token_dir, "token")
        with open(token, "w") as fh:
            fh.write(TOKEN)
        os.chmod(token, 0o600)
        r = world.runner
        source, pids = fake_proc.linear(("python3", ["python3", "-c", "_SKEIN_LOADER_MODE = 'client'"]),
                                        "bash", "agent", "sshd")
        record = r.resolve_record(world.reg, "agent")
        pl = r.place(r.ancestry(source, pids[0]), world.reg, record, self_pid=pids[0])
        line = r.preflight(token, env, world.reg, r.Settings(record=record, platform="posix"),
                           detector=r.RegistryDetector(), placement=pl)
        self.assertEqual(line["channel"], "Q")
        doc = r.load_preflight(token)
        journal = r.Journal(token, ISSUE, secrets=[TOKEN], env=env)
        ledger = r.Ledger(SERVER, "q", r.identity_from_doc(doc["identity"]), env=env, clock=world.clock.now)
        executor = r.ChannelExecutor(token, env, [TOKEN], doc.get("programs"), world.reg)
        sink = r.DeliverySink(journal, token, doc, world.reg, env, ledger, executor, ISSUE,
                              cancel=delivery.FakeCancel(), clock=world.clock)
        sink.page(delivery.CURSOR, [note(1)])
        subs = [c["argv"][0] for c in prog.calls()]
        for sub in ("probe", "check", "idle", "send"):
            self.assertIn(sub, subs)
        for call in prog.calls():
            marker = json.dumps(call)
            self.assertNotIn(KEY, marker)
            self.assertNotIn(TOKEN_KEY, marker)
            self.assertEqual(call["env"], {"HOST_KEY": None, "HOST_TOKEN": None, "KEY_COPY": None})


class OutcomeBranchesTest(unittest.TestCase):
    """Row #97: the branches of an http answer by the closed table of
    outcomes - nothing went out (a name that does not resolve, a key that is
    not one header line) is a refusal before send, called again within the
    budget; a connection broken after the request and an answer past the
    output cap are unknown, called once."""

    def outcome(self, world, timeout=2):
        mon = world.monitor()
        mon.page([note(1)])
        return [d[:2] for d in mon.deliveries()], len(mon.spy.calls)

    def test_nothing_went_out(self):
        def no_name(host, port):
            raise socket.gaierror(socket.EAI_NONAME, "Name or service not known")
        for name, change, resolve in (
                ("a name that does not resolve", {"HOST_URL": "https://host.test"}, no_name),
                ("a key that is not one header line", {"HOST_KEY": "cdk_" + "K" * 20 + "\nX-Injected: 1"}, None)):
            with self.subTest(case=name):
                world = World(self)
                world.env.update(change)
                with mock.patch.object(world.runner, "_resolve", resolve or world.runner._resolve):
                    self.assertEqual(self.outcome(world), ([(1, "refused-before-send")], 4))
                self.assertEqual(world.server.requests(), [])

    def test_a_connection_broken_after_the_request(self):
        world = World(self)
        server = socket.socket()
        server.bind(("127.0.0.1", 0))
        server.listen(1)
        self.addCleanup(server.close)

        def accept_and_drop():
            conn, _ = server.accept()
            conn.recv(65536)
            conn.close()
        threading.Thread(target=accept_and_drop, daemon=True).start()
        world.env["HOST_URL"] = "http://127.0.0.1:%d" % server.getsockname()[1]
        mon = world.monitor()
        mon.page([note(1)])
        self.assertEqual([d[:2] for d in mon.deliveries()], [(1, "unknown")])
        self.assertEqual(len(mon.spy.calls), 1)
        line, = [entry for entry in mon.lines() if entry["event"] == "delivery"]
        error = line["channelAnswer"]["httpError"]
        self.assertIsInstance(error, str)
        self.assertTrue(error)

    def test_an_answer_past_the_output_cap(self):
        world = World(self)
        world.server.respond([{"status": 201, "json": {"state": "queued", "pad": "x" * (70 * 1024)}}])
        self.assertEqual(self.outcome(world), ([(1, "unknown")], 1))

    def test_the_executor_preserves_distinct_transport_outcomes(self):
        world = World(self)
        executor = world.runner.HTTPExecutor(world.env, [])
        url = world.server.url + "/message"
        for answer, status, body, timed_out, error, truncated in (
            ({"timeout": True}, None, None, True, None, False),
            ({"error": "ConnectionResetError"}, None, None, False, "ConnectionResetError", False),
            ({"status": 201, "body": b'{"partial":true}', "truncated": True},
             201, b'{"partial":true}', False, None, True),
        ):
            with self.subTest(answer=answer):
                def send(transfer, *_):
                    transfer.answer.update(answer)

                with mock.patch.object(executor, "_send", side_effect=send):
                    result = executor.request({}, url, "POST", "", 2)
                self.assertEqual(result.http_status, status)
                self.assertEqual(result.stdout, body)
                self.assertIs(result.timed_out, timed_out)
                self.assertEqual(result.error, error)
                self.assertIs(result.truncated, truncated)
                self.assertIsNone(result.json)

        def refuse(transfer, *_):
            transfer.answer["refused"] = "ConnectionRefusedError"

        with mock.patch.object(executor, "_send", side_effect=refuse):
            with self.assertRaises(world.runner.ExecutorRefusal) as caught:
                executor.request({}, url, "POST", "", 2)
        self.assertIn("ConnectionRefusedError", caught.exception.reason)
        self.assertEqual(world.server.requests(), [])


class ResponseBoundaryTest(unittest.TestCase):
    def setUp(self):
        self.runner = harness.load_runner()
        self.executor = self.runner.HTTPExecutor({}, [])
        self.url = "http://127.0.0.1/message"
        self.socket = mock.Mock()
        self.response = mock.Mock(status=201)
        self.now = 10.0
        patches = (
            mock.patch.object(self.runner, "_connect_within", return_value=self.socket),
            mock.patch.object(self.runner.http.client, "HTTPResponse", return_value=self.response),
            mock.patch.object(self.runner, "time", SimpleNamespace(monotonic=lambda: self.now)),
        )
        for patch in patches:
            patch.start()
            self.addCleanup(patch.stop)

    def test_the_response_reads_at_most_one_byte_past_the_output_cap(self):
        cap = self.runner.OUTPUT_CAP_BYTES
        for size in (cap - 1, cap, cap + 4):
            with self.subTest(size=size):
                raw = (b"a" * (cap - 1) + b"bcdef")[:size]
                source = io.BytesIO(raw)
                self.response.read.side_effect = source.read
                result = self.executor.request({}, self.url, "POST", "", 0.5)
                self.assertEqual((result.http_status, result.stdout), (201, raw[:cap]))
                self.assertIs(result.truncated, size > cap)
                self.assertEqual(source.tell(), min(size, cap + 1))

    def test_the_request_and_body_use_the_remaining_deadline(self):
        for elapsed in (0.25, 0.5):
            with self.subTest(elapsed=elapsed):
                self.now = 10.0
                self.socket.settimeout.reset_mock()
                send_timeouts = []
                self.socket.sendall.side_effect = lambda _: send_timeouts.append(self.socket.settimeout.call_args)
                self.response.read.reset_mock()
                self.response.read.return_value = b""
                self.response.begin.side_effect = lambda: setattr(self, "now", 10.0 + elapsed)
                transfer = self.runner._Transfer(self.now + 0.5)
                self.executor._send(transfer, self.url, "POST", b"{}", {})
                self.assertTrue(transfer.sent)
                self.assertTrue(send_timeouts)
                self.assertEqual(send_timeouts, [mock.call(0.5)] * len(send_timeouts))
                if elapsed == 0.5:
                    self.assertIn("timeout", transfer.answer)
                    self.response.read.assert_not_called()
                else:
                    self.assertEqual(transfer.answer["status"], 201)
                    self.socket.settimeout.assert_called_with(0.25)

    def test_a_broken_body_read_after_cancel_is_a_timeout(self):
        for cancelled in (False, True):
            with self.subTest(cancelled=cancelled):
                transfer = self.runner._Transfer(self.now + 0.5)

                def interrupted(_):
                    if cancelled:
                        self.assertTrue(transfer.cancel())
                    raise ConnectionResetError()

                self.response.read.side_effect = interrupted
                self.executor._send(transfer, self.url, "POST", b"{}", {})
                if cancelled:
                    self.assertIn("timeout", transfer.answer)
                    self.assertNotIn("error", transfer.answer)
                else:
                    self.assertEqual(transfer.answer["error"], "ConnectionResetError")
                    self.assertNotIn("timeout", transfer.answer)

    def test_tls_refusal_preserves_the_phase_and_cause_before_sending(self):
        for outcome, expected in (("cancelled", "cancelled"), ("expired", "TLS handshake"),
                                  ("broken", "ConnectionResetError")):
            with self.subTest(outcome=outcome):
                self.now = 10.0
                self.socket.sendall.reset_mock()
                transfer = self.runner._Transfer(self.now + 0.5)
                tls = mock.Mock()

                def wrap(_, **kwargs):
                    if outcome == "cancelled":
                        transfer.cancel()
                    elif outcome == "expired":
                        self.now = transfer.deadline
                    else:
                        raise ConnectionResetError()
                    return tls

                context = mock.Mock(wrap_socket=wrap)
                with mock.patch.object(self.runner.ssl, "create_default_context", return_value=context):
                    self.executor._send(transfer, "https://example.test/", "POST", b"{}", {})

                self.assertIn(expected.lower(), transfer.answer["refused"].lower())
                self.assertFalse(transfer.sent)
                tls.do_handshake.assert_not_called()
                tls.sendall.assert_not_called()
                self.socket.sendall.assert_not_called()

    def test_an_expired_request_is_refused_before_the_first_byte(self):
        transfer = self.runner._Transfer(self.now)
        self.executor._send(transfer, self.url, "POST", b"{}", {})
        self.assertRegex(transfer.answer["refused"], r"\b(?:time|timeout|deadline)\b")
        self.assertFalse(transfer.sent)
        self.socket.sendall.assert_not_called()


class OneDeadlineTest(unittest.TestCase):
    """Warnings 4-6 of the wave 12 review, round 2: one deadline bounds the
    name lookup, the connection, the TLS handshake, the request and every
    read of the answer. Before the first byte of the request nothing was
    sent (a refusal before send); after it, unknown. The thread of the
    request ends by the deadline, and nothing goes out after it - also
    from a lookup that returns late or a thread that starts late. No test
    here reaches a network outside 127.0.0.1."""

    TIMEOUT = 0.5

    def setUp(self):
        self.world = World(self)
        self.executor = self.world.runner.HTTPExecutor(self.world.env, [])
        self.spec = http_channel()["executor"]

    def test_a_name_lookup_that_hangs_sends_nothing_ever(self):
        release = threading.Event()
        self.addCleanup(release.set)
        real = self.world.runner._resolve

        def hung(host, port):
            release.wait()
            return real("127.0.0.1", port)
        with mock.patch.object(self.world.runner, "_resolve", hung):
            started = time.monotonic()
            with self.assertRaises(self.world.runner.ExecutorRefusal):
                self.executor.call(self.spec, "hello", self.TIMEOUT)
            self.assertLess(time.monotonic() - started, self.TIMEOUT + 1)
            self.assertEqual(workers_after(self.world.runner, 1), [])
            # The lookup returns after the deadline: still nothing is sent.
            release.set()
            for t in [t for t in threading.enumerate() if t.name == self.world.runner.HTTP_RESOLVER_NAME]:
                t.join(1)
        self.assertEqual(self.world.server.requests(), [])

    def test_a_handshake_that_never_ends_sends_nothing(self):
        silent = SilentServer(self)
        self.world.env["HOST_URL"] = "https://127.0.0.1:%d" % silent.port
        with self.assertRaises(self.world.runner.ExecutorRefusal):
            self.executor.call(self.spec, "hello", self.TIMEOUT)
        self.assertEqual(workers_after(self.world.runner, 1), [])
        # Only the ClientHello went out, never the request.
        self.assertNotIn(b"POST", b"".join(silent.received))
        self.assertNotIn(KEY.encode(), b"".join(silent.received))

    def test_a_body_sent_byte_by_byte_ends_at_the_deadline(self):
        self.world.server.respond([{"status": 201, "dribble": 0.05}])
        started = time.monotonic()
        result = self.executor.call(self.spec, "hello", self.TIMEOUT)
        self.assertTrue(result.timed_out)
        self.assertLess(time.monotonic() - started, self.TIMEOUT + 1)
        self.assertEqual(workers_after(self.world.runner, 1), [])
        self.assertEqual(len(self.world.server.requests()), 1)

    def test_an_error_status_ends_at_the_deadline_too(self):
        # A status outside 2xx is read the same way as any answer.
        self.world.server.respond([{"status": 503, "dribble": 0.05}])
        result = self.executor.call(self.spec, "hello", self.TIMEOUT)
        self.assertTrue(result.timed_out)
        self.assertEqual(workers_after(self.world.runner, 1), [])

    def test_a_thread_that_starts_after_the_deadline_sends_nothing(self):
        r = self.world.runner
        transfer = r._Transfer(time.monotonic() - 1)
        self.executor._send(transfer, self.world.server.url + "/v0", "POST", b"{}", {})
        self.assertIn("refused", transfer.answer)
        self.assertEqual(self.world.server.requests(), [])

    def test_a_redirect_is_the_answer(self):
        self.world.server.respond([{"status": 307, "headers": {"Location": "http://127.0.0.1:9/x"}}])
        result = self.executor.call(self.spec, "hello", 2)
        self.assertEqual(result.http_status, 307)
        self.assertEqual(len(self.world.server.requests()), 1)


class ProxyTest(unittest.TestCase):
    """An https request goes through the http proxy of the agent's
    https_proxy unless no_proxy names the host: a CONNECT tunnel, so the
    proxy never sees the key; a proxy that refuses the tunnel is a refusal
    before send. A local http server never goes through a proxy."""

    def proxy(self, answer):
        server = socket.socket()
        server.bind(("127.0.0.1", 0))
        server.listen(1)
        self.addCleanup(server.close)
        heads = []

        def serve():
            conn, _ = server.accept()
            data = b""
            while b"\r\n\r\n" not in data:
                chunk = conn.recv(4096)
                if not chunk:
                    break
                data += chunk
            heads.append(data)
            conn.sendall(answer)
            conn.close()
        threading.Thread(target=serve, daemon=True).start()
        return server.getsockname()[1], heads

    def test_the_tunnel_names_the_host_and_carries_the_proxy_credentials(self):
        world = World(self)
        port, heads = self.proxy(b"HTTP/1.1 407 Proxy Authentication Required\r\n\r\n")
        env = dict(world.env, HOST_URL="https://api.host.test", https_proxy="http://u%%40x:p@127.0.0.1:%d" % port)
        del env["no_proxy"]
        with self.assertRaises(world.runner.ExecutorRefusal):
            world.runner.HTTPExecutor(env, []).call(http_channel()["executor"], "hello", 2)
        head = heads[0].decode("latin-1")
        self.assertTrue(head.startswith("CONNECT api.host.test:443 HTTP/1.1\r\n"), head)
        self.assertIn("Proxy-Authorization: Basic " + base64.b64encode(b"u@x:p").decode(), head)
        self.assertNotIn(KEY, head)

    def test_a_successful_tunnel_hands_the_request_and_its_key_to_tls(self):
        runner = harness.load_runner()
        env = {"HTTPS_PROXY": "http://user:pass@proxy.example:3128", "HOST_KEY": KEY}
        transport = mock.Mock()
        transport.recv.return_value = b"HTTP/1.1 200 Connection established\r\n\r\n"
        tls = mock.Mock()
        tls.makefile.return_value = io.BytesIO(
            b"HTTP/1.1 201 Created\r\nContent-Length: 18\r\n\r\n" b'{"state":"queued"}')
        context = mock.Mock()
        context.wrap_socket.return_value = tls
        spec = http_channel()["executor"]["http"]
        url = "https://api.example:8443/messages?delivery=queued"
        with mock.patch.object(runner, "_connect_within", return_value=transport) as connect, \
                mock.patch.object(runner.ssl, "create_default_context", return_value=context):
            result = runner.HTTPExecutor(env, []).request(spec, url, "POST", "hello", 5)

        self.assertEqual(connect.call_count, 1)
        self.assertEqual(connect.call_args[0][1:], ("proxy.example", 3128))
        self.assertIs(connect.call_args[0][0].sock, tls)
        (proxy_write,) = [args[0] for args, _ in transport.sendall.call_args_list]
        self.assertTrue(proxy_write.startswith(b"CONNECT api.example:8443 HTTP/1.1\r\n"))
        self.assertNotIn(KEY.encode("ascii"), proxy_write)
        context.wrap_socket.assert_called_once_with(transport, server_hostname="api.example",
                                                   do_handshake_on_connect=False)
        writes = [args[0] for args, _ in tls.sendall.call_args_list]
        head, body = b"".join(writes).split(b"\r\n\r\n", 1)
        self.assertTrue(head.startswith(b"POST /messages?delivery=queued HTTP/1.1\r\n"))
        self.assertIn(b"\r\nHost: api.example:8443\r\n", head + b"\r\n")
        self.assertIn(KEY.encode("ascii"), head)
        self.assertIn(b"hello", body)
        self.assertLess(tls.mock_calls.index(mock.call.do_handshake()),
                        tls.mock_calls.index(mock.call.sendall(writes[0])))
        self.assertEqual((result.http_status, result.json, result.truncated), (201, {"state": "queued"}, False))
        tls.close.assert_called_once_with()

    def test_the_origin_and_proxy_use_their_default_ports(self):
        runner = harness.load_runner()
        cases = (
            ("http://127.0.0.1", True, ("127.0.0.1", 80), b"127.0.0.1", False),
            ("https://api.example", False, ("api.example", 443), b"api.example", True),
            ("https://api.example", True, ("proxy.example", 80), b"api.example", True),
        )
        for url, with_proxy, destination, authority, secure in cases:
            with self.subTest(url=url, proxy=with_proxy):
                env = {"HTTPS_PROXY": "http://proxy.example"} if with_proxy else {}
                transport = mock.Mock()
                transport.recv.return_value = b"HTTP/1.1 200 Connection established\r\n\r\n"
                tls = mock.Mock()
                context = mock.Mock()
                context.wrap_socket.return_value = tls
                target = tls if secure else transport
                target.makefile.return_value = io.BytesIO(b"HTTP/1.1 204 No Content\r\n\r\n")
                with mock.patch.object(runner, "_connect_within", return_value=transport) as connect, \
                        mock.patch.object(runner.ssl, "create_default_context", return_value=context):
                    result = runner.HTTPExecutor(env, []).request({}, url, "POST", "hello", 0.5)

                self.assertEqual(connect.call_args[0][1:], destination)
                self.assertEqual(result.http_status, 204)
                head = target.sendall.call_args_list[0][0][0]
                self.assertTrue(head.startswith(b"POST / HTTP/1.1\r\n"))
                self.assertIn(b"\r\nHost: " + authority + b"\r\n", head)
                if secure:
                    (handshake_timeout,), _ = tls.settimeout.call_args_list[0]
                    self.assertGreater(handshake_timeout, 0)
                    self.assertLessEqual(handshake_timeout, 0.5)
                if with_proxy and secure:
                    connect_line = transport.sendall.call_args_list[0][0][0].split(b"\r\n", 1)[0]
                    self.assertEqual(connect_line, b"CONNECT api.example:443 HTTP/1.1")

    def test_no_proxy_and_a_local_server_go_direct(self):
        r = World(self).runner
        for host, no_proxy, bypassed in (("api.host.test", "host.test", True), ("api.host.test", ".host.test", True),
                                         ("api.host.test", "*", True), ("api.host.test", "host.test:8443", False),
                                         ("api.host.test", "other.test", False), ("evilhost.test", "host.test", False)):
            with self.subTest(host=host, no_proxy=no_proxy):
                self.assertEqual(r._bypassed(host, 443, no_proxy), bypassed)
        world = World(self)
        env = dict(world.env, https_proxy="http://127.0.0.1:9")
        del env["no_proxy"]
        result = world.runner.HTTPExecutor(env, []).call(http_channel()["executor"], "hello", 2)
        self.assertEqual(result.http_status, 201)

    def test_the_bypass_matches_the_request_port_and_accepts_uppercase_names(self):
        runner = harness.load_runner()
        env = {"HTTPS_PROXY": "proxy.example:3128", "NO_PROXY": "api.host.test:443, api.host.test:8443"}
        for url, bypassed in (("https://api.host.test", True), ("https://api.host.test:8443", True),
                              ("https://api.host.test:9443", False), ("https://other.host.test", False)):
            with self.subTest(url=url):
                proxy = runner._proxy_for(runner.urllib.parse.urlsplit(url), env)
                if bypassed:
                    self.assertIsNone(proxy)
                else:
                    self.assertEqual((proxy.scheme, proxy.hostname, proxy.port), ("http", "proxy.example", 3128))

    def test_an_empty_alias_keeps_the_proxy_and_an_unlisted_host_uses_it(self):
        runner = harness.load_runner()
        target = runner.urllib.parse.urlsplit("https://xxxx")
        proxy = runner._proxy_for(target, {"HTTPS_PROXY": "proxy.example:3128", "https_proxy": ""})
        self.assertEqual((proxy.hostname, proxy.port), ("proxy.example", 3128))

    def test_an_unsupported_proxy_is_refused_with_its_scheme_in_the_reason(self):
        runner = harness.load_runner()
        target = runner.urllib.parse.urlsplit("https://api.host.test")
        for proxy, hint in (("socks5://proxy.example", "socks5"), ("http:///no-host", "http")):
            with self.subTest(proxy=proxy):
                with self.assertRaises(runner._NotReached) as caught:
                    runner._proxy_for(target, {"https_proxy": proxy})
                self.assertIn(hint, str(caught.exception).lower())


if __name__ == "__main__":
    unittest.main()

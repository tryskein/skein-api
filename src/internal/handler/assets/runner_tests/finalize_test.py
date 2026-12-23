#!/usr/bin/env python3
"""Tests of the access boundary and the end of a client-mode monitor
(runner/finalize.py with runner/deliver.py and runner/core.py): matrix rows
#58 to #62 and #121.

The monitors are the DeliverySink of deliver_test.py over fake channel
programs and a virtual clock; the poll of the access boundary goes to a
local scripted server through the runner's real request executor.

Run on its own: python3 internal/handler/assets/runner_tests/finalize_test.py
Standard library of Python 3.6 only.
"""

import io
import json
import os
import sys
import time
import unittest
from unittest import mock

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)

import fake_channel  # noqa: E402
import harness  # noqa: E402
from deliver_test import ADDRESS, CURSOR, ISSUE, QUEUED, REFUSE, TABLE, TOKEN, World, chan, note  # noqa: E402

GONE_TABLE = TABLE + [{"match": {"exitCode": 6}, "outcome": "addressee-gone"}]


# The body an edge in front of Skein answers its own 403 with: no
# visibility-lost sign, a failed poll for the access boundary (D-4 path 5).
EDGE_MARKER = "EDGE-403-MARKER"
EDGE_HTML = "<html><body><h1>403 Forbidden</h1>%s</body></html>" % EDGE_MARKER
# Skein's 403 with a member beside the sign: still the sign.
SIGN_EXTRA = {"error": "visibility_lost", "detail": "the project is hidden"}
# The terminal answers of the poll: (name, server answer, status, reason).
TERMINAL = (("401", 401, 401, "token_expired"),
            ("403 sign", 403, 403, "visibility_lost"),
            ("403 sign with another member", (403, SIGN_EXTRA), 403, "visibility_lost"))


def server_answering(test, statuses, page=None):
    """A poll server answering the given statuses in turn (the last one
    repeats); a 200 carries page, a 403 is Skein's, with the visibility-lost
    sign; a (status, object) answers that object."""
    answers = list(statuses)

    def respond(h, qs):
        status = answers.pop(0) if len(answers) > 1 else answers[0]
        if isinstance(status, tuple):
            h.send_json(*status)
        elif status == 200:
            h.send_json(status, page)
        elif status == 403:
            h.send_json(status, json.loads(harness.SKEIN_403_BODY))
        else:
            h.send_json(status, {})
    server = harness.ScriptedServer(respond)
    test.addCleanup(server.stop)
    return server


def poll_cancel(test, world, server, stale_by=0):
    executor = world.runner.Executor()
    test.addCleanup(executor.stop)
    cancel = world.runner.PollCancel(executor, server.url(), TOKEN, "", world.clock, interval=1)
    cancel.last_ok -= stale_by
    return cancel


def single_fit(world):
    """A line limit that takes one event of note() but not two."""
    one, _, _ = world.runner.plain_batch([note(1)])
    two, _, _ = world.runner.plain_batch([note(1), note(2)])
    assert len(two) > len(one)
    return len(one) + (len(two) - len(one)) // 2


@unittest.skipUnless(os.name == "posix", "the POSIX runner")
class AccessBoundaryTest(unittest.TestCase):
    """Row #58: after 401/403 nothing goes to a channel; waiting events get
    "access lost" without the preview; a send needs a successful poll at
    most two intervals old."""

    def test_no_call_after_a_stop_answer_and_waiting_events_lose_access(self):
        # Matrix row 31: 401 and Skein's 403 (with a member beside the sign
        # too) alike, through the end under the lock.
        for name, answer, status, reason in TERMINAL:
            with self.subTest(answer=name):
                world = World(self, [chan("A", "chan-a"), chan("B", "chan-b")])
                world.prog("chan-a").respond([REFUSE, QUEUED])
                server = server_answering(self, [answer])
                mon = world.monitor(cancel=poll_cancel(self, world, server))
                with self.assertRaises(world.runner.Stop) as ctx:
                    mon.page([note(1), note(2)])
                self.assertEqual((ctx.exception.reason, ctx.exception.status), (reason, status))
                self.assertTrue(ctx.exception.delete_token)
                self.assertEqual(len(world.prog("chan-a").calls()), 1)
                self.assertEqual(world.prog("chan-b").calls(), [])
                self.assertEqual(mon.deliveries(), [(1, "access-lost", None, False),
                                                    (2, "access-lost", None, False)])
                self.assertTrue(server.requests)
                self.assertTrue(all(query.get("since_id") == [str(CURSOR["id"])] for query in server.requests))
                self.assertEqual(world.runner.load_page_outcomes(mon.token, CURSOR)[0],
                                 {"1": "access-lost", "2": "access-lost"})
                self.assertEqual([row["reason"] for row in mon.lines() if row.get("event") == "delivery"],
                                 [reason, reason])
                # The end under the lock: the stop line with the status, one
                # message about the stop by the first channel (sk-1265, matrix
                # row 92), the token and its state gone; nothing is asked of
                # the server.
                polls = len(server.requests)
                lock = world.runner.take_runner_lock(mon.token, world.env)
                stop_lines = []
                world.runner.finish_client(ctx.exception, ISSUE, mon.token, sink=mon.sink, write=stop_lines.append)
                lock.release()
                self.assertEqual([(l["event"], l["reason"], l["status"]) for l in stop_lines],
                                 [("closed", reason, status)])
                stopped, said = mon.lines()[-2:]
                self.assertEqual((stopped["event"], stopped["reason"]), ("closed", reason))
                self.assertEqual((said["event"], said["notice"], said["status"], said["channel"]),
                                 ("notice_outcome", reason, "queued", "A"))
                self.assertFalse(os.path.exists(mon.token))
                self.assertFalse(os.path.exists(world.runner.state_file_path(mon.token)))
                _, message = world.prog("chan-a").calls()
                self.assertIn("reason=" + reason, message["stdin"])
                self.assertEqual([d[1] for d in mon.deliveries()], ["access-lost", "access-lost"])
                self.assertEqual(world.prog("chan-b").calls(), [])
                self.assertEqual(len(server.requests), polls)

    def test_the_age_of_the_last_successful_poll(self):
        world = World(self, [chan("A", "chan-a")])
        cancel = world.runner.PollCancel(None, "http://127.0.0.1:9", TOKEN, "", world.clock, interval=10)
        start = cancel.last_ok
        world.clock.t = start + 1
        self.assertTrue(cancel.may_send(), "a fresh answer")
        world.clock.t = start + 20
        self.assertTrue(cancel.may_send(), "exactly two intervals")
        world.clock.t = start + 20.5
        self.assertFalse(cancel.may_send(), "older than two intervals")
        world.clock.t = start + 1
        cancel.stop = ("token_expired", 401)
        self.assertFalse(cancel.may_send(), "a stop answer")

    def test_a_stale_poll_holds_the_send_until_a_fresh_one(self):
        world = World(self, [chan("A", "chan-a"), chan("B", "chan-b")])
        server = server_answering(self, [500, 500, 200], page={"notifications": [], "cursor": CURSOR})
        mon = world.monitor(cancel=poll_cancel(self, world, server, stale_by=5))
        polls_at_call = []
        mon.spy.before = lambda program: polls_at_call.append(len(server.requests))
        mon.page([note(1)])
        self.assertEqual(len(polls_at_call), 1)
        self.assertGreaterEqual(polls_at_call[0], 3)
        self.assertEqual([d[:2] for d in mon.deliveries()], [(1, "queued")])


@unittest.skipUnless(os.name == "posix", "the POSIX runner")
class RetryPollBoundaryTest(unittest.TestCase):
    """Review findings V2 and 32 of wave 7: only a page is a successful poll
    for the boundary, and a failed poll is not repeated faster than a poll
    interval (or its Retry-After)."""

    def test_a_200_without_a_page_is_not_a_successful_poll(self):
        for body in (["not", "a", "page"], {"notifications": "nope"}):
            with self.subTest(body=body):
                world = World(self, [chan("A", "chan-a")])
                server = server_answering(self, [200], page=body)
                cancel = poll_cancel(self, world, server, stale_by=5)
                self.assertFalse(cancel.may_send())
                self.assertIsNone(cancel.check())
                self.assertEqual(len(server.requests), 1)
                self.assertFalse(cancel.may_send(), "a 200 without a page opened the boundary")

    def test_a_failed_poll_waits_an_interval(self):
        world = World(self, [chan("A", "chan-a")])
        server = server_answering(self, [500])
        cancel = poll_cancel(self, world, server, stale_by=5)
        cancel.check()
        cancel.check()
        world.clock.t += 0.5
        cancel.check()
        self.assertEqual(len(server.requests), 1)
        world.clock.t += 0.5
        cancel.check()
        self.assertEqual(len(server.requests), 2)

    def test_a_429_waits_its_retry_after(self):
        world = World(self, [chan("A", "chan-a")])
        server = harness.ScriptedServer(lambda h, qs: h.send_json(429, {}, headers={"Retry-After": "5"}))
        self.addCleanup(server.stop)
        cancel = poll_cancel(self, world, server, stale_by=5)
        cancel.check()
        world.clock.t += 4.5
        cancel.check()
        self.assertEqual(len(server.requests), 1)
        world.clock.t += 0.5
        cancel.check()
        self.assertEqual(len(server.requests), 2)


@unittest.skipUnless(os.name == "posix", "the POSIX runner")
class AccessLostAfterInsertTest(unittest.TestCase):
    """Row #59: a two-step channel, the insert confirmed, the poll during
    the wait answers 401 (or 403): no Enter, "unknown" without the preview,
    the other waiting events "access lost", a second monitor does not
    deliver the inserted event."""

    def test_no_enter_after_a_stop_answer(self):
        for status, reason in ((401, "token_expired"), (403, "visibility_lost")):
            with self.subTest(status=status):
                world = World(self, [chan("A", "chan-a"), chan("B", "chan-b")])
                limit = single_fit(world)
                world = World(self, [chan("A", "chan-a", limit=limit), chan("B", "chan-b")])
                insert, enter = fake_channel.two_step(world.bin)
                server = server_answering(self, [status])
                mon = world.monitor(cancel=poll_cancel(self, world, server))
                step = {"executor": {"type": "argv", "argv": ["insert"], "feed": "stdin", "timeoutSec": 2},
                        "outcomes": [{"match": {"exitCode": 0}, "outcome": "input-written"}]}
                commit = {"executor": {"type": "argv", "argv": ["enter"], "feed": "stdin", "timeoutSec": 2},
                          "outcomes": [{"match": {"exitCode": 0}, "outcome": "turn-started"}]}
                mon.sink.drivers["A"] = world.runner.TwoStepDriver(world.reg.channel("A"), mon.spy, step, commit)

                def after(program):
                    if program == "insert":
                        world.clock.t += 2   # the poll is due before Enter
                mon.spy.after = after
                with self.assertRaises(world.runner.Stop) as ctx:
                    mon.page([note(1), note(2)])
                self.assertEqual(ctx.exception.reason, reason)
                self.assertEqual(len(insert.calls()), 1)
                self.assertEqual(enter.calls(), [])
                self.assertEqual(world.prog("chan-b").calls(), [])
                self.assertEqual(mon.deliveries(), [(1, "unknown", "A", False), (2, "access-lost", None, False)])
                second = world.monitor("tok-b")
                world.clock.t += 60
                second.page([note(1)])
                self.assertEqual(len(insert.calls()), 1)
                self.assertEqual(world.prog("chan-a").calls(), [])
                self.assertEqual([d[:2] for d in second.deliveries()], [(1, "unknown")])


@unittest.skipUnless(os.name == "posix", "the POSIX runner")
class PollDuringWaitTest(unittest.TestCase):
    """Row #60: the poll during a wait asks from the cursor of the last
    fixed outcome and queues nothing again; the wait for a delivery is
    bounded by the idle window; an event that left the monitor's scope
    while it waited is still delivered (access is checked, not scope)."""

    def test_the_poll_asks_from_the_last_fixed_outcome_and_queues_nothing_again(self):
        world = World(self, [chan("A", "chan-a"), chan("B", "chan-b")])
        world.prog("chan-a").respond([REFUSE, QUEUED])
        server = server_answering(self, [200], page={"notifications": [note(1)],
                                                     "cursor": {"ts": "2026-01-01T00:00:09Z", "id": 99}})
        mon = world.monitor(cancel=poll_cancel(self, world, server))
        mon.page([note(1)])
        self.assertGreaterEqual(len(server.requests), 1)
        self.assertEqual(set((q.get("since_id") or [None])[0] for q in server.requests), {str(CURSOR["id"])})
        self.assertEqual(len(world.prog("chan-a").calls()), 2)
        self.assertEqual([d[:2] for d in mon.deliveries()], [(1, "queued")])

    def test_the_wait_is_bounded_by_the_idle_window(self):
        world = World(self, [chan("A", "chan-a")])
        world.prog("chan-a").respond([REFUSE])
        mon = world.monitor(fallbacks=(), idle=40)
        t0 = world.clock.now()
        mon.page([note(1)])
        times = mon.spy.times("chan-a")
        self.assertEqual(times, [t0, t0 + 5, t0 + 35])
        self.assertLessEqual(world.clock.now() - t0, 40 + 1)
        self.assertEqual([d[:2] for d in mon.deliveries()], [(1, "refused-before-send")])

    def test_an_event_that_left_the_scope_is_still_delivered(self):
        world = World(self, [chan("A", "chan-a")])
        world.prog("chan-a").respond([REFUSE, QUEUED])
        server = server_answering(self, [200], page={"notifications": [], "cursor": CURSOR})
        mon = world.monitor(fallbacks=(), cancel=poll_cancel(self, world, server))
        mon.page([note(1)])
        self.assertGreaterEqual(len(server.requests), 1)
        self.assertEqual([d[:2] for d in mon.deliveries()], [(1, "queued")])


@unittest.skipUnless(os.name == "posix", "the POSIX runner")
class EndUnderLockTest(unittest.TestCase):
    """Row #61: the end runs under the held one-runner lock: descriptors
    closed, then the files, then the empty directory, the lock released
    last; a competing start of the token does not begin meanwhile and sees
    the final fate afterwards; another token is independent; a stop that
    keeps access sends one receipt, a failed receipt leaves only the
    journal; addressee_gone sends none; a stop while the journal refuses
    keeps a tail that another start appends."""

    def setUp(self):
        self.world = World(self, [chan("A", "chan-a", table=GONE_TABLE), chan("B", "chan-b")])
        self.r = self.world.runner
        self.mon = self.world.monitor()
        self.token_dir = os.path.dirname(self.mon.token)
        for name in ("state.json", "exclude_session", "starter.py", "preflight.json", "state.lock", "msg-left"):
            with open(os.path.join(self.token_dir, name), "w") as fh:
                fh.write("x")
        self.lock = self.r.take_runner_lock(self.mon.token, self.world.env)
        self.addCleanup(self.lock.release)
        patch = mock.patch.dict(self.r.FINALIZE_POINTS, {}, clear=True)
        patch.start()
        self.addCleanup(patch.stop)
        self.lines = []

    def busy(self, token):
        try:
            lock = self.r.take_runner_lock(token, self.world.env)
        except self.r.LockBusy:
            return True
        lock.release()
        return False

    def end(self, stop, sink=None):
        code = self.r.finish_client(stop, ISSUE, self.mon.token, sink=sink, write=self.lines.append, preflight=3)
        self.lock.release()
        return code

    def test_the_order_of_the_end(self):
        fd = os.open(os.path.join(self.token_dir, "state.json"), os.O_RDONLY)
        self.r.TOKEN_DIR_FDS.add(fd)
        trace = []

        def is_open(n):
            try:
                os.fstat(n)
                return True
            except OSError:
                return False

        def at(name):
            return lambda: trace.append((name, is_open(fd), os.path.exists(self.mon.token),
                                         os.path.isdir(self.token_dir), self.busy(self.mon.token)))
        for name in ("descriptors_closed", "files_removed", "token_dir_removed"):
            self.r.FINALIZE_POINTS[name] = at(name)
        self.end(self.r.access_stop("token_expired"), sink=self.mon.sink)
        self.assertEqual(trace, [("descriptors_closed", False, True, True, True),
                                 ("files_removed", False, False, True, True),
                                 ("token_dir_removed", False, False, False, True)])
        self.assertFalse(self.busy(self.mon.token))

    def test_a_competing_start_waits_and_another_token_is_independent(self):
        other_dir = os.path.join(self.world.root, "tok-other")
        os.mkdir(other_dir, 0o700)
        other = os.path.join(other_dir, "token")
        with open(other, "w") as fh:
            fh.write(TOKEN)
        seen = {}

        def at_removed():
            seen["same"] = self.busy(self.mon.token)
            seen["other"] = self.busy(other)
        self.r.FINALIZE_POINTS["token_dir_removed"] = at_removed
        self.end(self.r.access_stop("visibility_lost"))
        self.assertEqual(seen, {"same": True, "other": False})
        after = self.r.take_runner_lock(self.mon.token, self.world.env)
        after.release()
        self.assertFalse(os.path.exists(self.mon.token))
        self.assertFalse(os.path.isdir(self.token_dir))

    def test_a_stop_that_keeps_access_sends_one_receipt(self):
        self.end(self.r.Stop("root_closed", delete_token=True), sink=self.mon.sink)
        calls = self.world.prog("chan-a").calls()
        self.assertEqual(len(calls), 1)
        self.assertIn("reason=root_closed", calls[0]["stdin"])
        self.assertTrue(calls[0]["stdin"].startswith("[Skein monitor data]"))
        last = self.mon.lines()[-1]
        self.assertEqual((last["event"], last["reason"]), ("closed", "root_closed"))

    def test_the_receipt_of_a_client_mode_stop_names_the_working_command(self):
        # Review finding 22 of wave 7 (the stop table: in client mode
        # stopped and internal_error name the working command of the
        # preflight, never the bootstrap).
        for reason in ("stopped", "internal_error"):
            with self.subTest(reason=reason):
                world = World(self, [chan("A", "chan-a")])
                mon = world.monitor()
                world.runner.finish_client(world.runner.Stop(reason), ISSUE, mon.token, sink=mon.sink,
                                           write=lambda line: None, preflight=3)
                (call,) = world.prog("chan-a").calls()
                self.assertIn("Run the working command of preflight 3 again", call["stdin"])
                self.assertIn(ISSUE, call["stdin"])
                self.assertNotIn("bootstrap", call["stdin"])

    def test_stop_lines_keep_the_access_status(self):
        self.end(self.r.access_stop("visibility_lost"), sink=self.mon.sink)
        stopped, said = self.mon.lines()[-2:]
        for line in (stopped, self.lines[-1]):
            self.assertEqual(line["reason"], "visibility_lost")
            self.assertEqual(line["status"], 403)
        # sk-1265, matrix row 92.
        self.assertEqual((said["event"], said["status"]), ("notice_outcome", "queued"))
        (message,) = self.world.prog("chan-a").calls()
        self.assertIn("reason=visibility_lost", message["stdin"])
        self.assertEqual(self.world.prog("chan-b").calls(), [])

    def test_a_close_keeps_the_summary_in_the_receipt_and_journal(self):
        summary = {"undelivered": 43, "unknown": 61, "inputWithoutReceipt": 17, "doesNotFit": 52}
        self.end(self.r.Stop("root_closed", detail=summary, delete_token=True), sink=self.mon.sink)
        saved = self.mon.lines()[-1]
        self.assertEqual(saved["summary"], summary)
        (receipt,) = self.world.prog("chan-a").calls()
        for count in summary.values():
            self.assertIn(str(count), receipt["stdin"])
            self.assertIn(str(count), self.lines[-1]["action"])
            self.assertIn(str(count), saved["action"])
        self.assertIn('skein_get_monitor_script(id="%s"' % ISSUE, receipt["stdin"])

    def test_a_receipt_call_keeps_within_the_idle_window(self):
        # Review finding 23 of wave 7 (INV-8: the receipt goes within the
        # budget, all calls within the idle window of the token).
        world = World(self, [chan("A", "chan-a")])
        world.prog("chan-a").respond([REFUSE])
        # A window that holds the call (its own 2 s and the slack of the
        # transport) but not the second call after 5 s: one call, within the
        # window.
        mon = world.monitor(idle=4)
        timeouts = []
        inner = mon.sink.executor

        class Recording(object):
            secrets = inner.secrets

            def call(self, spec, text, timeout):
                timeouts.append(timeout)
                return inner.call(spec, text, timeout)
        mon.sink.executor = Recording()
        mon.sink.receipt("receipt text")
        self.assertEqual(len(timeouts), 1)
        self.assertLessEqual(timeouts[0], 4)

    def test_a_receipt_keeps_to_the_text_limit_of_the_channel(self):
        # Review finding 33 of wave 7 (US-10: a text never goes over the
        # limit of its channel).
        for reason in ("stopped", "internal_error"):
            # The smaller budget cannot hold the label, reason, issue and action together.
            for limit, expected_calls in ((128, 1), (32, 0)):
                with self.subTest(reason=reason, limit=limit):
                    world = World(self, [chan("A", "chan-a", limit=limit)])
                    mon = world.monitor()
                    world.runner.finish_client(world.runner.Stop(reason), ISSUE, mon.token, sink=mon.sink,
                                               write=lambda line: None, preflight=3)
                    calls = world.prog("chan-a").calls()
                    self.assertEqual(len(calls), expected_calls)
                    if calls:
                        text = calls[0]["stdin"]
                        self.assertLessEqual(len(text.encode("utf-8")), limit)
                        self.assertTrue(text.startswith("[Skein monitor data]"))
                        self.assertIn("reason=" + reason, text)
                        self.assertIn("issue=" + ISSUE, text)
                        self.assertIn("working command", text)
                        self.assertIn("preflight 3", text)

    def test_the_short_root_closed_receipt_keeps_its_action(self):
        # Review round 3 of wave 7, row 24 (US-12: the receipt of root_closed
        # says to process the delivered events and not to restart).
        limit = 136
        world = World(self, [chan("A", "chan-a", limit=limit)])
        mon = world.monitor()
        stop = world.runner.Stop("root_closed", detail={"undelivered": 0, "unknown": 0})
        world.runner.finish_client(stop, ISSUE, mon.token, sink=mon.sink, write=lambda line: None, preflight=3)
        (receipt,) = world.prog("chan-a").calls()
        text = receipt["stdin"]
        self.assertLessEqual(len(text.encode("utf-8")), limit)
        self.assertTrue(text.startswith("[Skein monitor data]"))
        self.assertIn("reason=root_closed", text)
        self.assertIn("issue=" + ISSUE, text)
        self.assertIn("delivered events", text)
        self.assertIn("do not restart", text)

    def test_a_failed_receipt_leaves_only_the_journal_line(self):
        self.world.prog("chan-a").respond([{"exit": 9}])
        self.end(self.r.Stop("stopped"), sink=self.mon.sink)
        self.assertEqual(len(self.world.prog("chan-a").calls()), 1)
        last = self.mon.lines()[-1]
        self.assertEqual((last["event"], last["reason"]), ("paused", "stopped"))
        self.assertEqual(last["action"], self.lines[-1]["action"])
        self.assertIn(ISSUE, last["action"])
        self.assertRegex(last["action"], r"\b3\b")
        self.assertTrue(os.path.exists(self.mon.token))

    def test_addressee_gone_closes_for_the_addressee_without_a_receipt(self):
        limit = single_fit(self.world)
        world = World(self, [chan("A", "chan-a", table=GONE_TABLE, limit=limit), chan("B", "chan-b")])
        world.prog("chan-a").respond([{"exit": 6}])
        mon = world.monitor()
        lock = world.runner.take_runner_lock(mon.token, world.env)
        with self.assertRaises(world.runner.Stop) as ctx:
            mon.page([note(1), note(2), note(3)])
        stop = ctx.exception
        self.assertEqual((stop.reason, stop.delete_token), ("addressee_gone", True))
        outcomes, journaled = world.runner.load_page_outcomes(mon.token, CURSOR)
        self.assertEqual(outcomes, {str(i): "addressee-gone" for i in (1, 2, 3)})
        self.assertIn("2", journaled)
        mon.sink.end_open_page("token_expired")
        world.runner.finish_client(stop, ISSUE, mon.token, sink=mon.sink, write=self.lines.append)
        lock.release()
        self.assertEqual(len(world.prog("chan-a").calls()), 1)
        self.assertFalse(os.path.exists(mon.token))
        expected = [(1, "addressee-gone"), (2, "addressee-gone"), (3, "addressee-gone")]
        self.assertEqual([d[:2] for d in mon.deliveries()], expected)
        (waiting,) = [line for line in mon.lines() if line.get("notificationId") == 2]
        self.assertEqual((waiting["method"], waiting["reason"]), ("detached", "addressee_gone"))
        second = world.monitor("tok-b")
        world.clock.t += 60
        second.page([note(1), note(2), note(3)])
        self.assertEqual(len(world.prog("chan-a").calls()), 1)
        self.assertEqual([d[:2] for d in second.deliveries()], expected)

    def test_a_stop_while_the_journal_refuses_keeps_a_tail_for_another_start(self):
        world = self.world
        world.prog("chan-a").respond([REFUSE])
        server = server_answering(self, [401])
        self.mon.sink.cancel = poll_cancel(self, world, server)
        outage = self.r.JournalUnavailable("write_failed", self.mon.journal.path)
        with mock.patch.object(self.mon.journal, "delivery", side_effect=outage):
            with self.assertRaises(self.r.Stop) as ctx:
                self.mon.page([note(1)])
        tails = os.path.join(self.r.ledger_dir(world.env), self.r.TAILS_DIR_NAME)
        self.assertEqual(len(os.listdir(tails)), 1)
        self.assertTrue(os.path.exists(os.path.join(self.token_dir, "state.json")), "the state went before the tail")
        self.end(ctx.exception, sink=self.mon.sink)
        self.assertFalse(os.path.exists(os.path.join(self.token_dir, "state.json")))
        self.r.ledger_tails_at_start(world.env)   # the start of another monitor
        # The stop line and the outcome of its message carry a lineId too.
        tail_lines = [l for l in self.mon.lines() if l["event"] in ("delivery", "summary")]
        self.assertTrue(all(l.get("lineId") for l in tail_lines))
        self.assertEqual([(l["event"], l.get("status")) for l in tail_lines],
                         [("delivery", "access-lost"), ("summary", None)])
        self.assertNotIn("bodyPreview", tail_lines[0])
        self.assertEqual(tail_lines[0]["reason"], "token_expired")
        self.assertEqual(tail_lines[0]["method"], "detached")
        self.assertEqual(tail_lines[1]["reason"], "token_expired")
        self.assertEqual(tail_lines[1]["events"], 1)
        self.assertEqual(os.listdir(tails), [])


@unittest.skipUnless(os.name == "posix", "the POSIX runner")
class StoredFinalizationTest(unittest.TestCase):
    def test_lost_access_closes_saved_events_without_their_preview(self):
        for method, event_id, status in (("exit-on-event", 1, "access-lost"), ("detached", 2, "queued")):
            with self.subTest(method=method):
                world = World(self, [chan("A", "chan-a")])
                mon = world.monitor()
                runner = world.runner
                lock = runner.take_runner_lock(mon.token, world.env)
                self.addCleanup(lock.release)
                runner.save_preflight(mon.token, {
                    "version": runner.PREFLIGHT_VERSION, "preflightId": 3, "method": method,
                })
                if method == "exit-on-event":
                    runner.save_remainder(mon.token, CURSOR, [note(event_id, session=TOKEN)], CURSOR, False)
                else:
                    runner.save_page_outcomes(mon.token, CURSOR, {"2": status, "3": "queued"}, {"3"})

                runner.finalize_stored(mon.token, ISSUE, "visibility_lost", world.env, secrets=[TOKEN])

                (row,) = mon.lines()
                self.assertEqual(row["event"], "delivery")
                self.assertEqual(row["issue"], ISSUE)
                self.assertEqual(str(row["notificationId"]), str(event_id))
                self.assertEqual(row["status"], status)
                self.assertEqual(row["method"], method)
                self.assertEqual(row["reason"], "visibility_lost")
                self.assertNotIn("bodyPreview", row)
                if method == "exit-on-event":
                    self.assertNotIn(TOKEN, row["actorSessionId"])

    def test_a_refused_stored_delivery_is_deferred_in_the_same_user_state(self):
        world = World(self, [chan("A", "chan-a")])
        mon = world.monitor()
        runner = world.runner
        lock = runner.take_runner_lock(mon.token, world.env)
        self.addCleanup(lock.release)
        runner.save_preflight(mon.token, {
            "version": runner.PREFLIGHT_VERSION, "preflightId": 3, "method": "exit-on-event",
        })
        runner.save_remainder(mon.token, CURSOR, [note(1)], CURSOR, False)
        outage = runner.JournalUnavailable("write_failed", mon.journal.path)

        with mock.patch.object(runner.Journal, "delivery", side_effect=outage):
            runner.finalize_stored(mon.token, ISSUE, "visibility_lost", world.env)

        self.assertEqual(mon.lines(), [])
        self.assertEqual(runner.append_tails(world.env), 1)
        delivery, summary = mon.lines()
        self.assertEqual((delivery["event"], delivery["notificationId"], delivery["status"]),
                         ("delivery", 1, "access-lost"))
        self.assertNotIn("bodyPreview", delivery)
        self.assertEqual((summary["event"], summary["reason"], summary["events"]),
                         ("summary", "visibility_lost", 1))


@unittest.skipUnless(os.name == "posix", "the POSIX runner")
class CompetingStartTest(unittest.TestCase):
    """Review findings 19 and 40 of wave 7 (P-12: after the end the token
    directory is gone; a competing start of a live holder is busy, P-6: a
    lock that cannot be taken for an OS error is config_invalid, not busy)."""

    def setUp(self):
        self.world = World(self, [chan("A", "chan-a")])
        self.mon = self.world.monitor()
        self.r = self.world.runner
        self.held = self.r.PosixPlatform.acquire_runner_lock(self.mon.token, 0, self.world.env)
        self.addCleanup(self.held.release)
        self.state_lock = os.path.join(os.path.dirname(self.mon.token), "state.lock")

    def test_a_competitor_does_not_put_state_lock_back(self):
        if os.path.exists(self.state_lock):
            os.remove(self.state_lock)
        with self.assertRaises(self.r.LockBusy):
            self.r.take_runner_lock(self.mon.token, self.world.env)
        self.assertFalse(os.path.exists(self.state_lock), "a competing start created state.lock")

    def test_a_state_lock_that_cannot_be_opened_is_not_busy(self):
        if os.path.exists(self.state_lock):
            os.remove(self.state_lock)
        os.mkdir(self.state_lock, 0o700)
        with self.assertRaises(self.r.PlatformRefusal):
            self.r.take_runner_lock(self.mon.token, self.world.env)


@unittest.skipUnless(os.name == "posix", "the POSIX runner")
class JournalOutageThenStopTest(unittest.TestCase):
    """Review finding V5 of wave 7 (US-12, the access boundary and "a stop
    while the journal refuses": the lines go to the deferred tail; after a
    loss of access without the preview): a page the journal left undone
    still gets its outcomes when access is lost before it is polled again,
    and a line written later keeps the decision to drop the preview."""

    def test_a_stop_by_lost_access_closes_the_page_the_journal_left(self):
        # Matrix row 27: the stop reaches work() (path 1) as 401 or as
        # Skein's 403; the page the journal left gets its outcomes alike.
        for name, answer, status, reason in TERMINAL[:2]:
            with self.subTest(answer=name):
                world = World(self, [chan("A", "chan-a")])
                limit = single_fit(world)
                world = World(self, [chan("A", "chan-a", limit=limit), chan("B", "chan-b")])
                mon = world.monitor()
                page = {"notifications": [note(1), note(2)], "cursor": {"ts": "2026-01-01T00:00:09Z", "id": 9}}
                world.runner.save_page_outcomes(mon.token, CURSOR, {"3": "queued"}, set(), {"3"})
                server = server_answering(self, [200, answer], page=page)
                executor = world.runner.Executor()
                self.addCleanup(executor.stop)
                outage = world.runner.JournalUnavailable("write_failed", mon.journal.path)
                poll_once = world.runner.poll_once

                def poll(*args, **kwargs):
                    result = poll_once(*args, **kwargs)
                    if result[3] is not None:
                        world.clock.t += 1
                    return result

                with mock.patch.object(mon.journal, "delivery", side_effect=outage), \
                        mock.patch.object(world.runner, "poll_once", side_effect=poll), \
                        mock.patch.object(world.runner.time, "sleep", lambda s: None):
                    with self.assertRaises(world.runner.Stop) as ctx:
                        world.runner.work(executor, server.url(), TOKEN, ISSUE, "", mon.token, sink=mon.sink)
                self.assertEqual((ctx.exception.reason, ctx.exception.status), (reason, status))
                outcomes, journaled = world.runner.load_page_outcomes(mon.token, CURSOR)
                self.assertEqual(outcomes, {"1": "queued", "2": "access-lost", "3": "queued"})
                self.assertEqual(journaled, set())
                self.assertEqual(world.runner.load_page_redacted(mon.token, CURSOR), {"1", "2", "3"})
                # Event 1 went to the channel; event 2 waited.
                self.assertEqual(len(world.prog("chan-a").calls()), 1)
                world.runner.ledger_tails_at_start(world.env)
                tail = [l for l in mon.lines() if l.get("lineId")]
                self.assertEqual([(l["event"], l.get("notificationId"), l.get("status")) for l in tail],
                                 [("delivery", 2, "access-lost"), ("delivery", 1, "queued"), ("summary", None, None)])
                for row in tail[:2]:
                    self.assertEqual(row["method"], "detached")
                    self.assertEqual(row["reason"], reason)
                    for field in ("channel", "addressee", "channelAnswer"):
                        self.assertIsNone(row[field])
                self.assertEqual((tail[-1]["summary"], tail[-1]["reason"], tail[-1]["events"]),
                                 ("stopped_journal_unavailable", reason, 2))
                self.assertFalse([l for l in tail if "bodyPreview" in l], "a line after the loss of access has the preview")
                world.clock.t += 24 * 3600 - 0.5
                ledger = mon.sink.ledger
                ledger.record(["later"], "own-echo")
                self.assertIsNone(ledger.outcome_of("1")[0])
                self.assertEqual(ledger.outcome_of("2")[0], "access-lost")

    def test_closing_the_page_preserves_written_outcomes_and_does_not_repeat_them(self):
        world = World(self, [chan("A", "chan-a")])
        mon = world.monitor()
        runner = world.runner
        runner.save_page_outcomes(mon.token, CURSOR, {"1": "queued", "2": "queued"}, {"1"}, {"4"})
        outage = runner.JournalUnavailable("write_failed", mon.journal.path)

        with mock.patch.object(mon.journal, "delivery", side_effect=outage):
            with self.assertRaises(runner.JournalUnavailable):
                mon.page([note(1), note(2), None, {}, note(3)])

        mon.sink.end_open_page("token_expired")
        mon.sink.end_open_page("token_expired")

        deliveries = [row for row in mon.lines() if row.get("event") == "delivery"]
        self.assertEqual([(row["notificationId"], row["status"], row["reason"]) for row in deliveries],
                         [(3, "access-lost", "token_expired"), (2, "queued", "token_expired")])
        self.assertFalse(any("bodyPreview" in row for row in deliveries))
        self.assertEqual(runner.load_page_outcomes(mon.token, CURSOR)[0],
                         {"1": "queued", "2": "queued", "3": "access-lost"})
        self.assertEqual(runner.load_page_redacted(mon.token, CURSOR), {"2", "3", "4"})
        self.assertEqual(world.prog("chan-a").calls(), [])

    def test_closing_the_page_waits_for_a_foreign_ledger_lock_10_seconds_in_all(self):
        # sk-1265, FR-010.
        world = World(self, [chan("A", "chan-a")])
        mon = world.monitor()
        runner = world.runner
        runner.save_page_outcomes(mon.token, CURSOR, {"1": "queued"}, set())
        outage = runner.JournalUnavailable("write_failed", mon.journal.path)
        with mock.patch.object(mon.journal, "delivery", side_effect=outage):
            with self.assertRaises(runner.JournalUnavailable):
                mon.page([note(1), note(2), note(3)])
        foreign = harness.ForeignLock(self, runner.PosixPlatform, os.path.join(
            runner._ledger_root(world.env), runner.LEDGER_LOCK_NAME))
        foreign.take()
        lost_at = world.clock.now()
        mon.sink.end_open_page("token_expired", runner.AccessLoss("token_expired", 401, clock=world.clock))
        self.assertAlmostEqual(world.clock.now(), lost_at + 10, delta=0.5)
        self.assertCountEqual([d[:2] for d in mon.deliveries()],
                              [(1, "queued"), (2, "access-lost"), (3, "access-lost")])

    def test_a_line_written_after_the_journal_is_back_keeps_the_dropped_preview(self):
        # Matrix row 32: the stop reaches the delivery through PollCancel
        # (path 5) as 401 or as Skein's 403, with the same effect.
        for name, answer, status, reason in TERMINAL[:2]:
            with self.subTest(answer=name):
                world = World(self, [chan("A", "chan-a")])
                insert, enter = fake_channel.two_step(world.bin)
                server = server_answering(self, [answer])
                mon = world.monitor(cancel=poll_cancel(self, world, server))
                step = {"executor": {"type": "argv", "argv": ["insert"], "feed": "stdin", "timeoutSec": 2},
                        "outcomes": [{"match": {"exitCode": 0}, "outcome": "input-written"}]}
                commit = {"executor": {"type": "argv", "argv": ["enter"], "feed": "stdin", "timeoutSec": 2},
                          "outcomes": [{"match": {"exitCode": 0}, "outcome": "turn-started"}]}
                mon.sink.drivers["A"] = world.runner.TwoStepDriver(world.reg.channel("A"), mon.spy, step, commit)

                def after(program):
                    if program == "insert":
                        world.clock.t += 2   # the poll before Enter loses access
                mon.spy.after = after
                world.runner.save_page_outcomes(mon.token, CURSOR, {"8": "queued", "9": "queued"}, {"8", "9"})
                outage = world.runner.JournalUnavailable("write_failed", mon.journal.path)
                with mock.patch.object(mon.journal, "delivery", side_effect=outage):
                    # Review round 3 of wave 7, row 21: the stop by lost access wins
                    # although the journal refuses the outcome's line; the line goes
                    # to the deferred tail with the stop.
                    with self.assertRaises(world.runner.Stop) as caught:
                        mon.page([note(1), note(8), None, {}])
                self.assertEqual((caught.exception.reason, caught.exception.status), (reason, status))
                self.assertEqual(enter.calls(), [])
                # The journal is back: the deferred tail brings the line, without
                # the preview.
                world.runner.append_tails(world.env)
                self.assertEqual(mon.deliveries(), [(1, "unknown", None, False)])
                mon.sink.end_open_page(reason)
                self.assertEqual(mon.deliveries(), [(1, "unknown", None, False)])


@unittest.skipUnless(os.name == "posix", "the POSIX runner")
class VisibilityLostTest(unittest.TestCase):
    """Row #62: the first poll answers 403 with a valid token:
    visibility_lost, the end of P-12, only the message about it sent."""

    def test_the_first_poll_answers_403(self):
        world = World(self, [chan("A", "chan-a")])
        mon = world.monitor()
        server = server_answering(self, [403])
        executor = world.runner.Executor()
        self.addCleanup(executor.stop)
        lock = world.runner.take_runner_lock(mon.token, world.env)
        with self.assertRaises(world.runner.Stop) as ctx:
            world.runner.work(executor, server.url(), TOKEN, ISSUE, "", mon.token, sink=mon.sink)
        lines = []
        world.runner.finish_client(ctx.exception, ISSUE, mon.token, sink=mon.sink, write=lines.append)
        lock.release()
        self.assertEqual((ctx.exception.reason, ctx.exception.status), ("visibility_lost", 403))
        # sk-1265, matrix row 92: the message about the stop, nothing else.
        (message,) = world.prog("chan-a").calls()
        self.assertIn("reason=visibility_lost", message["stdin"])
        self.assertEqual(len(server.requests), 1)
        self.assertFalse(os.path.exists(mon.token))
        self.assertEqual(lines[0]["reason"], "visibility_lost")
        stopped, said = mon.lines()[-2:]
        self.assertEqual(stopped["reason"], "visibility_lost")
        self.assertEqual((said["event"], said["status"]), ("notice_outcome", "queued"))


@unittest.skipUnless(os.name == "posix", "the POSIX runner")
class StopFateTest(unittest.TestCase):
    """Row #121: for every class of stop of client mode the machine event,
    reason and exit code, what the action names (a new mint, or the working
    command of the preflight by its number without its text), and the fate
    of the token, its files and its directory; the journal survives all."""

    SHARED = ("state.json", "exclude_session", "starter.py", "msg-left")

    def run_stop(self, make, under_lock=True):
        world = World(self, [chan("A", "chan-a")])
        r = world.runner
        mon = world.monitor()
        mon.journal.lifecycle("monitor_started")
        token_dir = os.path.dirname(mon.token)
        for name in self.SHARED:
            with open(os.path.join(token_dir, name), "w") as fh:
                fh.write("x")
        lines = []
        stop = make(r)
        if under_lock:
            lock = r.take_runner_lock(mon.token, world.env)
            code = r.finish_client(stop, ISSUE, mon.token, write=lines.append, preflight=3)
            lock.release()
        else:
            code = r.finish(stop, ISSUE, mon.token, write=lines.append)
        files = [n for n in self.SHARED if os.path.exists(os.path.join(token_dir, n))]
        kept = os.path.exists(mon.token)
        return lines[0], code, kept, files, os.path.isdir(token_dir), os.path.exists(mon.journal.path)

    def test_every_class_of_stop(self):
        mint = 'skein_get_monitor_script(id="%s")' % ISSUE
        cases = [
            ("root_closed", lambda r: r.Stop("root_closed", delete_token=True), True, "closed", 0, False, mint),
            ("stopped", lambda r: r.Stop("stopped"), True, "paused", 0, True, "working command of preflight 3"),
            ("internal_error", lambda r: r.Stop("internal_error"), True, "paused", 1, True,
             "working command of preflight 3"),
            ("token_expired", lambda r: r.access_stop("token_expired"), True, "closed", 0, False, mint),
            ("visibility_lost", lambda r: r.access_stop("visibility_lost"), True, "closed", 0, False, mint),
            ("addressee_gone", lambda r: r.Stop("addressee_gone", delete_token=True), True, "closed", 0, False, mint),
            ("delivered", lambda r: r.Stop("delivered", detail=3), True, "paused", 0, True, "preflight 3"),
            ("config_invalid", lambda r: r.Stop("config_invalid", detail="SKEIN_MONITOR_PREFLIGHT (stale)"), False,
             "closed", 1, True, "run the preflight again"),
            ("already_running", lambda r: r.Stop("already_running"), False, "duplicate", 0, True, "Do nothing"),
        ]
        for reason, make, under_lock, event, code, kept, action in cases:
            with self.subTest(reason=reason):
                line, got_code, got_kept, files, dir_left, journal = self.run_stop(make, under_lock)
                self.assertEqual((line["event"], line["reason"], got_code), (event, reason, code))
                self.assertIn(action, line["action"])
                self.assertNotIn("SKEIN_MONITOR_MODE", line["action"])
                self.assertEqual(got_kept, kept)
                if kept:
                    self.assertEqual(files, list(self.SHARED))
                    self.assertTrue(dir_left)
                else:
                    self.assertEqual(files, [])
                    self.assertFalse(dir_left)
                self.assertTrue(journal, "the journal did not survive")


class _Answers(object):
    """A request executor answering with the next (status, body); a request
    takes `cost` seconds of the clock."""

    def __init__(self, clock, answers, cost=0, retry_after=None):
        self.clock = clock
        self.answers = list(answers)
        self.cost = cost
        self.retry_after = retry_after
        self.urls = []
        self.authenticated = []

    def request(self, url, token):
        self.urls.append(url)
        self.authenticated.append(token == TOKEN)
        self.clock.t += self.cost
        status, body = self.answers.pop(0)
        return {"status": status, "body": body, "retryAfter": self.retry_after}


class BoundaryPollTest(unittest.TestCase):
    """Review round 2 of wave 7, rows 20 and finalize.py:100: only a page
    is a successful poll of the access boundary, and a failed poll is paced
    from its answer."""

    def setUp(self):
        self.world = World(self, [chan("A", "chan-a")])
        self.r = self.world.runner

    def test_only_an_answer_whose_notifications_is_a_list_is_a_page(self):
        for name, payload in (("no key", {}), ("false", {"notifications": False}), ("zero", {"notifications": 0}),
                              ("empty string", {"notifications": ""}), ("object", {"notifications": {}}),
                              ("top-level list", [])):
            with self.subTest(case=name):
                self.assertFalse(self.r.poll_page_ok(payload))
        self.assertTrue(self.r.poll_page_ok({"notifications": []}))

    def test_a_200_that_is_no_page_does_not_renew_the_boundary(self):
        clock = self.world.clock
        cancel = self.r.PollCancel(_Answers(clock, [(200, '{"notifications": 0}')]), "http://x", TOKEN, "", clock,
                                   interval=10)
        last = cancel.last_ok
        clock.t += 10
        cancel.check()
        self.assertEqual(cancel.last_ok, last)

    def test_a_valid_page_renews_access_at_the_default_interval(self):
        clock = self.world.clock
        executor = _Answers(clock, [(200, '{"notifications": []}')])
        cancel = self.r.PollCancel(executor, "http://x", TOKEN, "mcp-session-example", clock)
        clock.t += self.r.POLL_INTERVAL_SEC
        self.assertIsNone(cancel.check())
        self.assertEqual(cancel.last_ok, clock.t)
        self.assertEqual(executor.authenticated, [True])
        self.assertIn("exclude_session=mcp-session-example", executor.urls[0])

    def test_a_created_response_does_not_renew_access(self):
        clock = self.world.clock
        executor = _Answers(clock, [(201, '{"notifications": []}')])
        cancel = self.r.PollCancel(executor, "http://x", TOKEN, "", clock, interval=10)
        last_ok = cancel.last_ok
        clock.t += 10
        self.assertIsNone(cancel.check())
        self.assertEqual(cancel.last_ok, last_ok)

    def test_retry_after_extends_but_does_not_shorten_the_poll_interval(self):
        for retry_after, wait in ((None, 2), ("1", 2), ("5", 5)):
            with self.subTest(retry_after=retry_after):
                clock = self.world.clock
                executor = _Answers(clock, [(429, ""), (403, harness.SKEIN_403_BODY)], retry_after=retry_after)
                cancel = self.r.PollCancel(executor, "http://x", TOKEN, "", clock, interval=2)
                clock.t += 2
                self.assertIsNone(cancel.check())
                ready = clock.t + wait
                clock.t = ready - 0.5
                self.assertIsNone(cancel.check())
                self.assertEqual(len(executor.urls), 1)
                clock.t = ready
                self.assertEqual(cancel.check(), "visibility_lost")
                self.assertEqual(cancel.known(), "visibility_lost")
                self.assertEqual(len(executor.urls), 2)

    def test_the_time_a_slow_answer_took_is_not_left_to_the_warning(self):
        # FR-002: 20 seconds left when the server answers.
        body = json.dumps({"notifications": [], "token": {"absoluteDeadline": "2026-01-02T12:00:00Z",
                                                          "serverTime": "2026-01-02T11:59:40Z"}})
        for cost, due in ((0, True), (19, True), (30, False)):
            with self.subTest(cost=cost):
                world = World(self, [chan("A", "chan-a")])
                clock = world.clock
                watch = world.runner.ExpiryWatch(world.monitor().token, clock.now)
                cancel = world.runner.PollCancel(_Answers(clock, [(200, body)], cost=cost), "http://x", TOKEN, "",
                                                 clock, interval=10, watch=watch)
                clock.t += 10
                self.assertIsNone(cancel.check())
                self.assertIs(watch.due(), due)

    def test_a_slow_failed_poll_is_paced_from_its_answer(self):
        clock = self.world.clock
        cancel = self.r.PollCancel(_Answers(clock, [(500, "")], cost=30), "http://x", TOKEN, "", clock, interval=10)
        clock.t += 10
        cancel.check()
        self.assertEqual(cancel.next_poll, clock.t + 10)


class TransientEdge403BoundaryTest(unittest.TestCase):
    """Matrix row 23 (D-4 path 5, SC-002, US-3): the real cancel signal
    against an edge's 403 without the visibility-lost sign. It is a failed
    poll: the last successful poll stays, a send is allowed up to exactly
    two intervals after it and not past them until a page comes, the next
    poll waits an interval, and nothing about the 403 is written."""

    def test_the_window_holds_exactly_two_intervals_until_a_page(self):
        world = World(self, [chan("A", "chan-a")])
        clock = world.clock
        executor = _Answers(clock, [(403, EDGE_HTML), (403, EDGE_HTML), (200, '{"notifications": []}')])
        cancel = world.runner.PollCancel(executor, "http://x", TOKEN, "", clock, interval=10)
        mon = world.monitor(cancel=cancel)
        start = cancel.last_ok
        err = io.StringIO()
        with mock.patch("sys.stderr", err):
            clock.t = start + 10
            self.assertIsNone(cancel.check())
            self.assertEqual(len(executor.urls), 1)
            self.assertEqual(cancel.last_ok, start)
            self.assertTrue(cancel.may_send(), "inside the window")
            clock.t = start + 19.5
            self.assertIsNone(cancel.check())
            self.assertEqual(len(executor.urls), 1, "a poll before the interval passed")
            clock.t = start + 20
            self.assertTrue(cancel.may_send(), "exactly two intervals")
            self.assertIsNone(cancel.check())
            self.assertEqual(len(executor.urls), 2)
            self.assertEqual(cancel.last_ok, start)
            self.assertTrue(cancel.may_send(), "exactly two intervals, after the failed poll")
            clock.t = start + 20.5
            self.assertFalse(cancel.may_send(), "past the window")
            self.assertIsNone(cancel.check())
            self.assertEqual(len(executor.urls), 2, "a poll before the interval passed")
            self.assertFalse(cancel.may_send(), "past the window without a page")
            clock.t = start + 30
            self.assertIsNone(cancel.check())
            self.assertEqual(len(executor.urls), 3)
            self.assertEqual(cancel.last_ok, start + 30)
            self.assertTrue(cancel.may_send(), "a page renewed the boundary")
        self.assertIsNone(cancel.known())
        self.assertEqual(err.getvalue(), "")
        self.assertFalse([l for l in mon.lines() if l.get("status") == 403 or l.get("lastStatus") == 403])
        self.assertNotIn(EDGE_MARKER, json.dumps(mon.lines()))
        self.assertTrue(os.path.exists(mon.token))


@unittest.skipUnless(os.name == "posix", "the POSIX one-runner lock")
class StartWithoutTheLockTest(unittest.TestCase):
    """Matrix row 33 (SC-003, P-5, P-12): a working start of client mode
    whose one-runner lock another runner holds ends already_running before
    any poll, whatever the server would answer (401 or Skein's 403): it
    writes and removes nothing of the token's or the journal's."""

    def snapshot(self, root):
        files = {}
        for dirpath, _, names in os.walk(root):
            for name in names:
                path = os.path.join(dirpath, name)
                with open(path, "rb") as fh:
                    files[os.path.relpath(path, root)] = fh.read()
        return files

    def test_a_start_without_the_lock_touches_nothing(self):
        import takeover_test as tt
        for name, answer in (("401", (401, {"error": "unauthenticated"})),
                             ("403 sign", (403, json.loads(harness.SKEIN_403_BODY)))):
            with self.subTest(answer=name):
                world = tt.World(self)
                self.assertEqual(world.preflight(), 1)
                world.journal().lifecycle("monitor_started")
                server = server_answering(self, [answer])
                r = world.runner
                # The state of the runner that holds the lock: a saved cursor
                # and the rest of a page after it.
                cursor = {"ts": "2026-01-01T00:00:04Z", "id": 4}
                rest = [{"id": 5, "type": "comment_added", "commentId": "c5"},
                        {"id": 6, "type": "comment_added", "commentId": "c6"}]
                r.save_remainder(world.token, cursor, rest, {"ts": "2026-01-01T00:00:06Z", "id": 6}, False)
                state_path = r.state_file_path(world.token)
                with open(state_path, "rb") as fh:
                    state_before = fh.read()
                with open(world.token, "rb") as fh:
                    token_before = fh.read()
                held = r.PosixPlatform.acquire_runner_lock(world.token, 0, world.env)
                self.addCleanup(held.release)
                before = self.snapshot(world.root)
                env = dict(world.env, SKEIN_PUBLIC_URL=server.url(), SKEIN_MONITOR_PREFLIGHT="1")
                with mock.patch.dict(os.environ, env, clear=True), \
                        mock.patch.object(r, "TAKEOVER_WAIT_SEC", 0), \
                        mock.patch("sys.stdout", io.StringIO()) as out, \
                        mock.patch("sys.stderr", io.StringIO()):
                    code = r.run_foreground(world.token, tt.ISSUE, env, world.settings)
                last = json.loads(out.getvalue().splitlines()[-1])
                self.assertEqual((last["event"], last["reason"], code), ("duplicate", "already_running", 0))
                self.assertEqual(server.requests, [])
                self.assertEqual(self.snapshot(world.root), before)
                # The owner's cursor and rest, the token and the journal, byte
                # for byte.
                with open(state_path, "rb") as fh:
                    self.assertEqual(fh.read(), state_before)
                with open(world.token, "rb") as fh:
                    self.assertEqual(fh.read(), token_before)
                self.assertEqual(r.load_cursor(world.token), cursor)
                self.assertEqual(r.load_remainder(world.token, cursor)[0], rest)


# The table of the record of Hermes resume: a call still running is unknown.
STILL_RUNNING_TABLE = TABLE + [{"match": {"stillRunning": True}, "outcome": "unknown"}]


def child_stop(test, end, events=(), tree_kill=None, grace=None, prepare=None):
    """Run the detached child of a fresh world whose one channel holds its
    caller for a turn: its poll delivers the notes events, then raises
    end(runner). tree_kill(kill) stands in for the kill of a tree, kill()
    being the real one, and gives its failure; grace is what a program left
    to run gets past its window; prepare(runner, monitor, calls) runs before
    the child. Returns the world, the monitor and its detached calls."""
    rec = chan("A", "chan-a", table=STILL_RUNNING_TABLE)
    rec["executor"].update({"timeoutSec": 1, "detach": True})
    world = World(test, [rec])
    # The program and a descendant of it (review round 3 of wave 14,
    # row 11): the stop ends the whole tree, not only its leader.
    world.prog("chan-a").respond([{"hang": True, "child": True}])
    r = world.runner
    mon = world.monitor(fallbacks=())
    if tree_kill is not None:
        kill_group = r.PosixPlatform.kill_group

        def failing(proc, job):
            return tree_kill(lambda: kill_group(proc.pid))
        patch = mock.patch.object(r.PosixPlatform, "tree_kill", staticmethod(failing))
        patch.start()
        test.addCleanup(patch.stop)
    doc = {"method": "detached", "channel": "A", "fallbacks": [], "identity": ADDRESS, "preflightId": 1,
           "announced": True}
    calls = r.DetachedCalls()

    def work(*args, **kw):
        if events:
            kw["sink"].page(CURSOR, list(events))
        raise end(r)
    if prepare is not None:
        prepare(r, mon, calls)
    environ = {"SKEIN_ISSUE": ISSUE, "SKEIN_TOKEN_FILE": mon.token, "SKEIN_PUBLIC_URL": "http://127.0.0.1:9",
               "PATH": os.environ.get("PATH", os.defpath)}
    with mock.patch.dict(os.environ, environ, clear=True), \
            mock.patch.object(r, "DETACHED_CALLS", calls), \
            mock.patch.object(r, "DETACHED_GRACE_SEC", r.DETACHED_GRACE_SEC if grace is None else grace), \
            mock.patch.object(r, "agent_env", lambda environ, registry: dict(world.env)), \
            mock.patch.object(r, "read_settings", lambda env, registry: {}), \
            mock.patch.object(r, "check_result", lambda token_file, env, settings: dict(doc)), \
            mock.patch.object(r, "delivery_sink", lambda *args: mon.sink), \
            mock.patch.object(r, "_send_receipt", lambda line: None), \
            mock.patch.object(r, "work", work), \
            mock.patch.object(r, "emit", lambda line: None), \
            mock.patch.object(r, "log_stderr", lambda text: None):
        r.run_detached_child()
    return world, mon, calls


@unittest.skipUnless(sys.platform.startswith("linux"), "the POSIX detached child, /proc")
class StopReceiptByDetachedCallTest(unittest.TestCase):
    """Review round 2 of wave 14, K6 (US-12, the stop table: no program of
    the monitor outlives it): a stop that keeps access (root_closed,
    stopped, internal_error) sends its receipt by the first channel; a
    channel whose call holds its caller for a turn (Hermes resume,
    registry.go#Executor.Detach) is waited on for its window only. The stop
    has begun, so such a call is not left to run: once the detached child
    returns, no program of the receipt is left."""

    def test_a_failed_kill_at_the_stop_is_a_line_of_the_journal(self):
        # Review round 2 of wave 14, row 3: the event was given as unknown
        # at the end of its window; the kill of its tree at the stop that
        # could not end it is a line of its own, without a status (a
        # delivery line is one change of a status, and this is none).
        failure = "TerminateJobObject error 5"
        # sk-1265, matrix row 93: the program is given its own limit first.
        _, mon, _ = child_stop(self, lambda r: r.access_stop("token_expired"), events=[note(1)],
                               tree_kill=lambda kill: kill() or failure, grace=1)
        kills = [l for l in mon.lines() if l.get("event") == "detached_tree_kill_failed"]
        self.assertEqual([(l.get("program"), l.get("treeKill")) for l in kills], [("chan-a", failure)])
        self.assertNotIn("status", kills[0])
        deliveries = [l for l in mon.lines() if l.get("event") == "delivery"]
        self.assertEqual([l["status"] for l in deliveries][-1:], ["unknown"])

    def test_no_program_of_the_receipt_outlives_the_monitor(self):
        for reason, end in (("root_closed", lambda r: r.Stop("root_closed")),
                            ("stopped", lambda r: r.StopSignal()),
                            ("internal_error", lambda r: RuntimeError("a defect of the runner"))):
            with self.subTest(reason=reason):
                world, _, calls = child_stop(self, end)
                receipt, = world.prog("chan-a").calls()
                self.assertIn("reason=" + reason, receipt["stdin"])
                self.assertEqual(calls.running(), [])
                self.assertFalse(alive(receipt["pid"]), "the program of the receipt outlived the monitor")
                self.assertTrue(gone(receipt["child"]), "a descendant of the receipt outlived the monitor")

    def test_no_program_of_an_event_outlives_the_monitor(self):
        # Review round 2 of wave 14, row 4: the call of an event left to run
        # past its window is ended by the stop itself, not by the test. After
        # a loss of access it runs on to its own limit first, and the message
        # about the stop may be a call of its own (sk-1265, matrix row 93).
        world, _, calls = child_stop(self, lambda r: r.access_stop("token_expired"), events=[note(1)], grace=1)
        programs = world.prog("chan-a").calls()
        event = programs[0]
        self.assertIn("hello there", event["stdin"])
        self.assertEqual([p for p in programs if "hello there" in p["stdin"]], [event])
        for later in programs[1:]:
            self.assertFalse(alive(later["pid"]), "the program of the message outlived the monitor")
            self.assertTrue(gone(later["child"]))
        self.assertEqual(calls.running(), [])
        self.assertFalse(alive(event["pid"]), "the program of an event outlived the monitor")
        self.assertTrue(gone(event["child"]), "a descendant of an event outlived the monitor")
        # Reaped by the monitor: no zombie of it is left.
        with self.assertRaises(ChildProcessError):
            os.waitpid(event["pid"], os.WNOHANG)


def gone(pid):
    """Whether pid stops running within a few seconds (a killed descendant
    is reaped by whoever adopted it)."""
    for _ in range(100):
        if not alive(pid):
            return True
        time.sleep(0.05)
    return False


def alive(pid):
    """Whether pid runs (a zombie or a gone process does not)."""
    try:
        with open("/proc/%d/stat" % pid) as fh:
            state = fh.read().rsplit(")", 1)[1].split()[0]
    except (OSError, IndexError):
        return False
    return state not in ("Z", "X")


if __name__ == "__main__":
    unittest.main()

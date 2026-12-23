#!/usr/bin/env python3
"""Tests of the message about a stop by lost access by the channels of a
detached monitor (runner/finalize.py#finish_client with runner/deliver.py,
runner/ledger.py, runner/detach.py and runner/executors.py): sk-1265, matrix
rows 76 to 91, 112, 115, 116 and 121.

A monitor is the one of notice_channel_test.py on virtual time. It loses its
access in the working loop or in a poll of an open delivery, then ends under
its one-runner lock. The rows about programs left to run take the detached
child of finalize_test.py and real time.

Expected values come from the table of outcomes of the feature, not from the
code: ten minutes from the answer bound the sending; 0, 5, 35 and 155 s are
the calls of one channel, 10 s the window of an addressee.

Run on its own: python3 internal/handler/assets/runner_tests/stop_notice_test.py
Standard library of Python 3.6 only.
"""

import io
import json
import os
import signal
import sys
import time
import unittest
from unittest import mock

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)

import fake_channel  # noqa: E402
import harness  # noqa: E402
from deliver_test import (ADDRESS, CURSOR, ISSUE, QUEUED, REFUSE, TABLE, TOKEN, Crash, Spy, chan, note,  # noqa: E402
                          two_channels)
from finalize_test import alive, child_stop, gone, poll_cancel, server_answering  # noqa: E402
from notice_channel_test import OTHER_ADDRESS, THRESHOLD, UNKNOWN, Base, Server, instant  # noqa: E402

LIMIT = 10 * 60
WINDOW = 10
LOST = ((401, "token_expired"), (403, "visibility_lost"))
# Far from the end of the token: no warning is due.
FAR = 3 * THRESHOLD


def kind(text):
    if "monitor stopped: reason=" in text:
        return "stop"
    return "warning" if "token_expiring" in text else "event"


class LosingServer(Server):
    """A poll that answers pages in turn, then loses the access with status:
    in the first poll after the last page is closed, or once the test sets
    stop. on_loss runs with that answer; a poll after it fails the test."""

    def __init__(self, clock, left=FAR, pages=(), status=None):
        Server.__init__(self, clock, left)
        self.pages = list(pages)
        self.paged = bool(pages)
        self.status = status
        self.lost_at = None
        self.on_loss = None
        self.ahead = 0

    def request(self, url, token):
        if self.status is not None and not self.pages and (not self.paged or "since_id=" in url):
            self.stop = self.status
        answer = Server.request(self, url, token)
        if answer["status"] in (401, 403):
            if self.lost_at is not None:
                raise Crash("a poll after the access was lost")
            self.lost_at = self.clock.now()
            if self.on_loss is not None:
                self.on_loss()
        elif answer["status"] == 200:
            body = json.loads(answer["body"])
            if self.pages:
                body["notifications"] = self.pages.pop(0)
            body["token"]["serverTime"] = instant(self.clock.now() + self.ahead)
            answer["body"] = json.dumps(body)
        return answer


class StopBase(Base):
    def losing(self, world, pages=(), status=401, name="tok-a", left=FAR, **kwargs):
        """A monitor whose working loop gets pages, then status."""
        return self.start(world, name=name, server=LosingServer(world.clock, left, pages, status), **kwargs)

    def run_loop(self, mon, executor=None, root=None):
        """The working loop until the stop by lost access."""
        r = mon.world.runner

        def pause(sec, sink):
            mon.world.clock.sleep(sec)
        with mock.patch.object(r, "sleep_or_hand_over", pause), mock.patch("sys.stderr", io.StringIO()), \
                self.assertRaises(r.Stop) as caught:
            r.work(executor or mon.server, "http://x", TOKEN, ISSUE, "", mon.token, sink=mon.sink, root=root,
                   watch=mon.watch)
        return caught.exception

    def watch_points(self, mon):
        """Note what is true at the points of the end of mon."""
        r = mon.world.runner
        mon.points = []

        def busy():
            try:
                r.take_runner_lock(mon.token, mon.world.env).release()
            except r.LockBusy:
                return True
            return False
        for name in ("files_removed", "token_dir_removed"):
            r.FINALIZE_POINTS[name] = lambda name=name: mon.points.append(
                (name, busy(), [line["event"] for line in mon.lines()][-1:], len(self.stops(mon))))

    def finish(self, mon, stop):
        """The end under the one-runner lock, held to its last step."""
        r = mon.world.runner
        mon.printed = []
        self.watch_points(mon)
        lock = r.take_runner_lock(mon.token, mon.world.env)
        try:
            return r.finish_client(stop, ISSUE, mon.token, sink=mon.sink, write=mon.printed.append, preflight=1)
        finally:
            lock.release()

    def run_out(self, mon):
        stop = self.run_loop(mon)
        self.finish(mon, stop)
        return stop

    def stops(self, mon):
        """(program, time) of the calls with the message about the stop."""
        return [(program, t) for program, t, text in mon.spy.calls if kind(text) == "stop"]

    def texts(self, mon):
        return [text for _, _, text in mon.spy.calls if kind(text) == "stop"]

    def lines_of(self, mon, event):
        return [line for line in mon.lines() if line["event"] == event]

    def assert_ended(self, mon, reason="token_expired"):
        """One stop with its files gone, within ten minutes of the answer."""
        self.assertEqual([line["reason"] for line in mon.printed], [reason])
        self.assertFalse(os.path.exists(os.path.dirname(mon.token)))
        self.assertEqual([(name, busy) for name, busy, _, _ in mon.points],
                         [("files_removed", True), ("token_dir_removed", True)])
        self.assertLessEqual(mon.world.clock.now() - mon.server.lost_at, LIMIT + 1e-6)

    def busy_addressee(self, world, moment=None, outcome="refused-before-send"):
        """Another monitor delivers to the addressee until moment, if ever."""
        attempt = self.ledger_of(world, "tok-other").begin([{"id": "90", "session": None}], "A").attempt

        def end():
            attempt.finish(outcome)
            attempt.release()
        if moment is not None:
            self.at(world, moment, end)
        else:
            self.addCleanup(attempt.release)
        return attempt

    def tails(self, world):
        directory = os.path.join(world.runner.ledger_dir(world.env), world.runner.TAILS_DIR_NAME)
        lines = []
        for name in sorted(os.listdir(directory)) if os.path.isdir(directory) else []:
            with open(os.path.join(directory, name)) as fh:
                lines.extend(json.loads(text) for text in json.load(fh)["lines"])
        return lines


class OrderTest(StopBase):
    def test_the_line_the_message_its_outcome_then_the_files(self):
        # Row 76.
        for status, reason in LOST:
            for case in ("at work", "while an event waits"):
                with self.subTest(status=status, case=case):
                    world = self.new_world()
                    skew = [0]
                    world.clock.monotonic = lambda: world.clock.t - skew[0]
                    # Far from the end by the clock of the server too.
                    ahead = 2 * 3600
                    if case == "at work":
                        mon = self.losing(world, [[note(1)]], status, left=FAR + ahead)
                        delivered = [(1, "queued")]
                    else:
                        world.prog("chan-a").respond([REFUSE, QUEUED])
                        mon = self.losing(world, [[note(1)]], None, left=FAR + ahead)
                        self.at(world, world.clock.now() + 2, lambda: setattr(mon.server, "stop", status))
                        delivered = [(1, "access-lost")]
                    mon.server.ahead = ahead
                    stop = self.run_loop(mon)
                    lost_at = mon.server.lost_at
                    # The clock of the machine is set forward meanwhile.
                    world.clock.t += 3600
                    skew[0] += 3600
                    at_call = []
                    mon.spy.before = lambda program: at_call.append([line["event"] for line in mon.lines()])
                    self.finish(mon, stop)
                    self.assertEqual([d[:2] for d in mon.deliveries()], delivered)
                    self.assertEqual([program for program, _ in self.stops(mon)], ["chan-a"])
                    self.assertEqual(at_call, [["delivery", "closed"]])
                    self.assertEqual(mon.points, [("files_removed", True, ["notice_outcome"], 1),
                                                  ("token_dir_removed", True, ["notice_outcome"], 1)])
                    self.assertEqual(self.outcomes(mon), [("queued", "A")])
                    self.assertEqual(self.lines_of(mon, "notice_outcome")[0]["notice"], reason)
                    (line,) = self.lines_of(mon, "closed")
                    (text,) = self.texts(mon)
                    at = instant(lost_at)[:19] + "Z"
                    self.assertEqual((line["reason"], line["status"], line["stoppedAt"]), (reason, status, at))
                    self.assertIn("journal file %s" % os.path.basename(mon.journal.path), line["action"])
                    self.assertIn(at, text)
                    self.assertIn("reason=" + reason, text)
                    self.assertFalse(os.path.exists(os.path.dirname(mon.token)))
                    # The runner lock is free after the end.
                    world.runner.take_runner_lock(mon.token, world.env).release()

    def test_nothing_is_asked_of_the_server_after_the_answer(self):
        # Row 77: a real server and the real executor of requests.
        for status, reason in LOST:
            with self.subTest(status=status):
                world = self.new_world()
                world.prog("chan-a").respond([REFUSE])
                server = server_answering(self, [status])
                cancel = poll_cancel(self, world, server)
                mon = world.monitor(cancel=cancel)
                mon.watch = None
                executor = world.runner.Executor()
                self.addCleanup(executor.stop)
                with mock.patch("sys.stderr", io.StringIO()), self.assertRaises(world.runner.Stop) as caught:
                    world.runner.work(executor, server.url(), TOKEN, ISSUE, "", mon.token, sink=mon.sink)
                self.busy_addressee(world, world.clock.now() + 60)
                self.finish(mon, caught.exception)
                self.assertEqual([program for program, _ in self.stops(mon)], ["chan-a"] * 4 + ["chan-b"])
                self.assertEqual(self.outcomes(mon), [("queued", "B")])
                self.assertEqual(len(server.requests), 1)

    def test_no_successful_poll_since_the_threshold_leaves_one_message(self):
        # Row 121.
        world = self.new_world()
        mon = self.losing(world, status=None, left=THRESHOLD + 60)
        end = mon.server.deadline
        real = mon.server.request

        def request(url, token):
            mon.server.failing = mon.server.left() <= THRESHOLD
            if world.clock.now() >= end:
                mon.server.stop = 401
            return real(url, token)
        mon.server.request = request
        stop = self.run_loop(mon)
        self.assertGreaterEqual(mon.server.lost_at, end)
        self.assertEqual((mon.spy.calls, self.records(mon)), ([], []))
        self.finish(mon, stop)
        self.assertEqual([kind(text) for _, _, text in mon.spy.calls], ["stop"])
        self.assertEqual(self.outcomes(mon), [("queued", "A")])
        self.assert_ended(mon)


    def test_a_root_closed_before_the_start_gets_no_warning(self):
        # Matrix row 39, by the channels: only the state knows of the close.
        for closed, reason, called in ((True, "root_closed", []), (False, "token_expired", ["warning"])):
            with self.subTest(closed=closed):
                world = self.new_world()
                r = world.runner
                mon = self.losing(world, [[]], left=THRESHOLD)
                if closed:
                    r.RootClosed(mon.token).received(CURSOR, [], True)
                    r.save_cursor(mon.token, CURSOR)
                    mon = self.restart(mon)
                root = r.RootClosed(mon.token)
                self.assertEqual(root.active, closed)
                self.assertEqual(self.run_loop(mon, root=root).reason, reason)
                self.assertEqual([kind(text) for _, _, text in mon.spy.calls], called)
                self.assertEqual(len(self.records(mon)), len(called))


class WaitingTest(StopBase):
    def test_a_busy_addressee_is_waited_for_within_the_time(self):
        # Row 78.
        for case in ("free after a minute", "never free"):
            with self.subTest(case=case):
                world = self.new_world()
                mon = self.losing(world)
                stop = self.run_loop(mon)
                lost_at = mon.server.lost_at
                # The time runs from the answer, not from the sending.
                world.clock.t += 30
                self.busy_addressee(world, lost_at + 90 if case == "free after a minute" else None)
                self.finish(mon, stop)
                if case == "free after a minute":
                    ((program, sent),) = self.stops(mon)
                    self.assertEqual(program, "chan-a")
                    self.assertGreaterEqual(sent, lost_at + 90)
                    self.assertLess(sent, lost_at + 90 + WINDOW + 2)
                    self.assertEqual(self.outcomes(mon), [("queued", "A")])
                else:
                    self.assertEqual(mon.spy.calls, [])
                    self.assertEqual(self.outcomes(mon), [("addressee-busy", "A")])
                    self.assertGreater(world.clock.now(), lost_at + LIMIT - 10)
                self.assert_ended(mon)

    def test_a_foreign_ledger_lock_bounds_nothing_but_the_wait(self):
        # Row 84.
        for place in ("before the text", "before Enter"):
            for case in ("free after a minute", "never free"):
                with self.subTest(place=place, case=case):
                    world = self.new_world()
                    r = world.runner
                    mon = self.losing(world, [[note(1)]], None)
                    insert, enter = self.two_steps(mon)
                    foreign = harness.ForeignLock(self, r.PosixPlatform, os.path.join(
                        r._ledger_root(world.env), r.LEDGER_LOCK_NAME))
                    mon.server.on_loss = foreign.take
                    late = []

                    def lose(*args):
                        if not late:
                            late.append(True)
                            world.clock.t += 1.5
                            mon.server.stop = 401
                    if place == "before the text":
                        mon.sink.wait_idle = lose
                    else:
                        mon.spy.after = lose
                    if case == "free after a minute":
                        self.at(world, world.clock.now() + 60, foreign.release)
                    stop = self.run_loop(mon)
                    self.finish(mon, stop)
                    # The event keeps what its channel gave it.
                    inserted = 0 if place == "before the text" else 1
                    self.assertEqual([d[:2] for d in mon.deliveries()], [(1, "unknown" if inserted else "access-lost")])
                    self.assertFalse(mon.sink.ledger_off)
                    self.assertEqual(mon.degraded("state_unavailable"), [])
                    if case == "free after a minute":
                        self.assertEqual((len(insert.calls()), len(enter.calls())), (inserted + 1, 1))
                        self.assertEqual(self.outcomes(mon), [("turn-started", "A")])
                    else:
                        self.assertEqual((len(insert.calls()), len(enter.calls())), (inserted, 0))
                        self.assertEqual(self.outcomes(mon), [("addressee-busy", "A")])
                        self.assertAlmostEqual(world.clock.now(), mon.server.lost_at + LIMIT, delta=1)
                    self.assert_ended(mon)
                    foreign.release()

    def warned_under_a_foreign_lock(self, handed, freed_after=None):
        """A warning cut by the loss of access while another process has
        ledger.lock: its hold of the addressee is not ended, unless the lock
        is free freed_after seconds later."""
        world = self.new_world()
        r = world.runner
        mon = self.losing(world, status=None, left=THRESHOLD)
        self.two_steps(mon)
        foreign = harness.ForeignLock(self, r.PosixPlatform, os.path.join(
            r._ledger_root(world.env), r.LEDGER_LOCK_NAME))
        mon.server.on_loss = foreign.take
        late = []

        def lose(*args):
            if not late:
                late.append(True)
                world.clock.t += 1.5
                mon.server.stop = 401
                if freed_after is not None:
                    self.at(world, world.clock.now() + freed_after, foreign.release)
        if handed:
            mon.spy.after = lose
        else:
            mon.sink.wait_idle = lose
        with self.assertRaises(r.Stop) as caught:
            self.turn(mon)
        self.assertEqual([kind(text) for _, _, text in mon.spy.calls], ["warning"] * handed)
        return world, mon, foreign, caught.exception

    def test_ones_own_unfinished_warning_is_not_waited_for(self):
        # Row 85.
        for handed, after in ((False, 0), (True, WINDOW)):
            with self.subTest(handed=handed):
                world, mon, foreign, stop = self.warned_under_a_foreign_lock(handed)
                freed = mon.server.lost_at + 30
                self.at(world, freed, foreign.release)
                self.finish(mon, stop)
                sent = self.stops(mon)[0][1]
                self.assertGreaterEqual(sent, freed + after)
                self.assertLess(sent, freed + after + 2)
                # The warning cut before Enter has an outcome of its own.
                self.assertEqual(self.outcomes(mon), [("unknown", "A")] * handed + [("turn-started", "A")])
                self.assert_ended(mon)

    def test_the_end_of_ones_own_warning_waits_for_the_ledger_as_the_stop_does(self):
        # FR-010: 10 s for the waits up to the stop line. An older monitor
        # knows a hold that was not ended by its time alone.
        world, mon, foreign, _ = self.warned_under_a_foreign_lock(True, 5)
        foreign.release()
        old = self.ledger_of(world, "tok-old", runner=harness.load_released_runner())
        decision = old.begin([{"id": "91", "session": None}], "A")
        self.assertIsNone(decision.attempt)
        self.assertEqual(decision.wait_until, mon.server.lost_at + WINDOW)

    def test_a_ledger_lock_held_at_any_end_of_an_attempt_is_waited_for_10_seconds(self):
        # FR-010: as much again as the waits up to the stop line, which took
        # all of theirs.
        gone_table = TABLE + [{"match": {"exitCode": 7}, "outcome": "addressee-gone"}]
        for case, outcome in (("another addressee", "addressee-changed"), ("the call is interrupted", "unknown"),
                              ("the addressee is gone", "addressee-gone"), ("the call is accepted", "queued")):
            with self.subTest(case=case):
                world = self.new_world(two_channels(a_kw={"table": gone_table}))
                r = world.runner
                world.prog("chan-a").respond([{"exit": 7} if case == "the addressee is gone" else QUEUED])
                mon = self.losing(world)
                stop = self.run_loop(mon)
                while stop.loss.wait_for_lock():
                    pass
                foreign = harness.ForeignLock(self, r.PosixPlatform, os.path.join(
                    r._ledger_root(world.env), r.LEDGER_LOCK_NAME))
                t0 = world.clock.now()
                checks = []

                def check_addressee(channel, timeout=None, guard=None):
                    checks.append(timeout)
                    if len(checks) == 2:
                        # The last check, right before the hand-over.
                        foreign.take()
                        raise r.AddresseeChanged()

                def after(program):
                    foreign.take()
                    if case == "the call is interrupted":
                        raise RuntimeError("the channel broke")
                if case == "another addressee":
                    mon.sink.check_addressee = check_addressee
                else:
                    mon.spy.after = after
                with mock.patch("sys.stderr", io.StringIO()):
                    self.finish(mon, stop)
                self.assertAlmostEqual(world.clock.now(), t0 + 10, delta=0.5)
                self.assertEqual(self.outcomes(mon), [(outcome, "A")])
                self.assertFalse(mon.sink.ledger_off)
                self.assert_ended(mon)
                foreign.release()

    def test_a_hold_and_a_window_of_another_are_waited_for(self):
        # Row 85.
        for case in ("a living hold", "a later window"):
            with self.subTest(case=case):
                world, mon, foreign, stop = self.warned_under_a_foreign_lock(False)
                freed = mon.server.lost_at + 30
                other = self.ledger_of(world, "tok-other")
                held = []

                def end():
                    self.assertEqual(self.stops(mon), [])
                    held[0].finish("refused-before-send")
                    held[0].release()

                def free():
                    foreign.release()
                    if case == "a later window":
                        self.deliver(other, "90")
                    else:
                        held.append(other.hold(400, "A").attempt)
                        self.at(world, freed + 60, end)
                self.at(world, freed, free)
                self.finish(mon, stop)
                sent = self.stops(mon)[0][1]
                until = freed + (WINDOW if case == "a later window" else 60)
                self.assertGreaterEqual(sent, until)
                self.assertLess(sent, until + 2)
                self.assert_ended(mon)

    def test_two_monitors_of_one_addressee_take_turns_and_a_third_does_not_wait(self):
        # Row 87.
        world = self.new_world()
        first = self.losing(world)
        second = self.losing(world, name="tok-b")
        third = self.losing(world, name="tok-c", identity=OTHER_ADDRESS)
        stops = [self.run_loop(mon) for mon in (first, second, third)]

        def waits():
            raise Crash("waits")

        def after(program):
            # The call of the first is under way.
            t0 = world.clock.now()
            self.finish(third, stops[2])
            self.assertEqual(self.stops(third), [("chan-a", t0)])
            world.clock.on_sleep = waits
            with self.assertRaises(Crash):
                self.finish(second, stops[1])
            world.clock.on_sleep = self.bounded
            self.assertEqual(second.spy.calls, [])
            self.watch_points(first)
        first.spy.after = after
        self.finish(first, stops[0])
        self.finish(second, stops[1])
        ((_, sent),), ((_, then),) = self.stops(first), self.stops(second)
        self.assertGreaterEqual(then, sent + WINDOW)
        for mon in (first, second, third):
            self.assertEqual(self.outcomes(mon), [("queued", "A")])
            self.assert_ended(mon)


class ChannelsTest(StopBase):
    def test_the_budget_of_each_channel_within_the_time(self):
        # Row 79.
        for case, second, calls in (("the second takes it", QUEUED, 1), ("all refuse", REFUSE, 4)):
            with self.subTest(case=case):
                world = self.new_world()
                world.prog("chan-a").respond([REFUSE])
                world.prog("chan-b").respond([second])
                mon = self.losing(world)
                self.run_out(mon)
                t0 = mon.server.lost_at
                times = (0, 5, 35, 155)
                self.assertEqual(self.stops(mon), [("chan-a", t0 + s) for s in times]
                                 + [("chan-b", t0 + 155 + s) for s in times[:calls]])
                self.assertEqual(self.outcomes(mon), [("queued" if calls == 1 else "refused-before-send", "B")])
                self.assert_ended(mon)

    def test_a_call_under_way_at_the_end_is_interrupted(self):
        # Row 79.
        channel = chan("A", "chan-a")
        channel["executor"]["timeoutSec"] = 60
        world = self.new_world([channel, chan("B", "chan-b")])
        world.prog("chan-a").respond([{"hang": True}])
        mon = self.losing(world)
        stop = self.run_loop(mon)
        self.busy_addressee(world, mon.server.lost_at + LIMIT - 6)
        started = time.monotonic()
        self.finish(mon, stop)
        self.assertLess(time.monotonic() - started, 30)
        self.assertEqual(len(mon.spy.calls), 1)
        (call,) = world.prog("chan-a").calls()
        self.assertEqual(kind(call["stdin"]), "stop")
        self.assertEqual(self.outcomes(mon), [("unknown", "A")])
        self.assert_ended(mon)

    def test_a_call_leaves_the_time_its_end_and_its_clean_up_take(self):
        # FR-010, 30 s before the end: 2 s end a program, 3 s one that is
        # left to run; the clean-up has its own time, 10 s when it names
        # none, and 2 s to end.
        for detach, unstage, kept in ((False, None, 2), (True, None, 3), (False, {"timeoutSec": 7}, 2 + 7 + 2),
                                      (False, {}, 2 + 10 + 2), (True, {"timeoutSec": 7}, 3 + 7 + 2)):
            with self.subTest(detach=detach, unstage=unstage):
                channel = chan("A", "chan-a")
                channel["executor"].update(timeoutSec=60, detach=detach)
                if unstage is not None:
                    channel["unstage"] = dict(unstage, type="argv", argv=["unstage"])
                world = self.new_world([channel])
                r = world.runner
                mon = self.losing(world, fallbacks=())
                stop = self.run_loop(mon)
                world.clock.t += LIMIT - 30
                timeouts = []

                def call(spec, text, timeout):
                    timeouts.append(timeout)
                    return r.CallResult(0, b'{"state": "queued"}', b"", False)
                mon.spy.call = call
                self.finish(mon, stop)
                self.assertEqual(timeouts, [30 - kept])
                self.assertEqual(self.outcomes(mon), [("queued", "A")])

    def test_a_clock_set_back_inside_a_call_does_not_prolong_the_stop(self):
        # FR-010: ten minutes of real time, whatever the clock of the machine
        # shows. The text is written 30 s before their end.
        for passed, entered in ((10, 1), (40, 0)):
            with self.subTest(passed=passed):
                world = self.new_world()
                skew = [0]
                world.clock.monotonic = lambda: world.clock.t - skew[0]
                mon = self.losing(world, fallbacks=())
                insert, enter = self.two_steps(mon)
                mon.sink.drivers["A"].commit["executor"]["timeoutSec"] = 60
                stop = self.run_loop(mon)
                world.clock.t += LIMIT - 30
                timeouts = {}
                call = mon.spy.call

                def timed(spec, text, timeout):
                    timeouts[spec["argv"][0]] = timeout
                    return call(spec, text, timeout)

                def after(program):
                    if program == "insert":
                        world.clock.t += passed - 3600
                        skew[0] -= 3600
                mon.spy.call, mon.spy.after = timed, after
                self.finish(mon, stop)
                self.assertEqual((len(insert.calls()), len(enter.calls())), (1, entered))
                self.assertEqual(self.outcomes(mon), [("turn-started" if entered else "unknown", "A")])
                if entered:
                    self.assertLessEqual(timeouts["enter"], 30 - passed)
                self.assert_ended(mon)

    def test_a_stop_picks_no_channel_of_its_own(self):
        # Row 79.
        for case, blind, fallbacks in (("a forced channel", False, ()), ("a blind one after it", True, ("B",))):
            with self.subTest(case=case):
                world = self.new_world(two_channels(b_kw={"blind": blind}))
                world.prog("chan-a").respond([REFUSE])
                mon = self.losing(world, fallbacks=fallbacks)
                self.run_out(mon)
                self.assertEqual([program for program, _ in self.stops(mon)], ["chan-a"] * 4)
                self.assertEqual(world.prog("chan-b").calls(), [])
                self.assertEqual(self.outcomes(mon), [("refused-before-send", "A")])
                self.assert_ended(mon)

    def test_a_channel_without_time_to_clean_up_leaves_the_rest_to_the_next(self):
        # FR-001, FR-010: the first channel needs 20 s and more to take its
        # staged text back, the second only its call.
        for case in ("too late from the start", "busy until too late", "refused until too late"):
            with self.subTest(case=case):
                first = chan("A", "chan-a")
                first["stage"] = {"type": "argv", "argv": ["stage"], "feed": "stdin", "timeoutSec": 1}
                first["unstage"] = {"type": "argv", "argv": ["unstage"], "timeoutSec": 20}
                world = self.new_world([first, chan("B", "chan-b")])
                fake_channel.FakeProgram(world.bin, "stage")
                fake_channel.FakeProgram(world.bin, "unstage")
                world.prog("chan-a").respond([REFUSE])
                mon = self.losing(world)
                stop = self.run_loop(mon)
                lost_at = mon.server.lost_at
                if case == "busy until too late":
                    self.busy_addressee(world, lost_at + LIMIT - 15)
                else:
                    world.clock.t += LIMIT - (15 if case == "too late from the start" else 60)
                self.finish(mon, stop)
                called = [program for program, _ in self.stops(mon)]
                self.assertEqual(called[-1], "chan-b")
                self.assertEqual("chan-a" in called, case == "refused until too late")
                self.assertEqual(self.outcomes(mon), [("queued", "B")])
                self.assert_ended(mon)

    def test_the_clean_up_of_a_staged_message_keeps_to_the_time_left(self):
        # Row 115: 120 s are left as the stage begins; an unstage has 20 s of
        # its own.
        for spent, timeouts, outcome in ((0, [20], "unknown"), (110, [10], "refused-before-send"),
                                         (120, [], "refused-before-send")):
            with self.subTest(spent=spent):
                world, stage, _ = self.staging_world()
                world.prog("chan-a").respond([UNKNOWN])
                mon = self.losing(world, fallbacks=())
                self.stages(mon)
                stop = self.run_loop(mon)
                world.clock.t += LIMIT - 120
                given = []
                call = mon.spy.call

                def timed(spec, text, timeout):
                    if spec["argv"][0] == "unstage":
                        given.append(timeout)
                    return call(spec, text, timeout)

                def after(program):
                    if program == "stage":
                        world.clock.t += spent
                mon.spy.call, mon.spy.after = timed, after
                self.finish(mon, stop)
                self.assertEqual(len(stage.calls()), 1)
                self.assertEqual(given, timeouts)
                self.assertEqual(self.outcomes(mon), [(outcome, "A")])
                self.assert_ended(mon)

    def test_an_unknown_outcome_is_the_last(self):
        # Row 80.
        world = self.new_world()
        world.prog("chan-a").respond([UNKNOWN, QUEUED])
        mon = self.losing(world)
        self.run_out(mon)
        self.assertEqual(self.stops(mon), [("chan-a", mon.server.lost_at)])
        self.assertEqual(world.prog("chan-b").calls(), [])
        self.assertEqual(self.outcomes(mon), [("unknown", "A")])
        self.assert_ended(mon)

    def test_a_channel_no_form_fits_is_passed_over(self):
        # Row 112.
        for case, limit_b, outcome in (("the second fits", None, ("queued", "B")),
                                       ("none fits", 50, ("does-not-fit", "B"))):
            with self.subTest(case=case):
                world = self.new_world([chan("A", "chan-a", limit=50), chan("B", "chan-b", limit=limit_b)])
                mon = self.losing(world)
                self.run_out(mon)
                self.assertEqual([program for program, _ in self.stops(mon)], ["chan-b"] if limit_b is None else [])
                self.assertEqual(self.outcomes(mon), [outcome])
                (line,) = self.lines_of(mon, "closed")
                self.assertIn("action", line)
                self.assertEqual(world.clock.now(), mon.server.lost_at)
                self.assert_ended(mon)

    def test_a_staged_text_begins_only_with_time_to_remove_it(self):
        # Row 115: a stage of 20 s and a call of 2 s, an unstage of 20 s.
        for left, sent in ((40, 0), (120, 1)):
            with self.subTest(left=left):
                world, stage, _ = self.staging_world()
                mon = self.losing(world, fallbacks=())
                self.stages(mon)
                stop = self.run_loop(mon)
                self.busy_addressee(world, mon.server.lost_at + LIMIT - left)
                self.finish(mon, stop)
                self.assertEqual((len(stage.calls()), len(world.prog("chan-a").calls())), (sent, sent))
                self.assertEqual(self.outcomes(mon), [("input-written" if sent else "refused-before-send", "A")])
                self.assert_ended(mon)


class SignalTest(StopBase):
    def test_a_signal_ends_the_waits_and_changes_no_reason(self):
        # Row 81.
        for case, outcome, calls in (("while it waits", "refused-before-send", 0),
                                     ("during a call that is accepted", "queued", 1),
                                     ("during a call that is refused", "refused-before-send", 1)):
            with self.subTest(case=case):
                world = self.new_world()
                mon = self.losing(world)
                stop = self.run_loop(mon)
                signalled = []

                def send(*args):
                    signalled.append(world.clock.now())
                    world.runner._on_signal(signal.SIGTERM, None)
                if case == "while it waits":
                    self.busy_addressee(world)
                    self.at(world, mon.server.lost_at + 20, send)
                else:
                    mon.spy.before = send
                    world.prog("chan-a").respond([QUEUED if outcome == "queued" else REFUSE])
                self.finish(mon, stop)
                self.assertEqual(len(signalled), 1)
                self.assertEqual(len(mon.spy.calls), calls)
                self.assertEqual(len(world.prog("chan-a").calls()), calls)
                self.assertEqual(world.prog("chan-b").calls(), [])
                self.assertEqual(self.outcomes(mon), [(outcome, "A")])
                self.assertEqual([line["reason"] for line in self.lines_of(mon, "closed")], ["token_expired"])
                self.assertEqual(self.lines_of(mon, "paused"), [])
                self.assertLessEqual(world.clock.now(), signalled[0] + 2)
                self.assert_ended(mon)

    def test_a_signal_before_the_stop_is_raised_keeps_the_reason(self):
        for case in ("at work", "while an event waits for ledger.lock"):
            with self.subTest(case=case):
                world = self.new_world()
                r = world.runner
                mon = self.losing(world, status=401 if case == "at work" else None)
                if case == "at work":
                    loss_of = r.AccessLoss

                    def signalled(*args, **kwargs):
                        loss = loss_of(*args, **kwargs)
                        r._on_signal(signal.SIGTERM, None)
                        return loss
                    r.AccessLoss = signalled
                else:
                    world.prog("chan-a").respond([REFUSE])
                    mon.server.pages, mon.server.paged = [[note(1)]], True
                    foreign = harness.ForeignLock(self, r.PosixPlatform, os.path.join(
                        r._ledger_root(world.env), r.LEDGER_LOCK_NAME))

                    def lost():
                        foreign.take()
                        # During the wait for the lock: the outcome of the
                        # event is written before the stop.
                        self.at(world, world.clock.now() + 3, lambda: r._on_signal(signal.SIGTERM, None))
                    mon.server.on_loss = lost
                    self.at(world, world.clock.now() + 2, lambda: setattr(mon.server, "stop", 401))
                stop = self.run_loop(mon)
                self.assertEqual(stop.reason, "token_expired")
                self.finish(mon, stop)
                self.assertEqual(self.stops(mon), [])
                self.assertEqual([d[:2] for d in mon.deliveries()],
                                 [] if case == "at work" else [(1, "access-lost")])
                self.assertEqual(self.outcomes(mon), [("refused-before-send", "A")])
                self.assertEqual(self.lines_of(mon, "paused"), [])
                self.assertLess(world.clock.now(), mon.server.lost_at + 5)
                self.assert_ended(mon)


    def test_a_second_signal_does_not_break_the_clean_up_after_the_first(self):
        world, stage, unstage = self.staging_world()
        r = world.runner
        mon = self.start(world, FAR, fallbacks=())
        self.stages(mon)
        signalled = []

        def send(program):
            if program in ("chan-a", "unstage"):
                signalled.append(program)
                r._on_signal(signal.SIGTERM, None)
        mon.spy.before = send
        with self.assertRaises(r.StopSignal):
            self.turn(mon, [note(1)])
        self.assertEqual(signalled, ["chan-a", "unstage"])
        self.assertEqual((len(stage.calls()), len(world.prog("chan-a").calls()), len(unstage.calls())), (1, 0, 1))


class NotSentTest(StopBase):
    def test_another_or_no_addressee_and_delivery_off_end_it_at_once(self):
        # Row 82.
        gone_table = TABLE + [{"match": {"exitCode": 7}, "outcome": "addressee-gone"}]
        for case, calls, outcomes in (("addressee changed", 0, [("addressee-changed", "A")]),
                                      ("addressee gone", 1, [("addressee-gone", "A")]),
                                      ("delivery off", 0, []), ("no ledger", 0, [])):
            with self.subTest(case=case):
                world = self.new_world(two_channels(a_kw={"table": gone_table}))
                world.env["PANE"] = "addr-1"
                world.prog("chan-a").respond([{"exit": 7}])
                identity = dict(ADDRESS, addresses=[{"channel": "A", "value": "addr-1", "qualifiers": [],
                                                     "env": "PANE"}])
                mon = self.losing(world, identity=identity)
                stop = self.run_loop(mon)
                if case == "addressee changed":
                    world.env["PANE"] = "addr-2"
                elif case == "delivery off":
                    mon.sink.journal_only = True
                elif case == "no ledger":
                    mon.sink.ledger_off = True
                self.finish(mon, stop)
                self.assertEqual(len(world.prog("chan-a").calls()), calls)
                self.assertEqual(world.prog("chan-b").calls(), [])
                self.assertEqual(self.outcomes(mon), outcomes)
                (line,) = self.lines_of(mon, "closed")
                self.assertIn("action", line)
                self.assertEqual(world.clock.now(), mon.server.lost_at)
                self.assert_ended(mon)

    def test_an_unexpected_error_ends_the_sending_with_what_is_known(self):
        for case, outcome, answer in (
                ("before any call", ("refused-before-send", "A"), None),
                ("after the refusals of the first", ("refused-before-send", "A"), {"exitCode": 3}),
                ("during a call", ("unknown", "A"), {"interrupted": True})):
            with self.subTest(case=case):
                world = self.new_world()
                world.prog("chan-a").respond([REFUSE])
                mon = self.losing(world)
                stop = self.run_loop(mon)
                broken = "B" if case == "after the refusals of the first" else "A"

                def fail(*args):
                    if case == "during a call" or args[0]["id"] == broken:
                        raise RuntimeError("the channel broke")
                if case == "during a call":
                    mon.spy.after = fail
                else:
                    mon.sink.wait_idle = fail
                with mock.patch("sys.stderr", io.StringIO()):
                    self.finish(mon, stop)
                self.assertEqual(self.outcomes(mon), [outcome])
                (said,) = self.said(mon)
                if answer is None:
                    self.assertTrue(said["channelAnswer"])
                    self.assertNotIn("exitCode", said["channelAnswer"])
                else:
                    self.assertEqual(said["channelAnswer"], answer)
                self.assertEqual(world.prog("chan-b").calls(), [])
                self.assert_ended(mon)

    def test_the_outcome_tells_the_refusal_of_the_channel_or_what_ended_the_sending(self):
        for case, spent, fallbacks, channel, cause in (
                ("refused until the time ran out", LIMIT - 20, (), "A", None),
                ("the second refused until the time ran out", LIMIT - 160, ("B",), "B", None),
                ("no time for a call", LIMIT - 1, (), "A", "time"),
                ("a signal while the addressee is busy", 0, (), "A", "signal"),
                ("a signal after the refusals of the first", 0, ("B",), "B", "signal")):
            with self.subTest(case=case):
                world = self.new_world()
                for program in ("chan-a", "chan-b"):
                    world.prog(program).respond([REFUSE])
                mon = self.losing(world, fallbacks=fallbacks)
                stop = self.run_loop(mon)
                world.clock.t += spent

                def send(*args):
                    world.runner._on_signal(signal.SIGTERM, None)
                if case == "a signal while the addressee is busy":
                    self.busy_addressee(world)
                    self.at(world, world.clock.now() + 20, send)
                elif case == "a signal after the refusals of the first":
                    mon.sink.wait_idle = lambda record, timeout: record["id"] == "B" and send()
                self.finish(mon, stop)
                (said,) = self.said(mon)
                self.assertEqual((said["status"], said["channel"]), ("refused-before-send", channel))
                if cause is None:
                    self.assertEqual(said["channelAnswer"], {"exitCode": 3})
                else:
                    reason = json.dumps(said["channelAnswer"])
                    self.assertEqual([word for word in ("time", "signal") if word in reason], [cause])
                self.assert_ended(mon)


class JournalDownTest(StopBase):
    def test_the_message_goes_without_the_journal_and_nothing_is_lost_in_silence(self):
        # Row 83.
        for refused in ("every line", "the outcome"):
            for tail in (True, False):
                for answer in (QUEUED, REFUSE):
                    with self.subTest(refused=refused, tail=tail, answer=answer):
                        self.check(refused, tail, answer)

    def test_a_line_that_left_the_journal_is_written_again_for_its_reference(self):
        for kept_by in ("journal", "tail", "stderr"):
            takes = kept_by == "journal"
            with self.subTest(kept_by=kept_by):
                world = self.new_world()
                r = world.runner
                mon = self.losing(world)
                stop = self.run_loop(mon)
                # Only the reference to the journal fits in the first channel.
                reference = r.lost_access_message(stop, ISSUE, mon.token, env=world.env).text(r.FORM_REFERENCE)
                mon.sink.registry.channel("A")["limits"] = {"line": {"max": len(reference), "unit": "chars"}}
                now = world.clock.now()
                attempt = self.busy_addressee(world)
                evicted = []

                def evict():
                    evicted.extend(self.lines_of(mon, "closed"))
                    with open(mon.journal.path, "w"):
                        pass
                    if not takes:
                        patch = mock.patch.object(r.Journal, "_write", side_effect=r.JournalUnavailable(
                            "write_failed", mon.journal.path))
                        patch.start()
                        self.addCleanup(patch.stop)
                    if kept_by == "stderr":
                        patch = mock.patch.object(r, "defer_lines", side_effect=r.LedgerUnavailable("write_failed"))
                        patch.start()
                        self.addCleanup(patch.stop)
                    attempt.finish("refused-before-send")
                    attempt.release()
                self.at(world, now + 20, evict)
                err = io.StringIO()
                with mock.patch("sys.stderr", err):
                    self.finish(mon, stop)
                (before,) = evicted
                (text,) = self.texts(mon)
                on_stderr = [json.loads(line) for line in err.getvalue().splitlines() if line.startswith("{")]
                kept = {"journal": mon.lines(), "tail": self.tails(world), "stderr": on_stderr}
                self.assertEqual([name for name in sorted(kept) if kept[name]], [kept_by])
                kept = sorted(kept[kept_by], key=lambda line: line["event"])
                self.assertEqual([line["event"] for line in kept], ["closed", "notice_outcome"])
                self.assertEqual((kept[0]["lineId"], kept[0]["action"]), (before["lineId"], before["action"]))
                self.assertEqual((kept[1]["status"], kept[1]["channel"]), ("queued", "A" if takes else "B"))
                # A reference only to a record the journal has.
                self.assertEqual("skein_get_monitor_script(" in text, not takes)
                self.assert_ended(mon)

    def test_a_foreign_ledger_lock_keeps_the_lines_from_the_tail_no_longer_than_the_waits(self):
        # FR-010: 10 s for all the waits up to the stop line, as much again
        # for the outcome of the message.
        for case, kept in (("no message", (["closed"], [])),
                           ("the outcome in time", (["closed"], ["closed", "notice_outcome"])),
                           ("the outcome too late", (["closed", "notice_outcome"], []))):
            with self.subTest(case=case):
                world = self.new_world()
                r = world.runner
                mon = self.losing(world)
                stop = self.run_loop(mon)
                foreign = harness.ForeignLock(self, r.PosixPlatform, os.path.join(
                    r._ledger_root(world.env), r.LEDGER_LOCK_NAME))
                taken = []

                def refuse(journal, record):
                    if record["event"] not in [event for event, _ in taken]:
                        foreign.take()
                        now = world.clock.now()
                        taken.append((record["event"], now))
                        if record["event"] == "notice_outcome" and case == "the outcome in time":
                            self.at(world, now + 5, foreign.release)
                        elif record["event"] == "closed" and case != "no message":
                            self.at(world, now + 30, foreign.release)
                    raise r.JournalUnavailable("write_failed", journal.path)
                mon.sink.journal_only = case == "no message"
                err = io.StringIO()
                with mock.patch.object(r.Journal, "_write", refuse), mock.patch("sys.stderr", err):
                    self.finish(mon, stop)
                self.assertEqual(len(self.stops(mon)), 0 if case == "no message" else 1)
                on_stderr = [json.loads(line) for line in err.getvalue().splitlines() if line.startswith("{")]
                self.assertEqual(tuple(sorted(line["event"] for line in lines)
                                       for lines in (on_stderr, self.tails(world))), kept)
                self.assertLessEqual(world.clock.now() - taken[-1][1], 10 + 0.5)
                self.assert_ended(mon)

    def check(self, refused, tail, answer):
        world = self.new_world()
        r = world.runner
        for program in ("chan-a", "chan-b"):
            world.prog(program).respond([answer])
        mon = self.losing(world)
        stop = self.run_loop(mon)
        write = r.Journal._write

        def refuse(journal, record):
            if refused == "every line" or record["event"] == "notice_outcome":
                raise r.JournalUnavailable("write_failed", journal.path)
            write(journal, record)

        def no_tail(*args, **kwargs):
            raise r.LedgerUnavailable("write_failed")
        err = io.StringIO()
        with mock.patch.object(r.Journal, "_write", refuse), mock.patch("sys.stderr", err), \
                mock.patch.object(r, "defer_lines", r.defer_lines if tail else no_tail):
            self.finish(mon, stop)
        status, channel, calls = ("queued", "A", 1) if answer is QUEUED else ("refused-before-send", "B", 8)
        self.assertEqual(len(self.stops(mon)), calls)
        # The whole text, not a reference to a record the journal has not.
        for text in self.texts(mon):
            self.assertIn("The monitor for issue %s has ended" % ISSUE, text)
        on_stderr = [json.loads(text) for text in err.getvalue().splitlines() if text.startswith("{")]
        kept, empty = (self.tails(world), on_stderr) if tail else (on_stderr, self.tails(world))
        self.assertEqual(empty, [])
        kept.sort(key=lambda line: line["event"])
        said = kept[-1]
        self.assertEqual((said["event"], said["notice"], said["status"], said["channel"]),
                         ("notice_outcome", "token_expired", status, channel))
        stopped = kept[:-1] if refused == "every line" else self.lines_of(mon, "closed")
        self.assertEqual(len(kept), 2 if refused == "every line" else 1)
        self.assertEqual([(line["event"], line["reason"], line["status"]) for line in stopped],
                         [("closed", "token_expired", 401)])
        self.assertIn("action", stopped[0])
        self.assert_ended(mon)


class PairTest(StopBase):
    def test_the_stop_follows_a_warning_whatever_became_of_it(self):
        # Row 86.
        for case in ("it waited", "no Enter came", "another channel took it"):
            with self.subTest(case=case):
                world = self.new_world()
                mon = self.losing(world, status=None, left=THRESHOLD)
                lose = lambda *args: setattr(mon.server, "stop", 401)  # noqa: E731
                if case == "it waited":
                    now = world.clock.now()
                    attempt = self.busy_addressee(world)

                    def end():
                        attempt.finish("refused-before-send")
                        attempt.release()
                    self.at(world, now + 20, lambda: (lose(), self.at(world, now + 60, end)))
                elif case == "no Enter came":
                    self.two_steps(mon)
                    late = []

                    def after(program):
                        if not late:
                            late.append(True)
                            world.clock.t += 1.5
                            lose()
                    mon.spy.after = after
                else:
                    world.prog("chan-a").respond([REFUSE] * 4 + [QUEUED])
                    self.at(world, world.clock.now() + 156, lose)
                self.run_out(mon)
                texts = [text for _, _, text in mon.spy.calls if text and kind(text) != "event"]
                kinds = [kind(text) for text in texts]
                self.assertEqual(kinds.count("stop"), 1)
                self.assertEqual(kinds[-1], "stop")
                self.assertEqual("warning" in kinds, case != "it waited")
                mark = os.path.basename(mon.journal.path)
                for text in texts:
                    self.assertIn(mark, text)
                self.assertIn("Any token_expiring of this monitor is void, read before or after this.", texts[-1])
                self.assert_ended(mon)
                second = self.losing(world, name="tok-b")
                self.run_out(second)
                (other,) = self.texts(second)
                self.assertNotIn(mark, other)
                self.assertIn(os.path.basename(second.journal.path), other)


class TextTest(StopBase):
    def test_the_boundary_and_what_was_not_delivered_before_it(self):
        # Row 88.
        for case in ("an event all channels refused", "no poll at all"):
            with self.subTest(case=case):
                world = self.new_world()
                # The token where a mint parameter is read from.
                world.env["SKEIN_EVENT_TYPES"] = TOKEN
                event = dict(note(987654), actor={"username": "mark-author"}, actorSessionId="mark-session",
                             commentId="mark-comment", bodyPreview="mark-body",
                             entity={"type": "issue", "id": "mark-9", "title": "mark-title"})
                pages = [[event]] if case != "no poll at all" else []
                if pages:
                    world.prog("chan-a").respond([REFUSE] * 4 + [QUEUED])
                    world.prog("chan-b").respond([REFUSE])
                mon = self.losing(world, pages)
                self.run_out(mon)
                self.assertEqual([d[1] for d in mon.deliveries()], ["refused-before-send"] * len(pages))
                (text,) = self.texts(mon)
                if pages:
                    self.assertIn("missedSince", text)
                    self.assertIn(CURSOR["ts"], text)
                    self.assertIn("Earlier events that were not delivered are in the journal file %s"
                                  % os.path.basename(mon.journal.path), text)
                else:
                    self.assertNotIn("missedSince", text)
                    self.assertIn("check the whole issue %s" % ISSUE, text)
                self.assertNotIn("mark-", text)
                self.assertNotIn("987654", text)
                self.assertNotIn(TOKEN, text)

    def test_the_mint_call_repeats_the_parameters_of_the_monitor(self):
        world = self.new_world()
        world.env.update(SKEIN_SUBTREE="1", SKEIN_EVENT_TYPES="comment_added,issue_closed", SKEIN_CLIENT="codex")
        mon = self.losing(world)
        self.run_out(mon)
        (text,) = self.texts(mon)
        call = text.partition("skein_get_monitor_script(")[2].partition(")")[0]
        for param in ('id="%s"' % ISSUE, "subtree=true", 'eventTypes=["comment_added", "issue_closed"]',
                      'client="codex"'):
            self.assertIn(param, call)

    def test_a_batch_program_gets_the_form_its_argument_takes(self):
        # Row 89.
        with open(harness.REGISTRY_JSON) as fh:
            (codex,) = [c for c in json.load(fh)["channels"] if c["id"] == "codex-queue"]
        for status, reason in LOST:
            for name in ("codex.cmd", "codex.exe"):
                with self.subTest(reason=reason, program=name):
                    world = self.new_world([codex])
                    world.env["CODEX_THREAD_ID"] = "thread-1"
                    r = world.runner
                    program = fake_channel.FakeProgram(world.bin, name)
                    mon = self.losing(world, status=status, channel="codex-queue", fallbacks=())
                    programs = {"codex": program.path}
                    mon.sink.doc["programs"] = programs
                    mon.sink.executor = Spy(r.ArgvExecutor(mon.token, world.env, [TOKEN], programs), world.clock)
                    with mock.patch.object(r, "is_batch_program", lambda path: path.endswith(".cmd")):
                        self.run_out(mon)
                    (call,) = program.calls()
                    text = call["argv"][-1]
                    self.assertEqual(kind(text), "stop")
                    self.assertIn("reason=" + reason, text)
                    self.assertIn(ISSUE, text)
                    self.assertEqual("skein_get_monitor_script(" in text, name == "codex.exe")
                    self.assertEqual(self.outcomes(mon), [("queued", "codex-queue")])


class ReceiptTest(StopBase):
    def test_a_stop_that_keeps_access_waits_for_no_window(self):
        # Row 91.
        for reason in ("root_closed", "stopped", "internal_error"):
            with self.subTest(reason=reason):
                world = self.new_world()
                r = world.runner
                mon = self.start(world, FAR)
                attempt = self.busy_addressee(world)
                t0 = world.clock.now()
                self.finish(mon, r.Stop(reason, delete_token=reason == "root_closed"))
                self.assertEqual(mon.spy.times("chan-a"), [t0])
                self.assertIn("reason=" + reason, mon.spy.calls[0][2])
                self.assertEqual(world.prog("chan-b").calls(), [])
                self.assertEqual(self.outcomes(mon), [])
                self.assertEqual(world.clock.now(), t0)
                # The window is as the attempt of the other leaves it.
                attempt.finish("refused-before-send")
                attempt.release()
                after = self.ledger_of(world, "tok-c").begin([{"id": "91", "session": None}], "A")
                self.assertIsNotNone(after.attempt)
                after.attempt.release()


class LeftToRunTest(unittest.TestCase):
    """Rows 90 and 116: a channel whose program holds its caller for a turn,
    in the detached child of the monitor."""

    def loss(self, r, left):
        """An access lost so long ago that left seconds of the stop stay."""
        class Clock(object):
            passed = 0

            def now(self):
                return time.time()

            def monotonic(self):
                return time.monotonic() + self.passed

            def sleep(self, sec):
                time.sleep(sec)
        clock = Clock()
        self.lost = r.AccessLoss("token_expired", 401, None, clock)
        clock.passed = LIMIT - left
        return r.access_stop("token_expired", self.lost)

    def run_child(self, left, grace, on_calls=None, **kwargs):
        """The end of a monitor with left seconds; at_files holds what was
        true when the token directory was gone. on_calls takes the detached
        calls before the child runs."""
        self.at_files = []

        def prepare(r, mon, calls):
            self.addCleanup(calls.end_all)
            if on_calls is not None:
                on_calls(calls)
            log = os.path.join(mon.world.bin, "chan-a.calls.jsonl")
            r.FINALIZE_POINTS["token_dir_removed"] = lambda: self.at_files.append(
                ([(call["pid"], alive(call["pid"])) for call in fake_channel.read_calls(log)],
                 [line["event"] for line in mon.lines()][-1]))
        world, mon, calls = child_stop(self, lambda r: self.loss(r, left), grace=grace, prepare=prepare, **kwargs)
        self.assertFalse(os.path.exists(os.path.dirname(mon.token)))
        # The one-runner lock is free.
        world.runner.take_runner_lock(mon.token, world.env).release()
        return world, mon, calls

    def assert_nothing_runs(self, programs):
        for program in programs:
            self.assertFalse(alive(program["pid"]))
            self.assertTrue(gone(program["child"]))

    @unittest.skipUnless(sys.platform.startswith("linux"), "the POSIX detached child, /proc")
    def test_the_message_runs_on_to_its_own_limit(self):
        # Row 90: a window of 1 s and 2 s past it.
        started = time.monotonic()
        world, mon, calls = self.run_child(LIMIT, 2)
        (program,) = world.prog("chan-a").calls()
        self.assertEqual(kind(program["stdin"]), "stop")
        self.assertEqual(self.at_files, [([(program["pid"], True)], "notice_outcome")])
        self.assertGreaterEqual(time.monotonic() - started, 3)
        self.assertGreater(self.lost.left(), LIMIT / 2)
        self.assertEqual([line["status"] for line in mon.lines() if line["event"] == "notice_outcome"], ["unknown"])
        self.assertEqual(calls.running(), [])
        self.assert_nothing_runs([program])

    @unittest.skipUnless(sys.platform.startswith("linux"), "the POSIX detached child, /proc")
    def test_near_the_end_every_program_is_gone_before_it(self):
        # Row 90: the limit of the call alone is far past the end.
        for case, events in (("the message", []), ("an event before it", [note(1)])):
            with self.subTest(case=case):
                world, _, calls = self.run_child(8, 60, events=events)
                self.assertGreater(self.lost.left(), 0)
                programs = world.prog("chan-a").calls()
                self.assertEqual(kind(programs[0]["stdin"]), "event" if events else "stop")
                self.assertEqual(calls.running(), [])
                self.assert_nothing_runs(programs)

    @unittest.skipUnless(sys.platform.startswith("linux"), "the POSIX detached child, /proc")
    def test_a_tree_that_cannot_be_killed_holds_nothing(self):
        # Row 116.
        failure = "TerminateJobObject error 5"
        kills, closing = [], []

        def tree_kill(kill):
            kills.append(kill)
            return failure

        def on_calls(calls):
            close = calls.close

            def closed():
                # Under the lock of the calls no watcher kills meanwhile.
                with calls._lock:
                    before, started = len(kills), time.monotonic()
                    close()
                    closing.append((len(kills) - before, time.monotonic() - started))
            calls.close = closed
        # The tree is really ended after the test.
        self.addCleanup(lambda: kills[-1]())
        _, mon, _ = self.run_child(12, 1, on_calls=on_calls, tree_kill=tree_kill)
        self.assertGreater(self.lost.left(), 0)
        ((last, took),) = closing
        self.assertEqual(last, 1)
        self.assertLess(took, 1)
        self.assertEqual([line["treeKill"] for line in mon.lines() if line["event"] == "detached_tree_kill_failed"],
                         [failure])
        self.assertEqual(self.at_files[0][1], "notice_outcome")


if __name__ == "__main__":
    unittest.main()

#!/usr/bin/env python3
"""Tests of the warning about the end of the token by the channels of a
detached monitor (runner/deliver.py with the hold of the addressee's window
in runner/ledger.py): sk-1265, matrix rows 55 to 75, 111, 113 and 114.

A monitor is the DeliverySink of deliver_test.py over the real ledger,
journal and fake channel programs, with the real poll of the access boundary
(PollCancel) against a server whose answers tell the time left to the
deadline of the token by the virtual clock. A turn is one round of the
working loop: a poll, then its page. A restart is a new monitor over the same
token directory.

Expected values come from the table of outcomes of the feature, not from the
code: 50 minutes is the threshold, 5 minutes the interval between attempts,
0, 5, 35 and 155 s the calls of one channel, 10 s (60 s in a series) the
window of an addressee.

Run on its own: python3 internal/handler/assets/runner_tests/notice_channel_test.py
Standard library of Python 3.6 only.
"""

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
from deliver_test import (ADDRESS, CURSOR, ISSUE, QUEUED, REFUSE, SERVER, TABLE, TOKEN, Crash, Spy,  # noqa: E402
                          World, chan, note, two_channels)

THRESHOLD = 50 * 60
INTERVAL = 5 * 60
UNKNOWN = {"exit": 9}
OTHER_ADDRESS = dict(ADDRESS, addresses=[{"channel": "A", "value": "addr-2", "qualifiers": []}])
BOTH_ADDRESSES = dict(ADDRESS, addresses=ADDRESS["addresses"] + OTHER_ADDRESS["addresses"])


def instant(t):
    return time.strftime("%Y-%m-%dT%H:%M:%S", time.gmtime(int(t))) + ".%06dZ" % int(t % 1 * 1000000)


def kind(text):
    return "warning" if "token_expiring" in text else "event"


class Server(object):
    """The poll of one token with left seconds to its deadline. Its clock is
    its own: a step of the wall clock of the agent's machine does not move
    it."""

    def __init__(self, clock, left):
        self.clock = clock
        self.deadline = self.time() + left
        self.polls = []
        # The time of the first answer at or past the threshold.
        self.first_due = None
        self.closed = False
        self.stop = None
        self.failing = False

    def time(self):
        return getattr(self.clock, "monotonic", self.clock.now)()

    def left(self, t=None):
        return self.deadline - (self.time() if t is None else t)

    def request(self, url, token):
        self.polls.append(self.clock.now())
        if self.stop is not None:
            return {"status": self.stop, "body": harness.SKEIN_403_BODY, "retryAfter": None}
        if self.failing:
            return {"status": 500, "body": "{}", "retryAfter": None}
        if self.first_due is None and self.left() <= THRESHOLD:
            self.first_due = self.clock.now()
        answer = {"notifications": [], "cursor": CURSOR, "rootClosed": self.closed,
                  "token": {"serverTime": instant(self.time()), "absoluteDeadline": instant(self.deadline),
                            "expiresAt": instant(self.deadline)}}
        return {"status": 200, "body": json.dumps(answer), "retryAfter": None}


@unittest.skipUnless(os.name == "posix", "the POSIX pipeline")
class Base(unittest.TestCase):
    def new_world(self, channels=None):
        world = World(self, channels or two_channels())
        world.runner.LOADER_MODE = "client"
        started = world.clock.now()

        def bounded():
            if world.clock.now() - started > 4 * 3600:
                raise Crash("the page waits without end")
        self.bounded = world.clock.on_sleep = bounded
        return world

    def start(self, world, left=THRESHOLD, name="tok-a", server=None, **kwargs):
        """A monitor process over the token directory name."""
        r = world.runner
        server = server or Server(world.clock, left)
        cancel = r.PollCancel(server, "http://x", TOKEN, "", world.clock, interval=1)
        mon = world.monitor(name, cancel=cancel, **kwargs)
        # A new process holds no part of the state in memory.
        r._STATE_PARTS.pop(r.state_file_path(mon.token), None)
        mon.server = server
        # The clocks as the working loop gives them to its watch.
        mon.watch = cancel.watch = mon.sink.watch = r.ExpiryWatch(
            mon.token, world.clock.now, getattr(world.clock, "monotonic", None))
        return mon

    def restart(self, mon, **kwargs):
        name = os.path.basename(os.path.dirname(mon.token))
        return self.start(mon.world, name=name, server=mon.server, **kwargs)

    def turn(self, mon, notes=(), cursor=CURSOR):
        mon.watch.note(json.loads(mon.server.request("", TOKEN)["body"]))
        mon.sink.note_poll_ok()
        mon.page(list(notes), cursor)

    def idle(self, mon, seconds):
        """Empty polls once a second."""
        end = mon.world.clock.now() + seconds
        while mon.world.clock.now() < end:
            mon.world.clock.t += 1
            self.turn(mon)

    def at(self, world, moment, action):
        """Run action once, in the first wait at or past moment."""
        todo = [action]

        def on_sleep():
            self.bounded()
            if todo and world.clock.now() >= moment:
                todo.pop()()
        world.clock.on_sleep = on_sleep

    def two_steps(self, mon):
        """Channel A as an insert and Enter."""
        insert, enter = fake_channel.two_step(mon.world.bin)
        step = {"executor": {"type": "argv", "argv": ["insert"], "feed": "stdin", "timeoutSec": 2},
                "outcomes": [{"match": {"exitCode": 0}, "outcome": "input-written"}]}
        commit = {"executor": {"type": "argv", "argv": ["enter"], "feed": "stdin", "timeoutSec": 2},
                  "outcomes": [{"match": {"exitCode": 0}, "outcome": "turn-started"}]}
        mon.sink.drivers["A"] = mon.world.runner.TwoStepDriver(mon.world.reg.channel("A"), mon.spy, step, commit)
        return insert, enter

    def staging_world(self):
        """A world whose channel A stages its text first, and the programs
        of the stage and of the unstage."""
        channel = chan("A", "chan-a")
        channel["stage"] = {"type": "argv", "argv": ["stage"], "feed": "stdin", "timeoutSec": 20}
        channel["unstage"] = {"type": "argv", "argv": ["unstage"], "feed": "stdin", "timeoutSec": 20}
        world = self.new_world([channel])
        return world, fake_channel.FakeProgram(world.bin, "stage"), fake_channel.FakeProgram(world.bin, "unstage")

    def stages(self, mon):
        """Channel A of a staging_world as a stage and an insert."""
        channel = mon.world.reg.channel("A")
        mon.sink.drivers["A"] = mon.world.runner.TwoStepDriver(
            channel, mon.spy, {"executor": channel["executor"], "outcomes": [
                {"match": {"exitCode": 0}, "outcome": "input-written"}]}, None,
            channel["stage"], channel["unstage"])

    def ledger_of(self, world, name, identity=ADDRESS, runner=None):
        r = runner or world.runner
        return r.Ledger(SERVER, name, r.identity_from_doc(identity), env=world.env, clock=world.clock.now)

    def deliver(self, ledger, eid, outcome="queued", session="s-1"):
        """One whole attempt of an event past the pipeline."""
        attempt = ledger.begin([{"id": eid, "session": session}], "A").attempt
        attempt.note_call()
        attempt.finish(outcome)
        attempt.release()

    def refused_before(self, mon, eid, times):
        """The event was refused by channel A so many times already: it goes
        in a batch of its own."""
        for _ in range(times):
            self.deliver(mon.sink.ledger, str(eid), "refused-before-send")

    def long_series(self, world):
        ledger = self.ledger_of(world, "tok-a")
        for i in range(30):
            self.deliver(ledger, "series-%d" % i)
            world.clock.t += 11
        world.clock.t += 60

    def kinds(self, mon):
        return [(program, kind(text)) for program, _, text in mon.spy.calls]

    def warnings(self, mon):
        return [(program, t) for program, t, text in mon.spy.calls if kind(text) == "warning"]

    def records(self, mon):
        return [line for line in mon.lines() if line["event"] == "token_expiring"]

    def outcomes(self, mon):
        return [(line["status"], line["channel"]) for line in mon.lines() if line["event"] == "notice_outcome"]

    def said(self, mon):
        """The lines of what became of the messages about the token."""
        return [line for line in mon.lines() if line["event"] == "notice_outcome"]

    def memory(self, mon):
        return mon.world.runner.ExpiryMemory(mon.token, mon.world.clock.now)

    def assert_nothing_remembered(self, mon):
        memory = self.memory(mon)
        self.assertEqual((memory.done, memory.unknown, memory.attempt_end), (False, None, None))


class AcceptedTest(Base):
    def test_the_first_answer_at_or_past_the_threshold_warns_before_the_event(self):
        # Row 55.
        for minutes in (50, 35):
            for answer, outcome in ((QUEUED, "queued"), ({"exit": 4}, "turn-started"),
                                    ({"exit": 0, "stdout": {"state": "written"}}, "input-written")):
                for notes in ([note(1)], []):
                    with self.subTest(minutes=minutes, outcome=outcome, events=len(notes)):
                        world = self.new_world()
                        world.prog("chan-a").respond([answer])
                        mon = self.start(world, minutes * 60)
                        recorded = []
                        mon.spy.before = lambda program: recorded.append(len(self.records(mon)))
                        t0 = world.clock.now()
                        self.turn(mon, notes)
                        self.assertEqual(self.warnings(mon), [("chan-a", t0)])
                        self.assertEqual(self.kinds(mon),
                                         [("chan-a", "warning")] + [("chan-a", "event")] * len(notes))
                        self.assertEqual(recorded[0], 1, "the call came before the full journal record")
                        (record,) = self.records(mon)
                        self.assertEqual(record["endsAt"], instant(mon.server.deadline)[:19] + "Z")
                        self.assertEqual(record["checkSince"], CURSOR["ts"])
                        self.assertIn("action", record)
                        self.assertEqual(self.outcomes(mon), [(outcome, "A")])
                        self.assertTrue(self.memory(mon).done)
                        self.assertEqual([d[:2] for d in mon.deliveries()], [(1, outcome)] * len(notes))

    def test_the_mint_call_repeats_the_parameters_of_the_monitor(self):
        world = self.new_world()
        world.env.update(SKEIN_SUBTREE="1", SKEIN_EVENT_TYPES="comment_added,issue_closed", SKEIN_CLIENT="codex")
        mon = self.start(world)
        self.turn(mon)
        ((_, _, text),) = mon.spy.calls
        (record,) = self.records(mon)
        for place, words in (("the text", text), ("the journal", record["action"])):
            call = words.partition("skein_get_monitor_script(")[2].partition(")")[0]
            for param in ('id="%s"' % ISSUE, "subtree=true", 'eventTypes=["comment_added", "issue_closed"]',
                          'client="codex"'):
                with self.subTest(place=place, param=param):
                    self.assertIn(param, call)

    def test_a_crash_before_the_mark_or_a_lost_state_costs_one_more_warning(self):
        # Row 113.
        for case in ("crash before the mark", "state lost", "state unreadable"):
            with self.subTest(case=case):
                world = self.new_world()
                r = world.runner
                mon = self.start(world)
                if case == "crash before the mark":
                    with mock.patch.object(r.ExpiryMemory, "mark_done", side_effect=Crash()), \
                            self.assertRaises(Crash):
                        self.turn(mon)
                else:
                    self.turn(mon)
                    path = r.state_file_path(mon.token)
                    os.remove(path)
                    if case == "state unreadable":
                        with open(path, "w") as fh:
                            fh.write("{broken")
                        os.chmod(path, 0o600)
                self.assertEqual(len(self.warnings(mon)), 1)
                second = self.restart(mon)
                self.turn(second)
                self.assertEqual(len(self.warnings(second)), 1)
                self.assertTrue(self.memory(second).done)
                third = self.restart(mon)
                self.idle(third, INTERVAL + 20)
                self.assertEqual(third.spy.calls, [])

    def test_the_warning_leaves_no_event_in_the_ledger_and_the_page_as_it_was(self):
        # Row 68.
        seen = []
        for left in (THRESHOLD, 2 * THRESHOLD):
            world = self.new_world()
            mon = self.start(world, left)
            self.refused_before(mon, 2, 1)
            world.clock.t += 5
            self.turn(mon, [note(1), note(2)])
            with open(mon.sink.ledger._path()) as fh:
                (entry,) = json.load(fh)["addressees"]
            seen.append((mon.deliveries(), world.runner.load_page_outcomes(mon.token, CURSOR),
                         sorted((eid, rec["addressee"]["outcome"]) for eid, rec in entry["events"].items())))
            self.assertEqual(len(self.warnings(mon)), 1 if left == THRESHOLD else 0)
        self.assertEqual(seen[0], seen[1])
        self.assertEqual(seen[0][2], [("1", "queued"), ("2", "queued")])

    def test_the_window_of_a_series_runs_from_the_warning(self):
        # Row 68, the rate.
        world = self.new_world()
        self.long_series(world)
        mon = self.start(world)
        self.turn(mon, [note(1)])
        (_, warned, _), (_, sent, _) = mon.spy.calls
        self.assertGreaterEqual(sent - warned, 60)
        self.assertLess(sent - warned, 62)


class WaitingTest(Base):
    def test_no_call_is_a_wait_until_its_cause_is_gone(self):
        # Row 56.
        for case, left, gone_after in (("busy addressee", 31 * 60, 300), ("rate window", 30 * 60 + 5, 10),
                                       ("stale poll", 31 * 60, 300)):
            with self.subTest(case=case):
                world = self.new_world()
                mon = self.start(world, left)
                t0 = world.clock.now()
                other = self.ledger_of(world, "tok-b")
                if case == "busy addressee":
                    attempt = other.begin([{"id": "90", "session": None}], "A").attempt

                    def end():
                        attempt.finish("refused-before-send")
                        attempt.release()
                    self.at(world, t0 + gone_after, end)
                    self.turn(mon)
                elif case == "rate window":
                    self.deliver(other, "90")
                    self.turn(mon)
                else:
                    self.at(world, t0 + gone_after, lambda: setattr(mon.server, "failing", False))
                    mon.watch.note(json.loads(mon.server.request("", TOKEN)["body"]))
                    mon.sink.note_poll_ok()
                    world.clock.t += 3
                    mon.server.failing = True
                    mon.page([])
                ((program, sent),) = self.warnings(mon)
                self.assertEqual(program, "chan-a")
                self.assertGreaterEqual(sent, t0 + gone_after)
                self.assertLess(mon.server.left(sent), 30 * 60)
                self.assertGreaterEqual(len(mon.server.polls), gone_after // 2, "the polls stopped during the wait")
                self.assertEqual(self.outcomes(mon), [("queued", "A")])
                self.assertTrue(self.memory(mon).done)

    def test_no_warning_goes_past_the_deadline_of_the_token(self):
        # FR-002, FR-011: up to the deadline, which runs on through failed
        # polls and by a clock that is not set back.
        for set_back in (False, True):
            with self.subTest(set_back=set_back):
                world = self.new_world()
                skew = [0]
                world.clock.monotonic = lambda: world.clock.t - skew[0]
                mon = self.start(world, 20)
                t0 = world.clock.now()
                attempt = self.ledger_of(world, "tok-b").begin([{"id": "90", "session": None}], "A").attempt

                def on_sleep():
                    self.bounded()
                    passed = world.clock.monotonic() - t0
                    if set_back and passed >= 10 and not skew[0]:
                        world.clock.t -= 3600
                        skew[0] = -3600
                    if passed >= 30 and not attempt.settled:
                        attempt.finish("refused-before-send")
                        attempt.release()
                world.clock.on_sleep = on_sleep
                # The event takes its turn when the warning is given up.
                turns = []
                begin = mon.sink.ledger.begin

                def turn_of_the_event(*args, **kwargs):
                    turns.append(world.clock.monotonic())
                    return begin(*args, **kwargs)
                # The server has not refused the token yet.
                with mock.patch.object(mon.sink.ledger, "begin", turn_of_the_event):
                    self.turn(mon, [note(1)])
                self.assertEqual(self.kinds(mon), [("chan-a", "event")])
                self.assertEqual([d[:2] for d in mon.deliveries()], [(1, "queued")])
                self.assertLessEqual(turns[0], t0 + 20)
                if not set_back:
                    # The window of another monitor, which the event then
                    # waits for, is in the ledger by the wall clock.
                    self.assertLess(world.clock.monotonic(), t0 + 60)
                self.assertFalse(self.memory(mon).done)

    def test_a_call_of_the_warning_is_over_by_the_deadline(self):
        channel = chan("A", "chan-a")
        channel["executor"]["timeoutSec"] = 60
        world = self.new_world([channel])
        mon = self.start(world, 15, fallbacks=())
        timeouts = []
        call = mon.spy.call

        def timed(spec, text, timeout):
            timeouts.append(timeout)
            return call(spec, text, timeout)
        mon.spy.call = timed
        self.turn(mon)
        self.assertEqual(self.kinds(mon), [("chan-a", "warning")])
        self.assertLess(timeouts[0], 15)

    def test_a_stop_signal_before_the_first_transfer_leaves_no_trace(self):
        # Row 114.
        world = self.new_world()
        r = world.runner
        mon = self.start(world)
        attempt = self.ledger_of(world, "tok-b").begin([{"id": "90", "session": None}], "A").attempt

        def signal():
            raise r.StopSignal()
        self.at(world, world.clock.now() + 20, signal)
        with self.assertRaises(r.StopSignal):
            self.turn(mon)
        self.assertEqual(mon.spy.calls, [])
        self.assert_nothing_remembered(mon)
        attempt.finish("refused-before-send")
        attempt.release()
        second = self.restart(mon)
        self.turn(second)
        self.idle(second, INTERVAL + 20)
        self.assertEqual(len(self.warnings(second)), 1)

    def test_lost_access_ends_the_warning_at_any_step(self):
        # Row 64.
        for status, reason in ((401, "token_expired"), (403, "visibility_lost")):
            for case in ("while it waits", "before the text", "before Enter"):
                with self.subTest(status=status, case=case):
                    world = self.new_world()
                    mon = self.start(world)
                    insert, enter = self.two_steps(mon)
                    lose = mock.Mock(side_effect=lambda: setattr(mon.server, "stop", status))
                    if case == "while it waits":
                        self.ledger_of(world, "tok-b").begin([{"id": "90", "session": None}], "A")
                        self.at(world, world.clock.now() + 30, lose)
                    elif case == "before the text":
                        def wait_idle(channel, timeout):
                            world.clock.t += 1.5
                            lose()
                        mon.sink.wait_idle = wait_idle
                    else:
                        def after(program):
                            world.clock.t += 1.5
                            lose()
                        mon.spy.after = after
                    with self.assertRaises(world.runner.Stop) as caught:
                        self.turn(mon, [note(1)])
                    self.assertEqual(caught.exception.reason, reason)
                    lose.assert_called_once_with()
                    self.assertEqual(len(insert.calls()), 1 if case == "before Enter" else 0)
                    self.assertEqual(enter.calls(), [])
                    self.assertEqual(world.prog("chan-b").calls(), [])
                    self.assertEqual([d[:2] for d in mon.deliveries()], [(1, "access-lost")])


    def test_a_close_of_the_root_ends_the_calls_and_the_waits(self):
        # FR-006: the token has 50 minutes left.
        for case, calls in (("between two calls", 1), ("while the addressee is busy", 0)):
            with self.subTest(case=case):
                world = self.new_world()
                world.prog("chan-a").respond([REFUSE, QUEUED])
                mon = self.start(world)
                t0 = world.clock.now()
                if not calls:
                    attempt = self.ledger_of(world, "tok-b").begin([{"id": "90", "session": None}], "A").attempt
                    self.addCleanup(attempt.release)
                self.at(world, t0 + 2, lambda: setattr(mon.server, "closed", True))
                self.turn(mon)
                self.assertGreaterEqual(world.clock.now(), t0 + 2)
                self.assertLess(world.clock.now(), t0 + 5)
                self.assertEqual(self.warnings(mon), [("chan-a", t0)] * calls)
                self.assertEqual(world.prog("chan-b").calls(), [])
                self.assertEqual(self.outcomes(mon), [("refused-before-send", "A")] * calls)

    def test_a_close_seen_before_enter_withholds_it(self):
        # FR-006: no warning about a monitor whose root is closed.
        for close, entered in ((True, 0), (False, 1)):
            with self.subTest(close=close):
                world = self.new_world()
                mon = self.start(world)
                insert, enter = self.two_steps(mon)

                def after(program):
                    if program == "insert":
                        # The check before Enter polls again.
                        world.clock.t += 1.5
                        mon.server.closed = close
                mon.spy.after = after
                self.turn(mon)
                self.assertEqual((len(insert.calls()), len(enter.calls())), (1, entered))
                (line,) = [line for line in mon.lines() if line["event"] == "notice_outcome"]
                if close:
                    self.assertEqual((line["status"], line["channelAnswer"]), ("unknown", {"commit": "withheld"}))
                else:
                    self.assertEqual(line["status"], "turn-started")
                self.assertEqual(world.prog("chan-b").calls(), [])
                self.idle(mon, INTERVAL + 20)
                self.assertEqual(len(insert.calls()), 1)


class RefusedTest(Base):
    def test_the_budget_of_each_channel_then_an_attempt_after_the_interval(self):
        # Row 57.
        world = self.new_world()
        for program in ("chan-a", "chan-b"):
            world.prog(program).respond([REFUSE] * 4 + [QUEUED])
        mon = self.start(world)
        t0 = world.clock.now()
        self.turn(mon, [note(1)])
        self.assertEqual(self.warnings(mon), [("chan-a", t0 + s) for s in (0, 5, 35, 155)]
                         + [("chan-b", t0 + 155 + s) for s in (0, 5, 35, 155)])
        self.assertFalse(self.memory(mon).done)
        self.assertEqual([d[:3] for d in mon.deliveries()], [(1, "queued", "A")])
        ended = t0 + 310
        self.idle(mon, INTERVAL + 20)
        self.assertEqual(self.warnings(mon)[8:], [("chan-a", ended + INTERVAL)])
        self.assertTrue(self.memory(mon).done)
        self.assertEqual(len(self.records(mon)), 1)

    def test_the_attempt_after_a_refused_one_goes_before_an_event_under_way(self):
        # Rows 57 and 65: the interval ends between two calls of the event.
        world = self.new_world()
        world.prog("chan-a").respond([REFUSE] * 6 + [QUEUED])
        world.prog("chan-b").respond([REFUSE])
        mon = self.start(world)
        self.turn(mon)
        ended = world.clock.now()
        self.assertEqual(len(self.warnings(mon)), 8)
        self.idle(mon, INTERVAL - 10)
        self.turn(mon, [note(1)])
        self.assertEqual(self.kinds(mon)[8:], [("chan-a", "event")] * 2 + [("chan-a", "warning"), ("chan-a", "event")])
        self.assertGreaterEqual(self.warnings(mon)[8][1], ended + INTERVAL)
        self.assertLess(self.warnings(mon)[8][1], ended + INTERVAL + 2)
        self.assertEqual([d[:3] for d in mon.deliveries()], [(1, "queued", "A")])

    def test_the_second_channel_takes_it_and_a_forced_one_has_no_second(self):
        # Row 57.
        for fallbacks, calls in ((("B",), 1), ((), 0)):
            with self.subTest(fallbacks=fallbacks):
                world = self.new_world()
                world.prog("chan-a").respond([REFUSE])
                mon = self.start(world, fallbacks=fallbacks)
                self.turn(mon)
                self.assertEqual(self.kinds(mon), [("chan-a", "warning")] * 4 + [("chan-b", "warning")] * calls)
                self.assertEqual(self.memory(mon).done, bool(calls))

    def test_a_refusal_before_the_deadline_leaves_its_outcome(self):
        # 20 s left: the calls at 0 and 5 s are refused, the third would come
        # at 35 s.
        for fallbacks in ((), ("B",)):
            with self.subTest(fallbacks=fallbacks):
                world = self.new_world()
                world.prog("chan-a").respond([REFUSE])
                mon = self.start(world, 20, fallbacks=fallbacks)
                t0 = world.clock.now()
                self.turn(mon)
                self.assertEqual(self.warnings(mon), [("chan-a", t0), ("chan-a", t0 + 5)])
                (line,) = [line for line in mon.lines() if line["event"] == "notice_outcome"]
                self.assertEqual((line["notice"], line["status"], line["channel"]),
                                 ("token_expiring", "refused-before-send", "A"))
                self.assertTrue(line["channelAnswer"])
                self.assertFalse(self.memory(mon).done)

    def test_a_channel_no_form_fits_is_not_called(self):
        # Row 111.
        world = self.new_world([chan("A", "chan-a", limit=50), chan("B", "chan-b")])
        mon = self.start(world)
        self.turn(mon)
        self.assertEqual(self.kinds(mon), [("chan-b", "warning")])
        self.assertEqual(self.outcomes(mon), [("does-not-fit", "A"), ("queued", "B")])
        self.assertTrue(self.memory(mon).done)

    def test_a_warning_no_channel_fits_lets_the_events_go_and_comes_again(self):
        # Row 111.
        limit = len(harness.load_runner().plain_batch([note(1)], minimal=True)[0])
        world = self.new_world([chan("A", "chan-a", limit=limit), chan("B", "chan-b", limit=limit)])
        mon = self.start(world)
        self.turn(mon, [note(1)])
        nowhere = [("does-not-fit", "A"), ("does-not-fit", "B")]
        self.assertEqual(self.kinds(mon), [("chan-a", "event")])
        self.assertEqual(self.outcomes(mon), nowhere)
        self.assertFalse(self.memory(mon).done)
        self.idle(mon, INTERVAL - 2)
        self.assertEqual(self.outcomes(mon), nowhere)
        self.idle(mon, 4)
        self.assertEqual(self.outcomes(mon), nowhere * 2)
        self.assertEqual(len(mon.spy.calls), 1)


class UnknownTest(Base):
    def first_unknown_from_the_second(self, retry=QUEUED, **kwargs):
        """Channel A refuses its four calls, B answers the first one with an
        unknown outcome and the next with retry."""
        world = self.new_world()
        world.prog("chan-a").respond([REFUSE] * 4 + [QUEUED])
        world.prog("chan-b").respond([UNKNOWN, retry])
        return self.start(world, **kwargs)

    def test_one_repeat_by_the_same_channel_is_the_last(self):
        # Row 58.
        for retry in (QUEUED, UNKNOWN, REFUSE):
            with self.subTest(retry=retry):
                mon = self.first_unknown_from_the_second(retry)
                self.turn(mon)
                self.assertEqual(self.kinds(mon), [("chan-a", "warning")] * 4 + [("chan-b", "warning")])
                self.assertFalse(self.memory(mon).done)
                ended = mon.world.clock.now()
                self.idle(mon, 3 * INTERVAL)
                self.assertEqual(self.warnings(mon)[5:], [("chan-b", ended + INTERVAL)])
                self.assertTrue(self.memory(mon).done)

    def interrupt(self, mon, program, exc, before=False):
        """The process ends at its next call of program."""
        def end(called):
            if called == program:
                raise exc
        setattr(mon.spy, "before" if before else "after", end)

    def test_a_signal_after_the_transfer_leaves_one_repeat_to_the_next_run(self):
        # Row 59.
        for case, kwargs, repeated_by in (
                ("the same channels", {}, "chan-b"),
                ("the channel is gone", {"fallbacks": ()}, "chan-a"),
                ("another addressee", {"identity": OTHER_ADDRESS}, "chan-a")):
            with self.subTest(case=case):
                mon = self.first_unknown_from_the_second()
                signal = mon.world.runner.StopSignal
                self.interrupt(mon, "chan-b", signal())
                with self.assertRaises(signal):
                    self.turn(mon)
                self.assertEqual(len(self.warnings(mon)), 5)
                self.assertFalse(self.memory(mon).done)
                second = self.restart(mon, **kwargs)
                self.idle(second, 3 * INTERVAL)
                self.assertEqual([program for program, _ in self.warnings(second)], [repeated_by])
                self.assertTrue(self.memory(second).done)

    def test_a_repeat_that_began_is_never_made_again(self):
        # Row 60.
        for case in ("a crash before its transfer", "a signal after it"):
            with self.subTest(case=case):
                mon = self.first_unknown_from_the_second()
                self.turn(mon)
                crash = case == "a crash before its transfer"
                exc = Crash() if crash else mon.world.runner.StopSignal()
                self.interrupt(mon, "chan-b", exc, before=crash)
                with self.assertRaises(type(exc)):
                    self.idle(mon, 2 * INTERVAL)
                self.assertEqual(len(mon.world.prog("chan-b").calls()), 1 if crash else 2)
                second = self.restart(mon)
                self.idle(second, 2 * INTERVAL)
                self.assertEqual(second.spy.calls, [])
                self.assertTrue(self.memory(second).done)


class AddresseeTest(Base):
    @staticmethod
    def identity(value):
        return dict(ADDRESS, addresses=[{"channel": "A", "value": value, "qualifiers": [], "env": "PANE"}])

    def test_another_addressee_gets_nothing_from_this_process(self):
        # Row 61.
        for case in ("before the text", "after the text"):
            with self.subTest(case=case):
                world = self.new_world()
                world.env["PANE"] = "addr-1"
                mon = self.start(world, identity=self.identity("addr-1"))
                insert, enter = self.two_steps(mon)
                if case == "before the text":
                    world.env["PANE"] = "addr-2"
                else:
                    mon.spy.after = lambda program: world.env.update(PANE="addr-2")
                self.turn(mon, [note(1)])
                self.idle(mon, 2 * INTERVAL)
                inserted = 0 if case == "before the text" else 1
                self.assertEqual((len(insert.calls()), len(enter.calls())), (inserted, 0))
                self.assertEqual(world.prog("chan-b").calls(), [])
                self.assertFalse(self.memory(mon).done)
                self.assertEqual(self.memory(mon).unknown is not None, bool(inserted))
                self.assertEqual([d[2:3] for d in mon.deliveries()], [(None,)])
                successor = self.restart(mon, identity=self.identity("addr-2"))
                self.turn(successor)
                self.assertEqual(self.kinds(successor), [("chan-a", "warning")])
                self.assertTrue(self.memory(successor).done)

    def test_a_repeat_that_met_another_addressee_leaves_the_warning_to_the_new_one(self):
        world = self.new_world()
        world.env["PANE"] = "addr-1"
        mon = self.start(world, identity=self.identity("addr-1"))
        insert, enter = self.two_steps(mon)
        enter.respond([UNKNOWN])
        self.turn(mon)
        self.assertEqual(self.outcomes(mon), [("unknown", "A")])
        mon.spy.after = lambda program: world.env.update(PANE="addr-2")
        self.idle(mon, INTERVAL + 20)
        # The addressee changed after the text of the repeat, before Enter.
        self.assertEqual((len(insert.calls()), len(enter.calls())), (2, 1))
        self.assertFalse(self.memory(mon).done)
        successor = self.restart(mon, identity=self.identity("addr-2"))
        self.turn(successor)
        self.assertEqual(self.kinds(successor), [("chan-a", "warning")])

    def test_an_addressee_that_is_gone_stops_the_monitor(self):
        # Row 62.
        gone = TABLE + [{"match": {"exitCode": 7}, "outcome": "addressee-gone"}]
        world = self.new_world(two_channels(a_kw={"table": gone}))
        world.prog("chan-a").respond([{"exit": 7}])
        mon = self.start(world)
        with self.assertRaises(world.runner.Stop) as caught:
            self.turn(mon, [note(1)])
        self.assertEqual(caught.exception.reason, "addressee_gone")
        self.assertEqual(self.kinds(mon), [("chan-a", "warning")])
        self.assertEqual([d[:2] for d in mon.deliveries()], [(1, "addressee-gone")])
        self.assertFalse(self.memory(mon).done)

    def test_with_delivery_off_only_the_journal_has_it_and_nothing_is_marked(self):
        # Row 63.
        for case in ("the journal only", "no ledger"):
            with self.subTest(case=case):
                world = self.new_world()
                mon = self.start(world)
                if case == "no ledger":
                    self.ledger_of(world, "tok-b").record(["90"], "own-echo")
                    with open(mon.sink.ledger._path(), "w") as fh:
                        fh.write("{broken")
                else:
                    mon.sink.journal_only = True
                self.turn(mon, [note(1)])
                self.idle(mon, 2 * INTERVAL)
                self.assertEqual(mon.spy.calls, [])
                self.assertEqual(len(self.records(mon)), 1)
                self.assert_nothing_remembered(mon)
                self.assertEqual([d[2:3] for d in mon.deliveries()], [(None,)])


class ThresholdDuringAnEventTest(Base):
    def threshold_in_the_second_attempt(self, answers, closed=False):
        """The event is refused once; the idle wait of its second attempt
        passes the threshold, so the poll after that wait shows it."""
        world = self.new_world()
        world.prog("chan-a").respond(answers)
        mon = self.start(world, THRESHOLD + 10)
        waits = []

        def wait_idle(channel, timeout):
            waits.append(timeout)
            if len(waits) == 2:
                world.clock.t += 10
                mon.server.closed = closed
        mon.sink.wait_idle = wait_idle
        self.t0 = world.clock.now()
        self.turn(mon, [note(1)])
        return mon

    def test_the_warning_goes_first_and_the_budget_of_the_event_stays(self):
        # Row 65.
        mon = self.threshold_in_the_second_attempt([REFUSE, QUEUED, REFUSE])
        self.assertEqual(self.kinds(mon), [("chan-a", "event"), ("chan-a", "warning")] + [("chan-a", "event")] * 3
                         + [("chan-b", "event")])
        self.assertEqual([d[:3] for d in mon.deliveries()], [(1, "queued", "B")])
        # The page is open: the check begins at the last closed cursor.
        self.assertEqual([record["checkSince"] for record in self.records(mon)], [CURSOR["ts"]])
        self.assertIn("checkSince=" + CURSOR["ts"], mon.spy.calls[1][2])

    def test_a_close_in_the_same_answer_lets_the_event_go(self):
        # Row 66.
        mon = self.threshold_in_the_second_attempt([REFUSE, QUEUED], closed=True)
        self.assertIsNotNone(mon.server.first_due)
        self.assertEqual(self.kinds(mon), [("chan-a", "event")] * 2)
        self.assertEqual(mon.spy.times("chan-a"), [self.t0, self.t0 + 15])
        self.assertEqual(self.records(mon), [])

    def test_a_threshold_before_enter_waits_for_the_outcome_of_the_event(self):
        # Row 67.
        world = self.new_world()
        mon = self.start(world, THRESHOLD + 205)
        self.refused_before(mon, 2, 1)
        world.clock.t += 200
        self.two_steps(mon)
        inserts = []

        def after(program):
            if program == "insert":
                inserts.append(program)
                if len(inserts) == 1:
                    world.clock.t += 10
        mon.spy.after = after
        self.turn(mon, [note(1), note(2)])
        self.assertEqual([program for program, _ in self.kinds(mon)], ["insert", "enter"] * 3)
        self.assertEqual([kind(text) for program, _, text in mon.spy.calls if program == "insert"],
                         ["event", "warning", "event"])
        self.assertEqual([d[:2] for d in mon.deliveries()], [(1, "turn-started"), (2, "turn-started")])

    def test_an_addressee_that_went_with_the_event_gets_no_warning(self):
        # Rows 62 and 67: the warning waits for the outcome of the event.
        world = self.new_world()
        mon = self.start(world, THRESHOLD + 205)
        self.refused_before(mon, 2, 1)
        world.clock.t += 200
        insert, enter = self.two_steps(mon)
        enter.respond([{"exit": 7}])
        mon.sink.drivers["A"].commit["outcomes"].append({"match": {"exitCode": 7}, "outcome": "addressee-gone"})

        def after(program):
            if program == "insert":
                world.clock.t += 10
        mon.spy.after = after
        with self.assertRaises(world.runner.Stop) as caught:
            self.turn(mon, [note(1), note(2)])
        self.assertEqual(caught.exception.reason, "addressee_gone")
        self.assertTrue(mon.watch.due(), "no warning was waiting")
        self.assertEqual((len(insert.calls()), len(enter.calls())), (1, 1))
        self.assertEqual((self.warnings(mon), self.records(mon)), ([], []))
        self.assertEqual([d[:2] for d in mon.deliveries()], [(1, "addressee-gone"), (2, "addressee-gone")])


class SharedLedgerTest(Base):
    """Monitors of one addressee on one ledger, of this version and of one
    with the released ledger."""

    @classmethod
    def setUpClass(cls):
        cls.released = harness.load_released_runner()

    def old(self, world, name="tok-old", identity=ADDRESS):
        return self.ledger_of(world, name, identity, self.released)

    def refused_entry(self, ledger, eid="91"):
        decision = ledger.begin([{"id": eid, "session": None}], "A")
        self.assertIsNone(decision.attempt, "a second attempt to the addressee")
        return decision

    def test_an_older_monitor_waits_for_a_warning_under_way(self):
        # Row 69.
        world = self.new_world()
        mon = self.start(world)
        old, elsewhere = self.old(world), self.old(world, "tok-old-2", OTHER_ADDRESS)
        bridge = self.old(world, "tok-old-3", BOTH_ADDRESSES)
        elsewhere.record(["80"], "own-echo")
        looked = []

        def after(program):
            # Past the ordinary window, within the attempt of the channel.
            world.clock.t += 20
            self.assertGreater(self.refused_entry(old).wait_until, world.clock.now())
            # A write of the older version rewrites the entry, then a merge
            # of two entries does.
            old.record(["81"], "own-echo")
            self.refused_entry(old)
            bridge.record(["82"], "own-echo")
            for ledger in (old, elsewhere, bridge):
                self.refused_entry(ledger)
            looked.append(program)
        mon.spy.after = after
        self.turn(mon)
        self.assertEqual(looked, ["chan-a"])
        self.assertTrue(self.memory(mon).done)

    def test_a_warning_waits_for_an_older_attempt_under_way(self):
        # Row 69.
        world = self.new_world()
        mon = self.start(world)
        attempt = self.old(world).begin([{"id": "90", "session": None}], "A").attempt
        ended = world.clock.now() + 60

        def end():
            self.assertEqual(mon.spy.calls, [])
            attempt.finish("queued")
            attempt.release()
        self.at(world, ended, end)
        self.turn(mon)
        ((_, sent),) = self.warnings(mon)
        self.assertGreaterEqual(sent, ended + 10)

    def test_after_the_warning_the_ordinary_window_holds(self):
        # Row 70.
        world = self.new_world()
        mon = self.start(world)
        self.turn(mon)
        ((_, sent),) = self.warnings(mon)
        old = self.old(world)
        self.assertEqual(self.refused_entry(old).wait_until, sent + 10)
        world.clock.t = sent + 10
        self.assertIsNotNone(old.begin([{"id": "91", "session": None}], "A").attempt)

    def die_holding(self, ledger, seconds):
        """Another process takes a hold and dies with it."""
        pid = os.fork()
        if pid == 0:
            held = False
            try:
                held = ledger.hold(seconds, "A").attempt is not None
            finally:
                os._exit(0 if held else 1)
        self.assertEqual(os.waitpid(pid, 0)[1], 0)

    def test_a_dead_owner_does_not_lock_the_addressee(self):
        # Row 70.
        world = self.new_world()
        t0 = world.clock.now()
        self.die_holding(self.ledger_of(world, "tok-dead"), 100)
        until = self.refused_entry(self.old(world)).wait_until
        self.assertLess(until, t0 + 101)
        world.clock.t = until
        self.assertIsNotNone(self.old(world).begin([{"id": "91", "session": None}], "A").attempt)

        world = self.new_world()
        t0 = world.clock.now()
        self.die_holding(self.ledger_of(world, "tok-dead"), 100)
        mon = self.start(world)
        self.turn(mon)
        ((_, sent),) = self.warnings(mon)
        self.assertGreaterEqual(sent, t0 + 10)
        self.assertLessEqual(sent, t0 + 11)

    def test_a_later_window_of_another_is_not_shortened(self):
        # Row 70.
        world = self.new_world()
        t0 = world.clock.now()
        self.die_holding(self.ledger_of(world, "tok-dead", OTHER_ADDRESS), 400)
        # The older version keeps the window alone.
        self.old(world, "tok-old-2", OTHER_ADDRESS).record(["80"], "own-echo")
        bridge = self.old(world, "tok-old-3", BOTH_ADDRESSES)
        mon = self.start(world)
        mon.spy.after = lambda program: bridge.record(["81"], "own-echo")
        self.turn(mon)
        self.assertEqual(len(self.warnings(mon)), 1)
        self.assertGreaterEqual(self.refused_entry(self.old(world)).wait_until, t0 + 400)

    def test_a_hold_lost_before_the_text_is_waited_for_and_costs_no_call(self):
        # Row 71.
        for case in ("erased", "too short for the call"):
            with self.subTest(case=case):
                world = self.new_world()
                world.prog("chan-a").respond([REFUSE])
                mon = self.start(world)
                path = mon.sink.ledger._path()
                waits = []

                def wait_idle(channel, timeout):
                    waits.append(timeout)
                    if len(waits) > 1:
                        return
                    if case == "erased":
                        with open(path) as fh:
                            doc = json.load(fh)
                        for entry in doc["addressees"]:
                            entry.pop("holds")
                            entry["window"] = {}
                        with open(path, "w") as fh:
                            json.dump(doc, fh)
                    else:
                        # The channel's attempt is 24 s: two checks and a call
                        # of 2 s with its slack.
                        world.clock.t += 22
                mon.sink.wait_idle = wait_idle
                t0 = world.clock.now()
                self.turn(mon)
                self.assertEqual(self.kinds(mon), [("chan-a", "warning")] * 4 + [("chan-b", "warning")])
                self.assertGreater(mon.spy.calls[0][1], t0)
                self.assertEqual(self.outcomes(mon), [("refused-before-send", "A"), ("queued", "B")])

    def foreign_lock(self, world):
        r = world.runner
        return harness.ForeignLock(self, r.PosixPlatform, os.path.join(r._ledger_root(world.env),
                                                                       r.LEDGER_LOCK_NAME))

    def test_a_held_ledger_lock_is_a_wait_that_polls_and_costs_no_call(self):
        # INV-6: the wait of a warning does not stop the polls.
        for case in ("from the start", "after the idle wait"):
            with self.subTest(case=case):
                world = self.new_world()
                world.prog("chan-a").respond([REFUSE])
                mon = self.start(world, THRESHOLD + 1)
                # The first page also appends the deferred tails.
                self.turn(mon)
                world.clock.t += 1
                foreign = self.foreign_lock(world)
                t0 = world.clock.now()
                self.at(world, t0 + 60, foreign.release)
                if case == "from the start":
                    foreign.take()
                else:
                    waits = []

                    def wait_idle(channel, timeout):
                        waits.append(timeout)
                        if len(waits) == 1:
                            foreign.take()
                    mon.sink.wait_idle = wait_idle
                self.turn(mon)
                self.assertGreaterEqual(len([t for t in mon.server.polls if t < t0 + 60]), 20)
                self.assertGreaterEqual(mon.spy.calls[0][1], t0 + 60)
                self.assertEqual(self.kinds(mon), [("chan-a", "warning")] * 4 + [("chan-b", "warning")])
                self.assertFalse(mon.sink.ledger_off)

    def test_a_ledger_lock_held_at_the_end_of_the_call_does_not_stop_the_monitor(self):
        world = self.new_world()
        mon = self.start(world)
        foreign = self.foreign_lock(world)
        mon.spy.after = lambda program: foreign.take()
        t0 = world.clock.now()
        self.turn(mon)
        self.assertLess(world.clock.now(), t0 + 3)
        self.assertEqual(self.outcomes(mon), [("queued", "A")])
        self.assertTrue(self.memory(mon).done)
        self.assertFalse(mon.sink.ledger_off)
        foreign.release()
        # Its hold does not lock the addressee: an ordinary window.
        now = world.clock.now()
        self.assertEqual(self.refused_entry(self.ledger_of(world, "tok-b")).wait_until, now + 10)

    def test_a_ledger_lock_held_at_any_end_of_an_attempt_is_not_waited_for_without_a_limit(self):
        # INV-6: the wait of a warning does not stop the polls.
        gone = TABLE + [{"match": {"exitCode": 7}, "outcome": "addressee-gone"}]
        for case, outcome in (("the hold is not proven", "queued"), ("another addressee", "addressee-changed"),
                              ("the call is interrupted", "unknown"), ("the addressee is gone", "addressee-gone")):
            with self.subTest(case=case):
                world = self.new_world(two_channels(a_kw={"table": gone}))
                r = world.runner
                mon = self.start(world)
                foreign = self.foreign_lock(world)
                t0 = world.clock.now()
                checks = []

                def check_addressee(channel, timeout=None, guard=None):
                    checks.append(timeout)
                    if len(checks) == 2:
                        # The last check, right before the hand-over.
                        foreign.take()
                        if case == "another addressee":
                            raise r.AddresseeChanged()

                def after(program):
                    foreign.take()
                    if case == "the call is interrupted":
                        raise r.StopSignal()
                if case in ("the hold is not proven", "another addressee"):
                    mon.sink.check_addressee = check_addressee
                else:
                    mon.spy.after = after
                if case == "the hold is not proven":
                    self.at(world, t0 + 5, foreign.release)
                    self.turn(mon)
                    ((_, sent),) = self.warnings(mon)
                    self.assertGreaterEqual(sent, t0 + 5)
                    self.assertLess(sent, t0 + 7)
                else:
                    if case == "another addressee":
                        self.turn(mon)
                    elif case == "the call is interrupted":
                        with self.assertRaises(r.StopSignal):
                            self.turn(mon)
                    else:
                        world.prog("chan-a").respond([{"exit": 7}])
                        with self.assertRaises(r.Stop) as caught:
                            self.turn(mon)
                        self.assertEqual(caught.exception.reason, "addressee_gone")
                    self.assertLess(world.clock.now(), t0 + 2)
                foreign.release()
                (line,) = self.said(mon)
                self.assertEqual((line["status"], line["channel"]), (outcome, "A"))
                self.assertTrue(line["channelAnswer"])
                if case == "the addressee is gone":
                    self.assertEqual(line["channelAnswer"]["exitCode"], 7)
                self.assertFalse(mon.sink.ledger_off)
                self.assertEqual(world.prog("chan-b").calls(), [])

    def test_a_ledger_lock_free_within_a_second_is_waited_for_in_the_attempt(self):
        world = self.new_world()
        mon = self.start(world, THRESHOLD + 1)
        # The first page also appends the deferred tails.
        self.turn(mon)
        world.clock.t += 1
        foreign = self.foreign_lock(world)
        t0 = world.clock.now()
        self.at(world, t0 + 0.5, foreign.release)
        foreign.take()
        self.turn(mon)
        ((_, sent),) = self.warnings(mon)
        self.assertGreaterEqual(sent, t0 + 0.5)
        self.assertLess(sent, t0 + 0.8)

    def test_an_interrupted_call_leaves_an_ordinary_window_and_its_outcome(self):
        world = self.new_world()
        r = world.runner
        mon = self.start(world)

        def after(program):
            raise r.StopSignal()
        mon.spy.after = after
        with self.assertRaises(r.StopSignal):
            self.turn(mon)
        ((_, sent),) = self.warnings(mon)
        (line,) = self.said(mon)
        self.assertEqual((line["status"], line["channel"], line["channelAnswer"]),
                         ("unknown", "A", {"interrupted": True}))
        self.assertEqual(self.refused_entry(self.old(world)).wait_until, sent + 10)

    def test_the_hold_outlasts_the_clean_up_of_a_staged_text(self):
        # An older monitor knows the hold by its time alone. The attempt is
        # 44 s: two checks, a stage of 20 s, a call of 2 s and its slack.
        for own, limit in ((20, 20), (None, 10)):
            with self.subTest(own=own):
                world, _, unstage = self.staging_world()
                if own is None:
                    # A clean-up that names no time has 10 s.
                    del world.reg.channel("A")["unstage"]["timeoutSec"]
                world.prog("chan-a").respond([REFUSE])
                mon = self.start(world, fallbacks=())
                self.stages(mon)
                old = self.old(world)
                t0 = world.clock.now()
                spare = []

                def after(program):
                    if program == "chan-a":
                        world.clock.t = t0 + 44
                    elif program == "unstage":
                        # All of its time and the slack of a call.
                        world.clock.t += limit + 2
                        spare.append(self.refused_entry(old).wait_until - world.clock.now())
                mon.spy.after = after
                self.turn(mon)
                self.assertEqual(len(unstage.calls()), 1)
                # What is kept for the end of its processes and the outcome.
                self.assertEqual(len(spare), 1)
                self.assertGreaterEqual(spare[0], 5)
                self.assertLess(spare[0], 6)

    def test_two_monitors_of_one_addressee_take_turns(self):
        # Row 72.
        for case, left, notes in (("both warn", 45 * 60, []), ("the second sends an event", 3 * THRESHOLD, [note(1)])):
            with self.subTest(case=case):
                world = self.new_world()
                first = self.start(world)
                second = self.start(world, left, name="tok-b")
                third = self.start(world, name="tok-c", identity=OTHER_ADDRESS)

                def busy():
                    raise Crash("waits")

                def after(program):
                    # The call of the first is under way.
                    self.turn(third)
                    world.clock.on_sleep = busy
                    with self.assertRaises(Crash):
                        self.turn(second, notes)
                    world.clock.on_sleep = self.bounded
                    self.assertEqual(second.spy.calls, [])
                first.spy.after = after
                self.turn(first)
                self.assertEqual(len(self.warnings(third)), 1)
                ((_, sent),) = self.warnings(first)
                self.turn(second, notes)
                ((_, then, _),) = second.spy.calls
                self.assertGreaterEqual(then, sent + 10)
                warned = [first, third] + ([second] if not notes else [])
                for mon in warned:
                    (text,) = [text for _, _, text in mon.spy.calls]
                    self.assertIn(os.path.basename(mon.journal.path), text)
                    self.assertIn(instant(mon.server.deadline)[:19], text)
                self.assertEqual(self.kinds(second), [("chan-a", "event" if notes else "warning")])


class LongestPathTest(Base):
    """Row 73: the slowest channel of the registry on virtual time."""

    def slow(self, left):
        with open(harness.REGISTRY_JSON) as fh:
            (orca,) = [c for c in json.load(fh)["channels"] if c["id"] == "orca"]
        call, wait = orca["executor"]["timeoutSec"], orca["idle"]["timeoutSec"]
        channel = chan("A", "chan-a")
        channel["executor"]["timeoutSec"] = call
        channel["idle"] = {"type": "argv", "argv": ["chan-a"], "timeoutSec": wait}
        world = self.new_world([channel])
        self.long_series(world)
        mon = self.start(world, left, fallbacks=())
        checks = []

        def check_addressee(channel, timeout=None, guard=None):
            # The last check is short: past two poll intervals the poll before
            # it is stale.
            checks.append(timeout)
            world.clock.t += 10 if len(checks) % 2 else 1

        def wait_idle(channel, timeout):
            world.clock.t += wait
        self.accepted = []

        def after(program):
            world.clock.t += call
            self.accepted.append(world.clock.now())
        mon.sink.check_addressee, mon.sink.wait_idle, mon.spy.after = check_addressee, wait_idle, after
        return mon

    def test_a_call_under_way_and_a_series_window_come_before_it(self):
        # The longest pause between two calls of one event.
        pause = 120
        mon = self.slow(THRESHOLD + 85 + pause)
        # Four batches: each event has a budget of its own.
        notes = [note(1), note(2), note(3), note(4)]
        for spent, event in enumerate(notes):
            self.refused_before(mon, event["id"], spent)
        mon.world.clock.t += pause
        self.turn(mon, notes)
        self.assertEqual([k for _, k in self.kinds(mon)], ["event", "warning"] + ["event"] * 3)
        self.assertGreater(mon.server.first_due, mon.spy.calls[0][1], "the threshold came before the first call")
        self.assertLess(self.accepted[1] - mon.server.first_due, 600)

    def test_an_idle_addressee_has_half_an_hour_left(self):
        mon = self.slow(40 * 60)
        self.turn(mon)
        self.assertEqual(self.kinds(mon), [("chan-a", "warning")])
        self.assertGreaterEqual(mon.server.left(self.accepted[0]), 30 * 60)


class TextTest(Base):
    def test_a_batch_program_gets_the_form_its_argument_takes(self):
        # Row 74.
        with open(harness.REGISTRY_JSON) as fh:
            (codex,) = [c for c in json.load(fh)["channels"] if c["id"] == "codex-queue"]
        for name in ("codex.cmd", "codex.exe"):
            with self.subTest(program=name):
                world = self.new_world([codex])
                world.env["CODEX_THREAD_ID"] = "thread-1"
                r = world.runner
                program = fake_channel.FakeProgram(world.bin, name)
                mon = self.start(world, channel="codex-queue", fallbacks=())
                programs = {"codex": program.path}
                mon.sink.doc["programs"] = programs
                mon.sink.executor = Spy(r.ArgvExecutor(mon.token, world.env, [TOKEN], programs), world.clock)
                with mock.patch.object(r, "is_batch_program", lambda path: path.endswith(".cmd")):
                    self.turn(mon)
                (call,) = program.calls()
                text = call["argv"][-1]
                self.assertEqual(kind(text), "warning")
                self.assertIn(ISSUE, text)
                self.assertIn("skein_get_monitor_script", text)
                self.assertEqual("skein_get_monitor_script(" in text, name == "codex.exe")
                self.assertEqual(self.outcomes(mon), [("queued", "codex-queue")])

    def test_a_text_refused_as_too_long_is_followed_by_a_shorter_one(self):
        table = TABLE + [{"match": {"exitCode": 8}, "outcome": "refused-before-send", "shorten": True}]
        world = self.new_world(two_channels(a_kw={"table": table}))
        world.prog("chan-a").respond([{"exit": 8}])
        mon = self.start(world)
        self.turn(mon)
        sizes = [len(text) for program, _, text in mon.spy.calls if program == "chan-a"]
        self.assertGreater(len(sizes), 1)
        self.assertEqual(sizes, sorted(set(sizes), reverse=True))
        self.assertEqual(self.outcomes(mon), [("refused-before-send", "A"), ("queued", "B")])

    def test_the_notes_of_a_channel_go_with_the_text_but_for_a_batch_program(self):
        for name, noted in (("chan.exe", True), ("chan.cmd", False)):
            with self.subTest(program=name):
                # The program is found on PATH: the preflight names none.
                channel = chan("A", name)
                channel["executor"].update(argv=[name, "{text}"], feed="arg")
                channel["textNotes"] = ["mark-first\x1b\u202e", "mark-second"]
                world = self.new_world([channel])
                mon = self.start(world, fallbacks=())
                with mock.patch.object(world.runner, "is_batch_program", lambda path: path.endswith(".cmd")):
                    self.turn(mon)
                self.assertEqual(self.kinds(mon), [(name, "warning")])
                ((_, _, text),) = mon.spy.calls
                self.assertEqual(["mark-first" in text, "mark-second" in text], [noted, noted])
                self.assertNotIn("\x1b", text)
                self.assertNotIn("\u202e", text)
                self.assertEqual(self.outcomes(mon), [("queued", "A")])

    def test_the_notes_count_in_the_unit_of_the_limit(self):
        notes = "\u00e9" * 40

        def sent(limits):
            channel = chan("A", "chan-a")
            channel["textNotes"] = [notes]
            if limits is not None:
                channel["limits"] = {"line": limits}
            mon = self.start(self.new_world([channel]), fallbacks=())
            self.turn(mon)
            ((_, _, text),) = mon.spy.calls
            self.assertIn(notes, text)
            return text
        whole = sent(None)
        size = len(whole.encode("utf-8"))
        self.assertEqual(len(sent({"max": size, "unit": "bytes"})), len(whole))
        shorter = sent({"max": size - 1, "unit": "bytes"})
        self.assertLess(len(shorter.encode("utf-8")), size)

    def test_nothing_of_an_event_and_no_token_is_in_the_message(self):
        # Row 75.
        world = self.new_world()
        # The token where a mint parameter is read from.
        world.env["SKEIN_EVENT_TYPES"] = TOKEN
        mon = self.start(world)
        event = dict(note(987654), actor={"username": "mark-author"}, actorSessionId="mark-session",
                     commentId="mark-comment", bodyPreview="mark-body",
                     entity={"type": "issue", "id": "mark-9", "title": "mark-title"}, title="mark-title")
        self.turn(mon, [event])
        (warning, sent) = [text for _, _, text in mon.spy.calls]
        self.assertIn("mark-body", sent)
        (record,) = self.records(mon)
        for text in (warning, json.dumps(record)):
            self.assertNotIn("mark-", text)
            self.assertNotIn("987654", text)
            self.assertNotIn(TOKEN, text)


if __name__ == "__main__":
    unittest.main()

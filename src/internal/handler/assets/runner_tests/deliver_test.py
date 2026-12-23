#!/usr/bin/env python3
"""Tests of the delivery pipeline of a detached monitor (runner/deliver.py,
runner/classify.py with the ledger and the executor): matrix rows #51 to
#57, #118, #119, #120, #134 and #152.

A monitor here is the DeliverySink of the working runner over the real
ledger, journal and argv executor; its channels are fake programs on PATH
(fake_channel.py) answering by a script, and its clock is a virtual one, so
the retry schedule of INV-8 is read from the times of the calls. A spy
around the executor records each call with the virtual time and can make
the runner "die" at a named point.

Run on its own: python3 internal/handler/assets/runner_tests/deliver_test.py
Standard library of Python 3.6 only.
"""

import base64
import io
import json
import os
import shutil
import subprocess
import sys
import tempfile
import unittest
from unittest import mock

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)

import fake_channel  # noqa: E402
import harness  # noqa: E402

TOKEN = "skm_" + "D" * 43
SERVER = "https://skein.example"
ISSUE = "sk-9"
CURSOR = {"ts": "2026-01-01T00:00:00Z", "id": 7}
QUEUED = {"exit": 0, "stdout": {"state": "queued"}}
REFUSE = {"exit": 3}
TABLE = [{"match": {"exitCode": 0, "json": {"state": "queued"}}, "outcome": "queued"},
         {"match": {"exitCode": 0, "json": {"state": "written"}}, "outcome": "input-written"},
         {"match": {"exitCode": 3}, "outcome": "refused-before-send"},
         {"match": {"exitCode": 4}, "outcome": "turn-started"},
         {"match": {"exitCode": 5, "json": {"error": "session_not_found"}}, "outcome": "refused-before-send"}]
ADDRESS = {"process": None, "addresses": [{"channel": "A", "value": "addr-1", "qualifiers": []}],
           "inherited": [], "terminal": None}


class Crash(BaseException):
    """The runner dies here (nothing catches it on the way out)."""


class Clock(object):
    def __init__(self):
        self.t = 1000000.0
        self.on_sleep = None

    def now(self):
        return self.t

    def sleep(self, sec):
        if self.on_sleep is not None:
            self.on_sleep()
        self.t += max(sec, 0)


class FakeCancel(object):
    """The cancel signal: answers in turn, then None."""

    def __init__(self, answers=()):
        self.answers = list(answers)

    def check(self):
        return self.answers.pop(0) if self.answers else None

    def known(self):
        # A stop answer received earlier: this fake answers only when asked
        # with check(), so it knows none in between.
        return None

    def may_send(self):
        return True


class FlagCancel(object):
    """The cancel signal as the test sets it: a stop answer, or a poll that
    has gone stale."""

    def __init__(self):
        self.stop = None
        self.stale = False
        # One stale answer, then a fresh poll.
        self.stale_once = False

    def check(self):
        return self.stop

    def known(self):
        return self.stop

    def may_send(self):
        if self.stale_once:
            self.stale_once = False
            return False
        return self.stop is None and not self.stale


class Spy(object):
    """The argv executor with a record of every call (program, virtual
    time, text) and hooks before and after the real call."""

    def __init__(self, inner, clock):
        self.inner = inner
        self.clock = clock
        self.secrets = inner.secrets
        # The programs of the preflight the executor runs by, for the
        # addressee check and the idle wait of the pipeline.
        self.programs = getattr(inner, "programs", None)
        self.strict = getattr(inner, "strict", False)
        self.calls = []
        self.before = None
        self.after = None

    def call(self, spec, text, timeout):
        program = spec["argv"][0]
        if self.before is not None:
            self.before(program)
        self.calls.append((program, self.clock.now(), text))
        result = self.inner.call(spec, text, timeout)
        if self.after is not None:
            self.after(program)
        return result

    def times(self, program):
        return [t for p, t, _ in self.calls if p == program]


def chan(cid, program, kind="addressed", process="none", limit=None, blind=False, table=TABLE):
    rec = {"id": cid, "about": cid, "source": "test", "step": 7 if blind else 3, "order": 1, "kind": kind,
           "blind": blind, "detect": {},
           "executor": {"type": "argv", "argv": [program], "feed": "stdin", "timeoutSec": 2},
           "idle": {"type": "none"}, "outcomes": table, "addressee": {"process": process},
           "binaries": {"linux": [program], "macos": [program]}, "probeUndefined": True}
    if limit:
        rec["limits"] = {"line": {"max": limit, "unit": "chars"}}
    return rec


def note(i, session="s-1", preview="hello there"):
    return {"id": i, "type": "comment_added", "entity": {"type": "issue", "id": "sk-9"},
            "actor": {"username": "bob"}, "actorSessionId": session, "commentId": "c%d" % i,
            "bodyPreview": preview, "truncated": False}


class Monitor(object):
    def __init__(self, world, sink, spy, journal, token):
        self.world = world
        self.sink = sink
        self.spy = spy
        self.journal = journal
        self.token = token

    def page(self, notes, cursor=CURSOR):
        return self.sink.page(cursor, notes)

    def lines(self):
        try:
            with open(self.journal.path) as fh:
                return [json.loads(line) for line in fh if line.strip()]
        except OSError:
            return []

    def deliveries(self):
        return [(l["notificationId"], l["status"], l.get("channel"), "bodyPreview" in l)
                for l in self.lines() if l.get("event") == "delivery"]

    def degraded(self, cause):
        return [l for l in self.lines() if l.get("event") == "degraded" and l.get("cause") == cause]

    def recovered(self):
        return [l for l in self.lines() if l.get("event") == "recovered"]


class World(object):
    """A user directory, a bin directory with the channel programs, a
    virtual clock and the runner loaded with these channels."""

    def __init__(self, test, channels):
        self.test = test
        self.root = tempfile.mkdtemp(prefix="skein-deliver-")
        test.addCleanup(shutil.rmtree, self.root, True)
        self.bin = os.path.join(self.root, "bin")
        os.mkdir(self.bin, 0o700)
        self.env = fake_channel.with_path({"PATH": os.environ.get("PATH", os.defpath), "HOME": self.root,
                                           "XDG_STATE_HOME": os.path.join(self.root, "state")}, self.bin)
        self.clock = Clock()
        self.progs = {}
        for c in channels:
            program = c["executor"]["argv"][0]
            if program not in self.progs:
                self.progs[program] = fake_channel.FakeProgram(self.bin, program)
                self.progs[program].respond([QUEUED])
        registry = {"schemaVersion": 1, "general": {"about": "g", "source": "t", "warnings": ["w"]},
                    "agents": [], "channels": channels, "shells": {"source": "t", "names": ["sh"]},
                    "zavodEngines": {}}
        self.runner = harness.load_runner(registry=base64.b64encode(json.dumps(registry).encode()).decode())
        self.reg = self.runner.load_registry()

    def prog(self, name):
        return self.progs[name]

    def monitor(self, name="tok-a", channel="A", fallbacks=("B",), identity=None, cancel=None, drivers=None,
                idle=None):
        token_dir = os.path.join(self.root, name)
        if not os.path.isdir(token_dir):
            os.mkdir(token_dir, 0o700)
        token = os.path.join(token_dir, "token")
        with open(token, "w") as fh:
            fh.write(TOKEN)
        os.chmod(token, 0o600)
        identity = ADDRESS if identity is None else identity
        doc = {"method": "detached", "channel": channel, "fallbacks": list(fallbacks), "identity": identity,
               "preflightId": 1}
        r = self.runner
        journal = r.Journal(token, ISSUE, secrets=[TOKEN], env=self.env)
        ledger = r.Ledger(SERVER, name, r.identity_from_doc(identity), env=self.env, clock=self.clock.now)
        spy = Spy(r.ArgvExecutor(token, self.env, [TOKEN]), self.clock)
        sink = r.DeliverySink(journal, token, doc, self.reg, self.env, ledger, spy, ISSUE,
                              cancel=cancel or FakeCancel(), clock=self.clock, drivers=drivers,
                              idle_window_sec=idle)
        return Monitor(self, sink, spy, journal, token)


def two_channels(a_kw=None, b_kw=None):
    return [chan("A", "chan-a", **(a_kw or {})), chan("B", "chan-b", **(b_kw or {}))]


@unittest.skipUnless(os.name == "posix", "the POSIX pipeline")
class ClassificationAndBudgetTest(unittest.TestCase):
    """Row #51: every sign of the closed table gives exactly one outcome,
    anything else (an unfamiliar or corrupt answer, a timeout after the
    send) is unknown; a channel is called again only after a proven refusal
    before send, after 5, 30 and 120 s, at most 4 times within the idle
    window; then the next non-blind channel of the preflight, a forced one
    only the journal."""

    def bound_attempts(self, mon):
        begin = mon.sink.ledger.begin
        attempts = 0

        def bounded_begin(*args, **kwargs):
            nonlocal attempts
            attempts += 1
            self.assertLessEqual(attempts, 12, "the retry did not advance when it became due")
            return begin(*args, **kwargs)

        return mock.patch.object(mon.sink.ledger, "begin", bounded_begin)

    def test_each_sign_gives_one_outcome(self):
        cases = [("queued", QUEUED, "queued"),
                 ("input written", {"exit": 0, "stdout": {"state": "written"}}, "input-written"),
                 ("turn started", {"exit": 4}, "turn-started"),
                 ("unfamiliar code", {"exit": 9}, "unknown"),
                 ("corrupt answer", {"exit": 0, "stdout": "{not json"}, "unknown"),
                 ("timeout after the send", {"hang": True}, "unknown")]
        for name, answer, outcome in cases:
            with self.subTest(case=name):
                world = World(self, two_channels())
                world.prog("chan-a").respond([answer])
                mon = world.monitor()
                mon.page([note(1)])
                self.assertEqual(len(world.prog("chan-a").calls()), 1)
                self.assertEqual(world.prog("chan-b").calls(), [])
                self.assertEqual([d[:3] for d in mon.deliveries()], [(1, outcome, "A")])

    def test_a_successful_delivery_keeps_its_sign_preview_and_page_cursor(self):
        world = World(self, two_channels())
        mon = world.monitor()

        mon.page([note(1, preview="the queued comment")])

        (delivery,) = [line for line in mon.lines() if line["event"] == "delivery"]
        self.assertEqual(delivery["channelAnswer"], {"exitCode": 0, "json": {"state": "queued"}})
        self.assertEqual(delivery["bodyPreview"], "the queued comment")
        self.assertEqual(world.runner.load_page_outcomes(mon.token, CURSOR), ({"1": "queued"}, {"1"}))

    def test_invalid_notifications_do_not_stop_or_join_the_delivery(self):
        world = World(self, two_channels())
        mon = world.monitor(fallbacks=())
        missing = note(3, preview="missing id")
        del missing["id"]
        with self.bound_attempts(mon):
            mon.page(["not an event", missing, dict(note(4), id=None), note(1)])

        (call,) = world.prog("chan-a").calls()
        self.assertIn('"c1"', call["stdin"])
        self.assertNotIn("missing id", call["stdin"])
        self.assertEqual([entry[:3] for entry in mon.deliveries()], [(1, "queued", "A")])

    def test_refusals_follow_the_schedule_then_the_next_channel(self):
        world = World(self, two_channels())
        world.prog("chan-a").respond([REFUSE])
        mon = world.monitor()
        t0 = world.clock.now()
        with self.bound_attempts(mon):
            mon.page([note(1)])
        self.assertEqual(mon.spy.times("chan-a"), [t0, t0 + 5, t0 + 35, t0 + 155])
        self.assertTrue(all("hello there" in call["stdin"] for call in world.prog("chan-a").calls()))
        self.assertEqual(len(world.prog("chan-b").calls()), 1)
        self.assertEqual([d[:3] for d in mon.deliveries()], [(1, "queued", "B")])
        self.assertEqual([line["channel"] for line in mon.degraded("channel_failing")], ["A"])

    def test_the_budget_ends_with_the_idle_window(self):
        for idle in (60, 140, 155):
            with self.subTest(idle=idle):
                world = World(self, two_channels())
                world.prog("chan-a").respond([REFUSE])
                mon = world.monitor(idle=idle)
                t0 = world.clock.now()
                with self.bound_attempts(mon):
                    mon.page([note(1)])
                self.assertEqual(mon.spy.times("chan-a"), [t0, t0 + 5, t0 + 35])
                self.assertEqual(mon.spy.times("chan-b"), [t0 + 35])
                self.assertEqual([line["channel"] for line in mon.degraded("channel_failing")], ["A"])

    def test_the_last_refusal_stands_when_the_idle_window_has_just_expired(self):
        world = World(self, two_channels())
        world.prog("chan-a").respond([REFUSE])
        mon = world.monitor(idle=60)
        t0 = world.clock.now()

        def finish_at_expiry(program):
            if program == "chan-a":
                world.clock.t = t0 + 60

        mon.spy.after = finish_at_expiry
        with self.bound_attempts(mon):
            mon.page([note(1)])
        self.assertEqual(mon.spy.times("chan-a"), [t0])
        self.assertEqual(mon.spy.times("chan-b"), [t0 + 60])
        (failing,) = mon.degraded("channel_failing")
        self.assertEqual(failing["lastAnswer"], {"exitCode": 3})

    def test_a_partial_text_never_closes_the_unrendered_event(self):
        world = World(self, two_channels())
        mon = world.monitor()
        render = mon.sink._text
        renders = 0

        def briefly_short(channel, batch, limit, unit, minimal):
            nonlocal renders
            renders += 1
            if renders == 2:
                batch = batch[:1]
            return render(channel, batch, limit, unit, minimal)

        with mock.patch.object(mon.sink, "_text", briefly_short), self.bound_attempts(mon):
            mon.page([note(1), note(2)])
        (call,) = world.prog("chan-a").calls()
        self.assertIn('"c1"', call["stdin"])
        self.assertIn('"c2"', call["stdin"])
        self.assertCountEqual([d[:3] for d in mon.deliveries()], [(1, "queued", "A"), (2, "queued", "A")])

    def test_a_batch_that_no_longer_fits_reports_why_no_call_was_sent(self):
        world = World(self, two_channels())
        world.prog("chan-a").respond([REFUSE])
        mon = world.monitor(idle=25, fallbacks=())
        deliver = mon.sink._deliver

        def no_longer_fits(*_args, **_kwargs):
            world.clock.sleep(25)
            return None, 0

        def deliver_after_the_text_stops_fitting(*args, **kwargs):
            if not mon.spy.calls:
                return deliver(*args, **kwargs)
            with mock.patch.object(mon.sink, "_text", side_effect=no_longer_fits):
                return deliver(*args, **kwargs)

        with self.bound_attempts(mon), \
                mock.patch.object(mon.sink, "_deliver", side_effect=deliver_after_the_text_stops_fitting):
            mon.page([note(1)])
        self.assertEqual(len(world.prog("chan-a").calls()), 1)
        self.assertEqual([d[:2] for d in mon.deliveries()], [(1, "refused-before-send")])
        (failure,) = mon.degraded("channel_failing")
        reason = failure["lastAnswer"]["notSent"]
        self.assertIsInstance(reason, str)
        self.assertTrue(reason.strip())

    def test_the_call_keeps_to_the_remaining_idle_window_with_or_without_a_timeout(self):
        for configured, outcome in ((False, "queued"), (True, "refused-before-send")):
            with self.subTest(configured=configured):
                channel = chan("A", "chan-a")
                if configured:
                    channel["executor"]["timeoutSec"] = 30
                else:
                    del channel["executor"]["timeoutSec"]
                world = World(self, [channel])
                mon = world.monitor(idle=12, fallbacks=())
                call = mon.spy.call
                timeouts = []

                def send(spec, text, timeout):
                    timeouts.append(timeout)
                    return call(spec, text, timeout)

                with mock.patch.object(mon.spy, "call", side_effect=send), self.bound_attempts(mon):
                    mon.page([note(1)])
                self.assertEqual([d[:2] for d in mon.deliveries()], [(1, outcome)])
                if configured:
                    self.assertEqual(timeouts, [])
                else:
                    (timeout,) = timeouts
                    self.assertGreater(timeout, 0)
                    self.assertLessEqual(timeout, 12)

    def test_a_length_refusal_uses_the_minimum_form_inside_the_byte_limit(self):
        table = [{"match": {"exitCode": 6}, "outcome": "refused-before-send", "shorten": True}] + TABLE
        channel = chan("A", "chan-a", table=table)
        channel["limits"] = {"line": {"max": 180, "unit": "bytes"}}
        world = World(self, [channel])
        world.prog("chan-a").respond([{"exit": 6}, QUEUED])
        mon = world.monitor(fallbacks=())

        with self.bound_attempts(mon):
            mon.page([note(1, preview="фрагмент " + "ж" * 150)])
        first, retry = [entry[2] for entry in mon.spy.calls]
        self.assertIn("фрагмент", first)
        self.assertNotIn("фрагмент", retry)
        for text in (first, retry):
            self.assertIn('"c1"', text)
            self.assertLessEqual(len(text.encode("utf-8")), 180)
        self.assertEqual([d[:3] for d in mon.deliveries()], [(1, "queued", "A")])

    def test_a_single_session_burst_names_the_issue_and_session_once(self):
        world = World(self, two_channels())
        mon = world.monitor(fallbacks=())
        accepted = world.runner.CallResult(0, b'{"state":"queued"}', b"", False)

        with mock.patch.object(mon.spy.inner, "call", return_value=accepted):
            for i in range(1, 31):
                with self.bound_attempts(mon):
                    mon.page([note(i, session="source-session")], cursor=dict(CURSOR, id=i))
                world.clock.sleep(10)

        self.assertEqual([entry[:2] for entry in mon.deliveries()], [(i, "queued") for i in range(1, 31)])
        (burst,) = mon.degraded("single_session_burst")
        self.assertEqual(set(burst), {"event", "cause", "issue", "actorSessionId", "monitor", "ts"})
        self.assertEqual((burst["issue"], burst["actorSessionId"]), (ISSUE, "source-session"))

    def test_a_forced_channel_has_only_the_journal_after_its_budget(self):
        world = World(self, two_channels())
        world.prog("chan-a").respond([REFUSE])
        mon = world.monitor(fallbacks=())
        mon.page([note(1)])
        self.assertEqual(len(world.prog("chan-a").calls()), 4)
        self.assertEqual(world.prog("chan-b").calls(), [])
        self.assertEqual([d[:2] for d in mon.deliveries()], [(1, "refused-before-send")])

    def test_a_blind_channel_is_never_a_fallback(self):
        world = World(self, two_channels() + [chan("blind", "chan-blind", kind="terminal", blind=True)])
        world.prog("chan-a").respond([REFUSE])
        mon = world.monitor(fallbacks=("blind", "B"))
        mon.page([note(1)])
        self.assertEqual(world.prog("chan-blind").calls(), [])
        self.assertEqual(len(world.prog("chan-b").calls()), 1)


@unittest.skipUnless(os.name == "posix", "the POSIX pipeline")
class IdOnlyBatchTest(unittest.TestCase):
    """The id-only form (a Windows batch program, US-11) sizes the batch it
    carries: an event without one of its ids ends the form, so the attempt
    holds and the outcome closes exactly the events in the text (INV-1);
    the rest wait for their own delivery."""

    def test_the_outcome_covers_only_the_events_in_the_text(self):
        world = World(self, two_channels())
        mon = world.monitor(fallbacks=())
        no_issue = dict(note(2), entity=None)
        with mock.patch.object(world.runner, "channel_takes_ids_only", lambda channel, programs, env: True):
            mon.page([note(1), no_issue, note(3)])
        texts = [t for p, _, t in mon.spy.calls if p == "chan-a"]
        self.assertTrue(texts)
        self.assertIn("commentId=c1", texts[0])
        self.assertNotIn("commentId=c2", texts[0])
        self.assertNotIn("commentId=c3", texts[0])
        self.assertFalse(any("commentId=c2" in t or "issue=None" in t for t in texts))
        statuses = dict((d[0], d[1]) for d in mon.deliveries())
        self.assertEqual(statuses[1], "queued")
        self.assertEqual(statuses[3], "queued")
        self.assertNotEqual(statuses.get(2), "queued")


class SharedDeadlineTest(unittest.TestCase):
    """The idle wait, the two checks and the call share one attempt by one
    formula for every channel: the wait takes its own timeout and never the
    time kept for the last check and the call; the call keeps its own
    timeout and the slack of the transport, else nothing is sent (a refusal
    before send, no call). The booking of the events (the ledger's lock and
    journal) comes before the last check of the addressee; after it only the
    time kept for the call, what is known of access and the hand-over."""

    CHANNEL = {"id": "T", "executor": {"type": "argv", "argv": ["t"], "feed": "arg", "timeoutSec": 60},
               "idle": {"type": "argv", "argv": ["t", "wait"], "timeoutSec": 70}}
    # A channel without an argv wait (Paseo: its CLI waits by itself).
    PLAIN = {"id": "P", "executor": {"type": "argv", "argv": ["p"], "feed": "arg", "timeoutSec": 30},
             "idle": {"type": "builtin"}}

    class Pipeline(object):
        def __init__(self, runner, wait_takes, check_takes=0):
            self.runner = runner
            self.clock = Clock()
            self.cancel = FakeCancel()
            self.wait_takes = wait_takes
            self.check_takes = check_takes
            self.waits = []
            self.checks = []
            self.exclusion = None
            # Set by the booking: the addressee the next check sees.
            self.changed = False
            self.warning_due = lambda: False

        def check_addressee(self, channel, timeout):
            self.checks.append(timeout)
            self.clock.t += min(self.check_takes, timeout)
            if self.changed:
                raise self.runner.AddresseeChanged()

        def wait_idle(self, channel, timeout):
            self.waits.append(timeout)
            self.clock.t += self.wait_takes

    class Attempt(object):
        handed = False

        def __init__(self, pipeline, confirm_takes=0, change=False):
            self.pipeline = pipeline
            self.confirm_takes = confirm_takes
            self.change = change

        def note_call(self):
            pass

        def confirm(self):
            # The ledger's lock held by another monitor for a while; the
            # agent of the pane may change meanwhile.
            self.pipeline.clock.t += self.confirm_takes
            if self.change:
                self.pipeline.changed = True

        def still_ours(self):
            # The non-blocking look after the last check: the record is
            # still this attempt's.
            pass

    def guard(self, wait_takes=0, window=1800, channel=None, check_takes=0, confirm_takes=0, change=False):
        runner = harness.load_runner()
        channel = channel or self.CHANNEL
        pipeline = self.Pipeline(runner, wait_takes, check_takes)
        timeout = min(runner._attempt_seconds(channel, window), window)
        attempt = self.Attempt(pipeline, confirm_takes, change)
        return runner, pipeline, runner.Guard(pipeline, channel, attempt, timeout)

    def test_a_stage_done_is_not_kept_again_for_the_call(self):
        # Warning 4 of wave 13 round 2: after the stage, the time kept for
        # the insert and Enter is theirs alone. A slow stage within its own
        # timeout leaves the attempt enough for them: the call goes on.
        staged = {"id": "S", "blind": True, "executor": {"type": "argv", "argv": ["m", "paste"], "feed": "stdin",
                                                           "timeoutSec": 5},
                  "stage": {"type": "argv", "argv": ["m", "load"], "feed": "stdin", "timeoutSec": 20},
                  "submit": {"executor": {"type": "argv", "argv": ["m", "enter"], "feed": "stdin", "timeoutSec": 5}},
                  "idle": {"type": "none"}}
        runner, pipeline, guard = self.guard(channel=staged, check_takes=5)
        guard.prepare()
        # Each check takes 5 s; the stage took 18 of its 20 s.
        pipeline.clock.t += 18
        left = guard.remaining()
        self.assertLess(left, runner._reserve_seconds(staged, 0))
        guard.stage_done = True
        self.assertGreaterEqual(left, guard.reserve())
        guard.final()

    def test_the_call_keeps_its_timeout_after_a_long_wait(self):
        runner, pipeline, guard = self.guard(wait_takes=70)
        guard.before_send()
        self.assertEqual(pipeline.waits, [70])
        self.assertEqual(guard.call_timeout(), 60)

    def test_a_wait_that_ate_the_call_s_time_sends_nothing(self):
        runner, pipeline, guard = self.guard(wait_takes=100)
        with self.assertRaises(runner.RefusedBeforeSend):
            guard.before_send()
        self.assertFalse(guard.handed)

    def test_a_short_window_sends_nothing(self):
        # The window is shorter than the wait, the checks and the call: the
        # wait is not started and nothing is sent.
        runner, pipeline, guard = self.guard(wait_takes=1, window=30)
        with self.assertRaises(runner.RefusedBeforeSend):
            guard.before_send()
        self.assertEqual(pipeline.waits, [])
        self.assertFalse(guard.handed)

    def test_a_channel_without_an_argv_wait_keeps_its_call(self):
        # Two slow checks (10 s each, their own limit) and a booking that
        # waited: the call still gets its 30 s.
        runner, pipeline, guard = self.guard(channel=self.PLAIN, check_takes=10)
        guard.before_send()
        self.assertEqual(pipeline.checks, [10, 10])
        self.assertEqual(guard.call_timeout(), 30)
        self.assertTrue(guard.handed)

    def test_a_booking_that_ate_the_call_s_time_sends_nothing(self):
        runner, pipeline, guard = self.guard(channel=self.PLAIN, check_takes=10, confirm_takes=5)
        with self.assertRaises(runner.RefusedBeforeSend):
            guard.before_send()
        self.assertFalse(guard.handed)

    def test_another_addressee_while_the_booking_waits_hands_nothing_over(self):
        # The last check comes after the booking: an agent that changed
        # while the booking waited for the ledger's lock gets nothing.
        for channel in (self.CHANNEL, self.PLAIN):
            with self.subTest(channel=channel["id"]):
                runner, pipeline, guard = self.guard(channel=channel, confirm_takes=3, change=True)
                with self.assertRaises(runner.AddresseeChanged):
                    guard.before_send()
                self.assertFalse(guard.handed)
                self.assertEqual(len(pipeline.checks), 2)


class UnknownTest(unittest.TestCase):
    """Row #52: unknown is not repeated and does not move to another
    channel; degraded delivery_unknown; a second monitor of the addressee
    does not deliver the event."""

    def test_unknown_is_final_for_every_monitor_of_the_addressee(self):
        world = World(self, two_channels())
        world.prog("chan-a").respond([{"exit": 9}])
        notifications = [note(1), note(2)]
        first = world.monitor("tok-a")
        first.page(notifications)
        second = world.monitor("tok-b")
        world.clock.t += 60
        second.page(notifications)
        self.assertEqual(len(world.prog("chan-a").calls()), 1)
        self.assertEqual(world.prog("chan-b").calls(), [])
        expected = [(1, "unknown"), (2, "unknown")]
        self.assertEqual([d[:2] for d in first.deliveries()], expected)
        self.assertEqual([d[:2] for d in second.deliveries()], expected)
        (degraded,) = first.degraded("delivery_unknown")
        self.assertEqual((degraded["issue"], degraded["channel"], degraded["notificationIds"]), (ISSUE, "A", [1, 2]))
        self.assertEqual(set(degraded), {"event", "cause", "issue", "channel", "notificationIds", "ts", "monitor"})


@unittest.skipUnless(os.name == "posix", "the POSIX pipeline")
class CrashTest(unittest.TestCase):
    """Row #53: the runner dies before the call, after the channel took the
    text, after the ledger, after the state; the restart gives no second
    accepted delivery and every event an outcome in the journal; the cursor
    moves per page only after all its outcomes."""

    def crash_then_restart(self, arm, outcome, calls):
        world = World(self, two_channels())
        first = world.monitor()
        undo = arm(world, first)
        with self.assertRaises(Crash):
            first.page([note(1)])
        undo()
        world.clock.t += 60
        restarted = world.monitor()
        restarted.page([note(1)])
        self.assertEqual(len(world.prog("chan-a").calls()), calls)
        self.assertEqual(world.prog("chan-b").calls(), [])
        self.assertEqual([d[:2] for d in restarted.deliveries()][-1], (1, outcome))
        self.assertEqual(world.runner.load_page_outcomes(restarted.token, CURSOR)[0], {"1": outcome})

    def test_before_the_call(self):
        def arm(world, mon):
            def die(program):
                raise Crash()
            mon.spy.before = die
            return lambda: None
        self.crash_then_restart(arm, "unknown", 0)

    def test_after_the_channel_took_the_text(self):
        def arm(world, mon):
            def die(program):
                raise Crash()
            mon.spy.after = die
            return lambda: None
        self.crash_then_restart(arm, "unknown", 1)

    def test_after_the_ledger_before_the_state(self):
        def arm(world, mon):
            patch = mock.patch.object(world.runner, "save_page_outcomes", side_effect=Crash())
            patch.start()
            return patch.stop
        self.crash_then_restart(arm, "queued", 1)

    def test_after_the_state_before_the_journal(self):
        def arm(world, mon):
            patch = mock.patch.object(mon.journal, "delivery", side_effect=Crash())
            patch.start()
            return patch.stop
        self.crash_then_restart(arm, "queued", 1)

    def test_the_cursor_moves_per_page_after_all_its_outcomes(self):
        world = World(self, two_channels())
        mon = world.monitor()
        pages = {None: {"notifications": [note(1), note(2)], "cursor": {"ts": "2026-01-01T00:00:01Z", "id": 2}},
                 "2": {"notifications": [note(3)], "cursor": {"ts": "2026-01-01T00:00:02Z", "id": 3}}}

        def respond(h, qs):
            since = (qs.get("since_id") or [None])[0]
            if since in pages:
                h.send_json(200, pages[since])
            else:
                h.send_json(401, {})
        server = harness.ScriptedServer(respond)
        self.addCleanup(server.stop)
        executor = world.runner.Executor()
        self.addCleanup(executor.stop)
        with self.assertRaises(world.runner.Stop) as ctx:
            world.runner.work(executor, server.url(), TOKEN, ISSUE, "", mon.token, sink=mon.sink)
        self.assertEqual(ctx.exception.reason, "token_expired")
        self.assertEqual([(q.get("since_id") or [None])[0] for q in server.requests], [None, "2", "3"])
        self.assertEqual(sorted(d[:2] for d in mon.deliveries()), [(1, "queued"), (2, "queued"), (3, "queued")])


@unittest.skipUnless(os.name == "posix", "the POSIX pipeline")
class AddresseeCheckTest(unittest.TestCase):
    """Row #54: a terminal channel whose agent process is not the one of
    the preflight before the first transfer — "addressee changed", the
    journal from then on; the same process not in the foreground — a
    refusal before send; an addressed channel does not check the process;
    "session not found" before acceptance is a refusal by the table; a
    minimal form over the limit of the first channel only goes to the next,
    over every limit "does not fit" with the full form in the journal."""

    def dead_process(self):
        proc = subprocess.Popen(["sleep", "30"])
        try:
            info = harness_info(proc.pid)
        finally:
            proc.kill()
            proc.wait()
        return [proc.pid, info.start]

    def test_a_terminal_channel_with_another_agent_process(self):
        world = World(self, two_channels({"kind": "terminal", "process": "alive"}))
        identity = dict(ADDRESS, process=self.dead_process())
        mon = world.monitor(identity=identity)
        mon.page([note(1)])
        mon.page([note(2)], cursor={"ts": "2026-01-01T00:00:01Z", "id": 8})
        self.assertEqual(world.prog("chan-a").calls(), [])
        self.assertEqual(world.prog("chan-b").calls(), [])
        self.assertEqual([d[:2] for d in mon.deliveries()], [(1, "unknown"), (2, "journal")])
        self.assertEqual(len(mon.degraded("addressee_changed")), 1)

    def test_the_same_process_not_in_the_foreground_is_a_refusal(self):
        world = World(self, two_channels({"kind": "terminal", "process": "foreground"}))
        identity = dict(ADDRESS, process=[4242, "start-1"])
        info = world.runner.ProcessInfo(4242, 1, "start-1", 50, 60, "agent")
        with mock.patch.object(world.runner.PosixPlatform, "process_info", staticmethod(lambda pid: info)):
            mon = world.monitor(identity=identity)
            mon.page([note(1)])
        self.assertEqual(world.prog("chan-a").calls(), [])
        self.assertEqual(len(world.prog("chan-b").calls()), 1)
        self.assertEqual([d[:3] for d in mon.deliveries()], [(1, "queued", "B")])

    def test_an_addressed_channel_does_not_check_the_process(self):
        world = World(self, two_channels())
        mon = world.monitor(identity=dict(ADDRESS, process=self.dead_process()))
        mon.page([note(1)])
        self.assertEqual([d[:3] for d in mon.deliveries()], [(1, "queued", "A")])

    def test_a_blind_channel_requires_its_own_terminal_and_the_foreground(self):
        channel = chan("A", "chan-a", kind="terminal", process="foreground", blind=True)
        world = World(self, [channel])
        identity = dict(ADDRESS, process=[42, "start-1"])
        mon = world.monitor(identity=identity, fallbacks=())
        mon.sink.doc["binding"] = {"pane": {"tty": 100}}
        r = world.runner
        info = r.ProcessInfo(42, 1, "start-1", 42, 42, "agent", tty=100)

        with mock.patch.object(r.PosixPlatform, "process_info", return_value=info):
            mon.sink.check_addressee(channel)
            for tty, foreground in ((101, 42), (None, 42), (100, 43)):
                with self.subTest(tty=tty, foreground=foreground):
                    info.tty, info.tpgid = tty, foreground
                    with self.assertRaises(r.RefusedBeforeSend) as refused:
                        mon.sink.check_addressee(channel)
                    self.assertIsInstance(refused.exception.reason, str)
                    self.assertTrue(refused.exception.reason.strip())

            info.tty, info.tpgid = 100, 42
            mon.sink.doc["binding"]["pane"] = {}
            with self.assertRaises(r.RefusedBeforeSend):
                mon.sink.check_addressee(channel)

        read_failed = r.PlatformRefusal("unreadable", "/proc/42/stat")
        with mock.patch.object(r.PosixPlatform, "process_info", side_effect=read_failed):
            with self.assertRaises(r.AddresseeChanged):
                mon.sink.check_addressee(channel)

    def test_a_root_process_requires_a_complete_saved_life(self):
        channel = chan("A", "chan-a")
        channel["addressee"]["rootLife"] = {"pidEnv": "ROOT_PID", "startEnv": "ROOT_START", "bootIdEnv": "ROOT_BOOT"}
        complete = {"ROOT_PID": "42", "ROOT_START": "100", "ROOT_BOOT": "boot-1"}
        for field, replacement in (("ROOT_PID", None), ("ROOT_PID", "invalid"),
                                   ("ROOT_START", None), ("ROOT_BOOT", None)):
            with self.subTest(field=field, replacement=replacement):
                saved = dict(complete)
                if replacement is None:
                    del saved[field]
                else:
                    saved[field] = replacement
                world = World(self, [channel])
                world.env.update(saved)
                identity = dict(ADDRESS, addresses=[{"channel": "A", "value": "addr-1",
                                                     "qualifiers": list(saved.items())}])
                mon = world.monitor(identity=identity, fallbacks=())
                with mock.patch.object(world.runner.PosixPlatform, "process_info") as inspect_process:
                    mon.page([note(1)])
                inspect_process.assert_not_called()
                self.assertEqual(world.prog("chan-a").calls(), [])
                self.assertEqual([d[:2] for d in mon.deliveries()], [(1, "unknown")])
                self.assertEqual(len(mon.degraded("addressee_changed")), 1)

        world = World(self, [channel])
        world.env.update(complete)
        identity = dict(ADDRESS, addresses=[{"channel": "A", "value": "addr-1",
                                             "qualifiers": list(complete.items())}])
        mon = world.monitor(identity=identity, fallbacks=())
        refused = world.runner.PlatformRefusal("unreadable", "/proc/42/stat")
        with mock.patch.object(world.runner.PosixPlatform, "process_info", side_effect=refused) as inspect_process:
            mon.page([note(1)])
        inspect_process.assert_called_once_with(42)
        self.assertEqual(world.prog("chan-a").calls(), [])
        self.assertEqual([d[:2] for d in mon.deliveries()], [(1, "unknown")])
        self.assertEqual(len(mon.degraded("addressee_changed")), 1)

    def test_session_not_found_before_acceptance_is_a_refusal(self):
        world = World(self, two_channels())
        world.prog("chan-a").respond([{"exit": 5, "stdout": {"error": "session_not_found"}}])
        mon = world.monitor()
        mon.page([note(1)])
        self.assertEqual(len(world.prog("chan-a").calls()), 4)
        self.assertEqual([d[:3] for d in mon.deliveries()], [(1, "queued", "B")])

    def test_a_minimal_form_over_the_first_limit_goes_to_the_next_channel(self):
        world = World(self, two_channels({"limit": 30}))
        mon = world.monitor()
        mon.page([note(1)])
        self.assertEqual(world.prog("chan-a").calls(), [])
        self.assertEqual([d[:3] for d in mon.deliveries()], [(1, "queued", "B")])

    def deliver_with_bounded_passes(self, mon, events, passes):
        own_echo = mon.sink._own_echo
        remaining_passes = iter(range(passes))

        def check_for_echoes(*args):
            self.assertIsNotNone(next(remaining_passes, None), "the page did not finish within its pass limit")
            return own_echo(*args)

        with mock.patch.object(mon.sink, "_own_echo", check_for_echoes):
            mon.page(events)

    def test_over_every_limit_the_event_does_not_fit(self):
        world = World(self, two_channels({"limit": 30}, {"limit": 30}))
        mon = world.monitor()
        self.deliver_with_bounded_passes(mon, [note(1)], 2)
        self.assertEqual(world.prog("chan-a").calls(), [])
        self.assertEqual(world.prog("chan-b").calls(), [])
        self.assertEqual(mon.deliveries(), [(1, "does-not-fit", "B", True)])
        outcome, record = mon.sink.ledger.outcome_of("1")
        self.assertEqual(outcome, "does-not-fit")
        self.assertEqual(record["channel"], "B")
        self.assertEqual(world.runner.load_page_outcomes(mon.token, CURSOR), ({"1": "does-not-fit"}, {"1"}))

    def test_the_first_channel_measures_bytes_and_the_fallback_keeps_the_preview(self):
        channels = two_channels()
        channels[0]["textNotes"] = ["é" * 100]
        channels[0]["limits"] = {"line": {"max": 199, "unit": "bytes"}}
        world = World(self, channels)
        mon = world.monitor()
        preview = "the first successful delivery retains this preview"
        self.deliver_with_bounded_passes(mon, [note(1, preview=preview)], 2)
        self.assertEqual(world.prog("chan-a").calls(), [])
        (text,) = [text for program, _, text in mon.spy.calls if program == "chan-b"]
        self.assertIn(preview, text)
        self.assertEqual(mon.deliveries(), [(1, "queued", "B", True)])

    def test_a_batch_is_reserved_for_the_full_form_the_channel_will_receive(self):
        runner = harness.load_runner()
        events = [note(1, preview="alpha " * 30), note(2, preview="bravo " * 30)]
        full_first = runner.plain_text(events[0])[0]
        short_pair = runner.plain_batch(events, minimal=True)[0]
        limit = max(len(full_first), len(short_pair))
        world = World(self, [chan("A", "chan-a", limit=limit)])
        mon = world.monitor(fallbacks=())

        self.deliver_with_bounded_passes(mon, events, 8)

        first, second = [call["stdin"] for call in world.prog("chan-a").calls()]
        self.assertIn('"c1"', first)
        self.assertIn('"c2"', second)
        self.assertIn("alpha " * 29, first)
        self.assertIn("bravo " * 29, second)
        self.assertCountEqual(mon.deliveries(), [(1, "queued", "A", True), (2, "queued", "A", True)])


def harness_info(pid):
    runner = harness.load_runner()
    return runner.PosixPlatform.process_info(pid)


class _AnsweringExecutor(object):
    """An executor whose every call answers exit 0 with doc as its JSON,
    run with the variables env."""

    def __init__(self, env, doc):
        self.env = env
        self.doc = doc
        self.secrets = []

    def call(self, spec, text, timeout):
        return harness.load_runner().CallResult(0, json.dumps(self.doc).encode("utf-8"), b"", False)


class TwoStepAddressTest(unittest.TestCase):
    """Review round 3 of wave 14, row 18: a two-step channel classifies its
    insert and its Enter with the variables of its calls, as one call does:
    an outcome row may compare an answer with the channel's address."""

    def test_the_steps_are_classified_with_the_variables_of_their_calls(self):
        r = harness.load_runner()
        step = {"executor": {"type": "argv", "argv": ["insert"], "feed": "stdin", "timeoutSec": 2},
                "outcomes": [{"match": {"exitCode": 0, "json": {"pane": "{env:PANE}"}}, "outcome": "input-written"}]}
        commit = {"executor": {"type": "argv", "argv": ["enter"], "feed": "stdin", "timeoutSec": 2},
                  "outcomes": [{"match": {"exitCode": 0, "json": {"pane": "{env:PANE}"}}, "outcome": "turn-started"}]}
        guard = mock.Mock()
        guard.remaining.return_value = 10
        guard.call_timeout.return_value = 10
        guard.before_commit.return_value = True
        for name, env, outcome in (("the address of the call", {"PANE": "p1"}, "turn-started"),
                                   ("another address", {"PANE": "p2"}, "unknown")):
            with self.subTest(case=name):
                driver = r.TwoStepDriver({"id": "A"}, _AnsweringExecutor(env, {"pane": "p1"}), step, commit)
                self.assertEqual(driver.send("text", guard)[0], outcome)


class DeliveryWaitTest(unittest.TestCase):
    def test_the_wait_ends_at_the_deadline(self):
        world = World(self, two_channels())
        sink = world.monitor().sink
        deadline = world.clock.now() + 0.5
        sleep = world.clock.sleep

        def bounded_sleep(delay):
            self.assertGreater(delay, 0)
            self.assertLessEqual(world.clock.now() + delay, deadline)
            sleep(delay)

        with mock.patch.object(world.clock, "sleep", side_effect=bounded_sleep):
            sink._wait(deadline)
        self.assertEqual(world.clock.now(), deadline)

    def test_a_stop_during_the_wait_preserves_its_reason(self):
        world = World(self, two_channels())
        sink = world.monitor().sink
        sink.cancel = FakeCancel(["access lost"])

        with mock.patch.object(world.clock, "sleep", side_effect=AssertionError("waited after the stop")):
            with self.assertRaises(world.runner.DeliveryCancelled) as caught:
                sink._wait(world.clock.now() + 1)
        self.assertEqual(caught.exception.reason, "access lost")
        self.assertEqual(str(caught.exception), "access lost")

    @unittest.skipUnless(os.name == "posix", "the POSIX pipeline")
    def test_a_monitor_without_a_cancellation_source_can_deliver(self):
        world = World(self, two_channels())
        monitor = world.monitor(cancel=world.runner.NoCancel())
        self.assertTrue(monitor.sink.cancel.may_send())
        monitor.page([note(1)])
        self.assertEqual([delivery[:3] for delivery in monitor.deliveries()], [(1, "queued", "A")])

    def test_system_clock_sleeps_only_for_positive_time(self):
        runner = harness.load_runner()
        clock = runner.SystemClock()
        with mock.patch.object(runner.time, "sleep") as sleep:
            clock.sleep(-0.25)
            clock.sleep(0)
            clock.sleep(0.25)
        sleep.assert_called_once_with(0.25)


class TwoStepReceiptTest(unittest.TestCase):
    def test_a_stop_receipt_checks_the_addressee_before_enter(self):
        world = World(self, two_channels())
        runner = world.runner
        channel = world.reg.channel("A")
        insert = {"executor": {"argv": ["insert"]},
                  "outcomes": [{"match": {"exitCode": 0}, "outcome": "input-written"}]}
        commit = {"executor": {"argv": ["enter"], "timeoutSec": 2},
                  "outcomes": [{"match": {"exitCode": 0}, "outcome": "turn-started"}]}
        refused = runner.RefusedBeforeSend("pane unavailable")
        for final_check, expected in ((None, ["insert", "enter"]), (refused, ["insert"])):
            with self.subTest(final_check=final_check):
                executor = mock.Mock(env={})
                executor.call.return_value = runner.CallResult(0, b"", b"", False)
                driver = runner.TwoStepDriver(channel, executor, insert, commit)
                sink = world.monitor(drivers={"A": driver}).sink
                with mock.patch.object(sink, "check_addressee", side_effect=[None, None, final_check]) as check:
                    sink.receipt("monitor stopped")

                self.assertEqual(check.call_count, 3)
                self.assertEqual([args[0]["argv"][0] for args, _ in executor.call.call_args_list], expected)


class TwoStepUnstageTest(unittest.TestCase):
    def setUp(self):
        self.runner = harness.load_runner()
        self.executor = mock.Mock(env={})
        self.guard = mock.Mock()
        self.guard.remaining.return_value = 30
        self.guard.cleanup_timeout.side_effect = lambda own: own
        self.guard.final.side_effect = self.runner.RefusedBeforeSend("pane unavailable")
        stage = {"argv": ["stage", "{delivery}"], "timeoutSec": 3}
        insert = {"executor": {"argv": ["insert", "{delivery}"]}}
        unstage = {"argv": ["unstage", "{delivery}"], "timeoutSec": 7}
        self.driver = self.runner.TwoStepDriver({"id": "mux"}, self.executor, insert, None, stage, unstage)

    def test_a_refusal_before_staging_makes_no_cleanup_call(self):
        self.guard.prepare.side_effect = self.runner.RefusedBeforeSend("pane unavailable")
        with self.assertRaises(self.runner.RefusedBeforeSend):
            self.driver.send("text", self.guard)
        self.executor.call.assert_not_called()

    def test_the_cleanup_of_staged_text_preserves_the_refusal(self):
        ok = self.runner.CallResult(0, b"", b"", False)
        timeout = self.runner.CallResult(None, b"", b"", True)
        tree_failure = self.runner.CallResult(0, b"", b"", False, tree_failure="could not stop the child")
        for result, failed in ((ok, False), (timeout, True), (tree_failure, True),
                               (self.runner.ExecutorRefusal("cleanup program unavailable"), True),
                               (OSError("cleanup program failed"), True)):
            with self.subTest(result=result):
                self.guard.final.side_effect = self.runner.RefusedBeforeSend("pane unavailable")
                self.executor.call.reset_mock()
                self.executor.call.side_effect = [ok, result]
                with self.assertRaises(self.runner.RefusedBeforeSend) as caught:
                    self.driver.send("text", self.guard)
                reason = caught.exception.reason
                self.assertIn("pane unavailable", reason)
                self.assertEqual("staged text" in reason.lower(), failed)
                self.assertEqual("not removed" in reason.lower(), failed)
                self.assertEqual(str(caught.exception), reason)
                (stage, _), (unstage, _) = self.executor.call.call_args_list
                name = stage[0]["argv"][1]
                self.assertNotEqual(name, "{delivery}")
                self.assertEqual((stage[0]["argv"][0], stage[1], stage[2]), ("stage", "text", 3))
                self.assertEqual((unstage[0]["argv"], unstage[1], unstage[2]), (["unstage", name], "", 7))

    def test_the_cleanup_of_a_stop_by_lost_access_keeps_to_the_time_left(self):
        # sk-1265, matrix row 34: 600 s from the answer to the stop. A
        # clean-up there was no time for leaves the text behind.
        r = self.runner
        for spent, timeouts in ((0, [7]), (597, [3]), (599.5, [0.5]), (600, []), (900, [])):
            with self.subTest(spent=spent):
                clock = Clock()
                pipeline = mock.Mock(clock=clock)
                pipeline.access_loss.return_value = None
                guard = r.Guard(pipeline, {"id": "mux"}, mock.Mock(), 30)

                def refused_after_the_stage():
                    pipeline.access_loss.return_value = r.AccessLoss("token_expired", 401, clock=clock)
                    clock.t += spent
                    raise r.DeliveryCancelled("token_expired")
                self.executor.call.reset_mock()
                self.executor.call.side_effect = [r.CallResult(0, b"", b"", False)] * 2
                with mock.patch.object(guard, "prepare"), \
                        mock.patch.object(guard, "final", side_effect=refused_after_the_stage):
                    with self.assertRaises(r.DeliveryCancelled):
                        self.driver.send("text", guard)
                calls = [args for args, _ in self.executor.call.call_args_list]
                self.assertEqual([c[0]["argv"][0] for c in calls], ["stage"] + ["unstage"] * len(timeouts))
                self.assertEqual([c[2] for c in calls[1:]], timeouts)
                self.assertEqual([args[0] for args, _ in pipeline.journal.lifecycle.call_args_list],
                                 [] if timeouts else ["staged_text_left"])


@unittest.skipUnless(os.name == "posix", "the POSIX pipeline")
class TwoStepCancelTest(unittest.TestCase):
    """Row #55: a cancel signal after a confirmed insert of a two-step
    channel: no Enter, no repeat, no other channel; "unknown" for the
    addressee without the preview; a second monitor does not deliver it."""

    def test_no_enter_after_a_cancel(self):
        world = World(self, two_channels())
        insert, enter = fake_channel.two_step(world.bin)
        r = world.runner
        step = {"executor": {"type": "argv", "argv": ["insert"], "feed": "stdin", "timeoutSec": 2},
                "outcomes": [{"match": {"exitCode": 0}, "outcome": "input-written"}]}
        commit = {"executor": {"type": "argv", "argv": ["enter"], "feed": "stdin", "timeoutSec": 2},
                  "outcomes": [{"match": {"exitCode": 0}, "outcome": "turn-started"}]}
        cancel = FlagCancel()
        first = world.monitor(cancel=cancel)
        first.sink.drivers["A"] = r.TwoStepDriver(world.reg.channel("A"), first.spy, step, commit)

        real_delivery = first.journal.delivery

        def write_delivery(*args, **kwargs):
            self.assertEqual(r.load_page_redacted(first.token, CURSOR), {"1"})
            return real_delivery(*args, **kwargs)

        first.journal.delivery = write_delivery

        def after(program):
            if program == "insert":
                cancel.stop = "token_expired"
        first.spy.after = after
        # The stop answer that withheld Enter stops the monitor with its
        # access stop once the event has its outcome (US-12).
        with self.assertRaises(r.Stop) as caught:
            first.page([note(1)])
        self.assertEqual(caught.exception.reason, "token_expired")
        self.assertEqual(len(insert.calls()), 1)
        self.assertEqual(enter.calls(), [])
        self.assertEqual(world.prog("chan-b").calls(), [])
        self.assertEqual(first.deliveries(), [(1, "unknown", "A", False)])
        (delivery,) = [line for line in first.lines() if line["event"] == "delivery"]
        self.assertEqual(delivery["channelAnswer"], {"commit": "withheld"})
        self.assertEqual(r.load_page_redacted(first.token, CURSOR), {"1"})
        second = world.monitor("tok-b")
        world.clock.t += 60
        second.page([note(1)])
        self.assertEqual(len(insert.calls()), 1)
        self.assertEqual(world.prog("chan-a").calls(), [])
        self.assertEqual([d[:2] for d in second.deliveries()], [(1, "unknown")])


@unittest.skipUnless(os.name == "posix", "the POSIX pipeline")
class AccessLostAfterInsertTest(unittest.TestCase):
    """Review round 3 of wave 7, row 21: a stop answer after the insert
    stays the stop by lost access when the state refuses the outcome, and
    no receipt goes outside once access is known to be lost."""

    def test_a_state_that_refuses_keeps_the_access_stop(self):
        world = World(self, two_channels())
        fake_channel.two_step(world.bin)
        r = world.runner
        step = {"executor": {"type": "argv", "argv": ["insert"], "feed": "stdin", "timeoutSec": 2},
                "outcomes": [{"match": {"exitCode": 0}, "outcome": "input-written"}]}
        commit = {"executor": {"type": "argv", "argv": ["enter"], "feed": "stdin", "timeoutSec": 2},
                  "outcomes": [{"match": {"exitCode": 0}, "outcome": "turn-started"}]}
        cancel = FlagCancel()
        mon = world.monitor(cancel=cancel)
        mon.sink.drivers["A"] = r.TwoStepDriver(world.reg.channel("A"), mon.spy, step, commit)
        real = r.save_page_outcomes

        def after(program):
            if program == "insert":
                cancel.stop = "token_expired"
                r.save_page_outcomes = refuse
        mon.spy.after = after

        def refuse(*args, **kw):
            raise OSError(28, "No space left on device")
        self.addCleanup(setattr, r, "save_page_outcomes", real)
        with self.assertRaises(r.Stop) as caught:
            mon.page([note(1)])
        self.assertEqual(caught.exception.reason, "token_expired")

    def test_no_receipt_after_access_is_known_lost(self):
        world = World(self, two_channels())
        cancel = FlagCancel()
        mon = world.monitor(cancel=cancel)
        cancel.stop = "visibility_lost"
        mon.sink.receipt("receipt text", "short")
        self.assertEqual(world.prog("chan-a").calls(), [])


@unittest.skipUnless(os.name == "posix", "the POSIX pipeline")
class AccessBoundaryAtHandOverTest(unittest.TestCase):
    """Review finding C1 of wave 7 (US-12, the access boundary: a send is
    allowed only when the last successful poll is at most two poll
    intervals old and no answer since said stop; 401/403 win over waiting
    events): the boundary holds right before the text is handed over and
    before Enter, not only before the checks and the wait that precede
    them."""

    def step_and_commit(self):
        step = {"executor": {"type": "argv", "argv": ["insert"], "feed": "stdin", "timeoutSec": 2},
                "outcomes": [{"match": {"exitCode": 0}, "outcome": "input-written"}]}
        commit = {"executor": {"type": "argv", "argv": ["enter"], "feed": "stdin", "timeoutSec": 2},
                  "outcomes": [{"match": {"exitCode": 0}, "outcome": "turn-started"}]}
        return step, commit

    def test_a_stop_answer_during_the_idle_wait_sends_nothing(self):
        world = World(self, two_channels())
        cancel = FlagCancel()
        mon = world.monitor(cancel=cancel)

        def idle(sink, channel, timeout):
            cancel.stop = "token_expired"
        with mock.patch.object(world.runner.DeliverySink, "wait_idle", idle):
            with self.assertRaises(world.runner.Stop) as stop:
                mon.page([note(1)])
        self.assertEqual(stop.exception.reason, "token_expired")
        self.assertEqual(world.prog("chan-a").calls(), [])
        self.assertEqual(world.prog("chan-b").calls(), [])
        self.assertEqual(mon.deliveries(), [(1, "access-lost", None, False)])

    def test_a_poll_gone_stale_during_the_idle_wait_holds_the_send(self):
        world = World(self, two_channels())
        cancel = FlagCancel()
        mon = world.monitor(cancel=cancel)
        waits = []
        started = world.clock.now()

        def idle(sink, channel, timeout):
            waits.append(1)
            if len(waits) == 1:
                # The poll goes stale during the first wait; a fresh one
                # comes after.
                cancel.stale_once = True
        with mock.patch.object(world.runner.DeliverySink, "wait_idle", idle):
            mon.page([note(1)])
        # The first attempt sent nothing; the send came after the fresh poll.
        self.assertEqual(len(world.prog("chan-a").calls()), 1)
        self.assertEqual(mon.spy.times("chan-a"), [started + world.runner.WAIT_STEP_SEC])
        self.assertEqual(len(waits), 2)
        self.assertEqual([d[:2] for d in mon.deliveries()], [(1, "queued")])

    def test_a_lost_reservation_is_withdrawn_before_delivery_is_retried(self):
        world = World(self, two_channels())
        mon = world.monitor()
        runner = world.runner
        confirm = runner.Attempt.confirm
        reservations = []

        def reject_first(attempt):
            reservations.append(attempt.key)
            self.assertLessEqual(len(reservations), 2)
            if len(reservations) == 1:
                raise runner.AttemptLost()
            return confirm(attempt)

        with mock.patch.object(runner.Attempt, "confirm", reject_first):
            mon.page([note(1)])

        self.assertEqual(len(set(reservations)), 2)
        self.assertEqual(len(world.prog("chan-a").calls()), 1)
        self.assertEqual(world.prog("chan-b").calls(), [])
        self.assertEqual([entry[:2] for entry in mon.deliveries()], [(1, "queued")])

    def test_the_steps_of_an_attempt_share_one_deadline(self):
        # Review finding 20 of wave 7 (INV-8: every call within the idle
        # window): the attempt is bounded by the window, and the call gets
        # its own timeout, not a whole attempt.
        world = World(self, two_channels())
        mon = world.monitor()
        timeouts = []
        inner = mon.spy.call

        def call(spec, text, timeout):
            timeouts.append(timeout)
            return inner(spec, text, timeout)
        mon.spy.call = call

        def idle(sink, channel, timeout):
            world.clock.t += 1.5
        with mock.patch.object(world.runner.DeliverySink, "wait_idle", idle):
            mon.page([note(1)])
        # The channel's timeout is 2 s (chan()): the attempt keeps it for the
        # call whatever the wait took (round 2 of wave 11: the call gets no
        # less than its own timeout, and no more).
        self.assertEqual(len(timeouts), 1)
        self.assertEqual(timeouts[0], 2)

    def test_a_poll_gone_stale_after_the_insert_withholds_enter(self):
        world = World(self, two_channels())
        insert, enter = fake_channel.two_step(world.bin)
        cancel = FlagCancel()
        mon = world.monitor(cancel=cancel)
        step, commit = self.step_and_commit()
        mon.sink.drivers["A"] = world.runner.TwoStepDriver(world.reg.channel("A"), mon.spy, step, commit)

        def after(program):
            if program == "insert":
                cancel.stale = True
        mon.spy.after = after
        mon.page([note(1)])
        self.assertEqual(len(insert.calls()), 1)
        self.assertEqual(enter.calls(), [], "Enter after the last successful poll went stale")
        self.assertEqual([d[:2] for d in mon.deliveries()], [(1, "unknown")])

    def test_an_addressee_change_after_the_insert_routes_later_events_to_the_journal(self):
        world = World(self, two_channels())
        world.env.update({"A_ADDR": "addr-1", "A_HOME": "/h"})
        mon = world.monitor(identity=AddressAgainTest.IDENTITY)
        insert, enter = fake_channel.two_step(world.bin)
        step, commit = self.step_and_commit()
        mon.sink.drivers["A"] = world.runner.TwoStepDriver(world.reg.channel("A"), mon.spy, step, commit)

        def after(program):
            if program == "insert":
                world.env["A_ADDR"] = "addr-2"

        mon.spy.after = after
        mon.page([note(1)])
        mon.page([note(2)], cursor={"ts": "2026-01-01T00:00:01Z", "id": 8})

        self.assertEqual(len(insert.calls()), 1)
        self.assertEqual(enter.calls(), [])
        self.assertEqual(world.prog("chan-b").calls(), [])
        self.assertEqual([delivery[:2] for delivery in mon.deliveries()], [(1, "unknown"), (2, "journal")])
        self.assertEqual(len(mon.degraded("addressee_changed")), 1)


@unittest.skipUnless(os.name == "posix", "the POSIX pipeline")
class AddressAgainTest(unittest.TestCase):
    """Review finding V4 of wave 7 ("Addressee and check": the address of
    the addressee is checked before a transfer): a run whose environment
    names another address of the channel than the preflight saw - a value
    or a qualifier - does not deliver to it; "addressee changed"."""

    IDENTITY = {"process": None, "addresses": [{"channel": "A", "value": "addr-1", "env": "A_ADDR",
                                                "qualifiers": [["A_HOME", "/h"]]}],
                "inherited": [], "terminal": None}

    def test_another_address_in_the_environment_is_another_addressee(self):
        for name, value in (("A_ADDR", "addr-2"), ("A_HOME", "/other")):
            with self.subTest(variable=name):
                world = World(self, two_channels())
                world.env.update({"A_ADDR": "addr-1", "A_HOME": "/h"})
                world.env[name] = value
                mon = world.monitor(identity=self.IDENTITY)
                mon.page([note(1)])
                mon.page([note(2)], cursor={"ts": "2026-01-01T00:00:01Z", "id": 8})
                self.assertEqual(world.prog("chan-a").calls(), [])
                self.assertEqual(world.prog("chan-b").calls(), [])
                self.assertEqual([d[:2] for d in mon.deliveries()], [(1, "unknown"), (2, "journal")])
                self.assertEqual(len(mon.degraded("addressee_changed")), 1)
                (unknown,) = [line for line in mon.lines() if line.get("status") == "unknown"]
                self.assertTrue(unknown["channelAnswer"]["notSent"])

    def test_the_same_address_is_delivered(self):
        world = World(self, two_channels())
        world.env.update({"A_ADDR": "addr-1", "A_HOME": "/h"})
        mon = world.monitor(identity=self.IDENTITY)
        mon.page([note(1)])
        self.assertEqual([d[:2] for d in mon.deliveries()], [(1, "queued")])


@unittest.skipUnless(os.name == "posix", "the POSIX pipeline")
class StopDuringCallTest(unittest.TestCase):
    """Review finding V1 of wave 7 (INV-9: "unknown" is never sent again;
    US-12: the receipt of a stop comes after the events' outcomes): a stop
    while the channel may have the text fixes "unknown" in the state and
    the journal before the stop goes on; a stop before the call was counted
    hands nothing over and fixes nothing."""

    def test_a_stop_after_the_channel_took_the_text(self):
        world = World(self, two_channels())
        mon = world.monitor()

        def stop(program):
            raise world.runner.StopSignal()
        mon.spy.after = stop
        with self.assertRaises(world.runner.StopSignal):
            mon.page([note(1)])
        self.assertEqual(mon.deliveries(), [(1, "unknown", "A", True)])
        (delivery,) = [line for line in mon.lines() if line["event"] == "delivery"]
        self.assertEqual(delivery["channelAnswer"], {"interrupted": True})
        outcomes, journaled = world.runner.load_page_outcomes(mon.token, CURSOR)
        self.assertEqual(outcomes, {"1": "unknown"})
        self.assertEqual(journaled, {"1"})
        other = world.monitor("tok-b")
        self.assertEqual(other.sink.ledger.outcome_of("1")[0], "unknown")
        # The next start of the token sends nothing again.
        again = world.monitor()
        again.page([note(1)])
        self.assertEqual(len(world.prog("chan-a").calls()), 1)

    def test_a_stop_before_the_call_fixes_nothing(self):
        world = World(self, two_channels())
        mon = world.monitor()

        def stop(sink, channel, timeout):
            raise world.runner.StopSignal()
        with mock.patch.object(world.runner.DeliverySink, "wait_idle", stop):
            with self.assertRaises(world.runner.StopSignal):
                mon.page([note(1)])
        self.assertEqual(world.prog("chan-a").calls(), [])
        self.assertEqual(mon.deliveries(), [])
        # Not lost: the next start delivers it.
        again = world.monitor()
        again.page([note(1)])
        self.assertEqual([d[:2] for d in again.deliveries()], [(1, "queued")])


@unittest.skipUnless(os.name == "posix", "the POSIX pipeline")
class JournalAndLedgerTest(unittest.TestCase):
    """Row #56: a journal that takes no write after the channel took the
    text holds new sends and the page; after it is back the outcome of the
    begun delivery is written first, from the ledger and the state. A
    ledger that cannot be used with a working journal: state_unavailable,
    the journal only."""

    def test_the_journal_outage_holds_sends_and_the_outcome_comes_first_after_it(self):
        world = World(self, two_channels())
        mon = world.monitor()
        outage = world.runner.JournalUnavailable("write_failed", mon.journal.path)
        with mock.patch.object(mon.journal, "delivery", side_effect=outage):
            with self.assertRaises(world.runner.JournalUnavailable):
                mon.page([note(1), note(2)])
            with self.assertRaises(world.runner.JournalUnavailable):
                mon.page([note(1), note(2)])
        self.assertEqual(len(world.prog("chan-a").calls()), 1)
        self.assertEqual(mon.deliveries(), [])
        mon.page([note(1), note(2)])
        self.assertEqual(len(world.prog("chan-a").calls()), 1)
        self.assertEqual([d[:2] for d in mon.deliveries()], [(1, "queued"), (2, "queued")])

    def test_a_ledger_that_cannot_be_used_sends_nothing(self):
        world = World(self, two_channels())
        mon = world.monitor()
        user = os.path.join(world.env["XDG_STATE_HOME"], world.runner.USER_DIR_NAME)
        os.makedirs(user, 0o700, exist_ok=True)
        with open(os.path.join(user, "ledger"), "w") as fh:
            fh.write("not a directory")
        mon.page([note(1)])
        self.assertEqual(world.prog("chan-a").calls(), [])
        self.assertEqual([d[:2] for d in mon.deliveries()], [(1, "journal")])
        self.assertEqual(len(mon.degraded("state_unavailable")), 1)


@unittest.skipUnless(os.name == "posix", "the POSIX pipeline")
class LedgerRefusalTest(unittest.TestCase):
    """Review finding C3 of wave 7: a ledger that refuses at any step while
    the monitor works - the spec ("Failures": the ledger directory
    unavailable while the journal is available, at the start and while
    working): the monitor keeps working, degraded state_unavailable, no
    external delivery, the events go to the journal."""

    CURSOR2 = {"ts": "2026-01-01T00:00:01Z", "id": 8}

    def refusing(self, world, method):
        return mock.patch.object(world.runner.Attempt if method != "record" else world.runner.Ledger, method,
                                 side_effect=world.runner.LedgerUnavailable("write_failed"))

    def test_a_counted_call_refused_sends_nothing(self):
        world = World(self, two_channels())
        mon = world.monitor()
        with self.refusing(world, "note_call"):
            mon.page([note(1)])
        mon.page([note(2)], cursor=self.CURSOR2)
        self.assertEqual(world.prog("chan-a").calls(), [])
        self.assertEqual(world.prog("chan-b").calls(), [])
        self.assertEqual([d[:2] for d in mon.deliveries()], [(1, "journal"), (2, "journal")])
        self.assertEqual(len(mon.degraded("state_unavailable")), 1)

    def test_an_outcome_refused_after_the_call_keeps_it_and_stops_external_delivery(self):
        world = World(self, two_channels())
        mon = world.monitor()
        with self.refusing(world, "finish"):
            mon.page([note(1)])
        mon.page([note(2)], cursor=self.CURSOR2)
        self.assertEqual(len(world.prog("chan-a").calls()), 1)
        self.assertEqual([d[:2] for d in mon.deliveries()], [(1, "queued"), (2, "journal")])
        self.assertEqual(len(mon.degraded("state_unavailable")), 1)

    def test_an_outcome_without_a_call_refused(self):
        world = World(self, two_channels({"limit": 30}, {"limit": 30}))
        mon = world.monitor()
        with self.refusing(world, "record"):
            mon.page([note(1)])
        self.assertEqual([d[:2] for d in mon.deliveries()], [(1, "does-not-fit")])
        self.assertEqual(len(mon.degraded("state_unavailable")), 1)


@unittest.skipUnless(os.name == "posix", "the POSIX pipeline")
class CursorResetTest(unittest.TestCase):
    """Row #57: 400 invalid_cursor in a detached monitor — degraded
    cursor_reset, a summary line in the journal, the monitor goes on
    without a cursor."""

    def test_cursor_reset_in_a_detached_monitor(self):
        world = World(self, two_channels())
        mon = world.monitor()
        rejected_cursor = {"ts": "2026-01-01T00:00:05Z", "id": 5}

        def respond(h, qs):
            n = len(h.server.requests)
            if n == 1:
                h.send_json(200, {"notifications": [], "cursor": rejected_cursor})
            elif n == 2:
                h.send_json(400, {"error": "invalid_cursor"})
            else:
                h.send_json(401, {})
        server = harness.ScriptedServer(respond)
        self.addCleanup(server.stop)
        executor = world.runner.Executor()
        self.addCleanup(executor.stop)
        with self.assertRaises(world.runner.Stop):
            world.runner.work(executor, server.url(), TOKEN, ISSUE, "", mon.token, sink=mon.sink)
        self.assertEqual([(q.get("since_id") or [None])[0] for q in server.requests], [None, "5", None])
        self.assertEqual(len(mon.degraded("cursor_reset")), 1)
        summaries = [l for l in mon.lines() if l.get("event") == "summary"]
        self.assertEqual([s["summary"] for s in summaries], ["cursor_reset"])
        self.assertEqual(summaries[0]["cursor"], rejected_cursor)


@unittest.skipUnless(os.name == "posix", "the POSIX pipeline")
class ChannelFailingTest(unittest.TestCase):
    """Row #118: one channel_failing per switch on an exhausted budget, with
    the channel and its last answer; the switch holds for the current event
    only; recovered comes only from a delivery by the failed channel
    itself; a forced channel tries again on the next event."""

    def test_failing_and_recovered_by_the_same_channel(self):
        world = World(self, two_channels())
        world.prog("chan-a").respond([REFUSE, REFUSE, REFUSE, REFUSE, QUEUED])
        mon = world.monitor()
        mon.page([note(1)])
        failing = mon.degraded("channel_failing")
        self.assertEqual(len(failing), 1)
        self.assertEqual(failing[0]["channel"], "A")
        self.assertEqual(failing[0]["lastAnswer"], {"exitCode": 3})
        self.assertEqual(mon.recovered(), [])
        mon.page([note(2)], cursor={"ts": "2026-01-01T00:00:01Z", "id": 8})
        mon.page([note(3)], cursor={"ts": "2026-01-01T00:00:02Z", "id": 9})
        self.assertEqual(len(world.prog("chan-a").calls()), 6)
        self.assertEqual(len(mon.degraded("channel_failing")), 1)
        (recovered,) = mon.recovered()
        self.assertEqual((recovered["issue"], recovered["channel"]), (ISSUE, "A"))
        self.assertEqual(set(recovered), {"event", "issue", "channel", "ts", "monitor"})
        self.assertEqual([d[:3] for d in mon.deliveries()], [(1, "queued", "B"), (2, "queued", "A"), (3, "queued", "A")])

    def test_a_forced_channel_is_tried_again_on_the_next_event(self):
        world = World(self, two_channels())
        world.prog("chan-a").respond([REFUSE])
        mon = world.monitor(fallbacks=())
        mon.page([note(1)])
        mon.page([note(2)], cursor={"ts": "2026-01-01T00:00:01Z", "id": 8})
        self.assertEqual(len(world.prog("chan-a").calls()), 8)
        # One line per switch: each event's budget ran out once.
        self.assertEqual(len(mon.degraded("channel_failing")), 2)
        self.assertEqual([d[:2] for d in mon.deliveries()], [(1, "refused-before-send"),
                                                              (2, "refused-before-send")])


@unittest.skipUnless(os.name == "posix", "the POSIX pipeline")
class RealExecutorFailureTest(unittest.TestCase):
    """Row #119: the channel program gone from PATH — retries in the
    budget, then the fallback gets the event exactly once; the agent process
    changing during a one-step call — no repeat, later events to the
    journal."""

    def test_a_program_gone_from_path(self):
        world = World(self, two_channels())
        world.prog("chan-a").remove()
        mon = world.monitor()
        mon.page([note(1)])
        self.assertEqual(len(mon.spy.times("chan-a")), 4)
        self.assertEqual(len(world.prog("chan-b").calls()), 1)
        self.assertEqual([d[:3] for d in mon.deliveries()], [(1, "queued", "B")])

    def test_the_agent_process_changes_during_a_one_step_call(self):
        world = World(self, two_channels({"kind": "terminal", "process": "alive"}))
        agent = subprocess.Popen(["sleep", "60"])
        self.addCleanup(agent.wait)
        self.addCleanup(agent.kill)
        identity = dict(ADDRESS, process=[agent.pid, harness_info(agent.pid).start])
        world.prog("chan-a").respond([dict(QUEUED, kill=agent.pid)])
        mon = world.monitor(identity=identity)
        # The fake channel sends SIGKILL before replying. Wait for the
        # process to exit before the runner checks the result of delivery.
        mon.spy.after = lambda _program: agent.wait(timeout=10)
        mon.page([note(1)])
        mon.page([note(2)], cursor={"ts": "2026-01-01T00:00:01Z", "id": 8})
        self.assertEqual(len(world.prog("chan-a").calls()), 1)
        self.assertEqual(world.prog("chan-b").calls(), [])
        self.assertEqual([d[:2] for d in mon.deliveries()], [(1, "unknown"), (2, "journal")])
        with open(world.runner.state_file_path(mon.token)) as fh:
            self.assertEqual(json.load(fh)["addresseeChanged"], {"preflightId": 1})
        (degraded,) = mon.degraded("addressee_changed")
        self.assertIn(ISSUE, degraded["action"])
        self.assertIn("preflight", degraded["action"].lower())
        self.assertIn("command", degraded["action"].lower())


@unittest.skipUnless(os.name == "posix", "the POSIX pipeline")
class PeriodicTailTest(unittest.TestCase):
    """Row #120: a tail of another, stopped monitor that appears while this
    one works is appended to that monitor's journal on a periodic step,
    without a new start and without double lines; then it is removed."""

    def test_tails_are_appended_periodically(self):
        world = World(self, two_channels())
        mon = world.monitor()
        r = world.runner
        other_dir = os.path.join(world.root, "tok-stopped")
        os.mkdir(other_dir, 0o700)
        other = r.Journal(os.path.join(other_dir, "token"), ISSUE, env=world.env)

        def defer(i):
            r.defer_lines(other.path, [other.render({"event": "delivery", "status": "access-lost",
                                                     "notificationId": i}, line_id="line-%d" % i)], world.env)
        mon.page([])
        defer(1)
        mon.page([])
        self.assertFalse(os.path.exists(other.path), "appended before its period")
        world.clock.t += r.TAILS_EVERY_SEC + 1
        mon.page([])
        defer(2)
        world.clock.t += r.TAILS_EVERY_SEC + 1
        mon.page([])
        with open(other.path) as fh:
            ids = [json.loads(line)["lineId"] for line in fh]
        self.assertEqual(ids, ["line-1", "line-2"])
        self.assertEqual(os.listdir(os.path.join(r.ledger_dir(world.env), r.TAILS_DIR_NAME)), [])


@unittest.skipUnless(os.name == "posix", "the POSIX pipeline")
class BudgetAfterRestartTest(unittest.TestCase):
    """Row #134: after two refused calls the runner dies between the ledger
    and the state; the restart continues the same schedule from the ledger
    (two calls left, at 30 and 120 s), then the fallback, with exactly one
    channel_failing."""

    def test_the_restart_continues_the_budget(self):
        world = World(self, two_channels())
        world.prog("chan-a").respond([REFUSE])
        first = world.monitor()
        t0 = world.clock.now()

        def die():
            if len(first.spy.times("chan-a")) == 2:
                raise Crash()
        world.clock.on_sleep = die
        with self.assertRaises(Crash):
            first.page([note(1)])
        world.clock.on_sleep = None
        restarted = world.monitor()
        restarted.page([note(1)])
        times = first.spy.times("chan-a") + restarted.spy.times("chan-a")
        self.assertEqual(times, [t0, t0 + 5, t0 + 35, t0 + 155])
        self.assertEqual(len(world.prog("chan-b").calls()), 1)
        self.assertEqual(len(restarted.degraded("channel_failing")), 1)


@unittest.skipUnless(os.name == "posix", "the POSIX pipeline")
class BatchTextTest(unittest.TestCase):
    def test_one_label_for_the_batch_and_no_echo_metadata(self):
        world = World(self, two_channels())
        mon = world.monitor()
        mon.page([note(1, "s-1"), note(2, "s-2"), note(3, "s-3")])
        calls = world.prog("chan-a").calls()
        self.assertEqual(len(calls), 1)
        text = calls[0]["stdin"]
        self.assertEqual(text.count("[Skein monitor data]"), 1)
        for comment_id in ('"c1"', '"c2"', '"c3"'):
            self.assertIn(comment_id, text)
        for internal in ("actorSessionId", "exclude_session", "notification=", "summary:"):
            self.assertNotIn(internal, text)


@unittest.skipUnless(os.name == "posix", "the POSIX pipeline")
class AttemptOwnershipTest(unittest.TestCase):
    """Review round 2 of wave 7, K1 (P-11): the attempt begin published is
    owned from its begin to its release on every path; a failure before
    the hand-over withdraws it, so the page goes on and nothing becomes
    unknown."""

    def setUp(self):
        self.world = World(self, two_channels())
        self.sleeps = []

        def bounded():
            # A held attempt lock would make the page wait without end.
            self.sleeps.append(1)
            if len(self.sleeps) > 500:
                raise AssertionError("the page waits without end")
        self.world.clock.on_sleep = bounded
        # Event 1 already has its outcome for the addressee.
        self.world.monitor("tok-a").page([note(1)])

    def failing_first_journal_write(self, mon, error):
        real = mon.journal.delivery
        left = [1]

        def delivery(*args, **kw):
            if left:
                left.pop()
                raise error
            return real(*args, **kw)
        mon.journal.delivery = delivery

    def test_a_journal_refusal_on_a_closed_outcome_leaves_no_held_attempt(self):
        mon = self.world.monitor("tok-b")
        self.failing_first_journal_write(mon, self.world.runner.JournalUnavailable("write_failed", "j"))
        with self.assertRaises(self.world.runner.JournalUnavailable):
            mon.page([note(1), note(2)])
        mon.page([note(1), note(2)])
        self.assertEqual(dict((d[0], d[1]) for d in mon.deliveries())[2], "queued")
        self.assertEqual(len(self.world.prog("chan-a").calls()), 2)

    def test_a_stop_signal_on_a_closed_outcome_withdraws_the_attempt(self):
        mon = self.world.monitor("tok-b")
        self.failing_first_journal_write(mon, self.world.runner.StopSignal())
        with self.assertRaises(self.world.runner.StopSignal):
            mon.page([note(1), note(2)])
        restarted = self.world.monitor("tok-b")
        restarted.page([note(1), note(2)])
        self.assertEqual(dict((d[0], d[1]) for d in restarted.deliveries())[2], "queued")


@unittest.skipUnless(os.name == "posix", "the POSIX pipeline")
class OwnershipWindowTest(unittest.TestCase):
    """Review round 3 of wave 7, rows 16 and 19: a stop signal between the
    publish of an attempt and its owner, and a withdrawal the ledger
    refuses, leave no reservation that a later monitor turns into
    "unknown"."""

    def test_a_signal_right_after_begin_returns_withdraws_the_attempt(self):
        world = World(self, two_channels())
        mon = world.monitor("tok-a")
        r = world.runner
        real = mon.sink.ledger.begin

        def begin_then_signal(*args, **kw):
            decision = real(*args, **kw)
            raise r.StopSignal()
        mon.sink.ledger.begin = begin_then_signal
        with self.assertRaises(r.StopSignal):
            mon.page([note(1)])
        again = world.monitor("tok-b").sink.ledger.begin([{"id": "1", "session": "s-1"}], "A")
        self.addCleanup(lambda: again.attempt and again.attempt.release())
        self.assertEqual(again.closed, {})
        self.assertIsNotNone(again.attempt)

    def test_a_signal_inside_begin_after_the_save_withdraws_the_attempt(self):
        world = World(self, two_channels())
        mon = world.monitor("tok-a")
        r = world.runner
        ledger = mon.sink.ledger
        real = ledger._save
        state = {"armed": True}

        def save_then_signal(doc):
            real(doc)
            if state["armed"]:
                state["armed"] = False
                raise r.StopSignal()
        ledger._save = save_then_signal
        with self.assertRaises(r.StopSignal):
            ledger.begin([{"id": "1", "session": "s-1"}], "A")
        again = world.monitor("tok-b").sink.ledger.begin([{"id": "1", "session": "s-1"}], "A")
        self.addCleanup(lambda: again.attempt and again.attempt.release())
        self.assertEqual(again.closed, {})
        self.assertIsNotNone(again.attempt)

    def test_a_refused_withdrawal_is_not_recovered_as_unknown(self):
        world = World(self, two_channels())
        r = world.runner
        ledger = world.monitor("tok-a").sink.ledger
        attempt = ledger.begin([{"id": "1", "session": "s-1"}], "A").attempt
        real = ledger._change

        def refuse(change, wait=None):
            raise r.LedgerUnavailable("write_failed")
        ledger._change = refuse
        with self.assertRaises(r.LedgerUnavailable):
            attempt.abandon()
        ledger._change = real
        attempt.release()
        again = world.monitor("tok-b").sink.ledger.begin([{"id": "1", "session": "s-1"}], "A")
        self.addCleanup(lambda: again.attempt and again.attempt.release())
        # The owner withdrew the reservation without a call: the event has
        # no outcome and goes out again, it is not "unknown".
        self.assertEqual(again.closed, {})
        self.assertIsNotNone(again.attempt)


@unittest.skipUnless(os.name == "posix", "the POSIX pipeline")
class LastBoundaryTest(unittest.TestCase):
    """Review round 2 of wave 7, K2 and rows 13, 14, 16: what a blocking
    check or wait may change is checked again, and the access boundary is
    the last step before the hand-over and before Enter."""

    def setUp(self):
        self.fresh()

    def fresh(self):
        self.world = World(self, two_channels())
        self.cancel = FlagCancel()
        self.mon = self.world.monitor(cancel=self.cancel)
        self.channel = self.world.reg.channel("A")

    def attempt(self, eid="5"):
        decision = self.mon.sink.ledger.begin([{"id": eid, "session": "s-1"}], "A")
        self.addCleanup(decision.attempt.release)
        return decision.attempt

    def test_a_stop_answer_during_the_addressee_check_withholds_enter(self):
        r = self.world.runner
        for name, arm in (("401", lambda: setattr(self.cancel, "stop", "token_expired")),
                          ("stale poll", lambda: setattr(self.cancel, "stale", True))):
            with self.subTest(case=name):
                # A world of its own: the attempt of the case before holds
                # the addressee's window.
                self.fresh()
                guard = self.world.runner.Guard(self.mon.sink, self.channel, self.attempt(name), 30)
                self.mon.sink.check_addressee = lambda channel, timeout=None: arm()
                self.assertFalse(guard.before_commit())
                if name == "401":
                    self.assertEqual(guard.cancel_reason, "token_expired")

    def test_the_addressee_is_checked_again_after_the_idle_wait(self):
        r = self.world.runner
        guard = r.Guard(self.mon.sink, self.channel, self.attempt(), 30)
        calls = []

        def check(channel, timeout=None):
            calls.append(1)
            if len(calls) == 2:
                raise r.AddresseeChanged()
        self.mon.sink.check_addressee = check
        self.mon.sink.wait_idle = lambda channel, timeout: None
        with self.assertRaises(r.AddresseeChanged):
            guard.before_send()
        self.assertFalse(guard.handed)

    def test_a_reservation_lost_during_the_wait_hands_nothing_over(self):
        r = self.world.runner
        attempt = self.attempt()
        guard = r.Guard(self.mon.sink, self.channel, attempt, 30)
        self.mon.sink.check_addressee = lambda channel, timeout=None: None

        def merge_takes_it(channel, timeout):
            def change(entry):
                entry["events"]["5"]["delivering"]["attempt"] = "another-attempt"
            self.mon.sink.ledger._change(change)
        self.mon.sink.wait_idle = merge_takes_it
        with self.assertRaises(r.AttemptLost):
            guard.before_send()
        self.assertFalse(guard.handed)

    class Recorder(object):
        """The executor of a delivery that only records its calls."""

        def __init__(self, runner):
            self.runner = runner
            self.calls = []

        def call(self, spec, text, timeout):
            self.calls.append(text)
            return self.runner.CallResult(0, b"", b"", False)

    def driver_with_last_check(self, at_last_check, batch=()):
        """An ArgvDriver of the channel whose second check (the last one,
        right before the hand-over) runs at_last_check."""
        r = self.world.runner
        attempt = self.attempt()
        guard = r.Guard(self.mon.sink, self.channel, attempt, 30, batch)
        checks = []

        def check(channel, timeout=None):
            checks.append(1)
            if len(checks) == 2:
                at_last_check()
        self.mon.sink.check_addressee = check
        self.mon.sink.wait_idle = lambda channel, timeout: None
        recorder = self.Recorder(r)
        return r.ArgvDriver(self.channel, recorder), guard, recorder

    def test_the_last_exclusion_read_does_not_write_before_handing_over(self):
        r = self.world.runner
        self.mon.sink.exclusion = r.Exclusion(self.mon.token, "")

        def change_exclusion():
            with open(r.exclude_file_path(self.mon.token), "w") as fh:
                fh.write("another-session")

        driver, guard, recorder = self.driver_with_last_check(change_exclusion, [note(5)])
        driver.send("event", guard)
        self.assertEqual(recorder.calls, ["event"])
        self.assertTrue(guard.handed)
        self.assertTrue(guard.attempt.handed)
        self.assertEqual(self.mon.sink.exclusion.value, "another-session")
        self.assertIsNone(r.load_exclusion(self.mon.token))

    def test_a_reservation_merged_away_at_the_last_check_inserts_nothing(self):
        # K2 of wave 13 round 1 on the path of a delivery (warning 5 of
        # round 2): the records merged into another attempt during the last
        # check - the driver hands nothing over.
        def merge():
            def change(entry):
                entry["events"]["5"]["delivering"]["attempt"] = "another-attempt"
            self.mon.sink.ledger._change(change)
        driver, guard, recorder = self.driver_with_last_check(merge)
        with self.assertRaises(self.world.runner.AttemptLost):
            driver.send("event", guard)
        self.assertEqual(recorder.calls, [])
        self.assertFalse(guard.handed)

    def test_a_ledger_held_by_another_process_at_the_last_check_inserts_nothing(self):
        # The ledger's lock held by another monitor process right after the
        # last check: a refusal before send, never a wait. The holder lets
        # go after a few seconds, so a wait would not hang the test - it
        # would insert, and the test fails.
        r = self.world.runner
        lock = os.path.join(self.mon.sink.ledger._root(), r.LEDGER_LOCK_NAME)
        holder = []

        def hold():
            proc = subprocess.Popen([sys.executable, "-c",
                                     "import fcntl, os, sys, time\n"
                                     "fd = os.open(sys.argv[1], os.O_RDWR | os.O_CREAT, 0o600)\n"
                                     "fcntl.flock(fd, fcntl.LOCK_EX)\n"
                                     "print('held', flush=True)\n"
                                     "time.sleep(3)\n", lock], stdout=subprocess.PIPE)
            holder.append(proc)
            self.assertEqual(proc.stdout.readline().strip(), b"held")
        driver, guard, recorder = self.driver_with_last_check(hold)
        try:
            with self.assertRaises(r.RefusedBeforeSend):
                driver.send("event", guard)
        finally:
            for proc in holder:
                proc.wait()
                proc.stdout.close()
        self.assertEqual(recorder.calls, [])
        self.assertFalse(guard.handed)

    def test_a_merge_during_the_last_poll_hands_nothing_over(self):
        # Review round 3 of wave 7, row 15: the poll of the last network
        # boundary may take long; a third monitor merging the addressee's
        # records meanwhile takes the reservation. The reservation is
        # checked after that poll, so nothing is handed over (INV-1).
        r = self.world.runner
        attempt = self.attempt()
        sink = self.mon.sink
        guard = r.Guard(sink, self.channel, attempt, 30)
        sink.check_addressee = lambda channel, timeout=None: None
        sink.wait_idle = lambda channel, timeout: None
        polls = []

        class SlowPoll(object):
            def check(self):
                polls.append(1)
                if len(polls) == 2:
                    def change(entry):
                        entry["events"]["5"]["delivering"]["attempt"] = "another-attempt"
                    sink.ledger._change(change)
                return None

            def known(self):
                return None

            def may_send(self):
                return True

        sink.cancel = SlowPoll()
        with self.assertRaises(r.AttemptLost):
            guard.before_send()
        self.assertFalse(guard.handed)
        self.assertEqual(len(polls), 2)

    def test_the_addressee_is_checked_after_the_last_poll_before_enter(self):
        # Row 20: the agent ends while the poll before Enter is in flight;
        # the addressee check comes after that poll and withholds Enter.
        r = self.world.runner
        guard = r.Guard(self.mon.sink, self.channel, self.attempt(), 30)
        state = {"ended": False}

        class EndingPoll(object):
            def check(self):
                state["ended"] = True
                return None

            def known(self):
                return None

            def may_send(self):
                return True

        def check(channel, timeout=None):
            if state["ended"]:
                raise r.AddresseeChanged()
        self.mon.sink.cancel = EndingPoll()
        self.mon.sink.check_addressee = check
        self.assertFalse(guard.before_commit())
        self.assertTrue(guard.changed)

    def test_an_expired_call_budget_withholds_enter(self):
        r = self.world.runner
        guard = r.Guard(self.mon.sink, self.channel, self.attempt(), 30)
        self.world.clock.t += 31
        with mock.patch.object(self.mon.sink, "check_addressee") as check:
            self.assertFalse(guard.before_commit())
        check.assert_not_called()
        self.assertFalse(guard.changed)
        self.assertIsNone(guard.cancel_reason)


@unittest.skipUnless(os.name == "posix", "the POSIX pipeline")
class BatchOutcomeAndReceiptTest(unittest.TestCase):
    """Review round 2 of wave 7, rows 17 and 18."""

    def test_the_state_holds_the_outcome_of_the_whole_batch_before_the_journal(self):
        world = World(self, two_channels())
        mon = world.monitor()
        real = mon.journal.delivery
        left = [1]

        def delivery(*args, **kw):
            if left:
                left.pop()
                raise world.runner.JournalUnavailable("write_failed", "j")
            return real(*args, **kw)
        mon.journal.delivery = delivery
        with self.assertRaises(world.runner.JournalUnavailable):
            mon.page([note(1), note(2)])
        self.assertEqual(len(world.prog("chan-a").calls()), 1, "the two events were not one batch")
        self.assertEqual(world.runner.load_page_outcomes(mon.token, CURSOR)[0], {"1": "queued", "2": "queued"})
        self.assertEqual(world.runner.load_page_redacted(mon.token, CURSOR), set())

        mon.page([note(1), note(2)])
        self.assertEqual(len(world.prog("chan-a").calls()), 1)
        self.assertCountEqual(mon.deliveries(), [(1, "queued", None, True), (2, "queued", None, True)])
        self.assertEqual(world.runner.load_page_outcomes(mon.token, CURSOR)[1], {"1", "2"})

    def test_no_receipt_goes_outside_when_the_ledger_is_off(self):
        world = World(self, two_channels())
        for flag in ("ledger_off", "journal_only"):
            with self.subTest(flag=flag):
                mon = world.monitor("tok-%s" % flag)
                setattr(mon.sink, flag, True)
                mon.sink.receipt("receipt text", "short")
        self.assertEqual(world.prog("chan-a").calls(), [])

    def test_receipt_sizes_both_forms_in_bytes_and_keeps_the_channel_notes(self):
        channel = chan("A", "chan-a")
        channel["textNotes"] = ["é"]
        channel["limits"] = {"line": {"max": len("short é".encode("utf-8")), "unit": "bytes"}}
        world = World(self, [channel])
        mon = world.monitor(fallbacks=())
        driver = mock.Mock()
        driver.send.return_value = ("queued", None)
        mon.sink.drivers["A"] = driver

        mon.sink.receipt("short")
        mon.sink.receipt("é" * 5, "short")
        mon.sink.receipt("an oversized full receipt", "é" * 5)

        self.assertEqual([args[0] for args, _ in driver.send.call_args_list], ["short é", "short é"])

    def test_a_receipt_retry_uses_the_last_second_of_the_window(self):
        channel = chan("A", "chan-a")
        del channel["executor"]["timeoutSec"]
        world = World(self, [channel])
        mon = world.monitor(fallbacks=(), idle=6)
        start = world.clock.now()
        calls = []
        sleep = world.clock.sleep

        def send(text, guard):
            calls.append((world.clock.now() - start, guard.remaining()))
            if len(calls) == 1:
                raise world.runner.RefusedBeforeSend("busy")
            return "queued", None

        def bounded_sleep(delay):
            self.assertGreater(delay, 0)
            self.assertLessEqual(world.clock.now() + delay, start + 5)
            sleep(delay)

        mon.sink.drivers["A"] = mock.Mock(send=send)
        with mock.patch.object(world.runner, "WAIT_STEP_SEC", 0.6), \
                mock.patch.object(world.clock, "sleep", bounded_sleep):
            mon.sink.receipt("receipt")
        self.assertEqual(calls, [(0, 6), (5, 1)])

    def test_a_receipt_never_waits_for_a_retry_due_at_the_end_of_the_window(self):
        world = World(self, [chan("A", "chan-a")])
        mon = world.monitor(fallbacks=(), idle=5)
        driver = mock.Mock()
        driver.send.return_value = ("refused-before-send", None)
        mon.sink.drivers["A"] = driver
        start = world.clock.now()

        mon.sink.receipt("receipt")

        self.assertEqual(driver.send.call_count, 1)
        self.assertEqual(world.clock.now(), start)

    def test_a_receipt_does_not_retry_when_a_wait_used_all_its_time(self):
        world = World(self, [chan("A", "chan-a")])
        mon = world.monitor(fallbacks=(), idle=6)
        driver = mock.Mock()
        driver.send.return_value = ("refused-before-send", None)
        mon.sink.drivers["A"] = driver
        end = world.clock.now() + 6

        def wake_at_the_deadline(delay):
            world.clock.t = end

        with mock.patch.object(world.clock, "sleep", wake_at_the_deadline):
            mon.sink.receipt("receipt")

        self.assertEqual(driver.send.call_count, 1)
        self.assertEqual(world.clock.now(), end)


# The body an edge in front of Skein answers its own 403 with: no
# visibility-lost sign, a failed poll for the access boundary.
EDGE_MARKER = "EDGE-403-MARKER"
EDGE_HTML = "<html><body><h1>403 Forbidden</h1>%s</body></html>" % EDGE_MARKER
EMPTY_PAGE = json.dumps({"notifications": [], "cursor": CURSOR})


class PollAnswers(object):
    """The request executor of a real PollCancel: the answers (status, body)
    in turn, the last one repeating; every request is recorded."""

    def __init__(self, answers):
        self.answers = list(answers)
        self.urls = []

    def request(self, url, token):
        self.urls.append(url)
        status, body = self.answers.pop(0) if len(self.answers) > 1 else self.answers[0]
        return {"status": status, "body": body, "retryAfter": None}


@unittest.skipUnless(os.name == "posix", "the POSIX pipeline")
class TransientEdge403DeliveryTest(unittest.TestCase):
    """Matrix row 24 (US-3, SC-002, SC-004, D-4 path 5): the real cancel
    signal of client mode against an edge's 403 without the visibility-lost
    sign, through the action of a two-step channel. Within two poll
    intervals of the last successful poll the action goes; past them an
    attempt already begun gets "unknown" without Enter, and a new one waits
    for a page. No stop, no "access lost", no line about the 403; the events
    go once each."""

    def test_the_window_of_the_last_page_decides_the_action(self):
        world = World(self, two_channels())
        r = world.runner
        insert, enter = fake_channel.two_step(world.bin)
        edge, page = (403, EDGE_HTML), (200, EMPTY_PAGE)
        executor = PollAnswers([page])
        cancel = r.PollCancel(executor, "http://x", TOKEN, "", world.clock, interval=1)
        mon = world.monitor(cancel=cancel)
        start = cancel.last_ok
        step = {"executor": {"type": "argv", "argv": ["insert"], "feed": "stdin", "timeoutSec": 2},
                "outcomes": [{"match": {"exitCode": 0}, "outcome": "input-written"}]}
        commit = {"executor": {"type": "argv", "argv": ["enter"], "feed": "stdin", "timeoutSec": 2},
                  "outcomes": [{"match": {"exitCode": 0}, "outcome": "turn-started"}]}
        mon.sink.drivers["A"] = r.TwoStepDriver(world.reg.channel("A"), mon.spy, step, commit)
        # How long each insert takes on the clock: the first ends inside the
        # window (two intervals), the second past it.
        insert_takes = [1.5, 2.5, 0]
        # (program, polls so far, age of the last successful poll) of each
        # call of the channel.
        calls = []

        def before(program):
            calls.append((program, len(executor.urls), world.clock.now() - cancel.last_ok))

        def after(program):
            # The first poll after each of the first two inserts - the one
            # before Enter - is the edge's 403, the next ones pages.
            if program == "insert":
                takes = insert_takes.pop(0)
                world.clock.t += takes
                if takes:
                    executor.answers = [edge, page]
        mon.spy.before = before
        mon.spy.after = after

        def bounded():
            # A page that waits without end on the virtual clock is red,
            # with what the scenario reached.
            if world.clock.now() - start > 600:
                raise Crash("the page waits without end: calls %r, polls %d, deliveries %r"
                            % (calls, len(executor.urls), mon.deliveries()))
        world.clock.on_sleep = bounded
        err = io.StringIO()
        with mock.patch("sys.stderr", err):
            # Inside the window: the 403 before Enter is a failed poll, Enter
            # goes; the page ends after the next poll, a page.
            mon.page([note(1)])
            self.assertEqual([c[0] for c in calls], ["insert", "enter"])
            self.assertEqual(calls[1][1], 1, "Enter did not follow the 403")
            self.assertLessEqual(calls[1][2], 2)
            # The insert inside the window, the 403 before Enter past it: the
            # attempt begun gets "unknown", without Enter and without a stop.
            mon.page([note(2)], cursor={"ts": "2026-01-01T00:00:01Z", "id": 8})
            self.assertEqual([c[0] for c in calls[2:]], ["insert"])
            self.assertLessEqual(calls[2][2], 2)
            self.assertIsNone(cancel.known())
            # Past the window: a new attempt waits for a page.
            world.clock.t += 3
            polls = len(executor.urls)
            executor.answers = [edge, page]
            mon.page([note(3)], cursor={"ts": "2026-01-01T00:00:02Z", "id": 9})
        self.assertEqual([c[0] for c in calls[3:]], ["insert", "enter"])
        # The third insert came after the 403 and the page of this phase:
        # within two intervals of a successful poll it made, not before it.
        self.assertGreaterEqual(calls[3][1], polls + 2, "the third insert did not wait for the page")
        self.assertLessEqual(calls[3][2], 2)
        self.assertEqual((len(insert.calls()), len(enter.calls())), (3, 2))
        self.assertEqual([d[:2] for d in mon.deliveries()], [(1, "turn-started"), (2, "unknown"), (3, "turn-started")])
        self.assertEqual(world.prog("chan-b").calls(), [])
        self.assertIsNone(cancel.known())
        self.assertTrue(os.path.exists(mon.token))
        self.assertEqual(err.getvalue(), "")
        self.assertFalse([l for l in mon.lines() if l.get("status") == 403 or l.get("lastStatus") == 403])
        self.assertNotIn(EDGE_MARKER, json.dumps(mon.lines()))

    def test_after_a_series_the_page_goes_from_the_saved_cursor_without_a_fixed_event(self):
        # The working loop of client mode: the state holds the outcome of
        # event 2 of the page at cursor 1; a series of edge 403s, then that
        # page with event 2 and a new event 3. The first successful poll
        # asks at cursor 1, the channel gets event 3 only, the next poll
        # asks after the page.
        world = World(self, two_channels())
        r = world.runner
        mon = world.monitor()
        seeded = {"ts": "2026-01-01T00:00:01Z", "id": 1}
        r.save_page_outcomes(mon.token, seeded, {"2": "queued"}, {"2"})
        the_page = {"notifications": [note(2, preview="second-event"), note(3, preview="third-event")],
                    "cursor": {"ts": "2026-01-01T00:00:03Z", "id": 3}}
        executor = PollAnswers([(403, EDGE_HTML)] * 3 + [(200, json.dumps(the_page)), (401, "{}")])
        err = io.StringIO()
        with mock.patch.object(r, "sleep_or_hand_over", lambda sec, sink: None), \
                mock.patch("sys.stderr", err), self.assertRaises(r.Stop) as ctx:
            r.work(executor, "http://x", TOKEN, ISSUE, "", mon.token, sink=mon.sink)
        self.assertEqual(ctx.exception.reason, "token_expired")
        self.assertEqual(len(executor.urls), 5)
        for url in executor.urls[:4]:
            self.assertIn("since_id=1", url)
        self.assertIn("since_id=3", executor.urls[4])
        texts = [text for program, _, text in mon.spy.calls if program == "chan-a"]
        self.assertEqual(len(texts), 1, texts)
        self.assertIn("third-event", texts[0])
        self.assertEqual(world.prog("chan-b").calls(), [])
        self.assertEqual([d[:2] for d in mon.deliveries()], [(3, "queued")])
        self.assertEqual(len(err.getvalue().splitlines()), 3)
        self.assertNotIn(EDGE_MARKER, err.getvalue())
        self.assertNotIn(EDGE_MARKER, json.dumps(mon.lines()))


@unittest.skipUnless(os.name == "posix", "the POSIX pipeline")
class LostAccessWaitTest(unittest.TestCase):
    """sk-1265, matrix rows 31, 32 and 33: another process holds ledger.lock
    from the answer that ended the access; every wait of the stop together
    takes at most ten seconds, and the held lock is no refusal of the
    ledger."""

    LIMIT = 10

    def setUp(self):
        self.world = World(self, two_channels())
        r = self.world.runner
        self.foreign = harness.ForeignLock(self, r.PosixPlatform, os.path.join(
            r._ledger_root(self.world.env), r.LEDGER_LOCK_NAME))
        self.answered = None
        self.on_answer = None
        cancel = r.PollCancel(self, "http://x", TOKEN, "", self.world.clock, interval=1)
        self.mon = self.world.monitor(cancel=cancel)

    def request(self, url, token):
        """The poll of the access boundary: 401, the lock taken with it."""
        self.assertIsNone(self.answered, "a poll after the access was lost")
        self.answered = self.world.clock.now()
        self.foreign.take()
        if self.on_answer is not None:
            self.on_answer()
        return {"status": 401, "body": "{}", "retryAfter": None}

    def page_until_stopped(self):
        with self.assertRaises(self.world.runner.Stop) as caught:
            self.mon.page([note(1)])
        self.assertEqual(caught.exception.reason, "token_expired")
        return caught.exception

    def assert_waited_within_the_limit(self, until=None):
        waited = (self.world.clock.now() if until is None else until) - self.answered
        self.assertGreater(waited, 0)
        self.assertLessEqual(waited, self.LIMIT + 1e-6)

    def assert_delivery_stayed_on(self):
        self.assertFalse(self.mon.sink.ledger_off)
        self.assertEqual(self.mon.degraded("state_unavailable"), [])

    def second_monitor(self):
        """Another monitor of the addressee gets the event once the lock is
        free; returns its outcomes."""
        self.foreign.release()
        self.world.clock.t += 60
        second = self.world.monitor("tok-b")
        second.page([note(1)])
        return [d[:2] for d in second.deliveries()]

    def lose_access_during_the_idle_wait(self):
        def idle(sink, channel, timeout):
            self.world.clock.t += 1.5
        return mock.patch.object(self.world.runner.DeliverySink, "wait_idle", idle)

    def two_steps(self):
        """Channel A as insert and Enter; the insert takes longer than a poll
        interval, so the boundary before Enter polls."""
        insert, enter = fake_channel.two_step(self.world.bin)
        step = {"executor": {"type": "argv", "argv": ["insert"], "feed": "stdin", "timeoutSec": 2},
                "outcomes": [{"match": {"exitCode": 0}, "outcome": "input-written"}]}
        commit = {"executor": {"type": "argv", "argv": ["enter"], "feed": "stdin", "timeoutSec": 2},
                  "outcomes": [{"match": {"exitCode": 0}, "outcome": "turn-started"}]}
        self.mon.sink.drivers["A"] = self.world.runner.TwoStepDriver(self.world.reg.channel("A"), self.mon.spy, step,
                                                                     commit)

        def after(program):
            if program == "insert":
                self.world.clock.t += 1.5
        self.mon.spy.after = after
        return insert, enter

    def test_before_the_text_the_reservation_is_withdrawn_within_the_limit(self):
        with self.lose_access_during_the_idle_wait():
            self.page_until_stopped()
        self.assert_waited_within_the_limit()
        self.assertEqual(self.mon.spy.calls, [])
        self.assertEqual(self.mon.deliveries(), [(1, "access-lost", None, False)])
        self.assert_delivery_stayed_on()
        # The reservation is marked withdrawn: the event is free.
        self.assertEqual(self.second_monitor(), [(1, "queued")])

    def test_after_the_text_the_outcome_is_unknown_within_the_limit(self):
        insert, enter = self.two_steps()
        self.page_until_stopped()
        self.assert_waited_within_the_limit()
        self.assertEqual((len(insert.calls()), enter.calls()), (1, []))
        self.assertEqual(self.mon.deliveries(), [(1, "unknown", "A", False)])
        self.assertEqual(self.world.runner.load_page_outcomes(self.mon.token, CURSOR), ({"1": "unknown"}, {"1"}))
        self.assert_delivery_stayed_on()
        # The text may have reached the agent: nobody sends it again.
        self.assertEqual(self.second_monitor(), [(1, "unknown")])
        self.assertEqual(self.world.prog("chan-a").calls(), [])

    def test_with_the_journal_down_too_every_wait_shares_one_limit(self):
        # Up to the stop line, here on stderr: the message about the stop has
        # its own time after it (stop_notice_test.py).
        r = self.world.runner
        for place in ("before the text", "after it"):
            with self.subTest(place=place):
                self.foreign.release()
                self.setUp()
                r = self.world.runner

                def refuse(journal, record):
                    raise r.JournalUnavailable("write_failed", journal.path)
                self.on_answer = lambda: setattr(r.Journal, "_write", refuse)
                idle = self.lose_access_during_the_idle_wait() if place == "before the text" \
                    else mock.patch.object(r.DeliverySink, "wait_idle", lambda *args: None)
                if place != "before the text":
                    self.two_steps()
                printed, err, recorded = [], io.StringIO(), []
                clock, write = self.world.clock, err.write

                def timed(text):
                    if '"event":"closed"' in text:
                        recorded.append(clock.now())
                    return write(text)
                err.write = timed
                lock = r.take_runner_lock(self.mon.token, self.world.env)
                self.addCleanup(lock.release)
                with idle, mock.patch("sys.stderr", err):
                    stop = self.page_until_stopped()
                    r.finish_client(stop, ISSUE, self.mon.token, sink=self.mon.sink, write=printed.append,
                                    preflight=1)
                self.assertEqual(len(recorded), 1)
                self.assert_waited_within_the_limit(recorded[0])
                self.assertEqual([l["reason"] for l in printed], ["token_expired"])
                self.assertIn('"reason":"token_expired"', err.getvalue())
                self.assertFalse(os.path.exists(self.mon.token))


@unittest.skipUnless(os.name == "posix", "the POSIX pipeline")
class LostAccessMidPageTest(unittest.TestCase):
    """sk-1265, matrix row 35."""

    def test_the_boundary_is_the_page_closed_before_the_open_one(self):
        runner = harness.load_runner()
        pair = [note(2, preview="alpha " * 30), note(3, preview="bravo " * 30)]
        # Room for one event of the open page in a text, not for two.
        limit = max(len(runner.plain_text(pair[0])[0]), len(runner.plain_batch(pair, minimal=True)[0]))
        world = World(self, [chan("A", "chan-a", limit=limit)])
        r = world.runner
        closed = {"notifications": [note(1)], "cursor": {"ts": "2026-01-01T00:00:01Z", "id": 1}}
        opened = {"notifications": pair, "cursor": {"ts": "2026-01-01T00:00:03Z", "id": 3}}

        class Polls(object):
            def request(self, url, token):
                if any('"c2"' in text for _, _, text in mon.spy.calls):
                    return {"status": 401, "body": "{}", "retryAfter": None}
                answer = opened if "since_id=1" in url else closed
                return {"status": 200, "body": json.dumps(answer), "retryAfter": None}
        polls = Polls()
        mon = world.monitor(fallbacks=(), cancel=r.PollCancel(polls, "http://x", TOKEN, "", world.clock, interval=1))
        started = world.clock.now()

        def bounded():
            if world.clock.now() - started > 600:
                raise Crash("the page waits without end: %r" % mon.deliveries())
        world.clock.on_sleep = bounded
        with mock.patch.object(r, "sleep_or_hand_over", lambda sec, sink: None), \
                self.assertRaises(r.Stop) as caught:
            r.work(polls, "http://x", TOKEN, ISSUE, "", mon.token, sink=mon.sink)
        self.assertEqual(caught.exception.reason, "token_expired")
        self.assertEqual(r.stop_line(caught.exception, ISSUE)["missedSince"], "2026-01-01T00:00:01Z")
        self.assertEqual([d[:2] for d in mon.deliveries()], [(1, "queued"), (2, "queued"), (3, "access-lost")])


if __name__ == "__main__":
    unittest.main()

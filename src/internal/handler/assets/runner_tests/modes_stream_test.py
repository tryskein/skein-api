#!/usr/bin/env python3
"""Tests of stream and exit-on-event with client (runner/modes_stream.py):
matrix rows #40, #41, #42.

The runner is loaded in process; the poll goes through a fake executor (the
boundary of the request process), time through a fake clock, and stdout
into a buffer that records each write. The journal and the state file are
the real ones, in a temporary state home and a private token directory.

Run on its own: python3 internal/handler/assets/runner_tests/modes_stream_test.py
Standard library of Python 3.6 only.
"""

import contextlib
import io
import json
import os
import random
import shutil
import sys
import tempfile
import time
import unittest
from urllib.parse import parse_qs, urlparse
from unittest import mock

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)

import harness  # noqa: E402

RUNNER = harness.load_runner()
ISSUE = "sk-40"
PREFLIGHT_ID = 4
COMMAND_MARK = "SKEIN_MONITOR_MODE=run"


def event(nid, preview="text"):
    return {"id": nid, "type": "comment_added", "entity": {"type": "issue", "id": ISSUE, "title": "a title"},
            "actor": {"username": "bob"}, "commentId": "c-%d" % nid, "bodyPreview": preview,
            "summary": "bob commented"}


def page(ids, cursor_id, root_closed=False):
    out = {"notifications": [event(i) for i in ids], "cursor": {"ts": "2026-01-01T00:00:%02dZ" % cursor_id,
                                                               "id": cursor_id}}
    if root_closed:
        out["rootClosed"] = True
    return out


class FakeClock(object):
    def __init__(self):
        self.now = 1000.0

    def __call__(self):
        return self.now

    def sleep(self, sec):
        self.now += max(sec, 0)


class StepTime(object):
    """The time module of the runner on a clock the test steps: monotonic
    stands still between sleeps, each sleep moves it on and is recorded;
    everything else is the real module."""

    def __init__(self):
        self.now = 1000.0
        self.sleeps = []

    def monotonic(self):
        return self.now

    def sleep(self, sec):
        self.sleeps.append(sec)
        self.now += max(sec, 0)

    def __getattr__(self, name):
        return getattr(time, name)


class PinnedRandom(object):
    """The random module of the runner with random() pinned to 1.0: a
    jittered wait is the whole wait."""

    def random(self):
        return 1.0

    def __getattr__(self, name):
        return getattr(random, name)


def stepped(clock):
    """The patches of a run on the stepped clock with the test's stall
    threshold and pinned jitter."""
    stack = contextlib.ExitStack()
    stack.enter_context(mock.patch.object(RUNNER, "time", clock))
    stack.enter_context(mock.patch.object(RUNNER, "random", PinnedRandom()))
    stack.enter_context(mock.patch.object(RUNNER, "STALL_THRESHOLD_SEC", STALL))
    return stack


# The waits of eight transient failures in a row of the runner rendered with
# the default poll interval (1 s) and backoff ceiling (10 s): doubled from the
# interval, capped at the ceiling.
SERIES_WAITS = [2.0, 4.0, 8.0, 10.0, 10.0, 10.0, 10.0, 10.0]


class Out(object):
    """stdout that records every write (one write is one batch) and the time
    of the fake clock it happened at."""

    def __init__(self, clock=None, ops=None):
        self.writes = []
        self.clock = clock
        self.ops = ops

    def write(self, text):
        self.writes.append((self.clock() if self.clock else None, text))
        if self.ops is not None:
            self.ops.append("write")

    def flush(self):
        if self.ops is not None:
            self.ops.append("flush")

    def lines(self):
        return [json.loads(l) for _, t in self.writes for l in t.splitlines() if l]


# The body an edge in front of Skein answers its own 403 with: it carries no
# visibility-lost sign, so on every poll path it is a transient failure
# (D-4). The marker must not reach any line of the monitor.
EDGE_MARKER = "EDGE-403-MARKER"
EDGE_HTML = "<html><body><h1>403 Forbidden</h1>%s</body></html>" % EDGE_MARKER
# The visibility-lost sign with another member beside it: still the sign.
SIGN_EXTRA = '{"error":"visibility_lost","detail":"the project is hidden"}'
# The stall threshold of the tests on a stepped clock: far below the length
# of their failure series.
STALL = 30


class Answer(object):
    """An executor answer FakeExecutor returns as it is."""

    def __init__(self, status, body=""):
        self.value = {"status": status, "body": body, "retryAfter": None}


def edge_403():
    return Answer(403, EDGE_HTML)


# The terminal answers of the access paths: (name, executor answer, status,
# reason) - 401, Skein's 403 and Skein's 403 with a member beside the sign.
TERMINAL = (("401", 401, 401, "token_expired"),
            ("403 sign", 403, 403, "visibility_lost"),
            ("403 sign with another member", Answer(403, SIGN_EXTRA), 403, "visibility_lost"))


class FakeExecutor(object):
    """Answers each poll with the next page and records its request. A status
    is answered without a body, except 403: that is Skein's, with the
    visibility-lost sign; an Answer goes as it is. on_request(n), when
    given, runs before the n-th answer (counted from 1)."""

    def __init__(self, answers, strict=False, on_request=None):
        self.answers = list(answers)
        self.strict = strict
        self.on_request = on_request
        self.urls = []
        self.tokens = []

    def request(self, url, token):
        self.urls.append(url)
        self.tokens.append(token)
        if self.on_request is not None:
            self.on_request(len(self.urls))
        if not self.answers:
            if self.strict:
                raise AssertionError("unexpected poll after the scripted answers")
            return {"status": 401}
        answer = self.answers.pop(0)
        if isinstance(answer, Answer):
            return dict(answer.value)
        if isinstance(answer, dict):
            return {"status": 200, "body": json.dumps(answer)}
        if answer == 403:
            return harness.skein_403()
        return {"status": answer}

    def stop(self):
        pass


class ByCursor(FakeExecutor):
    """Answers each poll by the since_id it asks (None without one): the
    answers of that cursor in turn, the last one repeating; the poll number
    last and every later one is answered 401."""

    def __init__(self, by_since, last, on_request=None):
        FakeExecutor.__init__(self, [], on_request=on_request)
        self.by_since = dict((k, list(v)) for k, v in by_since.items())
        self.last = last

    @staticmethod
    def since(url):
        values = parse_qs(urlparse(url).query).get("since_id")
        return values[0] if values else None

    def request(self, url, token):
        self.urls.append(url)
        self.tokens.append(token)
        if self.on_request is not None:
            self.on_request(len(self.urls))
        answers = self.by_since.get(self.since(url))
        if len(self.urls) >= self.last or not answers:
            return {"status": 401}
        answer = answers.pop(0) if len(answers) > 1 else answers[0]
        if isinstance(answer, Answer):
            return dict(answer.value)
        return {"status": 200, "body": json.dumps(answer)}


class Box(object):
    def __init__(self, test):
        self.root = tempfile.mkdtemp(prefix="skein-stream-")
        test.addCleanup(shutil.rmtree, self.root, True)
        self.token_dir = os.path.join(self.root, "skein-mon-stream")
        os.mkdir(self.token_dir, 0o700)
        self.token = os.path.join(self.token_dir, "token")
        with open(self.token, "w") as fh:
            fh.write("skm_" + "T" * 43)
        os.chmod(self.token, 0o600)
        self.env = {"HOME": self.root, "XDG_STATE_HOME": os.path.join(self.root, "state")}
        self.journal = RUNNER.Journal(self.token, ISSUE, secrets=["skm_" + "T" * 43], env=self.env)

    def output(self, limits, method, clock=None, out=None):
        clock = clock or FakeClock()
        pacer = RUNNER.Pacer(RUNNER.StreamLimits(limits), clock=clock, sleep=clock.sleep)
        return RUNNER.StreamOutput(RUNNER.StreamLimits(limits), self.journal, method,
                                   out=out or Out(clock), pacer=pacer, issue=ISSUE)

    def journal_lines(self):
        try:
            with open(self.journal.path) as fh:
                return [json.loads(l) for l in fh if l.strip()]
        except FileNotFoundError:
            return []

    def cycle(self, executor, output, method, env=None):
        """One run of the loop until its stop; returns the stop, after
        finish() printed its line through the output. env goes to the loop
        (its deferred tails)."""
        doc = {"method": method, "preflightId": PREFLIGHT_ID}
        with mock.patch.object(RUNNER.time, "sleep", lambda s: None):
            try:
                RUNNER.run_stream_loop(executor, "http://poll.test", "skm_x", ISSUE, "", self.token, doc, output,
                                       env=env)
            except RUNNER.Stop as stop:
                code = RUNNER.finish(stop, ISSUE, self.token, write=output.stop_line)
                return stop, code
        raise AssertionError("the loop returned")

    def stepped_cycle(self, executor, output, method, clock):
        """cycle() on the stepped clock (stepped); returns the stop, the exit
        code and what the run wrote to stderr."""
        doc = {"method": method, "preflightId": PREFLIGHT_ID}
        err = io.StringIO()
        with stepped(clock), mock.patch("sys.stderr", err):
            try:
                RUNNER.run_stream_loop(executor, "http://poll.test", "skm_x", ISSUE, "", self.token, doc, output)
            except RUNNER.Stop as stop:
                code = RUNNER.finish(stop, ISSUE, self.token, write=output.stop_line)
                return stop, code, err.getvalue()
        raise AssertionError("the loop returned")

    def state_bytes(self):
        """The state file as it is on disk, or None without one."""
        try:
            with open(RUNNER.state_file_path(self.token), "rb") as fh:
                return fh.read()
        except FileNotFoundError:
            return None

    def access_lost(self):
        """The journal lines that gave an event "access lost"."""
        return [l for l in self.journal_lines()
                if l.get("event") == "delivery" and l.get("status") == RUNNER.OUTCOME_ACCESS_LOST]


# The seeds of the state a transient 403 must leave as it is: the rest of a
# page an exit-on-event cycle kept, or the outcomes of a page fixed before.
# Each: (name, seed(box), the answers after the failure series, the events
# delivered after it, the query of the poll after the first valid page).
SEED_CURSOR = {"ts": "2026-01-01T00:00:01Z", "id": 1}


def seed_rest(box):
    RUNNER.save_remainder(box.token, SEED_CURSOR, [event(5), event(6)], page([], 6)["cursor"], False)


def seed_outcome(box):
    RUNNER.save_page_outcomes(box.token, SEED_CURSOR, {"3": "queued"}, set(), {"3"})


SEEDS = (
    # The valid poll only keeps the access boundary: the kept rest goes
    # first, then the poll after its cursor.
    ("kept rest", seed_rest, [page([1], 1), page([7], 7)], [5, 6, 7], "since_id=6"),
    ("fixed outcome", seed_outcome, [page([4], 4), page([5], 5)], [4, 5], "since_id=4"),
)


def size(text, unit="chars"):
    """The length of a line in the unit of a limit, counted here: characters
    (code points) or UTF-8 bytes."""
    return len(text.encode("utf-8")) if unit == "bytes" else len(text)


# The reference of a shortened service line (US-10 "Service lines within
# the limit": long fields become a "see journal" reference).
SEE_JOURNAL = "see journal"


class LimitsTest(unittest.TestCase):
    """Matrix row #40 (US-10 "Service lines within the limit", SC-003 "a batch
    longer than the limit")."""

    def test_service_lines_keep_to_the_line_limit(self):
        box = Box(self)
        bare = {"event": "degraded", "cause": "poll_failing"}
        line = dict(bare, preflightId=17, issue=ISSUE, action="Привет 😀", details="retry later")
        shortened = dict(line, action=SEE_JOURNAL)
        shapes = ((line, line["action"]), (shortened, SEE_JOURNAL), (bare, None))
        for shape, action in shapes:
            wire = json.dumps(shape, ensure_ascii=False, separators=(",", ":"))
            limit = size(wire, "bytes")
            with self.subTest(limit=limit):
                out = Out()
                box.output({"line": {"max": limit, "unit": "bytes"}}, "stream", out=out).lifecycle(line)
                (_, text), = out.writes
                self.assertLessEqual(size(text.rstrip("\n"), "bytes"), limit)
                emitted = json.loads(text)
                self.assertEqual(emitted["event"], "degraded")
                self.assertEqual(emitted["cause"], "poll_failing")
                self.assertEqual(emitted.get("action"), action)
                self.assertEqual(emitted.get("preflightId"), shape.get("preflightId"))
                self.assertEqual(emitted.get("issue"), shape.get("issue"))
                self.assertEqual(emitted.get("details"), shape.get("details"))
        journal_size = len(box.journal_lines())
        too_small = size(json.dumps(bare, separators=(",", ":")), "bytes") - 1
        out = Out()
        box.output({"line": {"max": too_small, "unit": "bytes"}}, "stream", out=out).lifecycle(line)
        self.assertEqual(out.writes, [])
        # The suppressed output still adds its original line to the journal.
        (record,) = box.journal_lines()[journal_size:]
        self.assertEqual({key: record[key] for key in line}, line)

    def test_shortened_service_line_still_counts_retained_unicode_in_bytes(self):
        box = Box(self)
        bare = {"event": "degraded", "cause": "poll_failing"}
        line = dict(bare, details="details " * 40, action="Réessai")
        shortened = dict(line, details=SEE_JOURNAL)
        wire = json.dumps(shortened, ensure_ascii=False, separators=(",", ":"))
        limit = size(wire, "bytes")
        out = Out()
        box.output({"line": {"max": limit, "unit": "bytes"}}, "stream", out=out).lifecycle(line)
        self.assertEqual(out.lines(), [shortened])
        out = Out()
        box.output({"line": {"max": limit - 1, "unit": "bytes"}}, "stream", out=out).lifecycle(line)
        self.assertEqual(out.lines(), [bare])

    def test_an_event_that_does_not_fit_gets_a_stand_in_or_only_the_journal(self):
        box = Box(self)
        huge = dict(event(9), entity={"id": "x" * 300})
        out = Out()
        output = box.output({"line": {"max": 250, "unit": "chars"}}, "stream", out=out)
        done = RUNNER.print_events(output, [huge], False, None)
        self.assertEqual(done, [huge])
        (stub,) = out.lines()
        self.assertEqual(stub, {"event": "notification_unfit", "action": "see journal"})
        # A limit too small even for the stand-in: only the journal.
        out = Out()
        output = box.output({"line": {"max": 20, "unit": "chars"}}, "stream", out=out)
        self.assertEqual(RUNNER.print_events(output, [huge], False, None), [huge])
        self.assertEqual(out.writes, [])
        unfit = [l for l in box.journal_lines() if l.get("notificationId") == 9 and l.get("status") == "unfit"]
        self.assertEqual(len(unfit), 2)

    def test_events_beyond_a_batch_go_into_the_next_one_and_into_the_journal(self):
        box = Box(self)
        out = Out()
        output = box.output({"line": {"max": 400, "unit": "chars"}, "batch": {"max": 2, "unit": "lines"}},
                            "stream", out=out)
        executor = FakeExecutor([page([1, 2, 3, 4, 5], 5)])
        stop, _ = box.cycle(executor, output, "stream")
        self.assertEqual(stop.reason, "token_expired")
        batches = [[json.loads(l) for l in t.splitlines()] for _, t in out.writes]
        events = [b for b in batches if b[0]["event"] == "notification"]
        self.assertEqual([[l["notification"]["commentId"] for l in b] for b in events], [["c-1", "c-2"], ["c-3", "c-4"], ["c-5"]])
        printed = [l["notificationId"] for l in box.journal_lines()
                   if l.get("event") == "delivery" and l.get("status") == "printed"]
        self.assertEqual(printed, [1, 2, 3, 4, 5])
        # The next poll goes on from the cursor of the whole page.
        self.assertIn("since_id=5", executor.urls[1])

    def test_a_full_exit_on_event_cycle_with_the_short_delivered_line(self):
        box = Box(self)
        # A limit that leaves the delivered line only its event and reason
        # (and the events only the journal).
        limits = {"line": {"max": 50, "unit": "chars"}}
        out = Out()
        stop, code = box.cycle(FakeExecutor([page([1], 1)]), box.output(limits, "exit-on-event", out=out),
                               "exit-on-event")
        self.assertEqual((stop.reason, code), ("delivered", 0))
        self.assertEqual(out.lines(), [{"event": "paused", "reason": "delivered"}])
        # The same working command again: the poll goes on from the cursor.
        executor = FakeExecutor([page([2], 2)])
        stop, _ = box.cycle(executor, box.output(limits, "exit-on-event"), "exit-on-event")
        self.assertIn("since_id=1", executor.urls[0])
        self.assertEqual(stop.reason, "delivered")
        unfit = [l["notificationId"] for l in box.journal_lines() if l.get("status") == "unfit"]
        self.assertEqual(unfit, [1, 2])
        self.assertTrue(os.path.exists(box.token), "the token was not kept")


class JournalDown(object):
    """The journal of a box refusing its first `failures` writes."""

    def __init__(self, box, failures):
        self.left = failures
        self.real_delivery = box.journal.delivery
        self.real_lifecycle = box.journal.lifecycle
        box.journal.delivery = self.delivery
        box.journal.lifecycle = self.lifecycle

    def _gate(self):
        if self.left > 0:
            self.left -= 1
            raise RUNNER.JournalUnavailable("write_failed", "/journal")

    def delivery(self, *args, **kwargs):
        self._gate()
        return self.real_delivery(*args, **kwargs)

    def lifecycle(self, *args, **kwargs):
        self._gate()
        return self.real_lifecycle(*args, **kwargs)


class JournalUnavailableTest(unittest.TestCase):
    """Review finding C1 of wave 6: an event whose only carrier is the
    journal has no outcome while the journal refuses it (US-10, the
    journal_unavailable degraded line of "Runner stdout lines")."""

    LONG = dict(event(9), entity={"id": "x" * 300})

    def unfit_records(self, box, nid):
        return [l for l in box.journal_lines() if l.get("notificationId") == nid and l.get("status") == "unfit"]

    def test_a_journal_only_event_waits_for_the_journal_and_the_cursor_stays(self):
        for method in ("stream", "exit-on-event"):
            with self.subTest(method=method):
                box = Box(self)
                JournalDown(box, 1)
                out = Out()
                # 20 chars: neither the event nor its stand-in fit, the
                # journal is its only carrier.
                executor = FakeExecutor([page([9], 9), page([9], 9)])
                executor.answers[0]["notifications"] = [self.LONG]
                executor.answers[1]["notifications"] = [self.LONG]
                limits = {"line": {"max": 60, "unit": "chars"}}
                stop, _ = box.cycle(executor, box.output(limits, method, out=out), method)
                # The first page did not move the cursor: the second poll asks
                # from the same place (the first poll of a new token has none).
                self.assertNotIn("since_id", executor.urls[1])
                lines = out.lines()
                self.assertEqual(lines[0], {"event": "degraded", "cause": "journal_unavailable"})
                self.assertEqual(lines[1]["event"], "recovered")
                self.assertEqual(len(self.unfit_records(box, 9)), 1)
                if method == "stream":
                    self.assertIn("since_id=9", executor.urls[2])
                    self.assertEqual(stop.reason, "token_expired")
                else:
                    self.assertEqual(stop.reason, "delivered")
                    self.assertEqual(RUNNER.load_cursor(box.token)["id"], 9)

    def test_a_stand_in_is_printed_only_after_its_journal_record(self):
        box = Box(self)
        JournalDown(box, 1)
        out = Out()
        output = box.output({"line": {"max": 250, "unit": "chars"}}, "stream", out=out)
        self.assertEqual(RUNNER.print_events(output, [self.LONG], False, None), [])
        self.assertEqual([l["event"] for l in out.lines()], ["degraded"])
        self.assertEqual(self.unfit_records(box, 9), [])
        # The journal is back: the record, then the stand-in that points at it.
        self.assertEqual(RUNNER.print_events(output, [self.LONG], False, None), [self.LONG])
        self.assertEqual([l["event"] for l in out.lines()], ["degraded", "recovered", "notification_unfit"])
        self.assertEqual(len(self.unfit_records(box, 9)), 1)

    def test_a_printed_event_whose_copy_fails_is_delivered_once(self):
        box = Box(self)
        JournalDown(box, 1)
        out = Out()
        output = box.output({"line": {"max": 400, "unit": "chars"}}, "stream", out=out)
        self.assertEqual(RUNNER.print_events(output, [event(1)], False, None), [event(1)])
        events = [l["event"] for l in out.lines()]
        self.assertEqual(events, ["notification", "degraded"])

    def test_a_failed_lifecycle_write_reports_the_outage_and_then_its_duration(self):
        box = Box(self)
        clock = FakeClock()
        out = Out(clock)
        output = box.output(None, "stream", clock=clock, out=out)
        line = {"event": "degraded", "cause": "poll_failing", "issue": ISSUE, "lastStatus": 503}
        failure = RUNNER.JournalUnavailable("write_failed", box.journal.path)
        self.assertFalse(output.journal_down())
        with mock.patch.object(box.journal, "lifecycle", side_effect=failure), \
                mock.patch("sys.stderr", io.StringIO()) as errors:
            output.lifecycle(line)
            output.lifecycle(line)
        self.assertTrue(output.journal_down())
        self.assertEqual(errors.getvalue().count("write_failed"), 1)
        (outage,) = [row for row in out.lines() if row.get("cause") == "journal_unavailable"]
        self.assertEqual((outage["event"], outage["issue"]), ("degraded", ISSUE))
        self.assertIn(ISSUE, outage["action"])
        self.assertIn("preflight", outage["action"].lower())

        clock.sleep(13.5)
        output.lifecycle(line)

        self.assertFalse(output.journal_down())
        (recovered,) = [row for row in out.lines() if row["event"] == "recovered"]
        self.assertEqual(recovered, {"event": "recovered", "cause": "journal_unavailable",
                                     "issue": ISSUE, "failedForSec": 13})
        original, recovery = box.journal_lines()
        for key, value in line.items():
            self.assertEqual(original[key], value)
        for key, value in recovered.items():
            self.assertEqual(recovery[key], value)


class StateUnavailableTest(unittest.TestCase):
    """Review finding C2 of wave 6: a state that cannot be written holds the
    run; the cursor in memory does not move past it and exit-on-event does
    not print delivered for an unsaved cycle."""

    def failing_save(self, failures):
        real = RUNNER.save_cursor
        left = [failures]

        def save(token_file, cursor):
            if left[0] > 0:
                left[0] -= 1
                raise OSError(28, "No space left on device")
            real(token_file, cursor)
        return mock.patch.object(RUNNER, "save_cursor", save)

    def test_stream_holds_until_the_cursor_is_saved(self):
        box = Box(self)
        out = Out()
        # The second answer is the liveness poll of the hold: not delivered.
        executor = FakeExecutor([page([1], 1), page([1, 2], 2)])
        with self.failing_save(1):
            stop, _ = box.cycle(executor, box.output(None, "stream", out=out), "stream")
        self.assertEqual(stop.reason, "token_expired")
        self.assertEqual([(l["event"], l.get("cause")) for l in out.lines()],
                         [("notification", None), ("degraded", "state_unavailable"),
                          ("recovered", "state_unavailable"), ("closed", None)])
        # The hold polled at the saved place (none: a new token) with the
        # monitor's token, the run went on from the saved cursor.
        self.assertNotIn("since_id", executor.urls[1])
        self.assertIn("since_id=1", executor.urls[2])
        self.assertEqual(executor.tokens, ["skm_x", "skm_x", "skm_x"])

    def test_exit_on_event_prints_delivered_only_for_a_saved_cycle(self):
        box = Box(self)
        out = Out()
        executor = FakeExecutor([page([1], 1), page([1], 1), page([1], 1)])
        with self.failing_save(2):
            stop, code = box.cycle(executor, box.output(None, "exit-on-event", out=out), "exit-on-event")
        self.assertEqual((stop.reason, code), ("delivered", 0))
        self.assertEqual([l["event"] for l in out.lines()], ["notification", "degraded", "recovered", "paused"])
        self.assertEqual(RUNNER.load_cursor(box.token)["id"], 1)

    def test_a_lost_access_ends_the_hold(self):
        box = Box(self)
        out = Out()
        executor = FakeExecutor([page([1], 1), 403])
        with self.failing_save(5):
            stop, _ = box.cycle(executor, box.output(None, "exit-on-event", out=out), "exit-on-event")
        self.assertEqual(stop.reason, "visibility_lost")
        self.assertNotIn("delivered", [l.get("reason") for l in out.lines()])

    def test_an_access_refusal_during_the_hold_stops_without_a_second_poll(self):
        for status, reason in ((401, "token_expired"), (403, "visibility_lost")):
            with self.subTest(status=status):
                save = mock.Mock(side_effect=OSError("state unavailable"))
                output = mock.Mock()
                report_lost = mock.Mock()
                poll = mock.Mock(side_effect=[(status, None, None, reason),
                                              AssertionError("polled after access was lost")])
                with mock.patch.object(RUNNER, "poll_once", poll), mock.patch.object(RUNNER.time, "sleep"):
                    with self.assertRaises(RUNNER.Stop) as stopped:
                        RUNNER._save_or_hold(save, "token-file", (), output, None, "https://poll.test",
                                             "skm_test", None, "", ISSUE, on_access_lost=report_lost)
                self.assertEqual((stopped.exception.status, stopped.exception.reason), (status, reason))
                self.assertTrue(stopped.exception.delete_token)
                self.assertEqual(poll.call_count, 1)
                ((loss,),) = [call[0] for call in report_lost.call_args_list]
                self.assertEqual((loss.reason, loss.status), (reason, status))


class TransientEdge403Test(unittest.TestCase):
    """Matrix rows 18 (its JournalSink run), 20, 21 and 22 (D-4, SC-002,
    SC-004, INV-3): a 403 an edge answers without the visibility-lost sign
    is a transient failure on poll paths 1-4. No stop, no "access lost";
    the token, the cursor, a kept rest and fixed outcomes stay; the working
    loops say degraded poll_failing once after the threshold and recovered
    after the first page, which delivers the events after the cursor once."""

    SERIES = 8

    def watch(self, box, last):
        """on_request recording, before every answer from the second to
        last, what the series changed of the token, the state and the
        outcomes; the test asserts the record empty."""
        seeded = box.state_bytes()
        problems = []

        def check(n):
            if not 2 <= n <= last:
                return
            if not os.path.exists(box.token):
                problems.append((n, "token gone"))
            if box.state_bytes() != seeded:
                problems.append((n, "state changed", box.state_bytes()))
            if box.access_lost():
                problems.append((n, "access lost", box.access_lost()))
        return check, problems

    def assert_one_degraded_then_recovered(self, lines):
        degraded = [l for l in lines if l.get("event") == "degraded"]
        self.assertEqual([(l["cause"], l["lastStatus"]) for l in degraded], [("poll_failing", 403)], lines)
        # Only once the series outlasted the threshold.
        self.assertGreater(degraded[0]["failingForSec"], STALL)
        recovered = [l for l in lines if l.get("event") == "recovered"]
        self.assertEqual(len(recovered), 1, lines)
        self.assertNotIn("cause", recovered[0])
        self.assertLess(lines.index(degraded[0]), lines.index(recovered[0]))

    def assert_same_cursor(self, executor, query):
        # Every poll of the series and the first valid one asked at the
        # seeded cursor; the poll after the page asked after it.
        series = executor.urls[:self.SERIES + 1]
        self.assertEqual(set(series), {series[0]})
        self.assertIn("since_id=1", series[0])
        self.assertIn(query, executor.urls[self.SERIES + 1])

    def assert_no_marker(self, *texts):
        for text in texts:
            self.assertNotIn(EDGE_MARKER, text)

    def test_path1_a_journal_monitor_rides_out_a_series(self):
        # Row 18, the JournalSink run of work(); the legacy run is in
        # monitor_runner_test.py (TransientEdge403Test).
        for name, seed, after, delivered, query in SEEDS:
            with self.subTest(seed=name):
                box = Box(self)
                seed(box)
                check, problems = self.watch(box, self.SERIES + 1)
                executor = FakeExecutor([edge_403()] * self.SERIES + after, on_request=check)
                sink = RUNNER.JournalSink(box.journal, "journal", None, box.env)
                err = io.StringIO()
                clock = StepTime()
                with stepped(clock), mock.patch("sys.stderr", err):
                    with self.assertRaises(RUNNER.Stop) as caught:
                        RUNNER.work(executor, "http://poll.test", "skm_x", ISSUE, "", box.token, sink=sink)
                # The executor's answers ran out: 401.
                self.assertEqual(caught.exception.reason, "token_expired")
                self.assertEqual(problems, [])
                lines = box.journal_lines()
                self.assert_one_degraded_then_recovered(lines)
                self.assert_same_cursor(executor, query)
                # One line with the status 403 for every failure, its wait
                # growing to the ceiling; nothing of the body.
                self.assertEqual((RUNNER.POLL_INTERVAL_SEC, RUNNER.BACKOFF_CEILING_SEC, self.SERIES), (1, 10, 8))
                self.assertEqual(clock.sleeps[:self.SERIES], SERIES_WAITS)
                failures = [l for l in err.getvalue().splitlines() if "failure" in l]
                self.assertEqual(len(failures), self.SERIES, failures)
                for line, wait in zip(failures, SERIES_WAITS):
                    self.assertIn("status=403", line)
                    self.assertIn("%.1fs" % wait, line)
                self.assert_no_marker(err.getvalue(), json.dumps(lines))
                # The only line about the series is degraded; no outcome but
                # the delivery of the events after the cursor, once each.
                self.assertEqual([l["notificationId"] for l in lines if l.get("event") == "delivery"], delivered)

    def test_path2_a_stream_monitor_rides_out_a_series(self):
        # Row 20, stream.
        for name, seed, after, delivered, query in SEEDS:
            with self.subTest(seed=name):
                box = Box(self)
                seed(box)
                check, problems = self.watch(box, self.SERIES + 1)
                executor = FakeExecutor([edge_403()] * self.SERIES + after, on_request=check)
                out = Out()
                clock = StepTime()
                stop, _, err = box.stepped_cycle(executor, box.output(None, "stream", out=out), "stream", clock)
                self.assertEqual(stop.reason, "token_expired")
                self.assertEqual(problems, [])
                lines = out.lines()
                self.assert_one_degraded_then_recovered(lines)
                self.assert_same_cursor(executor, query)
                # The wait grows to the ceiling; this path writes no stderr.
                self.assertEqual((RUNNER.POLL_INTERVAL_SEC, RUNNER.BACKOFF_CEILING_SEC, self.SERIES), (1, 10, 8))
                self.assertEqual(clock.sleeps[:self.SERIES], SERIES_WAITS)
                self.assertEqual(err, "")
                self.assert_no_marker("".join(t for _, t in out.writes), json.dumps(box.journal_lines()))
                self.assertEqual([l["notification"]["commentId"] for l in lines if l["event"] == "notification"],
                                 ["c-%d" % i for i in delivered])
                self.assertEqual(box.access_lost(), [])

    def test_path2_an_event_printed_before_the_series_is_not_printed_again(self):
        # Row 20, stream: event 1 printed by this process before the series
        # comes again on the page after it, beside a new event 2; the ids
        # this process gave an outcome keep it from a second print.
        box = Box(self)
        executor = FakeExecutor([page([1], 1)] + [edge_403()] * self.SERIES + [page([1, 2], 2)])
        out = Out()
        stop, _, err = box.stepped_cycle(executor, box.output(None, "stream", out=out), "stream", StepTime())
        self.assertEqual(stop.reason, "token_expired")
        self.assertEqual([l["notification"]["commentId"] for l in out.lines() if l["event"] == "notification"],
                         ["c-1", "c-2"])
        self.assertEqual([l["notificationId"] for l in box.journal_lines() if l.get("event") == "delivery"], [1, 2])
        # The series and the page after it asked after event 1.
        for url in executor.urls[1:self.SERIES + 2]:
            self.assertIn("since_id=1", url)
        self.assertEqual(err, "")

    def test_path2_exit_on_event_keeps_the_service_line_in_the_journal(self):
        # Row 20, exit-on-event: the line limit leaves room for the delivered
        # line only, so degraded goes to the journal alone.
        limit = len(RUNNER.lifecycle_line({"event": "paused", "reason": "delivered"}))
        degraded = {"event": "degraded", "cause": "poll_failing", "issue": ISSUE, "lastStatus": 403}
        self.assertIsNone(RUNNER.lifecycle_line(degraded, limit), "the limit must not take the degraded line")
        box = Box(self)
        check, problems = self.watch(box, self.SERIES + 1)
        executor = FakeExecutor([edge_403()] * self.SERIES + [page([1], 1)], strict=True, on_request=check)
        out = Out()
        output = box.output({"line": {"max": limit, "unit": "chars"}}, "exit-on-event", out=out)
        stop, code, err = box.stepped_cycle(executor, output, "exit-on-event", StepTime())
        self.assertEqual((stop.reason, code), ("delivered", 0))
        self.assertEqual(problems, [])
        self.assertNotIn("degraded", [l["event"] for l in out.lines()])
        self.assertEqual(out.lines()[-1], {"event": "paused", "reason": "delivered"})
        journal = box.journal_lines()
        self.assert_one_degraded_then_recovered(journal)
        self.assertEqual([l["notificationId"] for l in journal if l.get("event") == "delivery"], [1])
        self.assertEqual(err, "")
        self.assert_no_marker("".join(t for _, t in out.writes), json.dumps(journal))
        self.assertTrue(os.path.exists(box.token))
        self.assertEqual(RUNNER.load_cursor(box.token)["id"], 1)

    def test_path3_a_transient_403_at_the_boundary_holds_the_batch_back(self):
        # Row 21: the batch after the pace pause waits for a fresh poll; a
        # 403 without the sign is not one. The state holds the rest of a
        # page (events 5 and 6) at cursor 1; the pages of the polls differ
        # from it, so a rest taken again from a page would show.
        box = Box(self)
        seed_rest(box)
        seeded = box.state_bytes()
        clock = FakeClock()
        out = Out(clock)
        snapshots = {}

        def check(n):
            if n in (2, 3):
                snapshots[n] = {"printed": [l["notification"]["commentId"] for l in out.lines()
                                            if l["event"] == "notification"],
                                "state": box.state_bytes(), "journal": box.journal_lines()}
        # The answers by the cursor asked: at cursor 1 a page, the 403, then
        # another page for every later poll (each only keeps the boundary
        # of the rest); after the rest (cursor 6) event 7; after it (cursor
        # 7) nothing new. The tenth poll is answered 401.
        executor = ByCursor({"1": [page([9], 9), edge_403(), page([8], 8)], "6": [page([7], 7)],
                             "7": [page([], 7)]}, last=10, on_request=check)
        err = io.StringIO()
        with mock.patch("sys.stderr", err):
            stop, _ = box.cycle(executor, box.output(BoundaryAfterThePaceTest.LIMITS, "stream", clock=clock, out=out),
                                "stream")
        self.assertEqual(stop.reason, "token_expired")
        # The boundary poll answered 403: the batch did not go, the
        # freshness was not renewed by it, and the state and the journal
        # are as they were before its answer.
        self.assertEqual(snapshots[2]["printed"], ["c-5"])
        self.assertEqual(snapshots[3], snapshots[2])
        self.assertEqual(snapshots[3]["state"], seeded)
        # The next round's page only kept the boundary: the held event 6
        # went first, then the page after the rest's cursor; the pages that
        # kept the boundary gave nothing.
        self.assertEqual([l["notification"]["commentId"] for l in out.lines() if l["event"] == "notification"],
                         ["c-5", "c-6", "c-7"])
        # Every poll asked at cursor 1 until the rest went, then after it.
        asked = [executor.since(url) for url in executor.urls]
        first_after = asked.index("6")
        self.assertEqual(set(asked[:first_after]), {"1"})
        self.assertGreaterEqual(first_after, 3)
        self.assertEqual(len(executor.urls), 10)
        # No line about the 403 anywhere.
        self.assertEqual([l["event"] for l in out.lines() if l["event"] in ("degraded", "recovered")], [])
        journal = box.journal_lines()
        self.assertEqual([l for l in journal if l.get("event") in ("degraded", "recovered")], [])
        self.assertEqual(box.access_lost(), [])
        self.assertEqual(err.getvalue(), "")
        self.assert_no_marker("".join(t for _, t in out.writes), json.dumps(journal))

    def failing_save(self, failures):
        real = RUNNER.save_cursor
        left = [failures]

        def save(token_file, cursor):
            if left[0] > 0:
                left[0] -= 1
                raise OSError(28, "No space left on device")
            real(token_file, cursor)
        return mock.patch.object(RUNNER, "save_cursor", save)

    def test_path4_a_transient_403_in_the_hold_keeps_holding(self):
        # Row 22: the hold polls the boundary at the saved cursor; a 403
        # without the sign leaves it holding, the write then comes back. The
        # state already holds the rest of a page (events 5 and 6) at cursor
        # 1; the write of the cursor after them fails twice.
        box = Box(self)
        seed_rest(box)
        seeded = box.state_bytes()
        out = Out()
        snapshots = {}

        def check(n):
            if n in (2, 3):
                snapshots[n] = {"state": box.state_bytes(), "token": os.path.exists(box.token),
                                "lost": box.access_lost(), "journal": box.journal_lines(),
                                "events": [l["event"] for l in out.lines()]}
        executor = FakeExecutor([page([9], 9), edge_403(), page([8], 8)], strict=True, on_request=check)
        err = io.StringIO()
        with self.failing_save(2), mock.patch("sys.stderr", err):
            stop, code = box.cycle(executor, box.output(None, "exit-on-event", out=out), "exit-on-event")
        # In the hold, before the 403 and after it: the stored rest and
        # cursor, the token and the journal as they were.
        self.assertEqual(snapshots[2]["events"], ["notification", "notification", "degraded"])
        self.assertEqual(snapshots[3], snapshots[2])
        self.assertEqual(snapshots[3]["state"], seeded)
        self.assertTrue(snapshots[3]["token"])
        self.assertEqual(snapshots[3]["lost"], [])
        for url in executor.urls:
            self.assertIn("since_id=1", url)
        self.assertEqual((stop.reason, code), ("delivered", 0))
        self.assertEqual([(l["event"], l.get("cause")) for l in out.lines()],
                         [("notification", None), ("notification", None), ("degraded", "state_unavailable"),
                          ("recovered", "state_unavailable"), ("paused", None)])
        self.assertEqual([l["notification"]["commentId"] for l in out.lines() if l["event"] == "notification"],
                         ["c-5", "c-6"])
        journal = box.journal_lines()
        self.assertEqual([(l["event"], l.get("cause")) for l in journal if l.get("event") in ("degraded", "recovered")],
                         [("degraded", "state_unavailable"), ("recovered", "state_unavailable")])
        # The write came back: the cursor after the rest, the rest gone.
        self.assertEqual(RUNNER.load_cursor(box.token)["id"], 6)
        self.assertIsNone(RUNNER.load_remainder(box.token, RUNNER.load_cursor(box.token)))
        self.assertEqual(box.access_lost(), [])
        # Only the line of the state; nothing about the 403.
        self.assertEqual(len(err.getvalue().splitlines()), 1, err.getvalue())
        self.assertIn("cannot save the monitor state", err.getvalue())
        self.assert_no_marker(err.getvalue(), "".join(t for _, t in out.writes))


class LimitedStopWriterTest(unittest.TestCase):
    def test_an_early_stop_uses_the_stream_line_budget(self):
        required = {"event": "paused", "reason": "stopped"}
        line = dict(required, action="проверь журнал " * 20)
        max_bytes = size(RUNNER.lifecycle_line(required), "bytes")
        for method in (RUNNER.METHOD_STREAM, RUNNER.METHOD_EXIT_ON_EVENT):
            with self.subTest(method=method):
                limits = {"line": {"max": max_bytes, "unit": "bytes"}}
                writer = RUNNER.limited_write({"method": method, "limits": limits})
                output = Out()
                with mock.patch.object(RUNNER.sys, "stdout", output):
                    writer(line)
                self.assertEqual(output.lines(), [required])
                self.assertEqual(size(output.writes[0][1].rstrip("\n"), "bytes"), max_bytes)

        tiny = {"line": {"max": max_bytes - 1, "unit": "bytes"}}
        writer = RUNNER.limited_write({"method": RUNNER.METHOD_STREAM, "limits": tiny})
        output = Out()
        with mock.patch.object(RUNNER.sys, "stdout", output):
            writer(line)
        self.assertEqual(output.writes, [])
        for doc in (None, {}, {"method": RUNNER.METHOD_DETACHED}):
            self.assertIsNone(RUNNER.limited_write(doc))

    def test_the_budget_counts_utf8_bytes(self):
        line = {"event": "paused", "reason": "stopped", "action": "ж" * 40}
        complete = RUNNER.lifecycle_line(line)
        cap = len(complete)
        self.assertGreater(size(complete, "bytes"), cap)
        limits = {"line": {"max": cap, "unit": "bytes"}}
        writer = RUNNER.limited_write({"method": RUNNER.METHOD_STREAM, "limits": limits})
        output = Out()
        with mock.patch.object(RUNNER.sys, "stdout", output):
            writer(line)
        self.assertEqual(output.lines(), [dict(line, action=SEE_JOURNAL)])


    def test_a_stop_by_lost_access_refers_to_a_record_the_journal_holds_within_its_unit(self):
        # Two characters outside the BMP: more units of UTF-16, and still
        # more bytes, than characters.
        name = "\U0001f600\U0001f600.jsonl"
        message = RUNNER.LostAccessMessage("token_expired", ISSUE, 1767355200, page([], 6)["cursor"], 401, name, {})
        line = RUNNER.LostAccessLine(message)
        reference = json.dumps(message.line("reference"), ensure_ascii=False, separators=(",", ":"))

        def early(limits, recorded, out):
            with mock.patch.object(RUNNER.sys, "stdout", out):
                RUNNER.limited_write({"method": "stream", "limits": limits}, *recorded)(line)

        def working(limits, recorded, out):
            box = Box(self)
            if not recorded:
                JournalDown(box, 9)
            with mock.patch("sys.stderr", io.StringIO()):
                box.output(limits, "stream", out=out).stop_line(line)
        for writer in (early, working):
            for unit, length in (("chars", len(reference)), ("bytes", len(reference.encode("utf-8"))),
                                 ("utf16", len(reference.encode("utf-16-le")) // 2)):
                for recorded, limit, named in (((True,), length, True), ((True,), length - 1, False),
                                               ((), length, False)):
                    with self.subTest(writer=writer.__name__, unit=unit, recorded=recorded, limit=limit - length):
                        out = Out()
                        writer({"line": {"max": limit, "unit": unit}}, recorded, out)
                        printed = [l for l in out.lines() if l["event"] == "closed"]
                        self.assertEqual([l["reason"] for l in printed], ["token_expired"])
                        self.assertEqual(name in printed[0].get("action", ""), named)

    def test_the_stop_line_shows_no_secret_of_the_monitor(self):
        secret = "s3cr3t-value"
        message = RUNNER.LostAccessMessage("token_expired", ISSUE + "-" + secret, 1767355200, None, 401, "j.jsonl", {})
        out = Out()
        output = Box(self).output(None, "stream", out=out)
        output.secrets = [secret]
        output.stop_line(RUNNER.LostAccessLine(message))
        (line,) = out.lines()
        self.assertEqual(line["reason"], "token_expired")
        self.assertNotIn(secret, json.dumps(line))

    def test_the_warning_without_client_shows_no_secret_of_the_monitor(self):
        secret = "s3cr3t-value"
        issue = ISSUE + "-" + secret
        out = Out()
        with mock.patch("sys.stdout", out):
            self.assertTrue(RUNNER.StdoutSink(issue, [secret]).expiring(issue, "2026-01-02T12:00:00Z", None))
        (line,) = out.lines()
        self.assertEqual((line["event"], line["endsAt"]), ("token_expiring", "2026-01-02T12:00:00Z"))
        self.assertIn("skein_get_monitor_script(", line["action"])
        self.assertNotIn(secret, json.dumps(line))


class AccessLostInTheHoldTest(unittest.TestCase):
    """Review of wave 8, row 9: lost access while the rest of a page cannot
    be saved gives every event without an outcome "access lost" without the
    preview - the unprinted ones and the rest the state already keeps -
    before the token goes."""

    LIMITS = {"line": {"max": 400, "unit": "chars"}, "batch": {"max": 700, "unit": "bytes"}}

    def test_a_401_in_the_hold_closes_the_stored_and_the_waiting_events(self):
        # Matrix row 30: 401 and Skein's 403 (with a member beside the sign
        # too) in the hold alike.
        for name, refusal, status, reason in TERMINAL:
            with self.subTest(answer=name):
                box = Box(self)
                answer = page(list(range(1, 9)), 8)
                for n in answer["notifications"]:
                    n["bodyPreview"] = "привет " * 10
                first = Out()
                stop, _ = box.cycle(FakeExecutor([answer]), box.output(self.LIMITS, "exit-on-event", out=first),
                                    "exit-on-event")
                self.assertEqual(stop.reason, "delivered")
                printed = [l["notification"]["commentId"] for l in first.lines() if l["event"] == "notification"]
                self.assertIsNotNone(RUNNER.load_remainder(box.token, RUNNER.load_cursor(box.token)))

                def refuse(*args):
                    raise OSError(28, "No space left on device")
                second = Out()
                with mock.patch.object(RUNNER, "save_remainder", refuse):
                    stop, _ = box.cycle(FakeExecutor([answer, refusal]),
                                        box.output(self.LIMITS, "exit-on-event", out=second), "exit-on-event")
                self.assertEqual((stop.reason, stop.status), (reason, status))
                self.assertEqual(second.lines()[-1]["reason"], reason)
                printed += [l["notification"]["commentId"] for l in second.lines() if l["event"] == "notification"]
                self.assertLess(len(printed), 8)
                lost = [l for l in box.journal_lines()
                        if l.get("event") == "delivery" and l.get("status") == RUNNER.OUTCOME_ACCESS_LOST]
                self.assertEqual(sorted(l["notificationId"] for l in lost),
                                 [i for i in range(1, 9) if "c-%d" % i not in printed])
                self.assertFalse(any("bodyPreview" in l for l in lost))
                self.assertEqual(set((l["method"], l["reason"]) for l in lost), {("exit-on-event", reason)})
                self.assertFalse(os.path.exists(box.token))

    @unittest.skipUnless(os.name == "posix", "the POSIX file lock")
    def test_the_events_the_state_never_took_go_to_the_tail_when_the_journal_refuses(self):
        # The state takes nothing of the page; the wait for a ledger.lock of
        # another monitor is bounded.
        def refuse(*args):
            raise OSError(28, "No space left on device")
        for case in ("journal", "tail", "nothing"):
            with self.subTest(kept_by=case):
                box = Box(self)
                foreign = harness.ForeignLock(self, RUNNER.PosixPlatform, os.path.join(
                    RUNNER._ledger_root(box.env), RUNNER.LEDGER_LOCK_NAME))
                delivery = box.journal.delivery

                def deliver(n, status, **kwargs):
                    if case != "journal" and status == RUNNER.OUTCOME_ACCESS_LOST:
                        raise RUNNER.JournalUnavailable("write_failed", box.journal.path)
                    delivery(n, status, **kwargs)

                def on_request(n):
                    if n == 2 and case == "nothing":
                        foreign.take()
                out = Out()
                executor = FakeExecutor([page([1, 2, 3, 4], 4), 401], strict=True, on_request=on_request)
                with mock.patch.object(RUNNER, "save_remainder", refuse), \
                        mock.patch.object(box.journal, "delivery", deliver):
                    stop, _ = box.cycle(executor, box.output({"batch": {"max": 3, "unit": "lines"}}, "exit-on-event",
                                                             out=out), "exit-on-event", env=box.env)
                self.assertEqual(stop.reason, "token_expired")
                self.assertEqual([l["notification"]["commentId"] for l in out.lines() if l["event"] == "notification"],
                                 ["c-1", "c-2"])
                self.assertEqual(len(box.access_lost()), 2 if case == "journal" else 0)
                foreign.release()
                RUNNER.ledger_tails_at_start(box.env)
                self.assertEqual([(l["notificationId"], l["method"], l["reason"]) for l in box.access_lost()],
                                 [] if case == "nothing" else [(i, "exit-on-event", "token_expired") for i in (3, 4)])


class KeptRestAnyMethodTest(unittest.TestCase):
    """Review of wave 8, row 13: the rest of a page an exit-on-event cycle
    kept is taken first, from the state, whatever method the next preflight
    chose; the cursor then moves past its page."""

    def keep_rest(self, box):
        RUNNER.save_remainder(box.token, None, [event(5), event(6)], page([], 6)["cursor"], False)

    def journal_ids(self, box, status=None):
        return [l["notificationId"] for l in box.journal_lines()
                if l.get("event") == "delivery" and (status is None or l.get("status") == status)]

    def run_journal(self, box, executor):
        sink = RUNNER.JournalSink(box.journal, "journal", None, box.env)
        with mock.patch.object(RUNNER.time, "sleep", lambda s: None):
            with self.assertRaises(RUNNER.Stop) as caught:
                RUNNER.work(executor, "http://poll.test", "skm_x", ISSUE, "", box.token, sink=sink)
        return caught.exception

    def test_a_journal_monitor_takes_the_kept_rest(self):
        box = Box(self)
        self.keep_rest(box)
        executor = FakeExecutor([page([7], 7), 401], strict=True)
        stop = self.run_journal(box, executor)
        self.assertEqual(stop.reason, "token_expired")
        self.assertEqual(self.journal_ids(box), [5, 6])
        self.assertIn("since_id=6", executor.urls[1])
        self.assertEqual(executor.tokens, ["skm_x", "skm_x"])
        self.assertIsNone(RUNNER.load_remainder(box.token, page([], 6)["cursor"]))

    def test_a_stream_monitor_takes_the_kept_rest(self):
        box = Box(self)
        self.keep_rest(box)
        out = Out()
        executor = FakeExecutor([page([7], 7), 401])
        stop, _ = box.cycle(executor, box.output(None, "stream", out=out), "stream")
        self.assertEqual(stop.reason, "token_expired")
        self.assertEqual([l["notification"]["commentId"] for l in out.lines() if l["event"] == "notification"], ["c-5", "c-6"])
        self.assertIn("since_id=6", executor.urls[1])

    def test_lost_access_on_the_first_poll_closes_the_kept_rest(self):
        # Matrix row 26: 401 and Skein's 403 (with a member beside the sign
        # too) alike.
        # The lines name the method of the saved preflight and the reason of
        # the stop; with the journal down they go to the deferred tail of the
        # sink's environment and reach the journal at the next start.
        for name, answer, status, reason in TERMINAL:
            for journal_down in (False, True):
                with self.subTest(answer=name, journal_down=journal_down):
                    box = Box(self)
                    self.keep_rest(box)
                    RUNNER.save_preflight(box.token, {"version": RUNNER.PREFLIGHT_VERSION,
                                                      "preflightId": PREFLIGHT_ID, "method": "exit-on-event"})
                    if journal_down:
                        outage = RUNNER.JournalUnavailable("write_failed", box.journal.path)
                        with mock.patch.object(box.journal, "delivery", side_effect=outage):
                            stop = self.run_journal(box, FakeExecutor([answer], strict=True))
                        self.assertEqual(box.journal_lines(), [])
                        RUNNER.ledger_tails_at_start(box.env)
                    else:
                        stop = self.run_journal(box, FakeExecutor([answer], strict=True))
                    self.assertEqual((stop.reason, stop.status, stop.delete_token), (reason, status, True))
                    lost = [l for l in box.journal_lines() if l.get("event") == "delivery"]
                    self.assertEqual([(l["notificationId"], l["status"], l["method"], l["reason"]) for l in lost],
                                     [(n, RUNNER.OUTCOME_ACCESS_LOST, "exit-on-event", reason) for n in (5, 6)])
                    self.assertFalse(any("bodyPreview" in l for l in lost))
                    summaries = [(l["reason"], l["events"]) for l in box.journal_lines()
                                 if l.get("summary") == "stopped_journal_unavailable"]
                    self.assertEqual(summaries, [(reason, 2)] if journal_down else [])
                    written = []
                    RUNNER.finish(stop, ISSUE, box.token, write=written.append)
                    self.assertEqual([(l["event"], l["reason"], l["status"]) for l in written],
                                     [("closed", reason, status)])
                    self.assertFalse(os.path.exists(box.token))


class BoundaryAfterThePaceTest(unittest.TestCase):
    """Review of wave 8, row 14: a batch written after a pace pause longer
    than two poll intervals waits for a fresh poll; 401 or 403 there gives
    the events not printed yet access-lost without the preview."""

    LIMITS = {"line": {"max": 400, "unit": "chars"}, "batch": {"max": 1, "unit": "lines"},
              "rate": {"burst": 1, "intervalSec": 5}}

    def test_a_401_after_the_pause_stops_before_the_next_batch(self):
        # Matrix row 29: 401 and Skein's 403 (with a member beside the sign
        # too) at the boundary alike.
        for name, answer, status, reason in TERMINAL:
            with self.subTest(answer=name):
                box = Box(self)
                clock = FakeClock()
                out = Out(clock)
                executor = FakeExecutor([page([1, 2], 2), answer])
                stop, _ = box.cycle(executor, box.output(self.LIMITS, "stream", clock=clock, out=out), "stream")
                self.assertEqual((stop.reason, stop.status), (reason, status))
                self.assertEqual([l["notification"]["commentId"] for l in out.lines() if l["event"] == "notification"],
                                 ["c-1"])
                self.assertEqual([(l["event"], l.get("reason")) for l in out.lines()][-1], ("closed", reason))
                lost = [l for l in box.journal_lines()
                        if l.get("event") == "delivery" and l.get("status") == RUNNER.OUTCOME_ACCESS_LOST]
                self.assertEqual([(l["notificationId"], l["reason"]) for l in lost], [(2, reason)])
                self.assertFalse(any("bodyPreview" in l for l in lost))
                self.assertFalse(os.path.exists(box.token))
                # The boundary poll asked at the page's own cursor, with the
                # monitor's token.
                self.assertNotIn("since_id", executor.urls[1])
                self.assertEqual(executor.tokens, ["skm_x", "skm_x"])

    def test_a_refused_journal_at_the_boundary_defers_the_access_lost_lines(self):
        # The same boundary with a journal that takes no access-lost line:
        # the line goes to the deferred tail with its stop summary.
        for name, answer, status, reason in TERMINAL:
            with self.subTest(answer=name):
                box = Box(self)
                clock = FakeClock()
                out = Out(clock)
                executor = FakeExecutor([page([1, 2], 2), answer])
                write_delivery = box.journal.delivery

                def deliver(notification, outcome, *args, **kwargs):
                    if outcome == RUNNER.OUTCOME_ACCESS_LOST:
                        raise RUNNER.JournalUnavailable("write_failed", box.journal.path)
                    return write_delivery(notification, outcome, *args, **kwargs)

                with mock.patch.object(box.journal, "delivery", side_effect=deliver):
                    stop, _ = box.cycle(executor, box.output(self.LIMITS, "stream", clock=clock, out=out), "stream",
                                        env=box.env)
                self.assertEqual((stop.reason, stop.status), (reason, status))
                self.assertEqual(box.access_lost(), [])
                RUNNER.ledger_tails_at_start(box.env)
                self.assertEqual([(l["notificationId"], l["reason"]) for l in box.access_lost()], [(2, reason)])
                summary, = [l for l in box.journal_lines() if l.get("summary") == "stopped_journal_unavailable"]
                self.assertEqual((summary["reason"], summary["events"]), (reason, 1))
                self.assertFalse(os.path.exists(box.token))

    def test_a_fresh_poll_after_the_pause_lets_the_batch_go(self):
        box = Box(self)
        clock = FakeClock()
        out = Out(clock)
        executor = FakeExecutor([page([1, 2], 2), page([1, 2], 2), 401])
        stop, _ = box.cycle(executor, box.output(self.LIMITS, "stream", clock=clock, out=out), "stream")
        self.assertEqual([l["notification"]["commentId"] for l in out.lines() if l["event"] == "notification"], ["c-1", "c-2"])
        self.assertEqual(stop.reason, "token_expired")

    def test_an_access_refusal_stops_the_stream_before_another_poll(self):
        for status, reason in ((401, "token_expired"), (403, "visibility_lost")):
            with self.subTest(status=status):
                box = Box(self)
                out = Out()
                executor = FakeExecutor([])
                refusal = harness.skein_403() if status == 403 else {"status": status}
                executor.request = mock.Mock(side_effect=[refusal, AssertionError("polled after access loss")])
                stop, code = box.cycle(executor, box.output(None, "stream", out=out), "stream")
                self.assertEqual((stop.status, stop.reason, code), (status, reason, 0))
                self.assertEqual(executor.request.call_count, 1)
                self.assertEqual([(line["event"], line.get("reason")) for line in out.lines()], [("closed", reason)])


class ExitOnEventTest(unittest.TestCase):
    """Matrix row #41 (US-3 "the stdout guarantee", INV-11)."""

    def test_batch_flush_cursor_then_one_delivered_line(self):
        box = Box(self)
        ops = []
        out = Out(ops=ops)
        real_save = RUNNER.save_cursor

        def save(token_file, cursor):
            ops.append("cursor")
            real_save(token_file, cursor)

        with mock.patch.object(RUNNER, "save_cursor", save):
            stop, code = box.cycle(FakeExecutor([page([1, 2], 2)]), box.output(None, "exit-on-event", out=out),
                                   "exit-on-event")
        self.assertEqual(ops, ["write", "flush", "cursor", "write", "flush"])
        lines = out.lines()
        self.assertEqual([l["notification"]["commentId"] for l in lines[:-1]], ["c-1", "c-2"])
        last = lines[-1]
        self.assertEqual((last["event"], last["reason"], code), ("paused", "delivered", 0))
        self.assertEqual([l for l in lines if l.get("reason")], [last], "more than one stop line")
        self.assertIn("preflight %d" % PREFLIGHT_ID, last["action"])
        self.assertNotIn(COMMAND_MARK, last["action"])
        self.assertLessEqual(len(out.writes[-1][1].rstrip("\n").encode("utf-8")), 256)
        self.assertTrue(os.path.exists(box.token))

    def test_killed_between_the_output_and_the_cursor_repeats_not_loses(self):
        box = Box(self)
        RUNNER.save_cursor(box.token, page([], 0)["cursor"])

        class Killed(BaseException):
            pass

        def die(token_file, cursor):
            raise Killed()

        out = Out()
        with mock.patch.object(RUNNER, "save_cursor", die):
            with self.assertRaises(Killed):
                box.cycle(FakeExecutor([page([7, 8], 8)]), box.output(None, "exit-on-event", out=out),
                          "exit-on-event")
        self.assertEqual([l["notification"]["commentId"] for l in out.lines()], ["c-7", "c-8"])
        # The next cycle polls from the old cursor and prints the same ids.
        executor = FakeExecutor([page([7, 8], 8)])
        out = Out()
        stop, _ = box.cycle(executor, box.output(None, "exit-on-event", out=out), "exit-on-event")
        self.assertIn("since_id=0", executor.urls[0])
        self.assertEqual([l["notification"]["commentId"] for l in out.lines() if l["event"] == "notification"], ["c-7", "c-8"])
        self.assertEqual(stop.reason, "delivered")

    def test_a_partial_page_goes_on_in_the_next_cycle_and_root_closed_only_at_its_end(self):
        box = Box(self)
        limits = {"batch": {"max": 3, "unit": "lines"}}
        closing = page([1, 2, 3, 4], 4, root_closed=True)
        got = []
        for _ in range(2):
            out = Out()
            stop, _ = box.cycle(FakeExecutor([closing]), box.output(limits, "exit-on-event", out=out),
                                "exit-on-event")
            got.append(([l["notification"]["commentId"] for l in out.lines() if l["event"] == "notification"],
                        stop.reason))
        # Two events and delivered fill the first batch of three lines; the
        # rest of the same page, then root_closed (INV-11).
        self.assertEqual(got, [(["c-1", "c-2"], "delivered"), (["c-3", "c-4"], "root_closed")])


class ReservedSlotTest(unittest.TestCase):
    """Review finding 4 of wave 6: the room an exit-on-event batch keeps is
    that of the longest stop line that may take it, and a line written there
    is checked against the batch it joins."""

    LIMITS = {"line": {"max": 400, "unit": "chars"}, "batch": {"max": 1000, "unit": "chars"},
              "rate": {"burst": 1, "intervalSec": 5}}

    def groups(self, out):
        """The writes joined into batches: a write at the time of the one
        before it took no turn of its own (the rate gives every turn 5 s)."""
        groups = []
        for t, text in out.writes:
            if groups and groups[-1][0] == t:
                groups[-1][1].append(text)
            else:
                groups.append((t, [text]))
        return [texts for _, texts in groups]

    def test_root_closed_takes_the_room_of_the_batch_within_its_limit(self):
        box = Box(self)
        clock = FakeClock()
        out = Out(clock)
        closing = page([1, 2], 2, root_closed=True)
        for n in closing["notifications"]:
            n["bodyPreview"] = "p" * 120
        stop, _ = box.cycle(FakeExecutor([closing]), box.output(self.LIMITS, "exit-on-event", clock=clock,
                                                                out=out), "exit-on-event")
        self.assertEqual(stop.reason, "root_closed")
        last = self.groups(out)[-1]
        self.assertEqual(json.loads(last[-1])["reason"], "root_closed", "the stop line took a turn of its own")
        self.assertLessEqual(sum(size(t) for t in last), 1000)

    def test_a_line_longer_than_the_room_takes_a_turn_of_its_own(self):
        box = Box(self)
        clock = FakeClock()
        out = Out(clock)
        output = box.output(self.LIMITS, "stream", clock=clock, out=out)
        output.batch(["x" * 950], reserve=True)
        output.lifecycle({"event": "degraded", "cause": "poll_failing", "issue": ISSUE, "action": "y" * 300})
        self.assertEqual(len(self.groups(out)), 2)
        self.assertGreaterEqual(out.writes[1][0] - out.writes[0][0], 5 - 1e-6)

    def test_a_batch_takes_the_longest_prefix_that_leaves_room_for_the_stop(self):
        box = Box(self)
        events = ["first", "second", "third"]
        for limit, expected in ((4, 3), (3, 2), (1, 0)):
            with self.subTest(limit=limit):
                output = box.output({"batch": {"max": limit, "unit": "lines"}}, "exit-on-event")
                fits = output.fits
                checks = iter(range(len(events) + 1))

                def bounded_fit(lines):
                    self.assertIsNotNone(next(checks, None), "the batch prefix did not advance")
                    return fits(lines)

                with mock.patch.object(output, "fits", bounded_fit):
                    self.assertEqual(output.take(events, "stop"), expected)


class PageRestTest(unittest.TestCase):
    """Review finding 6 of wave 6: a page printed in part goes on from the
    rest kept of it, not from a new poll whose page may differ (US-12)."""

    def test_an_event_gone_from_the_second_poll_is_still_delivered(self):
        box = Box(self)
        limits = {"batch": {"max": 3, "unit": "lines"}}
        got = []
        first = page([1, 2, 3, 4], 4)
        # By the second cycle event 3 has left the monitor's subtree.
        second = page([1, 2, 4], 4)
        for answer in (first, second):
            out = Out()
            stop, _ = box.cycle(FakeExecutor([answer]), box.output(limits, "exit-on-event", out=out),
                                "exit-on-event")
            got.append(([l["notification"]["commentId"] for l in out.lines() if l["event"] == "notification"],
                        stop.reason))
        self.assertEqual(got, [(["c-1", "c-2"], "delivered"), (["c-3", "c-4"], "delivered")])
        self.assertEqual(RUNNER.load_cursor(box.token)["id"], 4)

    def test_a_stream_rest_waiting_for_the_journal_is_kept_across_polls(self):
        box = Box(self)
        JournalDown(box, 1)
        long_event = dict(event(9), entity={"id": "x" * 300})
        first = page([1], 9)
        first["notifications"].insert(0, long_event)
        # The second poll no longer has event 9.
        executor = FakeExecutor([first, page([1], 9)])
        stop, _ = box.cycle(executor, box.output({"line": {"max": 60, "unit": "chars"}}, "stream"), "stream")
        self.assertEqual(stop.reason, "token_expired")
        unfit = [l for l in box.journal_lines() if l.get("notificationId") == 9 and l.get("status") == "unfit"]
        self.assertEqual(len(unfit), 1)
        self.assertIn("since_id=9", executor.urls[2])


class CycleOutputTest(unittest.TestCase):
    """Review finding 9 of wave 6: the whole stdout of an exit-on-event
    cycle keeps to the batch limit, an event is shortened to what a batch
    still holds, the stdout is UTF-8 whatever the locale, and the reserved
    stop line is written in the window of its batch only."""

    def run_cycle(self, box, limits, answers, out):
        output = box.output(limits, "exit-on-event", out=out)
        # As the working start does: room for the stop line, then
        # monitor_started.
        output.keep_room(RUNNER.cycle_stop_lines(ISSUE, PREFLIGHT_ID))
        output.lifecycle({"event": "monitor_started", "preflightId": PREFLIGHT_ID, "method": "exit-on-event",
                          "channel": "stdout"})
        return box.cycle(FakeExecutor(answers), output, "exit-on-event")

    def test_the_whole_cycle_keeps_to_the_batch_limit(self):
        box = Box(self)
        limits = {"line": {"max": 400, "unit": "chars"}, "batch": {"max": 700, "unit": "bytes"}}
        answer = page([1, 2, 3, 4], 4)
        for n in answer["notifications"]:
            n["bodyPreview"] = "привет " * 10
        got = []
        for _ in range(4):
            out = Out()
            stop, _ = self.run_cycle(box, limits, [answer], out)
            text = "".join(t for _, t in out.writes)
            self.assertLessEqual(len(text.encode("utf-8")), 700, text)
            got += [l["notification"]["commentId"] for l in out.lines() if l["event"] == "notification"]
            self.assertEqual(out.lines()[-1]["reason"], "delivered")
            if stop.reason == "delivered" and got == ["c-1", "c-2", "c-3", "c-4"]:
                break
        self.assertEqual(got, ["c-1", "c-2", "c-3", "c-4"])

    def test_an_event_is_shortened_to_what_the_batch_holds(self):
        box = Box(self)
        out = Out()
        limits = {"line": {"max": 210, "unit": "chars"}, "batch": {"max": 300, "unit": "bytes"}}
        output = box.output(limits, "stream", out=out)
        long_event = event(5, preview="ж" * 400)
        self.assertEqual(RUNNER.print_events(output, [long_event], False, None), [long_event])
        (line,) = out.lines()
        self.assertEqual(line["event"], "notification")
        self.assertEqual(line["notification"]["commentId"], "c-5")
        self.assertIn("bodyPreview", line["deliveryCut"])
        self.assertLessEqual(len(out.writes[0][1].rstrip("\n")), 210)
        self.assertLessEqual(len(out.writes[0][1].encode("utf-8")), 300)

    def test_the_stdout_is_utf8_under_an_ascii_locale(self):
        box = Box(self)
        raw = io.BytesIO()
        ascii_stdout = io.TextIOWrapper(raw, encoding="ascii")
        output = box.output(None, "stream")
        output.out = None
        with mock.patch("sys.stdout", ascii_stdout):
            RUNNER.print_events(output, [event(6, preview="привет")], False, None)
        line = json.loads(raw.getvalue().decode("utf-8"))
        self.assertEqual(line["notification"]["bodyPreview"], "привет")

    def test_the_reserved_line_after_its_window_takes_a_turn(self):
        box = Box(self)
        clock = FakeClock()
        out = Out(clock)
        limits = {"window": {"lengthMs": 200, "lines": 3, "budget": 4, "refillSec": 20}}
        output = box.output(limits, "stream", clock=clock, out=out)
        output.batch(["{}"], reserve=True)
        # A long state write: the tool has read that window by now.
        clock.now += 5
        output.stop_line({"event": "paused", "reason": "delivered"})
        self.assertGreater(output.pacer.closed_at, clock.now, "the stop line joined a window already read")
        # Within the window it joins the batch.
        output.batch(["{}"], reserve=True)
        closed = output.pacer.closed_at
        output.stop_line({"event": "paused", "reason": "delivered"})
        self.assertEqual(output.pacer.closed_at, closed)

    def test_the_stop_uses_the_room_kept_for_it_in_a_cycle(self):
        # sk-1265, matrix row 52: a service line is shortened to the rest of
        # the cycle; one that does not fit even so is in the journal only.
        stop = {"event": "paused", "reason": "delivered", "action": "s" * 100}
        service = {"event": "degraded", "cause": "poll_failing", "action": "d" * 100}
        shortened = dict(service, action="see journal")
        for limit, printed in ((260, [shortened]), (190, [])):
            with self.subTest(limit=limit):
                box = Box(self)
                out = Out()
                output = box.output({"batch": {"max": limit, "unit": "chars"}}, "exit-on-event", out=out)
                output.keep_room([stop])

                self.assertEqual(output.lifecycle(service), bool(printed))
                output.stop_line(stop)

                self.assertEqual(out.lines(), printed + [stop])
                self.assertLessEqual(len("".join(t for _, t in out.writes)), limit)
                self.assertEqual([line["event"] for line in box.journal_lines()], ["degraded", "paused"])
                self.assertEqual(box.journal_lines()[0]["action"], service["action"])

    def test_service_lines_apply_the_stdout_redaction_and_byte_limit(self):
        box = Box(self)
        secret = "private-diagnostic-value"
        full = box.output(None, "stream")
        full.secrets = [secret]
        line = {"event": "degraded", "cause": "poll_failing", "action": "read " + secret}
        rendered = full.line(line)
        self.assertNotIn(secret, rendered)
        self.assertEqual(json.loads(rendered)["cause"], "poll_failing")

        line["action"] = "ж" * 40
        limit = len(json.dumps(line, ensure_ascii=False, separators=(",", ":")))
        limited = box.output({"line": {"max": limit, "unit": "bytes"}}, "stream")
        rendered = limited.line(line)
        self.assertLessEqual(len(rendered.encode("utf-8")), limit)
        self.assertEqual(json.loads(rendered)["cause"], "poll_failing")


class PollPauseTest(unittest.TestCase):
    """The pause between polls: a second more after every page that has
    nothing new, up to the ceiling; the shortest one after a full page, which
    may have more behind it."""

    def test_the_pause_grows_on_empty_pages_only(self):
        box = Box(self)
        clock = StepTime()
        full = list(range(1, 51))
        answers = [page([], 0)] * 11 + [page(full, 50), page(full, 51), page(full[:49], 52), page([], 53),
                                        page([54], 54), page([], 54)]
        with mock.patch.object(RUNNER, "POLL_INTERVAL_SEC", 1), mock.patch.object(RUNNER, "BACKOFF_CEILING_SEC", 10):
            box.stepped_cycle(FakeExecutor(answers), box.output(None, "stream"), "stream", clock)
        self.assertEqual(clock.sleeps, [2, 3, 4, 5, 6, 7, 8, 9, 10, 10, 10] + [1, 1, 2, 3] + [1, 2])


class RateAndUnitsTest(unittest.TestCase):
    """Review finding 10 of wave 6: the rate bucket {burst, intervalSec}
    and a batch limit in characters with non-ASCII text."""

    def test_a_burst_then_one_batch_per_interval(self):
        box = Box(self)
        clock = FakeClock()
        start = clock.now
        out = Out(clock)
        output = box.output({"rate": {"burst": 2, "intervalSec": 5}}, "stream", clock=clock, out=out)
        for i in range(4):
            output.batch(["{\"n\":%d}" % i])
        self.assertEqual([round(t - start, 6) for t, _ in out.writes], [0, 0, 5, 10])

    def test_the_next_batch_waits_only_for_the_unfilled_part_of_its_rate_token(self):
        clock = FakeClock()
        waits = []

        def sleep(seconds):
            self.assertEqual(len(waits), 0, "a batch with a token waited instead of being written")
            self.assertEqual(seconds, 3)
            waits.append(seconds)
            clock.sleep(seconds)

        with mock.patch.object(RUNNER.time, "sleep", side_effect=AssertionError("used the real clock")):
            pacer = RUNNER.Pacer(RUNNER.StreamLimits({"rate": {"burst": 1, "intervalSec": 5}}),
                                 clock=clock, sleep=sleep)
            pacer.wait_turn()
            self.assertEqual(waits, [])
            clock.sleep(2)
            pacer.wait_turn()
        self.assertEqual(waits, [3])

    def test_a_pacer_without_limits_allows_batches_immediately(self):
        clock = FakeClock()
        sleep = mock.Mock(side_effect=AssertionError("a batch without limits waited"))
        pacer = RUNNER.Pacer(RUNNER.StreamLimits(), clock=clock, sleep=sleep)
        pacer.wait_turn()
        pacer.wait_turn()
        sleep.assert_not_called()

    def test_a_batch_can_use_the_whole_limit_in_its_configured_unit(self):
        texts = ["é", "𐐀"]
        for unit, full in (("chars", 4), ("utf16", 5), ("bytes", 8), ("lines", 2), ("events", 2)):
            with self.subTest(unit=unit):
                limits = RUNNER.StreamLimits({"batch": {"max": full, "unit": unit}})
                shorter = RUNNER.StreamLimits({"batch": {"max": full - 1, "unit": unit}})
                self.assertEqual(limits.batch_size(texts), full)
                self.assertEqual(limits.lines_cap(), full if unit in ("lines", "events") else None)
                self.assertTrue(limits.fits(texts))
                self.assertFalse(shorter.fits(texts))
        unlimited = RUNNER.StreamLimits(None)
        self.assertTrue(unlimited.fits(texts))
        self.assertEqual(unlimited.batch_size(texts), 2)

    def test_a_batch_limit_in_characters_counts_characters_not_bytes(self):
        box = Box(self)
        out = Out()
        output = box.output({"batch": {"max": 600, "unit": "chars"}}, "stream", out=out)
        events = [event(i, preview="ж" * 90) for i in (1, 2, 3, 4)]
        self.assertEqual(RUNNER.print_events(output, events, False, None), events)
        first = out.writes[0][1]
        self.assertEqual(len(first.splitlines()), 2)
        self.assertLessEqual(len(first), 600)
        self.assertGreater(len(first.encode("utf-8")), 600)
        self.assertTrue(all(len(t) <= 600 for _, t in out.writes))


class WindowModelTest(unittest.TestCase):
    """Matrix row #42 (the window model of a harness, US-10 pace), fake
    clock, a synthetic record."""

    LIMITS = {"line": {"max": 400, "unit": "chars"},
              "window": {"lengthMs": 200, "lines": 3, "budget": 4, "refillSec": 20}}

    def test_the_window_remains_open_until_its_configured_duration(self):
        clock = FakeClock()
        pacer = RUNNER.Pacer(RUNNER.StreamLimits(self.LIMITS), clock=clock, sleep=clock.sleep)
        pacer.wait_turn()
        clock.sleep(0.1999)
        self.assertTrue(pacer.window_open())
        clock.sleep(0.0002)
        self.assertFalse(pacer.window_open())

    def test_the_next_window_waits_only_until_the_previous_window_and_margin_end(self):
        clock = FakeClock()
        waits = []

        def sleep(seconds):
            self.assertEqual(len(waits), 0, "the next window waited twice")
            self.assertAlmostEqual(seconds, 0.2 + RUNNER.WINDOW_MARGIN_SEC, places=8)
            waits.append(seconds)
            clock.sleep(seconds)

        with mock.patch.object(RUNNER.time, "sleep", side_effect=AssertionError("used the real clock")):
            pacer = RUNNER.Pacer(RUNNER.StreamLimits(self.LIMITS), clock=clock, sleep=sleep)
            pacer.wait_turn()
            self.assertEqual(waits, [])
            pacer.wait_turn()
        self.assertEqual(len(waits), 1)

    def test_batches_keep_to_the_windows_and_their_budget(self):
        box = Box(self)
        clock = FakeClock()
        start = clock.now
        out = Out(clock)
        output = box.output(self.LIMITS, "stream", clock=clock, out=out)
        # A service line spends a window of the same budget.
        output.lifecycle({"event": "monitor_started", "preflightId": PREFLIGHT_ID, "method": "stream",
                          "channel": "stdout"})
        RUNNER.print_events(output, [event(i) for i in range(1, 11)], False, None)
        times = [t for t, _ in out.writes]
        sizes = [len(t.splitlines()) for _, t in out.writes]
        self.assertEqual(sum(sizes), 11)
        # No window holds more than its lines, service lines included.
        self.assertTrue(all(n <= 3 for n in sizes), sizes)
        # Two batches never share a window.
        gaps = [b - a for a, b in zip(times, times[1:])]
        self.assertTrue(all(g > 0.2 for g in gaps), gaps)
        # The budget of 4 windows: the fifth waits for a window to come back.
        self.assertGreaterEqual(times[4] - start, 20 - 1e-6)
        self.assertLess(times[3] - start, 20)


if __name__ == "__main__":
    unittest.main()

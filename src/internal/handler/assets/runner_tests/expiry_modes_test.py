#!/usr/bin/env python3
"""Tests of the warning about the end of the token where a monitor writes to
stdout or to the journal (sk-1265): matrix rows 36-51, 109, 110 and 120.

Each run is one process of a monitor: a fresh body, the whole run of the
method up to its exit code, over the real journal and state of a private
token directory. The poll is scripted at the boundary of the request
process, time is a fake clock of the machine, unrelated to the server's
times. A state that cannot be written is a directory in its place.

Expected values are those of the spec: the warning is due once at most 50
minutes are left by the server's clock, goes before the next event, is
printed once per token, and attempts that nothing took are 5 minutes apart.

Run on its own: python3 internal/handler/assets/runner_tests/expiry_modes_test.py
Standard library of Python 3.6 only.
"""

import contextlib
import datetime
import io
import json
import os
import shutil
import sys
import tempfile
import unittest
from unittest import mock
from urllib.parse import parse_qs, urlparse

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)

import harness  # noqa: E402
import modes_stream_test as ms  # noqa: E402

CLIENT = {"_SKEIN_LOADER_MODE": "client"}
LEGACY, STREAM, EXIT, JOURNAL = "without client", "stream", "exit-on-event", "journal"
ISSUE = "zz-77"
LONG_ISSUE = "z" * 55 + "-1234.123"
TOKEN = "skm_" + "E" * 43
PREFLIGHT = 4
DEADLINE = datetime.datetime(2026, 1, 2, 12, 0, 0)
ENDS_AT = "2026-01-02T12:00:00Z"
WARNING = "token_expiring"
MINT_CALL = "skein_get_monitor_script("
# The answer that ends a run as a signal does: the files stay.
SIGNAL = object()
# The client, the platform and the mint of a monitor on Windows whose
# tokenDir takes 7 bytes of a stop line for each of its letters.
WINDOWS = {"SKEIN_CLIENT": "dsh", "SKEIN_PLATFORM": "windows", "SKEIN_SUBTREE": "1",
           "SKEIN_EVENT_TYPES": "comment.created,issue.closed,issue.updated,issue.status_changed",
           "SKEIN_TOKEN_FILE": "/C:\\" + "\u0416" * 150 + "/skein-mon-x/token"}

with open(harness.REGISTRY_JSON, encoding="utf-8") as _fh:
    AGENTS = json.load(_fh)["agents"]


def stdout_methods():
    """(agent id, method) of every method of the registry that prints."""
    return [(a["id"], m) for a in AGENTS for m in a.get("methods") or [] if m["kind"] in (STREAM, EXIT)]


def limits_of(agent):
    (method,) = [m for name, m in stdout_methods() if name == agent]
    return method["limits"]


def ts(cursor_id):
    return "2026-01-01T00:%02d:%02dZ" % divmod(cursor_id, 60)


def left(minutes=0, seconds=0):
    """The token of an answer given that long before its deadline."""
    now = DEADLINE - datetime.timedelta(minutes=minutes, seconds=seconds)
    return {"absoluteDeadline": ENDS_AT, "serverTime": now.strftime("%Y-%m-%dT%H:%M:%SZ"), "expiresAt": ENDS_AT}


def event(nid, preview="text"):
    return dict(ms.event(nid, preview), entity={"type": "issue", "id": ISSUE})


def page(ids, cursor_id, minutes=None, closed=False, token=None, preview="text"):
    out = {"notifications": [event(i, preview) for i in ids], "cursor": {"ts": ts(cursor_id), "id": cursor_id}}
    if minutes is not None:
        token = left(minutes)
    if token is not None:
        out["token"] = token
    if closed:
        out["rootClosed"] = True
    return out


def comments(ids):
    return ["c-%d" % i for i in ids]


def measured(text, unit):
    if unit == "utf16":
        return len(text.encode("utf-16-le")) // 2
    return ms.size(text, unit)


class Clock(ms.StepTime):
    """The stepped clock with the time of day of the machine beside it."""

    def __init__(self):
        ms.StepTime.__init__(self)
        self.wall = 1800000000.0

    def time(self):
        return self.wall

    def sleep(self, sec):
        ms.StepTime.sleep(self, sec)
        self.wall += max(sec, 0)


class Script(object):
    """The request process: answers are a list (then SIGNAL) or a function
    of the since_id asked; an answer that is a function is called when its
    poll comes."""

    def __init__(self, runner, clock, answers):
        self.runner = runner
        self.clock = clock
        self.answers = answers
        # (wall time, since_id) of every poll.
        self.polls = []

    def request(self, url, token):
        since = parse_qs(urlparse(url).query).get("since_id", [None])[0]
        self.polls.append((self.clock.wall, since))
        if callable(self.answers):
            answer = self.answers(since)
        else:
            answer = self.answers.pop(0) if self.answers else SIGNAL
        if callable(answer):
            answer = answer()
        if answer is SIGNAL:
            raise self.runner.StopSignal()
        if isinstance(answer, dict):
            return {"status": 200, "body": json.dumps(answer)}
        return harness.skein_403() if answer == 403 else {"status": answer}

    def stop(self):
        pass


class Run(object):
    """What one process of a monitor did. lines: its stdout, or the journal
    lines of a journal monitor."""

    def __init__(self, code, lines, writes, polls, ended, cursor, rest):
        self.code = code
        self.lines = lines
        self.writes = writes
        self.polls = polls
        self.ended = ended
        self.cursor = cursor
        self.rest = rest

    @property
    def text(self):
        return "".join(t for _, t in self.writes)

    def kinds(self, without=()):
        """The run in short: the comment of each event, the reason of a stop,
        the event of any other line but monitor_started."""
        out = []
        for line in self.lines:
            if line["event"] == "notification":
                out.append(line["notification"]["commentId"])
            elif line["event"] == "delivery":
                out.append("c-%d" % line["notificationId"])
            elif line["event"] != "monitor_started":
                out.append(line.get("reason") or line["event"])
        return [k for k in out if k not in without]

    def warnings(self):
        return [l for l in self.lines if l["event"] == WARNING]


class Monitor(object):
    """The files of one token and the clock of its machine; run() is one
    process on them."""

    def __init__(self, test, issue=ISSUE, env=None, settings=None):
        self.issue = issue
        # What the working command knows of the agent beside the environment
        # of its process.
        self.settings = settings or {}
        self.root = tempfile.mkdtemp(prefix="skein-expiry-modes-")
        test.addCleanup(shutil.rmtree, self.root, True)
        token_dir = os.path.join(self.root, "skein-mon-%s-0123456789abcdef" % issue)
        os.mkdir(token_dir, 0o700)
        self.token = os.path.join(token_dir, "token")
        self.state = os.path.join(token_dir, "state.json")
        with open(self.token, "w") as fh:
            fh.write(TOKEN)
        os.chmod(self.token, 0o600)
        self.env = {"HOME": self.root, "XDG_STATE_HOME": os.path.join(self.root, "state"),
                    "SKEIN_PUBLIC_URL": "http://poll.test", "SKEIN_ISSUE": issue, "SKEIN_TOKEN_FILE": self.token,
                    "SKEIN_MONITOR_MODE": "run", "SKEIN_CLIENT": "some-agent", "SKEIN_PLATFORM": "posix"}
        self.env.update(env or {})
        self.clock = Clock()
        self.journal_down = False
        # (wall time, whether the journal took it) of every warning offered
        # to the journal.
        self.offers = []

    # --- the state that cannot be written

    def block_state(self):
        if os.path.exists(self.state):
            os.rename(self.state, self.state + ".aside")
        os.mkdir(self.state)

    def unblock_state(self):
        os.rmdir(self.state)
        if os.path.exists(self.state + ".aside"):
            os.rename(self.state + ".aside", self.state)

    def blocking(self, answer):
        """The answer, the state failing from it on."""
        return lambda: (self.block_state(), answer)[1]

    def unblocking(self, answer):
        return lambda: (self.unblock_state(), answer)[1]

    # --- one process

    def started_line(self, runner, method, **fields):
        doc = {"preflightId": PREFLIGHT, "method": method, "channel": "stdout", "reason": "%s: available" % method,
               "warnings": [], "journal": runner.journal_path(self.token, self.env)}
        return runner.monitor_started_line(dict(doc, **fields), self.issue, True)

    def patched(self, runner, script, out):
        stack = contextlib.ExitStack()
        write = runner.Journal._write

        def gate(journal, record):
            if record.get("event") == WARNING:
                self.offers.append((self.clock.wall, not self.journal_down))
            if self.journal_down:
                raise runner.JournalUnavailable("write_failed", "journal")
            return write(journal, record)

        for patch in (mock.patch.object(runner, "time", self.clock),
                      mock.patch.object(runner, "random", ms.PinnedRandom()),
                      mock.patch.object(runner, "Executor", lambda: script),
                      mock.patch.object(runner.Journal, "_write", gate),
                      mock.patch.dict(os.environ, self.env, clear=True),
                      mock.patch("sys.stdout", out), mock.patch("sys.stderr", io.StringIO())):
            stack.enter_context(patch)
        return stack

    def run(self, method, answers, limits=None, started=None, preflight=PREFLIGHT, runner=None):
        runner = runner or harness.load_runner(None if method == LEGACY else CLIENT)
        script = Script(runner, self.clock, answers)
        out = ms.Out(self.clock.time)
        before = len(self.journal_lines(runner))
        with self.patched(runner, script, out):
            if method == LEGACY:
                code = runner.run()
            elif method == JOURNAL:
                code = self._journal(runner, script, preflight)
            else:
                code = self._foreground(runner, method, limits, started or {}, preflight)
        lines = self.journal_lines(runner)[before:] if method == JOURNAL else out.lines()
        cursor = runner.load_cursor(self.token)
        return Run(code, lines, out.writes, script.polls, self.clock.wall, cursor,
                   runner.load_remainder(self.token, cursor))

    def _foreground(self, runner, method, limits, started, preflight):
        """The working command of a stream or exit-on-event result, past the
        checks of its start."""
        monitor = self

        class Started(runner.WorkingStart):
            def begin(self, token_file, env, settings, issue):
                self.token_file, self.issue, self.env = token_file, issue, env
                self.lock = runner.take_runner_lock(token_file, env)
                self.token = TOKEN
                self.doc = {"preflightId": preflight, "method": method, "limits": limits}
                self.line = monitor.started_line(runner, method, **started)

        with mock.patch.object(runner, "WorkingStart", Started):
            return runner.run_foreground(self.token, self.issue, dict(self.env, **self.settings), {})

    def _journal(self, runner, script, preflight):
        """The process of a journal monitor after its start."""
        lock = runner.take_runner_lock(self.token, self.env)
        journal = runner.Journal(self.token, self.issue, secrets=[TOKEN], env=self.env)
        sink = runner.JournalSink(journal, JOURNAL, "journal", dict(self.env, **self.settings))
        try:
            outcome = runner.Stop("stopped")
            try:
                runner.work(script, "http://poll.test", TOKEN, self.issue, "", self.token, sink=sink,
                            root=runner.RootClosed(self.token))
            except runner.Stop as stop:
                outcome = stop
            except runner.StopSignal:
                pass
            return runner.finish_client(outcome, self.issue, self.token, sink=sink, preflight=preflight)
        finally:
            lock.release()

    def journal_lines(self, runner):
        try:
            with open(runner.journal_path(self.token, self.env)) as fh:
                return [json.loads(l) for l in fh]
        except FileNotFoundError:
            return []


class ModesTest(unittest.TestCase):
    def assert_new_then_old(self, action, events):
        """The order of the last line after a warning."""
        new, old = action.index("new monitor"), action.index("working command of preflight %d" % PREFLIGHT)
        self.assertLess(new, old, action)
        if events:
            self.assertLess(action.index("events above"), new, action)
        else:
            self.assertNotIn("events above", action)

    def assert_within(self, run, limits):
        """Every line and every batch of the run within the limits of its
        method; the cycle of exit-on-event is one batch."""
        line, batch, window = (limits or {}).get("line"), (limits or {}).get("batch"), (limits or {}).get("window")
        texts = [t for _, t in run.writes]
        if run.lines[0].get("method") == EXIT or run.lines[-1].get("reason") == "delivered":
            texts = ["".join(texts)]
        for text in texts:
            rows = text.splitlines()
            if line:
                self.assertLessEqual(max(measured(r, line["unit"]) for r in rows), line["max"])
            if batch and batch["unit"] in ("lines", "events"):
                self.assertLessEqual(len(rows), batch["max"])
            elif batch:
                self.assertLessEqual(measured(text, batch["unit"]), batch["max"])
            if window:
                self.assertLessEqual(len(rows), window["lines"])


class ThresholdInTheModesTest(ModesTest):
    def test_the_poll_that_reaches_50_minutes_warns_before_its_events(self):
        # Matrix row 36.
        cases = (
            ("51 then 50 minutes, events", [([1, 2], 2, 51), ([3], 3, 50), ([4], 4, 49)],
             ["c-1", "c-2", WARNING, "c-3", "c-4"], ts(2)),
            ("51 then 50 minutes, no events", [([], 2, 51), ([], 2, 50), ([], 2, 49)], [WARNING], ts(2)),
            ("35 minutes in the first answer", [([1], 1, 35), ([2], 2, 34)], [WARNING, "c-1", "c-2"], None),
        )
        for method in (LEGACY, STREAM, JOURNAL):
            for name, answers, want, since in cases:
                with self.subTest(method=method, case=name):
                    run = Monitor(self).run(method, [page(*a) for a in answers])
                    self.assertEqual(run.kinds(), want + ["stopped"])
                    (line,) = run.warnings()
                    self.assertEqual((line["issue"], line["endsAt"], line.get("checkSince")), (ISSUE, ENDS_AT, since))
                    self.assertNotIn("reason", line)
                    # The same answers without the times of the token.
                    plain = Monitor(self).run(method, [page(ids, nid) for ids, nid, _ in answers])
                    self.assertEqual(run.kinds(without=(WARNING,)), plain.kinds())
                    self.assertEqual(run.cursor, plain.cursor)

    def test_the_warning_names_the_mint_of_its_monitor_and_the_command_of_a_cycle_only(self):
        for method in (STREAM, EXIT, JOURNAL):
            with self.subTest(method=method):
                mon = Monitor(self, settings={"SKEIN_CLIENT": "codex", "SKEIN_SUBTREE": "1",
                                              "SKEIN_EVENT_TYPES": "comment.created,issue.closed"})
                (line,) = mon.run(method, [page([], 1, 50)]).warnings()
                for part in ('id="%s"' % ISSUE, "subtree=true", 'eventTypes=["comment.created", "issue.closed"]',
                             'client="codex"', 'platform="posix"'):
                    self.assertIn(part, line["action"])
                self.assertEqual("working command of preflight %d" % PREFLIGHT in line["action"], method == EXIT)
                self.assertEqual("Do not stop this monitor" in line["action"], method != EXIT)

    def test_a_recorded_warning_is_not_repeated_by_any_later_run(self):
        # Matrix row 37: a restart, the next cycle, another preflight that
        # took over, and a rejected cursor.
        for method in (LEGACY, STREAM, EXIT, JOURNAL):
            with self.subTest(method=method):
                mon = Monitor(self)
                self.assertEqual(mon.run(method, [page([1], 1, 51)]).warnings(), [])
                first = mon.run(method, [page([2], 2, 45)])
                self.assertEqual(len(first.warnings()), 1)
                self.assertEqual("c-2" in first.kinds(), method != EXIT)
                later = [mon.run(method, [page([2, 3] if method == EXIT else [3], 3, 44)]),
                         mon.run(method, [400, page([4], 4, 43)], preflight=9),
                         mon.run(method, [page([5], 5, 42)])]
                self.assertIn("degraded", later[1].kinds())
                self.assertEqual([r.warnings() for r in later], [[], [], []])
                events = [k for r in later for k in r.kinds() if k.startswith("c-")]
                self.assertEqual(events, comments([2, 3, 4, 5] if method == EXIT else [3, 4, 5]))

    def test_the_threshold_seen_by_the_access_check_goes_before_the_batch(self):
        # Matrix row 38: omp, one event a page, until the pace makes a batch
        # wait and the runner asks for the access again before writing it.
        mon = Monitor(self)
        served, nested = [], []

        def answer(since):
            if served and since == served[-1][0]:
                nested.append((mon.clock.wall, served[-1][1]))
            if len(served) >= 40:
                return SIGNAL
            nid = int(since or 0) + 1
            served.append((since, nid))
            return page([nid], nid, 50 if nested else 51)

        run = mon.run(STREAM, answer, limits=limits_of("omp"))
        self.assertTrue(nested, "no batch waited for the access")
        seen_at, withheld = nested[0]
        kinds = run.kinds()
        self.assertEqual(kinds.count(WARNING), 1)
        self.assertEqual(kinds[kinds.index(WARNING) + 1], "c-%d" % withheld)
        events = [k for k in kinds if k.startswith("c-")]
        self.assertEqual(events, comments(range(1, len(events) + 1)))
        (printed_at,) = [at for at, text in run.writes if WARNING in text]
        self.assertLessEqual(printed_at - seen_at, 10 * 60)

    def test_the_threshold_seen_in_a_hold_goes_before_the_next_event(self):
        # Matrix row 38.
        for method in (STREAM, EXIT):
            with self.subTest(method=method):
                mon = Monitor(self)
                run = mon.run(method, [mon.blocking(page([1], 1, 51)), page([], 1, 50),
                                       mon.unblocking(page([], 1, 49)), page([2], 2, 48)])
                want = ["c-1", WARNING, "c-2", "stopped"] if method == STREAM else ["c-1", WARNING, "delivered"]
                self.assertEqual(run.kinds(without=("degraded", "recovered")), want)
                if method == EXIT:
                    self.assert_new_then_old(run.lines[-1]["action"], events=True)
                self.assertEqual(mon.run(method, [page([3], 3, 47)]).warnings(), [])

    def assert_never_warned(self, mon):
        """Nothing is remembered of a warning: the next run gives it."""
        self.assertEqual(mon.run(STREAM, [page([], 60, 45)]).kinds(), [WARNING, "stopped"])

    def test_the_time_a_slow_answer_took_is_not_left_to_the_warning(self):
        # FR-002: 20 seconds left when the server answers, 30 later here.
        for method, poll in ((STREAM, "of the loop"), (LEGACY, "of the loop"), (JOURNAL, "of the loop"),
                             (STREAM, "of a hold"), (STREAM, "of the access check")):
            with self.subTest(method=method, poll=poll):
                mon = Monitor(self)

                def slow(nid, ids=()):
                    mon.clock.sleep(30)
                    return page(list(ids), nid, token=left(seconds=20))
                limits, nested, served = None, [], []
                if poll == "of the loop":
                    answers = [lambda: slow(1, [1])]
                elif poll == "of a hold":
                    answers = [mon.blocking(page([1], 1, 51)), lambda: slow(1), mon.unblocking(page([], 1))]
                else:
                    limits = limits_of("omp")

                    def answers(since):
                        if nested or len(served) >= 40:
                            return SIGNAL
                        if served and since == served[-1][0]:
                            nested.append(since)
                            return slow(served[-1][1])
                        nid = int(since or 0) + 1
                        served.append((since, nid))
                        return page([nid], nid, 51)
                run = mon.run(method, answers, limits=limits)
                self.assertEqual(bool(nested), poll == "of the access check")
                events = comments(range(1, max(len(served), 1) + 1))
                self.assertEqual(run.kinds(without=("degraded", "recovered")), events + ["stopped"])
                self.assert_never_warned(mon)

    def test_a_warning_whose_turn_comes_after_the_deadline_is_not_printed(self):
        # FR-002: the line of the start took the only turn of a minute.
        limits = dict(limits_of("omp"), rate={"burst": 1, "intervalSec": 60}, window=None)
        for seconds, want in ((20, []), (90, [WARNING])):
            with self.subTest(left=seconds):
                mon = Monitor(self)
                run = mon.run(STREAM, [page([], 1, token=left(seconds=seconds))], limits=limits)
                self.assertEqual(run.kinds(), want + ["stopped"])
                if not want:
                    self.assert_never_warned(mon)

    def test_a_closed_root_gets_no_warning(self):
        # Matrix row 39.
        for method in (LEGACY, STREAM, EXIT, JOURNAL):
            with self.subTest(method=method, close="in the same answer"):
                run = Monitor(self).run(method, [page([1], 1, 40, closed=True)])
                self.assertEqual(run.kinds(), ["c-1", "root_closed"])
        for method in (STREAM, EXIT, JOURNAL):
            with self.subTest(method=method, close="saved before"):
                mon = Monitor(self)
                full = list(range(1, 51))
                first = mon.run(method, [page(full, 50, 51, closed=True)])
                self.assertEqual(first.kinds(), comments(full) + ["delivered" if method == EXIT else "stopped"])
                self.assertEqual(mon.run(method, [page([51], 51, 40)]).kinds(), ["c-51", "root_closed"])

    def test_an_unusable_token_neither_warns_nor_forgets(self):
        # Matrix row 40.
        unusable = [None, "soon", [], {"absoluteDeadline": ENDS_AT},
                    {"absoluteDeadline": "tomorrow", "serverTime": "2026-01-02T11:30:00Z"},
                    {"absoluteDeadline": ENDS_AT, "serverTime": "2026-01-02T11:30:00"}]
        count = len(unusable)
        for method in (LEGACY, STREAM, JOURNAL):
            with self.subTest(method=method):
                mon = Monitor(self)
                answers = [page([i], i, token=t) for i, t in enumerate(unusable, 1)]
                run = mon.run(method, answers + [page([9], 9, 50)])
                self.assertEqual(run.kinds(), comments(range(1, count + 1)) + [WARNING, "c-9", "stopped"])
                run = mon.run(method, [page([10 + i], 10 + i, token=t) for i, t in enumerate(unusable)]
                              + [page([20], 20, 40)])
                self.assertEqual(run.kinds(), comments(list(range(10, 10 + count)) + [20]) + ["stopped"])
        with self.subTest(method=EXIT):
            mon = Monitor(self)
            run = mon.run(EXIT, [page([], 1, token=t) for t in unusable] + [page([2], 2, 50)])
            self.assertEqual(run.kinds(), [WARNING, "delivered"])
            for i, token in enumerate(unusable + [left(40)], 2):
                self.assertEqual(mon.run(EXIT, [page([i], i, token=token)]).kinds(), ["c-%d" % i, "delivered"])

    def test_no_warning_comes_from_polls_that_fail(self):
        # Matrix row 120: 51 minutes are left in the last answer, then
        # nothing but failures until the token is dead.
        for method, limits in ((LEGACY, None), (STREAM, limits_of("omp")), (EXIT, limits_of("dsh"))):
            with self.subTest(method=method):
                mon = Monitor(self)
                dead_at = mon.clock.wall + 51 * 60
                failures = []

                def answer(since):
                    if since is None:
                        return page([], 7, 51)
                    if mon.clock.wall > dead_at:
                        return 401
                    failures.append(since)
                    return (0, 500)[len(failures) % 2]

                run = mon.run(method, answer, limits=limits)
                self.assertTrue(failures)
                self.assertEqual(run.kinds(), ["degraded", "token_expired"])
                last = run.lines[-1]
                stopped = datetime.datetime.utcfromtimestamp(int(run.polls[-1][0]))
                self.assertEqual((last["stoppedAt"], last["missedSince"]),
                                 (stopped.strftime("%Y-%m-%dT%H:%M:%SZ"), ts(7)))


class DeadlineOfTheWarningTest(ModesTest):
    def test_the_warning_arrives_within_10_minutes_and_30_before_the_end(self):
        # Matrix row 110: the first usable answer comes 40 minutes before the
        # end; an exit-on-event monitor delivers by ending its cycle.
        for method, limits in ((LEGACY, None), (STREAM, limits_of("omp")), (EXIT, limits_of("dsh")),
                               (JOURNAL, None)):
            with self.subTest(method=method):
                mon = Monitor(self)
                answered = mon.clock.wall
                deadline = answered + 40 * 60

                def answer(since):
                    if mon.clock.wall > answered + 15 * 60:
                        return SIGNAL
                    return page([], 1, token=left(seconds=int(deadline - mon.clock.wall)))

                run = mon.run(method, answer, limits=limits)
                self.assertEqual(len(run.warnings()), 1)
                if method == JOURNAL:
                    ((arrived, taken),) = mon.offers
                    self.assertTrue(taken)
                elif method == EXIT:
                    self.assertEqual(run.kinds(), [WARNING, "delivered"])
                    arrived = run.ended
                else:
                    (arrived,) = [at for at, text in run.writes if WARNING in text]
                self.assertLessEqual(arrived - answered, 10 * 60)
                self.assertGreaterEqual(deadline - arrived, 30 * 60)


class CycleEndTest(ModesTest):
    def test_the_cycle_ends_with_the_warning_and_leaves_the_events(self):
        # Matrix row 41: the rest of a page kept before (four lines a cycle:
        # monitor_started, two events and the last line) and the events of
        # the answer itself.
        four = {"batch": {"max": 4, "unit": "lines"}}
        for minutes in (50, 35):
            for name, limits in (("kept rest", four), ("events of the answer", None)):
                with self.subTest(minutes=minutes, events=name):
                    mon = Monitor(self)
                    if limits is None:
                        before = mon.run(EXIT, [page([], 1, 51)])
                        waiting = page([2, 3, 4], 4, minutes)
                        want = comments([2, 3, 4])
                    else:
                        before = mon.run(EXIT, [page([1, 2, 3, 4], 4, 51)], limits=limits)
                        self.assertEqual(before.kinds(), ["c-1", "c-2", "delivered"])
                        waiting = page([1, 2, 3, 4], 4, minutes)
                        want = comments([3, 4])
                    run = mon.run(EXIT, [waiting], limits=limits)
                    self.assertEqual(run.kinds(), [WARNING, "delivered"])
                    last = run.lines[-1]
                    self.assertEqual((last["event"], run.code), ("paused", 0))
                    self.assert_new_then_old(last["action"], events=False)
                    self.assertTrue(os.path.exists(mon.token))
                    self.assertEqual((run.cursor, run.rest), (before.cursor, before.rest))
                    after = mon.run(EXIT, [waiting], limits=limits)
                    self.assertEqual(after.kinds(), want + ["delivered"])
                    self.assertNotIn("new monitor", after.lines[-1]["action"])

    def test_a_warning_without_its_mark_lets_the_events_through(self):
        # Matrix row 42: the first process dies while the state still fails,
        # so the next one knows neither the warning nor the event.
        mon = Monitor(self)
        died = mon.run(EXIT, [mon.blocking(page([1], 1, 50))])
        self.assertEqual(died.kinds(without=("degraded",)), [WARNING, "c-1", "stopped"])
        mon.unblock_state()
        cycles = [mon.run(EXIT, [mon.blocking(page([1, 2], 2, 49)), page([], 2, 49), mon.unblocking(page([], 2, 48))]),
                  mon.run(EXIT, [page([3], 3, 47)])]
        self.assertEqual(cycles[0].kinds(without=("degraded", "recovered")), [WARNING, "c-1", "c-2", "delivered"])
        self.assert_new_then_old(cycles[0].lines[-1]["action"], events=True)
        self.assertEqual(cycles[1].kinds(), ["c-3", "delivered"])

    def test_a_mark_that_waited_goes_with_the_next_write_of_the_state(self):
        # Matrix row 43.
        for ids in ([], [1]):
            with self.subTest(events=ids):
                mon = Monitor(self)
                run = mon.run(EXIT, [mon.blocking(page(ids, 1, 50)), page([], 1, 49),
                                     mon.unblocking(page([], 1, 48))])
                self.assertEqual(run.kinds(without=("degraded", "recovered")), [WARNING] + comments(ids) + ["delivered"])
                self.assert_new_then_old(run.lines[-1]["action"], events=bool(ids))
                self.assertEqual(run.cursor, {"ts": ts(1), "id": 1})
                self.assertEqual(mon.run(EXIT, [page([2], 2, 47)]).kinds(), ["c-2", "delivered"])


    def test_a_page_cut_after_the_warning_ends_the_cycle_with_its_events_first(self):
        # Five lines a cycle: monitor_started, the warning, two events and
        # the last line.
        mon = Monitor(self)
        limits = {"batch": {"max": 5, "unit": "lines"}}
        run = mon.run(EXIT, [mon.blocking(page([1, 2, 3, 4], 4, 50)), mon.unblocking(page([], 4, 49))], limits=limits)
        self.assertEqual(run.kinds(), [WARNING, "c-1", "c-2", "delivered"])
        self.assert_new_then_old(run.lines[-1]["action"], events=True)
        self.assertEqual([n["id"] for n in run.rest[0]], [3, 4])
        self.assertEqual(mon.run(EXIT, [page([], 4, 48)], limits=limits).kinds(), ["c-3", "c-4", "delivered"])


class RefusedWarningTest(ModesTest):
    def assert_apart(self, offers):
        times = [at for at, _ in offers]
        self.assertGreaterEqual(min(b - a for a, b in zip(times, times[1:])), 5 * 60)

    def test_short_cycles_without_a_journal_keep_trying_and_deliver(self):
        # Matrix row 44: only the form that refers to the journal fits.
        limits = {"line": {"max": 400, "unit": "chars"}}
        mon = Monitor(self)
        mon.journal_down = True
        for nid in range(1, 15):
            run = mon.run(EXIT, [page([nid], nid, 45)], limits=limits)
            self.assertEqual(run.kinds(without=("degraded",)), ["c-%d" % nid, "delivered"])
            self.assertNotIn("new monitor", run.lines[-1]["action"])
            mon.clock.wall += 60
        self.assertGreaterEqual(len(mon.offers), 3)
        self.assert_apart(mon.offers)
        mon.journal_down = False
        mon.clock.wall += 5 * 60
        self.assertEqual(mon.run(EXIT, [page([15], 15, 40)], limits=limits).kinds(), [WARNING, "delivered"])
        self.assertEqual(mon.run(EXIT, [page([15], 15, 39)], limits=limits).kinds(), ["c-15", "delivered"])

    def test_a_journal_monitor_retries_until_its_journal_takes_the_warning(self):
        # Matrix row 45.
        mon = Monitor(self)

        def quiet_for(minutes):
            end = mon.clock.wall + minutes * 60
            return lambda since: SIGNAL if mon.clock.wall > end else page([], 1, 45)

        mon.journal_down = True
        self.assertEqual(mon.run(JOURNAL, quiet_for(11)).warnings(), [])
        self.assertGreaterEqual(len(mon.offers), 2)
        self.assertFalse(any(taken for _, taken in mon.offers))
        # A restart keeps the interval.
        mon.run(JOURNAL, quiet_for(6))
        self.assert_apart(mon.offers)
        mon.journal_down = False
        self.assertEqual(len(mon.run(JOURNAL, quiet_for(6)).warnings()), 1)
        self.assert_apart(mon.offers)
        self.assertEqual([taken for _, taken in mon.offers].count(True), 1)
        self.assertEqual(mon.run(JOURNAL, quiet_for(6)).warnings(), [])


class LimitsOfTheRegistryTest(ModesTest):
    def test_every_method_that_prints_takes_the_warning(self):
        # Matrix row 46.
        methods = stdout_methods()
        self.assertEqual(set(m["kind"] for _, m in methods), {STREAM, EXIT})
        for agent, method in methods:
            with self.subTest(agent=agent, method=method["kind"]):
                mon = Monitor(self, issue=LONG_ISSUE, env={"SKEIN_CLIENT": agent})
                run = mon.run(method["kind"], [page([], 1, 50)], limits=method.get("limits"))
                self.assertEqual(run.lines[0]["event"], "monitor_started")
                self.assertEqual(run.kinds(), [WARNING, "delivered" if method["kind"] == EXIT else "stopped"])
                self.assert_within(run, method.get("limits"))

    def test_a_rejected_cursor_is_explained_within_the_tightest_line(self):
        # US-2: what may repeat, what may be missing and what to check.
        for issue, boundary, check in ((issue, boundary, check) for issue in ("sk-1265.2.2", LONG_ISSUE)
                                       for boundary, check in ((ts(1), "check the issue yourself from " + ts(1)),
                                                               ("2026-01-01T00:00:01", "check the whole issue"))):
            with self.subTest(issue=issue, boundary=boundary):
                first = page([], 1, 51)
                first["cursor"]["ts"] = boundary
                mon = Monitor(self, issue=issue, env={"SKEIN_CLIENT": "omp"})
                run = mon.run(STREAM, [first, 400, page([], 2, 51)], limits=limits_of("omp"))
                (line,) = [l for l in run.lines if l.get("cause") == "cursor_reset"]
                self.assertEqual((line["event"], line["issue"]), ("degraded", issue))
                self.assertRegex(line["action"], r"token was minted.*may come again.*earlier version.*may not come")
                self.assertIn(check, line["action"])
                self.assertIn("Do not restart", line["action"])
                self.assert_within(run, limits_of("omp"))

    def test_a_long_start_line_of_dsh_leaves_the_warning_and_an_event(self):
        # Matrix row 47.
        started = {"warnings": ["w" * 300, "v" * 300],
                   "journal": "/home/" + "u" * 200 + "/.local/state/skein-monitor/journal/j.jsonl"}
        for recorded in (True, False):
            with self.subTest(recorded=recorded):
                mon = Monitor(self, issue=LONG_ISSUE, env={"SKEIN_CLIENT": "dsh"})
                answer = page([1], 1, 50)
                answers = [answer] if recorded else [mon.blocking(answer), mon.unblocking(page([], 1, 49))]
                run = mon.run(EXIT, answers, limits=limits_of("dsh"), started=started)
                self.assertEqual((run.lines[0]["event"], run.lines[0]["journal"]), ("monitor_started", "see journal"))
                self.assertEqual(run.kinds(without=("degraded", "recovered")),
                                 [WARNING, "delivered"] if recorded else [WARNING, "c-1", "delivered"])
                self.assert_within(run, limits_of("dsh"))

    def test_a_long_token_folder_of_windows_leaves_them_too(self):
        # Matrix row 48, the end of a cycle with events.
        mon = Monitor(self, issue=LONG_ISSUE, env=WINDOWS)
        run = mon.run(EXIT, [mon.blocking(page([1], 1, 50)), mon.unblocking(page([], 1, 49))],
                      limits=limits_of("dsh"))
        self.assertEqual(run.lines[0]["event"], "monitor_started")
        self.assertEqual(run.kinds(without=("degraded", "recovered")), [WARNING, "c-1", "delivered"])
        self.assert_new_then_old(run.lines[-1]["action"], events=True)
        self.assert_within(run, limits_of("dsh"))

    def test_a_long_token_folder_leaves_an_event_its_place_without_a_warning(self):
        # The composition of messages: a full last line that leaves no place
        # to an event gives way to the short one.
        for issue in (ISSUE, LONG_ISSUE):
            with self.subTest(issue=issue, warning="to come"):
                mon = Monitor(self, issue=issue, env=WINDOWS)
                run = mon.run(EXIT, [page([1], 1, 51)], limits=limits_of("dsh"))
                self.assertEqual(run.kinds(), ["c-1", "delivered"])
                self.assert_within(run, limits_of("dsh"))
            with self.subTest(issue=issue, warning="given before"):
                self.assertEqual(mon.run(EXIT, [page([], 1, 50)], limits=limits_of("dsh")).kinds(),
                                 [WARNING, "delivered"])
                run = mon.run(EXIT, [page([2], 2, 49)], limits=limits_of("dsh"))
                self.assertEqual(run.kinds(), ["c-2", "delivered"])
                self.assert_within(run, limits_of("dsh"))
            with self.subTest(issue=issue, warning="to come", ends="closed"):
                mon = Monitor(self, issue=issue, env=WINDOWS)
                run = mon.run(EXIT, [page([1], 1, 51, closed=True)], limits=limits_of("dsh"))
                self.assertEqual(run.kinds(), ["c-1", "root_closed"])
                self.assertIn("do not restart the monitor", run.lines[-1]["action"])
                self.assertIn("skein_get_monitor_script", run.lines[-1]["action"])
                self.assert_within(run, limits_of("dsh"))

    def closed_after_the_warning(self, env):
        """The output of a dsh cycle that printed the warning and an event and
        ends by the close of the root; returns the lines and the text. The
        loop saves the state before it polls again, so no script of answers
        leads here: the output is driven itself."""
        mon = Monitor(self, issue=LONG_ISSUE, env=env)
        runner = harness.load_runner(CLIENT)
        out = ms.Out()
        with mon.patched(runner, None, out):
            journal = runner.Journal(mon.token, mon.issue, env=mon.env)
            output = runner.StreamOutput(runner.StreamLimits(limits_of("dsh")), journal, EXIT, out=out,
                                         issue=mon.issue)
            runner.keep_cycle_room(output, mon.issue, PREFLIGHT, True)
            self.assertTrue(output.lifecycle(mon.started_line(runner, EXIT)))
            message = runner.ExpiringMessage(mon.issue, ENDS_AT, {"ts": ts(1), "id": 1},
                                             os.path.basename(journal.path), PREFLIGHT, mon.env)
            self.assertTrue(output.warning(message, runner.WrittenRecord(True)))
            self.assertEqual(len(runner.print_events(output, [event(1)], True, output.last_lines())), 1)
            runner.finish(runner.Stop("root_closed", detail=runner.LONGEST_SUMMARY), mon.issue, None,
                          write=output.stop_line)
        text = "".join(t for _, t in out.writes)
        self.assertLessEqual(len(text.encode("utf-8")), 2048)
        self.assertEqual([l["event"] for l in out.lines()], ["monitor_started", WARNING, "notification", "closed"])
        return out.lines()

    def test_the_close_after_a_warning_names_the_tool_when_its_call_has_no_room(self):
        # Matrix row 48, root_closed.
        last = self.closed_after_the_warning(WINDOWS)[-1]
        self.assertEqual(last["reason"], "root_closed")
        self.assertIn("do not restart the monitor", last["action"])
        self.assertIn("skein_get_monitor_script and the same parameters as at the mint", last["action"])
        self.assertNotIn(MINT_CALL, last["action"])

    def test_the_close_after_a_warning_keeps_its_call_when_it_has_room(self):
        # Matrix row 109.
        last = self.closed_after_the_warning({"SKEIN_CLIENT": "dsh"})[-1]
        self.assertEqual(last["reason"], "root_closed")
        self.assertIn(MINT_CALL + 'id="%s"' % LONG_ISSUE, last["action"])

    def test_the_close_without_a_warning_keeps_its_call(self):
        # Matrix row 49.
        mon = Monitor(self, issue=LONG_ISSUE, env=WINDOWS)
        run = mon.run(EXIT, [page([], 1, 51, closed=True)], limits=limits_of("dsh"))
        self.assertEqual(run.kinds(), ["root_closed"])
        self.assertIn(MINT_CALL, run.lines[-1]["action"])
        self.assertIn("tokenDir=", run.lines[-1]["action"])
        self.assertLessEqual(len(run.text.encode("utf-8")), 2048)

    def test_events_that_left_no_room_put_the_warning_into_the_next_cycle(self):
        # Matrix row 50: the threshold is seen by a poll of the hold, after
        # the batch.
        mon = Monitor(self, issue=LONG_ISSUE, env={"SKEIN_CLIENT": "dsh"})
        ids = list(range(1, 21))
        full = page(ids, 20, 51, preview="p" * 60)
        for n in full["notifications"]:
            n["entity"]["id"] = LONG_ISSUE
        first = mon.run(EXIT, [mon.blocking(full), page([], 20, 50), mon.unblocking(page([], 20, 50))],
                        limits=limits_of("dsh"))
        events = first.kinds(without=("degraded", "recovered"))
        self.assertEqual(events.pop(), "delivered")
        self.assertEqual(events, comments(ids[:len(events)]))
        self.assertTrue(0 < len(events) < len(ids), events)
        self.assertNotIn("new monitor", first.lines[-1]["action"])
        self.assertLessEqual(len(first.text.encode("utf-8")), 2048)
        self.assertEqual([n["id"] for n in first.rest[0]], ids[len(events):])
        second = mon.run(EXIT, [page([], 20, 49)], limits=limits_of("dsh"))
        self.assertEqual(second.kinds(), [WARNING, "delivered"])
        while len(events) < len(ids):
            run = mon.run(EXIT, [page([], 20, 48)], limits=limits_of("dsh"))
            self.assertEqual(run.kinds()[-1], "delivered")
            self.assertGreater(len(run.kinds()), 1, "a cycle without an event")
            events += run.kinds()[:-1]
        self.assertEqual(events, comments(ids))

    def test_lost_access_after_the_warning_still_has_its_line(self):
        # Matrix row 51.
        mon = Monitor(self, issue=LONG_ISSUE, env={"SKEIN_CLIENT": "dsh"})
        mon.run(EXIT, [page([], 3, 51)], limits=limits_of("dsh"))
        run = mon.run(EXIT, [mon.blocking(page([], 3, 50)), 401], limits=limits_of("dsh"))
        self.assertEqual(run.kinds(without=("degraded",)), [WARNING, "token_expired"])
        last = run.lines[-1]
        stopped = datetime.datetime.utcfromtimestamp(int(run.polls[-1][0]))
        self.assertEqual((last["event"], last["stoppedAt"], last["missedSince"]),
                         ("closed", stopped.strftime("%Y-%m-%dT%H:%M:%SZ"), ts(3)))
        self.assertLessEqual(len(run.text.encode("utf-8")), 2048)


class RoomOfACycleTest(ModesTest):
    """The composition of an exit-on-event cycle at every size of its output:
    a long issue id, a large number of the preflight result and a mint call
    much longer than its name."""

    NUMBER = 1234567
    MINT = {"SKEIN_SUBTREE": "1", "SKEIN_EVENT_TYPES": WINDOWS["SKEIN_EVENT_TYPES"]}
    # The longest shortest line of an event: the type and the comment id.
    LONG_EVENT = dict(event(1), type="issue.delegation_resumed", commentId="c" * 36,
                      entity={"type": "issue", "id": LONG_ISSUE})
    # From a size that holds the shortest start line, the warning, an event
    # and the last line of this issue together.
    SIZES = range(1200, 2400, 10)

    @classmethod
    def setUpClass(cls):
        cls.runner = harness.load_runner(CLIENT)

    def cycle(self, size, answers_of, before=None, env=MINT, **started):
        """One cycle within size bytes; answers_of(monitor) are its answers,
        before(monitor) its earlier life."""
        mon = Monitor(self, issue=LONG_ISSUE, env=env)
        if before is not None:
            before(mon)
        run = mon.run(EXIT, answers_of(mon), limits={"batch": {"max": size, "unit": "bytes"}}, started=started,
                      preflight=self.NUMBER, runner=self.runner)
        run.size = len(run.text.encode("utf-8"))
        return run

    def test_every_stop_has_its_line_after_the_events(self):
        def crash():
            raise RuntimeError("a defect")
        ids = list(range(1, 21))
        ways = (("delivered", lambda mon: [page(ids, 20, 51)]),
                ("root_closed", lambda mon: [page([1], 1, 51, closed=True)]),
                ("stopped", lambda mon: [mon.blocking(page(ids, 20, 51)), SIGNAL]),
                ("internal_error", lambda mon: [mon.blocking(page(ids, 20, 51)), crash]),
                ("token_expired", lambda mon: [mon.blocking(page(ids, 20, 51)), 401]),
                ("visibility_lost", lambda mon: [mon.blocking(page(ids, 20, 51)), 403]))
        for reason, answers_of in ways:
            with self.subTest(reason=reason):
                bad = []
                for size in self.SIZES:
                    run = self.cycle(size, answers_of)
                    kinds = run.kinds(without=("degraded",))
                    if run.size > size or kinds[-1] != reason or "c-1" not in kinds or (
                            reason not in ("token_expired", "visibility_lost") and "action" not in run.lines[-1]):
                        bad.append((size, run.size, kinds, len(run.lines[-1])))
                self.assertEqual(bad, [])

    def close(self, mon, pages):
        """The root closed before, with the largest counts and pages read
        since."""
        mon.run(EXIT, [page([], 1, 51)])
        with open(mon.state) as fh:
            doc = json.load(fh)
        counts = dict((key, 999999) for key in ("undelivered", "unknown", "inputWithoutReceipt", "doesNotFit"))
        doc["rootClosed"] = {"pages": pages, "counts": counts, "page": {"cursor": doc["cursor"], "full": True}}
        with open(mon.state, "w") as fh:
            json.dump(doc, fh)

    def test_events_leave_the_longest_last_line_its_full_text(self):
        # The last page of the reading after the close, a full one.
        ids = list(range(2, 52))
        closed, bad = 0, []
        for size in range(7600, 8600, 10):
            run = self.cycle(size, lambda mon: [page(ids, 51, 51, closed=True)], lambda mon: self.close(mon, 20))
            last = run.lines[-1]
            closed += last["reason"] == "root_closed"
            if run.size > size or last["reason"] == "root_closed" and MINT_CALL not in last["action"]:
                bad.append((size, run.size, last))
        self.assertEqual(bad, [])
        self.assertTrue(0 < closed < 100, closed)

    def test_a_service_line_goes_beside_the_short_text_of_the_last_line(self):
        # A mint call longer than its name by more than a start and an event line.
        env = dict(self.MINT, SKEIN_EVENT_TYPES=",".join([self.MINT["SKEIN_EVENT_TYPES"]] * 10))
        cut = set()
        for size in range(1100, 1500, 10):
            run = self.cycle(size, lambda mon: [400, page([], 2, 51, closed=True)], lambda mon: self.close(mon, 1),
                             env=env)
            self.assertLessEqual(run.size, size)
            self.assertEqual(run.lines[-1]["reason"], "root_closed")
            self.assertIn("skein_get_monitor_script", run.lines[-1].get("action", ""))
            if "degraded" in run.kinds() and MINT_CALL not in run.lines[-1]["action"]:
                cut.add(run.lines[-2].get("action", "see journal") == "see journal")
        self.assertEqual(cut, {False, True}, "the line as it is and shortened")

    LONG_START = {"warnings": ["w" * 300, "v" * 300]}

    def test_a_long_start_line_leaves_the_warning_and_an_event_their_place(self):
        def first(answers_of):
            return lambda mon: [400] + answers_of(mon)

        def warned(mon):
            return [page([1], 1, 50)]

        def refused(mon):
            return [mon.blocking(dict(page([], 1, 50), notifications=[self.LONG_EVENT])),
                    mon.unblocking(page([], 1, 49))]
        for name, answers_of, want in (
                ("the warning", warned, [WARNING, "delivered"]),
                ("an event after it", refused, [WARNING, self.LONG_EVENT["commentId"], "delivered"]),
                ("the warning after a rejected cursor", first(warned), [WARNING, "delivered"]),
                ("both after a rejected cursor", first(refused),
                 [WARNING, self.LONG_EVENT["commentId"], "delivered"])):
            with self.subTest(case=name):
                bad = []
                for size in self.SIZES:
                    run = self.cycle(size, answers_of, **self.LONG_START)
                    if run.size > size or run.kinds(without=("degraded", "recovered")) != want:
                        bad.append((size, run.size, run.kinds()))
                self.assertEqual(bad, [])

    def test_no_place_is_kept_for_a_warning_that_does_not_come(self):
        full = list(range(1, 51))

        def cut(size, before=None):
            run = self.cycle(size, lambda mon: [page([51], 51, 51)], before, **self.LONG_START)
            return run.lines[0].get("warnings") == "see journal"
        size = max(size for size in self.SIZES if cut(size))
        for name, before in (("given before", lambda mon: mon.run(EXIT, [page([], 1, 50)])),
                             ("the root closed before", lambda mon: mon.run(EXIT, [page(full, 50, 51, closed=True)]))):
            with self.subTest(case=name):
                self.assertFalse(cut(size, before))

    def test_the_line_of_a_rejected_cursor_takes_no_place_of_the_event(self):
        # Where neither its text nor the short view fits beside the places
        # kept, the line is in the journal only.
        bad, printed = [], set()
        for size in self.SIZES:
            run = self.cycle(size, lambda mon: [400, page([2], 2, 51)], lambda mon: mon.run(EXIT, [page([1], 1, 51)]))
            if run.size > size or run.kinds(without=("degraded",)) != ["c-2", "delivered"]:
                bad.append((size, run.size, run.kinds()))
            printed.update(line["action"] for line in run.lines if line["event"] == "degraded" and "action" in line)
        self.assertGreater(len(printed), 1, "the text and its short view")
        self.assertEqual(bad, [])


if __name__ == "__main__":
    unittest.main()

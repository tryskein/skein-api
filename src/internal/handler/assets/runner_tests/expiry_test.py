#!/usr/bin/env python3
"""Tests of the end of the token (runner/expiry.py): which poll answers make
the warning due, how times are named, the memory of the warning, and the
forms of the warning and of the lost-access stops.

Expected values are those of the spec: the threshold is 50 minutes by the
server's clock, inclusive; times are named in UTC to the second, rounded
down, and only when they are RFC 3339 moments with a zone; attempts are 5
minutes apart; the first form that fits is taken; a stop asks for at most
one new monitor.

Run on its own: python3 internal/handler/assets/runner_tests/expiry_test.py
Standard library of Python 3.6 only.
"""

import json
import os
import re
import shutil
import sys
import tempfile
import time
import unittest
from unittest import mock

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)

import harness  # noqa: E402

CLIENT = {"_SKEIN_LOADER_MODE": "client"}
RUNNER = harness.load_runner(CLIENT)
LEGACY = harness.load_runner()
ISSUE = "zz-77"
ENDS_AT = "2026-01-02T12:00:00Z"
CURSOR = {"ts": "2026-01-02T11:05:06.789Z", "id": 41}
BOUNDARY = "2026-01-02T11:05:06Z"
STOPPED = 1767355200.9  # 2026-01-02T12:00:00.9Z
STOPPED_AT = "2026-01-02T12:00:00Z"
TOOL = "skein_get_monitor_script"
REASONS = ("token_expired", "visibility_lost")
# The tightest stdout line of the registry.
TIGHTEST_LINE = 400
ENV = {"SKEIN_CLIENT": "codex", "SKEIN_PLATFORM": "posix", "SKEIN_SUBTREE": "1",
       "SKEIN_EVENT_TYPES": "comment.created,issue.closed"}


def answer(deadline=ENDS_AT, now="2026-01-02T11:30:00Z", **more):
    return {"notifications": [], "token": dict({"absoluteDeadline": deadline, "serverTime": now}, **more)}


class Home(object):
    """A private token directory of an issue and the journal of its
    monitor."""

    def __init__(self, test, issue=ISSUE, runner=RUNNER):
        self.root = tempfile.mkdtemp(prefix="skein-expiry-")
        test.addCleanup(shutil.rmtree, self.root, True)
        token_dir = os.path.join(self.root, "skein-mon-%s-0123456789abcdef" % issue)
        os.mkdir(token_dir, 0o700)
        self.token = os.path.join(token_dir, "token")
        self.state = os.path.join(token_dir, "state.json")
        self.env = {"XDG_STATE_HOME": os.path.join(self.root, "state"), "HOME": self.root}
        self.journal = runner.Journal(self.token, issue, env=self.env)
        self.name = os.path.basename(self.journal.path)

    def write_state(self, **parts):
        with open(self.state, "w") as fh:
            json.dump(dict({"version": 1, "cursor": CURSOR}, **parts), fh)
        os.chmod(self.state, 0o600)

    def records(self):
        """Every line of every kept journal file."""
        out = []
        for name in sorted(os.listdir(os.path.dirname(self.journal.path))):
            with open(os.path.join(os.path.dirname(self.journal.path), name)) as fh:
                out.extend(json.loads(line) for line in fh)
        return out


def expiring(journal=None, issue=ISSUE, cursor=CURSOR, preflight=None, env=ENV, runner=RUNNER, secrets=()):
    return runner.ExpiringMessage(issue, ENDS_AT, cursor, journal, preflight, env, secrets)


def stopped(reason, journal=None, issue=ISSUE, cursor=CURSOR, env=ENV, runner=RUNNER, secrets=()):
    return runner.LostAccessMessage(reason, issue, STOPPED, cursor, 401, journal, env, secrets)


def messages(journal=None, **kw):
    """The warning and both stops."""
    return [("token_expiring", expiring(journal, **kw))] + [(r, stopped(r, journal, **kw)) for r in REASONS]


class ThresholdTest(unittest.TestCase):
    """Matrix row 10."""

    def test_only_a_usable_token_at_the_threshold_makes_the_warning_due(self):
        cases = [
            ("no token", {"notifications": []}, None),
            ("not an answer", None, None),
            ("token is a string", {"token": "x"}, None),
            ("token is a list", {"token": []}, None),
            ("deadline missing", {"token": {"serverTime": "2026-01-02T11:30:00Z"}}, None),
            ("server time missing", {"token": {"absoluteDeadline": ENDS_AT}}, None),
            ("deadline without a zone", answer(deadline="2026-01-02T12:00:00"), None),
            ("server time without a zone", answer(now="2026-01-02T11:30:00"), None),
            ("server time is a number", answer(now=1767353400), None),
            ("server time at the deadline", answer(now=ENDS_AT), None),
            ("server time past the deadline", answer(now="2026-01-02T12:00:01Z"), None),
            ("more than 50 minutes", answer(now="2026-01-02T11:09:59.999999Z"), None),
            ("exactly 50 minutes", answer(now="2026-01-02T11:10:00Z"), ENDS_AT),
            ("30 minutes", answer(), ENDS_AT),
            ("the last instant", answer(now="2026-01-02T11:59:59.999999Z"), ENDS_AT),
            ("unknown fields", answer(kind="monitor", extra={"a": 1}), ENDS_AT),
            ("unusable expiresAt", answer(expiresAt="soon"), ENDS_AT),
            ("zones differ", answer(deadline="2026-01-02T14:00:00+02:00", now="2026-01-02T06:10:00-05:00"), ENDS_AT),
        ]
        for name, body, want in cases:
            with self.subTest(name):
                self.assertEqual(RUNNER.expiring_deadline(body), want)


class TimeTest(unittest.TestCase):
    """Matrix row 11."""

    def test_a_moment_is_named_in_utc_rounded_down_to_the_second(self):
        for value, want in (("2026-01-02T03:04:05Z", "2026-01-02T03:04:05Z"),
                            ("2026-01-02T03:04:05.999999999Z", "2026-01-02T03:04:05Z"),
                            ("2026-01-02T03:04:05.9+02:30", "2026-01-02T00:34:05Z"),
                            ("2026-01-01T23:30:00-01:00", "2026-01-02T00:30:00Z"),
                            ("2026-01-02T23:04:05+23:59", "2026-01-01T23:05:05Z"),
                            ("2026-01-02t03:04:05z", "2026-01-02T03:04:05Z")):
            with self.subTest(value):
                self.assertEqual(RUNNER.shown_instant(value), want)

    @unittest.skipUnless(hasattr(time, "tzset"), "a time zone of the process")
    def test_the_time_of_a_stop_is_in_utc_whatever_the_zone_of_the_machine(self):
        self.addCleanup(time.tzset)
        zone = mock.patch.dict(os.environ, {"TZ": "ZZZ-05:30"})
        zone.start()
        self.addCleanup(zone.stop)
        time.tzset()
        self.assertEqual(time.localtime(STOPPED).tm_hour, 17)
        self.assertEqual(stopped("token_expired").line()["stoppedAt"], STOPPED_AT)

    def test_a_time_that_is_no_moment_is_not_named_and_the_whole_issue_is_checked(self):
        for value in ("2026-01-02T03:04:05", "2026-01-02 03:04:05Z", "2026-02-30T03:04:05Z", "2026-01-02T25:04:05Z",
                      "2026-01-02T03:04:05+99:00", "2026-01-02T03:04:05+24:00", "2026-01-02T03:04:05+23:60",
                      "2026-01-02T03:04:05Z\n", "0001-01-01T00:00:00+01:00", "t", "", None, 5, {}):
            for name, message in messages("j.jsonl", cursor={"ts": value, "id": 1}):
                with self.subTest(value=value, message=name):
                    line = message.line()
                    self.assertNotIn("checkSince", line)
                    self.assertNotIn("missedSince", line)
                    self.assertIn("whole issue " + ISSUE, line["action"])
                    text = message.text()
                    self.assertNotRegex(text, "(checkSince|missedSince)=")
                    if isinstance(value, str) and len(value) > 1:
                        self.assertNotIn(value, json.dumps(line) + text)

    def test_a_missing_cursor_has_no_boundary(self):
        for cursor in (None, {}, "2026-01-02T03:04:05Z"):
            self.assertIsNone(RUNNER.cursor_boundary(cursor))


@unittest.skipUnless(os.name == "posix", "a private directory of POSIX")
class MemoryTest(unittest.TestCase):
    """Matrix row 12. A new process is a runner loaded anew."""

    def memory(self, home, now, runner=None):
        return (runner or harness.load_runner(CLIENT)).ExpiryMemory(home.token, lambda: now)

    def test_everything_outlives_a_lost_cursor_and_a_new_process(self):
        home = Home(self)
        home.write_state()
        runner = harness.load_runner(CLIENT)
        first = self.memory(home, 1000.0, runner)
        first.note_unknown("zavod", [["zavod", "a", []]])
        first.begin_retry()
        runner.save_cursor(home.token, None)
        second = self.memory(home, 1001.0)
        self.assertEqual((second.done, second.attempt_end), (False, 1000.0))
        self.assertEqual(second.unknown, {"channel": "zavod", "addressee": [["zavod", "a", []]], "retried": True})
        second.mark_done()
        third = self.memory(home, 1002.0)
        self.assertTrue(third.done)
        self.assertFalse(third.attempt_allowed())

    def test_a_state_without_a_usable_memory_reads_as_not_warned(self):
        for name, parts in (
                ("an earlier state", {}),
                ("not an object", {"expiryWarning": "yes"}),
                ("values of other types", {"expiryWarning": {"doneAt": "1", "attemptEndedAt": True, "unknown": []}}),
                ("not a number", {"expiryWarning": {"doneAt": float("nan"), "attemptEndedAt": -1}}),
                ("the future", {"expiryWarning": {"doneAt": 2000.5, "attemptEndedAt": 2001}}),
                ("an incomplete outcome", {"expiryWarning": {"unknown": {"channel": "zavod", "retried": False}}})):
            with self.subTest(name):
                home = Home(self)
                home.write_state(**parts)
                memory = self.memory(home, 2000.0)
                self.assertEqual((memory.done, memory.attempt_end, memory.unknown), (False, None, None))
                self.assertTrue(memory.attempt_allowed())

    def test_attempts_are_five_minutes_apart_from_the_end_of_the_last_one(self):
        home = Home(self)
        home.write_state()
        self.memory(home, 1000.0).end_attempt()
        for now, allowed in ((1000.0, False), (1299.9, False), (1300.0, True)):
            with self.subTest(now=now):
                self.assertIs(self.memory(home, now).attempt_allowed(), allowed)


@unittest.skipUnless(os.name == "posix", "the POSIX journal")
class ChoiceTest(unittest.TestCase):
    """Matrix rows 13 and 16."""

    def require_line(self, name, form, line, issue, home):
        """The composition the spec requires of a line of this form."""
        text = json.dumps(line, ensure_ascii=False)
        if name == "token_expiring":
            self.assertEqual((line["event"], line["issue"], line["endsAt"], line["checkSince"]),
                             ("token_expiring", issue, ENDS_AT, BOUNDARY))
        else:
            self.assertEqual((line["event"], line["reason"], line["stoppedAt"], line["missedSince"]),
                             ("closed", name, STOPPED_AT, BOUNDARY))
        if form == RUNNER.FORM_MINIMAL:
            self.assertEqual(set(line), {"event", "reason", "stoppedAt", "missedSince"})
            return
        self.assertIn(issue, text)
        if form == RUNNER.FORM_REFERENCE:
            self.assertIn(home.name, line["action"])
            self.assertNotIn(TOOL, text)
        else:
            self.assertEqual(line["action"].count(RUNNER.mint_call(issue, ENV)), 1)
            self.assertIn("from " + BOUNDARY, line["action"])

    def test_a_shrinking_line_limit_takes_each_form_in_turn(self):
        issue = "zz-\u0436\U0001f600"
        for name, message_of in (("token_expiring", expiring),) + tuple(
                (r, lambda journal, r=r, **kw: stopped(r, journal, **kw)) for r in REASONS):
            for unit in ("chars", "utf16", "bytes"):
                with self.subTest(message=name, unit=unit):
                    home = Home(self)
                    message = message_of(home.name, issue=issue)
                    record = RUNNER.FullRecord(home.journal, message)
                    limit, taken = 100000, []
                    while True:
                        form, text = RUNNER.choose_line(message, limit, unit, record=record)
                        if form is None:
                            self.assertIsNone(text)
                            taken.append(form)
                            break
                        taken.append(form)
                        self.require_line(name, form, json.loads(text), issue, home)
                        if form == RUNNER.FORM_MINIMAL:
                            break
                        size = {"chars": len(text), "utf16": len(text.encode("utf-16-le")) // 2,
                                "bytes": len(text.encode("utf-8"))}[unit]
                        self.assertLessEqual(size, limit)
                        self.assertEqual(RUNNER.choose_line(message, size, unit, record=record), (form, text))
                        limit = size - 1
                    last = None if name == "token_expiring" else RUNNER.FORM_MINIMAL
                    self.assertEqual(taken, [RUNNER.FORM_FULL, RUNNER.FORM_SHORT, RUNNER.FORM_REFERENCE, last])

    def test_a_shrinking_channel_limit_takes_each_form_in_turn_and_then_refuses(self):
        for name, batch in ((n, b) for n in ("token_expiring",) + REASONS for b in (False, True)):
            with self.subTest(message=name, batch=batch):
                home = Home(self)
                message = dict(messages(home.name))[name]
                record = RUNNER.FullRecord(home.journal, message)
                limit, taken = 100000, []
                while True:
                    form, text = RUNNER.choose_text(message, limit, "chars", batch, record)
                    taken.append(form)
                    if form is None:
                        break
                    self.assertLessEqual(len(text), limit)
                    # The label of a batch argument has no brackets.
                    self.assertTrue(text.startswith("Skein monitor data: " if batch else "[Skein monitor data]. "),
                                    text)
                    times = ("endsAt=" + ENDS_AT, "checkSince=" + BOUNDARY) if name == "token_expiring" else (
                        "stoppedAt=" + STOPPED_AT, "missedSince=" + BOUNDARY)
                    for part in (name, "issue=" + ISSUE, "monitor=" + home.name) + times:
                        self.assertIn(part, text)
                    self.assertEqual(TOOL in text, form != RUNNER.FORM_REFERENCE)
                    if name in REASONS:
                        self.assertRegex(text, r"token_expiring of this monitor is void")
                    limit = len(text) - 1
                first = [RUNNER.FORM_BATCH] if batch else [RUNNER.FORM_FULL, RUNNER.FORM_SHORT]
                self.assertEqual(taken, first + [RUNNER.FORM_REFERENCE, None])

    def test_the_room_left_in_a_cycle_constrains_the_line_too(self):
        home = Home(self)
        message = expiring(home.name)
        record = RUNNER.FullRecord(home.journal, message)
        form, _ = RUNNER.choose_line(message, 5000, fits=lambda text: len(text) <= TIGHTEST_LINE, record=record)
        self.assertEqual(form, RUNNER.FORM_REFERENCE)

    def reference(self, message, record):
        return RUNNER.choose_line(message, TIGHTEST_LINE, record=record)[0]

    def test_a_reference_needs_the_record_and_writes_it_once(self):
        home = Home(self)
        message = expiring(home.name)
        self.assertIsNone(self.reference(message, None))
        record = RUNNER.FullRecord(home.journal, message)
        self.assertEqual(self.reference(message, record), RUNNER.FORM_REFERENCE)
        self.assertEqual(self.reference(message, record), RUNNER.FORM_REFERENCE)
        lines = home.records()
        self.assertEqual([l["event"] for l in lines], ["token_expiring"])
        self.assertIn(RUNNER.mint_call(ISSUE, ENV), lines[0]["action"])
        # The whole warning: only its full form names the end in the action.
        self.assertIn(ENDS_AT, lines[0]["action"])

    def test_a_rotated_record_still_counts_and_an_evicted_one_is_written_again(self):
        home = Home(self)
        message = expiring(home.name)
        record = RUNNER.FullRecord(home.journal, message)
        self.assertTrue(record.keep())

        def kept():
            return len([l for l in home.records() if l["event"] == "token_expiring"])

        with mock.patch.object(RUNNER, "JOURNAL_MAX_BYTES", 4000):
            for _ in range(RUNNER.JOURNAL_KEEP_FILES - 1):
                home.journal.lifecycle("degraded", cause="x" * 3500)
            self.assertEqual(kept(), 1)
            self.assertEqual(self.reference(message, record), RUNNER.FORM_REFERENCE)
            self.assertEqual(kept(), 1)
            home.journal.lifecycle("degraded", cause="x" * 3500)
            self.assertEqual(kept(), 0)
            self.assertEqual(self.reference(message, record), RUNNER.FORM_REFERENCE)
            self.assertEqual(kept(), 1)

    def test_a_refusing_journal_leaves_the_warning_without_a_form_and_the_stop_with_the_minimal_one(self):
        for name, message in messages("j.jsonl"):
            with self.subTest(name):
                home = Home(self)
                record = RUNNER.FullRecord(home.journal, message)
                with mock.patch.object(home.journal, "_append", side_effect=OSError("disk full")):
                    form = self.reference(message, record)
                    self.assertEqual(RUNNER.choose_text(message, 500, record=record), (None, None))
                self.assertEqual(form, None if name == "token_expiring" else RUNNER.FORM_MINIMAL)

    def test_the_record_of_another_monitor_does_not_count(self):
        mine, other = Home(self), Home(self)
        message = expiring(mine.name)
        theirs = RUNNER.FullRecord(other.journal, expiring(other.name))
        self.assertTrue(theirs.keep())
        record = RUNNER.FullRecord(mine.journal, message)
        self.assertFalse(record.held())
        self.assertEqual(self.reference(message, record), RUNNER.FORM_REFERENCE)
        self.assertEqual(len(mine.records()), 1)
        self.assertNotEqual(mine.records()[0]["lineId"], other.records()[0]["lineId"])


class ActionTest(unittest.TestCase):
    """Matrix row 14."""

    FORMS = ("full", "short", "batch")

    def sentence(self, text, word):
        """The one sentence of text that holds word."""
        found = [s for s in re.split(r"(?<=\.) ", text) if word in s]
        self.assertEqual(len(found), 1, text)
        return found[0]

    def test_a_stop_asks_for_one_conditional_mint_and_the_check_in_either_case(self):
        for reason in REASONS:
            for form in self.FORMS:
                for cursor, boundary in ((CURSOR, BOUNDARY), (None, None)):
                    with self.subTest(reason=reason, form=form, boundary=boundary):
                        action = stopped(reason, "j.jsonl", cursor=cursor).line(form)["action"]
                        mint = self.sentence(action, TOOL)
                        self.assertEqual(action.count(TOOL), 1)
                        self.assertRegex(mint, r"only if no new monitor runs yet, mint one with " + TOOL)
                        self.assertRegex(mint, r"whether or not one already runs, check ")
                        self.assertIn("from " + boundary if boundary else "whole issue", mint)
                        self.assertRegex(action, r"need not follow the issue any more, do nothing")
                        self.assertRegex(self.sentence(action, "token_expiring"), r"void, read before or after")
                        self.assertEqual("until that access is back" in action, reason == "visibility_lost")
                        if reason == "visibility_lost":
                            wait = action.index("until that access is back")
                            self.assertLess(wait, action.index(TOOL))

    def test_the_whole_stop_says_what_ended_the_monitor(self):
        expired, no_access = r"token (has )?expired", r"no longer have access"
        for reason, cause, other in (("token_expired", expired, no_access), ("visibility_lost", no_access, expired)):
            with self.subTest(reason=reason):
                action = stopped(reason, "j.jsonl").line()["action"]
                self.assertRegex(action, cause)
                self.assertNotRegex(action, other)

    def test_no_form_shows_a_value_it_has_not(self):
        for cursor in (CURSOR, None):
            for name, message in messages("j.jsonl", cursor=cursor) + [
                    ("of exit-on-event", expiring("j.jsonl", cursor=cursor, preflight=12))]:
                for form in self.FORMS + ("reference",):
                    with self.subTest(message=name, form=form, cursor=cursor):
                        for text in (json.dumps(message.line(form)), message.text(form, form == "batch")):
                            # "None left" are words of a reference.
                            self.assertNotRegex(text, r"None(?! left)")
                            self.assertNotIn("null", text)

    def test_a_stop_names_whose_clock_each_time_is(self):
        for reason in REASONS:
            for form in self.FORMS:
                with self.subTest(reason=reason, form=form):
                    known = stopped(reason).line(form)["action"]
                    self.assertRegex(known, r"stoppedAt[^,.]*machine")
                    self.assertRegex(known, r"missedSince[^,.]*server time")
                    self.assertNotIn("server time", stopped(reason, cursor=None).line(form)["action"])

    def test_the_warning_keeps_the_old_monitor_running(self):
        for form in self.FORMS:
            for cursor, check in ((CURSOR, "from " + BOUNDARY), (None, "whole issue")):
                with self.subTest(form=form, check=check):
                    action = expiring("j.jsonl", cursor=cursor).line(form)["action"]
                    self.assertEqual(action.count(TOOL), 1)
                    self.assertRegex(self.sentence(action, TOOL), r"^If no new monitor runs yet, mint ")
                    self.assertRegex(action, r"Do not stop this monitor.*run it again")
                    dead_end = self.sentence(action, "cannot run again")
                    self.assertIn("one new monitor", dead_end)
                    self.assertIn(check, dead_end)
                    self.assertRegex(action, r"endsAt.*server time")
                    self.assertEqual("checkSince" in action, cursor is not None)
                    if form == "full":
                        self.assertIn(ENDS_AT, action)

    def test_the_warning_of_exit_on_event_puts_the_new_monitor_first(self):
        for form in self.FORMS:
            with self.subTest(form=form):
                action = expiring("j.jsonl", preflight=12).line(form)["action"]
                self.assertLess(action.index(TOOL), action.index("working command of preflight 12"))
                self.assertNotIn("Do not stop this monitor", action)

    def test_a_stop_sends_for_earlier_undelivered_events_to_the_journal(self):
        for reason in REASONS:
            self.assertRegex(stopped(reason, "j.jsonl").text(), r"not delivered are in the journal file j\.jsonl")


@unittest.skipUnless(os.name == "posix", "the POSIX journal")
class ReferenceTest(unittest.TestCase):
    """Matrix row 15."""

    def test_a_reference_is_whole_and_the_warning_fits_the_tightest_line(self):
        for issue in ("sk-1265", "skein-1265.12.34.5", "a" * 50 + "-123456.123.45"):
            home = Home(self, issue=issue)
            for name, message in messages(home.name, issue=issue):
                with self.subTest(issue=issue, message=name):
                    line = message.line(RUNNER.FORM_REFERENCE)
                    text = message.text(RUNNER.FORM_REFERENCE)
                    times = {"endsAt": ENDS_AT, "checkSince": BOUNDARY} if name == "token_expiring" else {
                        "stoppedAt": STOPPED_AT, "missedSince": BOUNDARY}
                    for key, value in times.items():
                        self.assertEqual(line[key], value)
                        self.assertIn("%s=%s" % (key, value), text)
                    for body in (line["action"], text):
                        self.assertIn(home.name, body)
                        self.assertRegex(body, r"last %s record" % name)
                        # Down to the oldest file the journal keeps.
                        self.assertRegex(body, r" \.1 to \.%d\b" % (RUNNER.JOURNAL_KEEP_FILES - 1))
                        self.assertIn("Skein guide", body)
                    self.assertIn(issue, json.dumps(line))
                    self.assertIn("issue=%s " % issue, text)
                    if name == "token_expiring":
                        self.assertNotIn("reason", line)
                        self.assertLessEqual(len(json.dumps(line, separators=(",", ":"))), TIGHTEST_LINE)
                    else:
                        self.assertIn("token_expiring", line["action"])
                        self.assertIn("token_expiring", text)

    def test_no_form_of_the_warning_line_has_a_reason(self):
        for form in ("full", "short", "batch", "reference"):
            self.assertNotIn("reason", expiring("j.jsonl").line(form))


class BatchTest(unittest.TestCase):
    """Matrix row 17."""

    ENV = {"SKEIN_CLIENT": "codex", "SKEIN_PLATFORM": "windows", "SKEIN_SUBTREE": "1",
           "SKEIN_EVENT_TYPES": "comment.created,issue.closed"}

    def text(self, message):
        form, text = RUNNER.choose_text(message, batch=True)
        self.assertEqual(form, RUNNER.FORM_BATCH)
        self.assertRegex(text, RUNNER.BATCH_SAFE_ARG)
        return text

    def test_every_parameter_is_named_and_an_unsafe_value_refers_to_the_mint(self):
        for folder, shown in (("/work/plain", "/work/plain"), ("/work/a (b)", None),
                              ("/work/\u0416\u0416", None), ("/work/a and b", None)):
            env = dict(self.ENV, SKEIN_TOKEN_FILE=folder + "/skein-mon-zz-77-0123456789abcdef/token")
            for name, message in messages("j.jsonl", env=env):
                with self.subTest(folder=folder, message=name):
                    text = self.text(message)
                    for part in (name, "issue=" + ISSUE, "monitor=j.jsonl", BOUNDARY, TOOL, "id=" + ISSUE,
                                 "subtree=true", "eventTypes=comment.created,issue.closed", "client=codex",
                                 "platform=windows", "tokenDir=%s" % (shown or "the same as at the mint")):
                        self.assertIn(part, text)

    def test_unsafe_event_types_refer_to_the_mint(self):
        env = dict(self.ENV, SKEIN_EVENT_TYPES="comment(created),issue.closed")
        self.assertIn("eventTypes=the same as at the mint", self.text(expiring("j.jsonl", env=env)))

    def test_an_issue_id_a_batch_program_refuses_leaves_no_form(self):
        self.assertEqual(RUNNER.choose_text(expiring("j.jsonl", issue="zz&77"), batch=True), (None, None))


class MintTest(unittest.TestCase):
    """Matrix row 18, and what never enters a message."""

    def test_with_client_the_call_repeats_every_parameter(self):
        env = dict(ENV, SKEIN_PLATFORM="windows", SKEIN_TOKEN_FILE="/work/t/skein-mon-x/token")
        call = (TOOL + '(id="zz-77", subtree=true, eventTypes=["comment.created", "issue.closed"], client="codex", '
                'platform="windows", tokenDir="/work/t")')
        for name, message in messages("j.jsonl", env=env):
            for form in ("full", "short"):
                with self.subTest(message=name, form=form):
                    self.assertIn(call, message.line(form)["action"])
                    self.assertNotIn("if the earlier mint set them", message.line(form)["action"])

    def test_without_client_the_text_asks_to_repeat_subtree_and_event_types(self):
        for name, message in messages(None, runner=LEGACY):
            for form in ("full", "short"):
                with self.subTest(message=name, form=form):
                    action = message.line(form)["action"]
                    self.assertIn(TOOL + '(id="zz-77")', action)
                    self.assertRegex(action, r"repeating subtree and eventTypes if [^.]* adding nothing else")
                    self.assertNotIn("codex", action)

    def test_secrets_are_cut_out_of_every_form(self):
        secret = "s3cr3t-value"
        env = dict(ENV, SKEIN_EVENT_TYPES="comment.created," + secret)
        for name, message in messages("j.jsonl", env=env, secrets=[secret]):
            with self.subTest(name):
                for form in ("full", "short", "batch", "reference"):
                    self.assertNotIn(secret, json.dumps(message.line(form)))
                    self.assertNotIn(secret, message.text(form))
                self.assertIn("eventTypes=the same as at the mint", RUNNER.choose_text(message, batch=True)[1])


if __name__ == "__main__":
    unittest.main()

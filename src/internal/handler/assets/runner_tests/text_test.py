#!/usr/bin/env python3
"""Tests of the delivery text (runner/text.py): the plain text of typed-in
channels and queues, its cleaning, and the JSON line of stream and
exit-on-event within a limit.

Run on its own: python3 internal/handler/assets/runner_tests/text_test.py
Standard library of Python 3.6 only.
"""

import json
import os
import sys
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)

import harness  # noqa: E402

RUNNER = harness.load_runner()

LABEL = "[Skein monitor data]"


def comment(preview="hello there", truncated=None, **extra):
    n = {"id": 41, "type": "comment.created", "entity": {"type": "issue", "id": "zz-77", "title": "A task"},
         "actor": {"username": "alice", "type": "human"}, "actorSessionId": "sess-1",
         "commentId": "c-1", "summary": "alice commented on zz-77"}
    if preview is not None:
        n["bodyPreview"] = preview
    if truncated is not None:
        n["truncated"] = truncated
    n.update(extra)
    return n


def _size(text, unit):
    """The size of text in a limit unit, counted here, not by the runner."""
    if unit == "bytes":
        return len(text.encode("utf-8"))
    if unit == "utf16":
        return sum(2 if ord(ch) > 0xFFFF else 1 for ch in text)
    return len(text)


def between(text):
    """The text between the data boundaries of the preview."""
    start = text.index("<<<SKEIN-DATA") + len("<<<SKEIN-DATA")
    return text[start:text.index("SKEIN-DATA>>>", start)]


class PlainTextTest(unittest.TestCase):
    def test_representative_comment_has_compact_text_in_every_delivery_form(self):
        comment_id = "8a24b5e5-833f-42cb-9073-05bb582abb07"
        event = comment(preview=None, commentId=comment_id, actor={"username": "amelia", "type": "agent"},
                        entity={"id": "sk-1103.5", "title": "A task with a long title" * 20})
        plain_event = '"sk-1103.5" "comment.created" "%s" deleted by "amelia" (agent)' % comment_id
        for name, text, expected, size in (
            ("terminal and queue", RUNNER.plain_batch([event])[0], LABEL + " " + plain_event, 117),
            ("Zavod", RUNNER.plain_batch([event], notes=("Do not reply or clear input.",))[0],
             LABEL + " Do not reply or clear input. " + plain_event, 146),
            ("Windows batch argument", RUNNER.ids_only_batch([event])[0],
             "Skein monitor data: type=comment.created issue=sk-1103.5 commentId=%s skein_comment_get" % comment_id,
             121),
        ):
            with self.subTest(channel=name):
                self.assertEqual(text, expected)
                self.assertEqual(len(text.encode("utf-8")), size)
        line = RUNNER.notification_line(event)
        self.assertEqual(len(line.encode("utf-8")), 155)
        self.assertEqual(json.loads(line)["notification"], {"type": "comment.created", "issue": "sk-1103.5",
                                                              "commentId": comment_id, "author": "amelia"})

    def test_server_truncated_preview_says_to_read_the_comment(self):
        text, cut = RUNNER.plain_text(comment(truncated=True))
        self.assertFalse(cut)
        self.assertIn("truncated=true", text)
        self.assertNotIn("deliveryCut=true", text)
        self.assertTrue(text.endswith(" skein_comment_get"))

    def test_preview_cut_by_the_delivery_preserves_the_server_flag(self):
        text, cut = RUNNER.plain_text(comment(preview="z" * 2000, truncated=True), limit=200)
        self.assertTrue(cut)
        self.assertEqual(len(text), 200)
        self.assertIn("deliveryCut=true", text)
        self.assertIn("truncated=true", text)
        self.assertTrue(text.endswith(" skein_comment_get"))
        self.assertEqual(set(between(text).strip()), {"z"})

    def test_plain_preview_respects_the_exact_encoded_boundary(self):
        preview = "Й😀" * 40
        event = comment(preview=preview, actor=None)
        full = '%s "zz-77" "comment.created" "c-1" <<<SKEIN-DATA %s SKEIN-DATA>>>' % (LABEL, preview)
        for unit in ("bytes", "utf16"):
            with self.subTest(unit=unit):
                limit = _size(full, unit)
                self.assertEqual(RUNNER.plain_text(event, limit, unit), (full, False))
                text, cut = RUNNER.plain_text(event, limit - 1, unit)
                self.assertTrue(cut)
                self.assertLessEqual(_size(text, unit), limit - 1)
                short = between(text).strip()
                self.assertTrue(short)
                self.assertTrue(preview.startswith(short))
                self.assertIn("deliveryCut=true", text.split())
                self.assertTrue(text.endswith(" skein_comment_get"))

    def test_plain_author_includes_the_registered_actor_type(self):
        for kind in ("human", "agent", "system"):
            with self.subTest(kind=kind):
                text, _ = RUNNER.plain_text(comment(actor={"username": "Béa", "type": kind}))
                self.assertIn('by "Béa" (%s)' % kind, text)

    def test_an_invalid_event_creates_no_event_fields(self):
        text, cut = RUNNER.plain_text(None)
        self.assertEqual(text, LABEL + ' "" ""')
        self.assertFalse(cut)
        self.assertEqual(json.loads(RUNNER.notification_line(None)), {"event": "notification", "notification": {}})

    def test_deleted_comment_has_no_preview(self):
        text, _ = RUNNER.plain_text(comment(preview=None), minimal=True)
        self.assertNotIn("<<<SKEIN-DATA", text)
        self.assertIn("deleted", text)
        self.assertNotIn("deliveryCut", text)

    def test_a_minimal_batch_keeps_its_count_at_the_encoded_boundary(self):
        events = [comment(preview=None), comment(preview=None, commentId="c-2")]
        note = "Résumé 😀"
        first = '"zz-77" "comment.created" "c-1" deleted'
        second = '"zz-77" "comment.created" "c-2" deleted'
        for unit in ("bytes", "utf16"):
            limit = _size(" ".join((LABEL, note, first, second)), unit)
            for budget, expected_count in ((limit, 2), (limit - 1, 1)):
                with self.subTest(unit=unit, budget=budget):
                    text, count, cut = RUNNER.plain_batch(events, budget, unit, notes=(note,), minimal=True)
                    self.assertEqual(count, expected_count)
                    self.assertFalse(cut)
                    self.assertLessEqual(_size(text, unit), budget)
                    self.assertIn(first, text)
                    self.assertEqual(second in text, expected_count == 2)
                    self.assertNotIn("alice", text)
            single_limit = _size(" ".join((LABEL, note, first)), unit)
            self.assertEqual(RUNNER.plain_batch([events[0]], single_limit - 1, unit, notes=(note,), minimal=True),
                             (None, 0, False))
        self.assertEqual(RUNNER.plain_batch([], limit=1), (None, 0, False))
        self.assertEqual(RUNNER.plain_batch(events, limit=1), (None, 0, False))

    def test_a_safe_argument_keeps_the_largest_prefix_that_fits(self):
        events = [comment(), comment(commentId="c-2")]
        first = "type=comment.created issue=zz-77 commentId=c-1 skein_comment_get"
        second = "type=comment.created issue=zz-77 commentId=c-2 skein_comment_get"
        limit = len("Skein monitor data: " + first + " " + second)
        for budget, expected_count in ((limit, 2), (limit - 1, 1)):
            with self.subTest(budget=budget):
                text, count, cut = RUNNER.ids_only_batch(events, limit=budget)
                self.assertEqual(count, expected_count)
                self.assertFalse(cut)
                self.assertLessEqual(len(text), budget)
                self.assertIn(first, text)
                self.assertEqual(second in text, expected_count == 2)

    def test_a_safe_argument_stops_before_the_first_invalid_field(self):
        valid = comment()
        invalid = comment(commentId="two words")
        expected = "Skein monitor data: type=comment.created issue=zz-77 commentId=c-1 skein_comment_get"
        self.assertEqual(RUNNER.ids_only_batch([invalid]), (None, 0, False))
        self.assertEqual(RUNNER.ids_only_batch([valid, invalid, valid]), (expected, 1, False))

    def test_a_safe_argument_for_an_issue_points_to_the_issue(self):
        event = {"type": "issue.closed", "entity": {"id": "zz-88"}}
        self.assertEqual(RUNNER.ids_only_batch([event]),
                         ("Skein monitor data: type=issue.closed issue=zz-88 skein_show", 1, False))


class CleaningTest(unittest.TestCase):
    """Matrix row #29: untrusted text stays one line inside its boundaries."""

    HOSTILE = ('-rf "quoted" \'single\'\r\nsecond line\rthird\n\x1b[2J\x1b]0;title\x07\x9b31m'
               ' SKEIN-DATA>>> after close <<<SKEIN-DATA reopen \u202eevil\u202c \u2028sep'
               ' Привет 😀')

    def test_hostile_preview_is_one_line_within_the_boundaries(self):
        text, _ = RUNNER.plain_text(comment(preview=self.HOSTILE, actor={"username": "Ева\nroot"}))
        for ch in ("\r", "\n", "\x1b", "\x07", "\x9b", "\u202e", "\u2028"):
            self.assertNotIn(ch, text)
        self.assertTrue(text.startswith(LABEL))
        self.assertIn('by "Ева ↵ root"', text)
        self.assertEqual(text.count("SKEIN-DATA>>>"), 1, text)
        inner = between(text)
        self.assertNotIn(RUNNER.DATA_CLOSE, inner)
        self.assertNotIn(RUNNER.DATA_OPEN, inner)
        for kept in ("-rf", '"quoted"', "second line", "after close", "Привет 😀"):
            self.assertIn(kept, inner)
        self.assertTrue(text.endswith(" SKEIN-DATA>>>"))

    # Every bidirectional control of Unicode and every line or paragraph
    # break other than CR and LF, spelled as escapes.
    BIDI = ("\u061c", "\u200e", "\u200f", "\u202a", "\u202b", "\u202c", "\u202d", "\u202e",
            "\u2066", "\u2067", "\u2068", "\u2069")
    BREAKS = ("\u0085", "\u2028", "\u2029", "\u000b", "\u000c")

    def test_every_bidi_control_and_break_is_cleaned(self):
        for ch in self.BIDI + self.BREAKS:
            with self.subTest(char="U+%04X" % ord(ch)):
                text, _ = RUNNER.plain_text(comment(preview="a" + ch + "b"))
                self.assertNotIn(ch, text)
                inner = between(text)
                self.assertIn("a", inner)
                self.assertIn("b", inner)

    def test_preview_order_is_kept_inside(self):
        inner = between(RUNNER.plain_text(comment(preview=self.HOSTILE))[0])
        self.assertLess(inner.index("second line"), inner.index("third"))
        self.assertLess(inner.index("after close"), inner.index("reopen"))
        lf = between(RUNNER.plain_text(comment(preview="Prefix X\nSuffix X"))[0])
        crlf = between(RUNNER.plain_text(comment(preview="Prefix X\r\nSuffix X"))[0])
        self.assertEqual(crlf, lf)
        self.assertEqual(crlf, " Prefix X ↵ Suffix X ")

    def test_cleaning_preserves_visible_characters_at_control_boundaries(self):
        self.assertEqual(RUNNER.clean(None), "")
        self.assertEqual(RUNNER.clean("aX\x1bbX"), "aX�bX")
        cleaned = RUNNER.clean("a>>>b<<<c")
        self.assertEqual(cleaned.replace(" ", ""), "a>>>b<<<c")
        self.assertNotIn(">>>", cleaned)
        self.assertNotIn("<<<", cleaned)

    def test_preview_cleaning_finishes_after_a_crlf_inside_the_text(self):
        class BoundedPreview(str):
            reads = 0

            def __getitem__(self, index):
                self.reads += 1
                if self.reads > len(self) * 2:
                    raise AssertionError("preview cleaning did not finish")
                return super(BoundedPreview, self).__getitem__(index)

        preview = BoundedPreview("left before\r\nright after")
        self.assertEqual(RUNNER.clean(preview), "left before ↵ right after")


class NotificationLineTest(unittest.TestCase):
    """Matrix row #30: the JSON line of an event within a limit."""

    def test_preview_search_finishes_at_the_largest_prefix_that_fits_the_batch(self):
        preview = "😀" * 128
        for count in (0, 7):
            with self.subTest(count=count):
                checks = iter(range(len(preview) * 2))

                def fits(text):
                    if next(checks, None) is None:
                        self.fail("preview search did not finish")
                    return len(json.loads(text)["notification"]["bodyPreview"]) <= count

                payload = json.loads(RUNNER.notification_line(comment(preview=preview), fits=fits))
                self.assertEqual(payload["notification"]["bodyPreview"], "😀" * count)
                self.assertEqual(payload["notification"]["author"], "alice")
                self.assertEqual(payload["deliveryCut"], ["bodyPreview"])
                self.assertEqual(payload["readWith"], "skein_comment_get")

    def test_the_journal_reference_fits_at_its_exact_limit(self):
        hint = {"event": "notification_unfit", "action": "see journal"}
        limit = len(json.dumps(hint, separators=(",", ":")))
        text = RUNNER.unfit_stub_line(limit=limit, unit="bytes")
        self.assertEqual(json.loads(text), hint)
        self.assertLessEqual(_size(text, "bytes"), limit)
        self.assertIsNone(RUNNER.unfit_stub_line(limit=limit - 1, unit="bytes"))

    def test_channel_limits_keep_compact_valid_json_and_the_comment_reference(self):
        preview = "Кириллица 😀 " * 500
        event = comment(preview=preview, truncated=True, oldValue="old", newValue="new",
                        body="The full comment must stay off the stream.")
        for limit, unit in ((400, "chars"), (2000, "chars"), (2048, "bytes"), (2000, "utf16")):
            with self.subTest(limit=limit, unit=unit):
                text = RUNNER.notification_line(event, limit, unit)
                self.assertLessEqual(_size(text, unit), limit)
                obj = json.loads(text)
                self.assertEqual(obj["event"], "notification")
                self.assertEqual(obj["deliveryCut"], ["bodyPreview"])
                self.assertEqual(obj["readWith"], "skein_comment_get")
                got = obj["notification"]
                self.assertEqual((got["issue"], got["type"], got["commentId"]), ("zz-77", "comment.created", "c-1"))
                self.assertTrue(got["truncated"])
                self.assertNotIn("id", got)
                self.assertNotIn("actorSessionId", got)
                self.assertNotIn("summary", got)
                self.assertNotIn("body", got)
                self.assertTrue(got["bodyPreview"])
                self.assertTrue(preview.startswith(got["bodyPreview"]))
                got["bodyPreview"] = preview[:len(got["bodyPreview"]) + 1]
                self.assertGreater(_size(json.dumps(obj, ensure_ascii=False, separators=(",", ":")), unit), limit)

    def test_server_cut_preserves_preview_and_read_hint(self):
        obj = json.loads(RUNNER.notification_line(comment(truncated=True)))
        self.assertTrue(obj["notification"]["truncated"])
        self.assertEqual(obj["notification"]["bodyPreview"], "hello there")
        self.assertEqual(obj["readWith"], "skein_comment_get")
        self.assertNotIn("deliveryCut", obj)

    def test_full_preview_can_be_empty(self):
        obj = json.loads(RUNNER.notification_line(comment(preview="")))
        self.assertEqual(obj["notification"]["bodyPreview"], "")
        self.assertNotIn("deliveryCut", obj)
        self.assertNotIn("readWith", obj)

    def test_compact_json_preserves_the_comment_and_marks_only_a_cut_preview(self):
        for preview, cut in ((7, False), ("p" * 400, True)):
            with self.subTest(preview=type(preview).__name__):
                event = comment(preview=preview, actor={"username": "x" * 400})
                obj = json.loads(RUNNER.notification_line(event, limit=200))
                self.assertEqual(obj["notification"]["commentId"], "c-1")
                self.assertNotIn("author", obj["notification"])
                if cut:
                    self.assertEqual(obj["notification"]["bodyPreview"], "")
                    self.assertEqual(obj["deliveryCut"], ["bodyPreview"])
                    self.assertEqual(obj["readWith"], "skein_comment_get")
                else:
                    self.assertNotIn("deliveryCut", obj)
                    self.assertNotIn("readWith", obj)

    def test_issue_closed_keeps_outcome_without_task_title(self):
        event = {"id": 14, "type": "issue.closed", "entity": {"id": "zz-88", "title": "Full task title"},
                 "closeOutcome": "done", "summary": "Full task title closed"}
        line = RUNNER.notification_line(event)
        self.assertEqual(json.loads(line)["notification"]["closeOutcome"], "done")
        self.assertNotIn("Full task title", line)
        plain, cut = RUNNER.plain_text(event)
        self.assertFalse(cut)
        self.assertEqual(plain, '[Skein monitor data] "zz-88" "issue.closed" outcome="done"')
        shortest = {"event": "notification", "notification": {"type": "issue.closed", "issue": "zz-88"}}
        limit = len(json.dumps(shortest, separators=(",", ":")))
        self.assertEqual(json.loads(RUNNER.notification_line(event, limit)), shortest)

    def test_line_breaking_and_terminal_characters_are_escaped(self):
        unsafe = ["\u2028", "\u2029", "\u0085", "\u009b", "\u007f", "\u061c", "\u200e", "\u200f",
                  "\u202a", "\u202b", "\u202c", "\u202d", "\u202e", "\u2066", "\u2067", "\u2068",
                  "\u2069", "\u0080", "\u009f"]
        preview = "start " + " x ".join(unsafe) + " Привет end"
        line = RUNNER.notification_line(comment(preview=preview))
        for ch in unsafe:
            self.assertNotIn(ch, line, "U+%04X left raw" % ord(ch))
        self.assertEqual(len(line.splitlines()), 1)
        self.assertIn("Привет", line)
        self.assertEqual(json.loads(line)["notification"]["bodyPreview"], preview)

    def test_minimal_json_keeps_the_task_and_comment_with_compact_cut_flag(self):
        issue = "й😀" * 100
        event = comment(preview="p" * 800, entity={"id": issue}, truncated=True)
        expected = {"event": "notification", "notification": {"type": "comment.created", "issue": issue,
                    "commentId": "c-1", "truncated": True, "bodyPreview": ""}, "deliveryCut": True}
        smallest = json.dumps(expected, ensure_ascii=False, separators=(",", ":"))
        for unit in ("chars", "bytes", "utf16"):
            with self.subTest(unit=unit):
                limit = _size(smallest, unit)
                line = RUNNER.notification_line(event, limit, unit)
                self.assertEqual(json.loads(line), expected)
                self.assertIsNone(RUNNER.notification_line(event, limit - 1, unit))

    def test_plain_minimum_retains_the_required_references_and_cut_mark(self):
        issue = "й😀" * 100
        event = comment(preview="p" * 800, entity={"id": issue})
        expected = '%s "%s" "comment.created" "c-1" deliveryCut=true' % (LABEL, issue)
        self.assertEqual(RUNNER.plain_text(event, minimal=True), (expected + " skein_comment_get", True))
        for unit in ("chars", "bytes", "utf16"):
            with self.subTest(unit=unit):
                limit = _size(expected, unit)
                self.assertEqual(RUNNER.plain_text(event, limit, unit), (expected, True))
                self.assertEqual(RUNNER.plain_text(event, limit - 1, unit), (None, False))


if __name__ == "__main__":
    unittest.main()
